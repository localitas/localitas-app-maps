package maps

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	client "github.com/localitas/localitas-go"
	"github.com/oklog/ulid/v2"
)

// The basemap: the family picks a region once; the app cuts it out of a
// Protomaps daily build, as `pmtiles extract` does, and keeps it as a
// managed file of the cluster, by ID, which it serves the page over HTTP
// Range requests. Until a region is installed the page asks
// tile.openstreetmap.org, as OpenStreetMap's tile policy lets a browser do.

var (
	// protomapsBuildsURL lists Protomaps' daily planet builds, newest last.
	protomapsBuildsURL = "https://build-metadata.protomaps.dev/builds.json"
	// protomapsBuildURL is where a listed build is read from.
	protomapsBuildURL = "https://build.protomaps.com/"
	// extractRetry is how a range of a build is asked again.
	extractRetry = defaultRetry
)

// Region statuses.
const (
	basemapInstalling = "installing"
	basemapInstalled  = "installed"
	basemapFailed     = "failed"
)

// The managed files a basemap is kept as are Localitas's own, in its folder
// Maps: the family's, not one person's, and kept when the person who
// installed it leaves.
const (
	basemapOwner  = "system:localitas"
	basemapFolder = "Maps"
)

// BasemapRegion is a region a family installed or is installing.
type BasemapRegion struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Region
	SourceURL  string `json:"source_url"`
	Status     string `json:"status"`
	BytesDone  int64  `json:"bytes_done"`
	BytesTotal int64  `json:"bytes_total"`
	FileID     string `json:"file_id,omitempty"`
	FileSize   int64  `json:"file_size,omitempty"`
	FileHash   string `json:"file_hash,omitempty"`
	Error      string `json:"error,omitempty"`
	CreatedBy  string `json:"created_by,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

// TileURL is where the page reads the region's archive, relative to the
// app's base.
func (b *BasemapRegion) TileURL() string { return "basemaps/" + b.ID + ".pmtiles" }

// Percent is how much of the region's tiles has arrived.
func (b *BasemapRegion) Percent() int {
	if b.BytesTotal <= 0 {
		return 0
	}
	return int(min(b.BytesDone*100/b.BytesTotal, 100))
}

const regionColumns = `id, name, min_lon, min_lat, max_lon, max_lat, min_zoom, max_zoom, source_url, status,
	bytes_done, bytes_total, file_id, file_size, file_hash, error, created_by, created_at, updated_at`

func scanRegion(row interface{ Scan(...any) error }) (*BasemapRegion, error) {
	var b BasemapRegion
	err := row.Scan(&b.ID, &b.Name, &b.MinLon, &b.MinLat, &b.MaxLon, &b.MaxLat, &b.MinZoom, &b.MaxZoom, &b.SourceURL, &b.Status,
		&b.BytesDone, &b.BytesTotal, &b.FileID, &b.FileSize, &b.FileHash, &b.Error, &b.CreatedBy, &b.CreatedAt, &b.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func (s *Store) insertRegion(ctx context.Context, b *BasemapRegion) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO basemap_regions (`+regionColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.ID, b.Name, b.MinLon, b.MinLat, b.MaxLon, b.MaxLat, b.MinZoom, b.MaxZoom, b.SourceURL, b.Status,
		b.BytesDone, b.BytesTotal, b.FileID, b.FileSize, b.FileHash, b.Error, b.CreatedBy, b.CreatedAt, b.UpdatedAt)
	return err
}

// basemapRegion is region id, nil when there is none.
func (s *Store) basemapRegion(ctx context.Context, id string) (*BasemapRegion, error) {
	return scanRegion(s.db.QueryRowContext(ctx, `SELECT `+regionColumns+` FROM basemap_regions WHERE id = ?`, id))
}

// installedRegion is the map's region: the newest one installed.
func (s *Store) installedRegion(ctx context.Context) (*BasemapRegion, error) {
	return scanRegion(s.db.QueryRowContext(ctx, `SELECT `+regionColumns+` FROM basemap_regions WHERE status = ? ORDER BY updated_at DESC, id DESC LIMIT 1`, basemapInstalled))
}

// latestRegion is the newest region asked for, whatever became of it.
func (s *Store) latestRegion(ctx context.Context) (*BasemapRegion, error) {
	return scanRegion(s.db.QueryRowContext(ctx, `SELECT `+regionColumns+` FROM basemap_regions ORDER BY id DESC LIMIT 1`))
}

// regionsBefore are the regions asked for before id.
func (s *Store) regionsBefore(ctx context.Context, id string) ([]*BasemapRegion, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+regionColumns+` FROM basemap_regions WHERE id < ? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*BasemapRegion
	for rows.Next() {
		b, err := scanRegion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) setRegionProgress(ctx context.Context, id string, done, total int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE basemap_regions SET bytes_done = ?, bytes_total = ?, updated_at = ? WHERE id = ? AND status = ?`,
		done, total, time.Now().UTC().Unix(), id, basemapInstalling)
	return err
}

// finishRegion records region id installed as file, if it is still being
// installed, and reports whether it was.
func (s *Store) finishRegion(ctx context.Context, id string, file *client.FileNode, size int64, hash string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE basemap_regions SET status = ?, file_id = ?, file_size = ?, file_hash = ?, bytes_done = bytes_total, updated_at = ? WHERE id = ? AND status = ?`,
		basemapInstalled, file.ID, size, hash, time.Now().UTC().Unix(), id, basemapInstalling)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) failRegion(ctx context.Context, id, why string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE basemap_regions SET status = ?, error = ?, updated_at = ? WHERE id = ? AND status = ?`,
		basemapFailed, why, time.Now().UTC().Unix(), id, basemapInstalling)
	return err
}

func (s *Store) deleteRegion(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM basemap_regions WHERE id = ?`, id)
	return err
}

// managedFiles keeps the basemap's archives in the cluster's managed
// storage through the filesystem's node API, as core's apps do
// (base.HTTPManagedFileClient), naming the owner they are kept for.
type managedFiles struct {
	c *client.Client
}

// create stores the size bytes of r as a new file named name in Localitas's
// folder Maps, a free variant of the name where it is taken.
func (m managedFiles) create(ctx context.Context, name string, r io.ReaderAt, size int64) (*client.FileNode, error) {
	q := url.Values{"owner_id": {basemapOwner}, "folder": {basemapFolder}, "name": {name}, "conflict": {"rename"}}
	var out client.FileNode
	if err := m.c.Send(ctx, http.MethodPost, "/apps/filesystem/api/nodes?"+q.Encode(), "application/octet-stream", io.NewSectionReader(r, 0, size), &out); err != nil {
		return nil, err
	}
	if out.ID == "" {
		return nil, errors.New("core stored the basemap but named no file ID")
	}
	return &out, nil
}

// remove moves file id to its owner's trash; a file gone already is no
// error.
func (m managedFiles) remove(ctx context.Context, id string) error {
	err := m.c.Do(ctx, http.MethodDelete, "/apps/filesystem/api/nodes/"+url.PathEscape(id)+"?owner_id="+url.QueryEscape(basemapOwner), nil, nil)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}

type byteRangeKey struct{}

type byteRange struct{ off, n int64 }

// rangedTransport asks for the byte range its request's context carries,
// and takes only the 206 of exactly those bytes: core's answer of a whole
// file to a part asked for is an error, not bytes at the wrong place.
type rangedTransport struct{ base http.RoundTripper }

func (t rangedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rg, ok := req.Context().Value(byteRangeKey{}).(byteRange)
	if !ok {
		return t.base.RoundTrip(req)
	}
	req = req.Clone(req.Context())
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", rg.off, rg.off+rg.n-1))
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode >= 400 {
		return resp, err
	}
	start, _, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if resp.StatusCode != http.StatusPartialContent || !ok || start != rg.off {
		resp.Body.Close()
		return nil, fmt.Errorf("asked core for bytes %d-%d of %s, it answered %d %q", rg.off, rg.off+rg.n-1, req.URL.Path, resp.StatusCode, resp.Header.Get("Content-Range"))
	}
	return resp, nil
}

var rangedHTTP = func() *http.Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.ResponseHeaderTimeout = time.Minute
	return &http.Client{Transport: rangedTransport{base: base}}
}()

// fileBytes reads a managed file's bytes by ID through the filesystem API,
// from whichever node holds them, a range at a time.
type fileBytes struct {
	ctx  context.Context
	c    *client.Client
	id   string
	size int64
}

func (f fileBytes) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.size {
		return 0, io.EOF
	}
	n := min(int64(len(p)), f.size-off)
	ctx := context.WithValue(f.ctx, byteRangeKey{}, byteRange{off: off, n: n})
	w := &sliceWriter{b: p[:n]}
	if _, err := f.c.Download(ctx, "/apps/filesystem/managed/"+url.PathEscape(f.id), w); err != nil {
		return w.n, err
	}
	if int64(w.n) < n {
		return w.n, io.ErrUnexpectedEOF
	}
	if n < int64(len(p)) {
		return w.n, io.EOF
	}
	return w.n, nil
}

// sliceWriter fills b, and refuses a byte more.
type sliceWriter struct {
	b []byte
	n int
}

func (w *sliceWriter) Write(p []byte) (int, error) {
	if len(p) > len(w.b)-w.n {
		return 0, errors.New("core answered more bytes than were asked for")
	}
	w.n += copy(w.b[w.n:], p)
	return len(p), nil
}

// basemaps runs the app's installs: one at a time, a newer one ending the
// one before.
type basemaps struct {
	mu     sync.Mutex
	cancel map[string]context.CancelFunc
	// ended is closed when the install of its region ends.
	ended map[string]chan struct{}
	wg    sync.WaitGroup
}

// awaitInstall waits up to timeout for this app's install of region id to
// end; an install it is not running has ended.
func (a *App) awaitInstall(ctx context.Context, id string, timeout time.Duration) {
	a.basemaps.mu.Lock()
	ended, ok := a.basemaps.ended[id]
	a.basemaps.mu.Unlock()
	if !ok {
		return
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-ended:
	case <-t.C:
	case <-ctx.Done():
	}
}

// newestBuild is the URL of Protomaps' newest daily planet build.
func newestBuild(ctx context.Context) (string, error) {
	resp, err := within(30*time.Second).Get(ctx, "Protomaps builds", protomapsBuildsURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the list of Protomaps builds answered %s", resp.Status)
	}
	var builds []struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&builds); err != nil {
		return "", fmt.Errorf("the list of Protomaps builds: %w", err)
	}
	for i := len(builds) - 1; i >= 0; i-- {
		if strings.HasSuffix(builds[i].Key, ".pmtiles") {
			return protomapsBuildURL + builds[i].Key, nil
		}
	}
	return "", errors.New("the list of Protomaps builds names no build")
}

// InstallRequest is a region to install: its name, box and most detailed
// zoom, and the build to cut it from (the newest Protomaps daily build
// when "").
type InstallRequest struct {
	Name    string  `json:"name"`
	MinLon  float64 `json:"min_lon"`
	MinLat  float64 `json:"min_lat"`
	MaxLon  float64 `json:"max_lon"`
	MaxLat  float64 `json:"max_lat"`
	MaxZoom int     `json:"max_zoom"`
	Source  string  `json:"source,omitempty"`
}

func (q InstallRequest) region() Region {
	return Region{MinLon: q.MinLon, MinLat: q.MinLat, MaxLon: q.MaxLon, MaxLat: q.MaxLat, MinZoom: 0, MaxZoom: q.MaxZoom}
}

// startInstall records the region asked for and installs it in the
// background, ending any install it supersedes.
func (a *App) startInstall(ctx context.Context, q InstallRequest, by string) (*BasemapRegion, error) {
	q.Name = strings.TrimSpace(q.Name)
	if q.Name == "" {
		return nil, errors.New("name the region")
	}
	if err := q.region().check(); err != nil {
		return nil, err
	}
	if q.Source == "" {
		build, err := newestBuild(ctx)
		if err != nil {
			return nil, err
		}
		q.Source = build
	} else if u, err := url.Parse(q.Source); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("source %q is not an http or https URL of a PMTiles build", q.Source)
	}
	now := time.Now().UTC().Unix()
	b := &BasemapRegion{ID: ulid.Make().String(), Name: q.Name, Region: q.region(), SourceURL: q.Source,
		Status: basemapInstalling, CreatedBy: by, CreatedAt: now, UpdatedAt: now}
	if err := a.Store.insertRegion(ctx, b); err != nil {
		return nil, err
	}
	a.runInstall(context.WithoutCancel(ctx), b)
	return b, nil
}

// ResumeInstalls starts again, from its first byte, the install the app
// was running when it stopped: the newest region asked for, recorded as
// installing. The temporary file it was cut into went with the process.
func (a *App) ResumeInstalls(ctx context.Context) error {
	b, err := a.Store.latestRegion(ctx)
	if err != nil || b == nil || b.Status != basemapInstalling {
		return err
	}
	logger.Info("basemap install resumed after a restart", "region", b.ID, "name", b.Name)
	a.runInstall(context.WithoutCancel(ctx), b)
	return nil
}

// runInstall installs b in the background, ending any install it
// supersedes.
func (a *App) runInstall(ctx context.Context, b *BasemapRegion) {
	jobCtx, cancel := context.WithCancel(ctx)
	a.basemaps.mu.Lock()
	for id, stop := range a.basemaps.cancel {
		stop()
		delete(a.basemaps.cancel, id)
	}
	if a.basemaps.cancel == nil {
		a.basemaps.cancel = map[string]context.CancelFunc{}
		a.basemaps.ended = map[string]chan struct{}{}
	}
	a.basemaps.cancel[b.ID] = cancel
	ended := make(chan struct{})
	a.basemaps.ended[b.ID] = ended
	a.basemaps.wg.Add(1)
	a.basemaps.mu.Unlock()
	go func() {
		defer a.basemaps.wg.Done()
		defer func() {
			a.basemaps.mu.Lock()
			delete(a.basemaps.cancel, b.ID)
			delete(a.basemaps.ended, b.ID)
			a.basemaps.mu.Unlock()
			cancel()
			close(ended)
		}()
		a.install(jobCtx, b)
	}()
}

// install cuts region b out of its build into a file of this machine's,
// stores it in the cluster, and makes it the map's: the regions before it
// are removed then, their files to the trash. A failure is recorded on b.
func (a *App) install(ctx context.Context, b *BasemapRegion) {
	if err := a.installRegion(ctx, b); err != nil {
		why := err.Error()
		if ctx.Err() != nil {
			why = "a newer install or a removal ended it"
		}
		logger.Warn("basemap install failed", "region", b.ID, "error", err)
		if err := a.Store.failRegion(context.WithoutCancel(ctx), b.ID, why); err != nil {
			logger.Error("basemap install failure not recorded", "region", b.ID, "error", err)
		}
	}
}

func (a *App) installRegion(ctx context.Context, b *BasemapRegion) error {
	f, err := os.CreateTemp("", "maps-basemap-*.pmtiles")
	if err != nil {
		return err
	}
	defer func() {
		f.Close()
		os.Remove(f.Name())
	}()
	var total atomic.Int64
	var done atomic.Int64
	// The progress is written each whole percent: what the page shows.
	var mu sync.Mutex
	shown := -1
	report := func() {
		t := total.Load()
		if t <= 0 {
			return
		}
		pct := int(done.Load() * 100 / t)
		mu.Lock()
		defer mu.Unlock()
		if pct <= shown {
			return
		}
		shown = pct
		if err := a.Store.setRegionProgress(ctx, b.ID, min(done.Load(), t), t); err != nil {
			logger.Warn("basemap progress not recorded", "region", b.ID, "error", err)
		}
	}
	err = extractRegion(ctx, b.SourceURL, b.Region, f, extractRetry, func(n int64) { total.Store(n); report() }, &progressCounter{n: &done, changed: report})
	if err != nil {
		return err
	}
	size, hash, err := fileSHA256(f)
	if err != nil {
		return err
	}
	var file *client.FileNode
	files := managedFiles{c: a.client}
	err = extractRetry.do(ctx, func() error {
		var err error
		file, err = files.create(ctx, regionFileName(b.Name), f, size)
		if client.IsRefused(err) {
			return finalError{err}
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("store the region in the cluster: %w", err)
	}
	if file.Hash != "" && file.Hash != hash {
		files.remove(context.WithoutCancel(ctx), file.ID)
		return fmt.Errorf("core stored the region with hash %s; its bytes hash to %s", file.Hash, hash)
	}
	ok, err := a.Store.finishRegion(context.WithoutCancel(ctx), b.ID, file, size, hash)
	if err != nil || !ok {
		files.remove(context.WithoutCancel(ctx), file.ID)
		if err == nil {
			err = errors.New("the install was ended before it finished")
		}
		return err
	}
	before, err := a.Store.regionsBefore(context.WithoutCancel(ctx), b.ID)
	if err != nil {
		logger.Warn("regions before the new one not listed; they stay", "region", b.ID, "error", err)
		return nil
	}
	for _, old := range before {
		if err := a.removeRegion(context.WithoutCancel(ctx), old); err != nil {
			logger.Warn("a region before the new one not removed", "region", old.ID, "error", err)
		}
	}
	return nil
}

// regionFileName is the name a region's file is kept under: its own name,
// a character a file name cannot hold made a dash.
func regionFileName(name string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '-'
		}
		return r
	}, strings.Trim(name, ". ")) + ".pmtiles"
}

// progressCounter counts bytes as they arrive and says so.
type progressCounter struct {
	n       *atomic.Int64
	changed func()
}

func (p *progressCounter) Add(n int64) {
	p.n.Add(n)
	p.changed()
}

// removeRegion ends b's install if it runs, moves its file to the trash
// and forgets it.
func (a *App) removeRegion(ctx context.Context, b *BasemapRegion) error {
	a.basemaps.mu.Lock()
	if stop, ok := a.basemaps.cancel[b.ID]; ok {
		stop()
	}
	a.basemaps.mu.Unlock()
	if b.FileID != "" {
		if err := (managedFiles{c: a.client}).remove(ctx, b.FileID); err != nil {
			return err
		}
	}
	return a.Store.deleteRegion(ctx, b.ID)
}

func fileSHA256(f *os.File) (int64, string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, "", err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// BasemapStatus is the basemap as the page and the API show it: the region
// the map draws, and the newest one asked for when it is another.
type BasemapStatus struct {
	Installed *BasemapRegion `json:"installed"`
	Latest    *BasemapRegion `json:"latest,omitempty"`
	// Admin is whether the caller may install and remove regions.
	Admin bool `json:"-"`
	// Watching is a refresh of the panel while Latest installs.
	Watching bool `json:"-"`
	// Refused is why the install just asked for was refused.
	Refused string `json:"-"`
}

func (a *App) basemapStatus(ctx context.Context) (BasemapStatus, error) {
	var st BasemapStatus
	if a.Store == nil {
		return st, nil
	}
	installed, err := a.Store.installedRegion(ctx)
	if err != nil {
		return st, err
	}
	latest, err := a.Store.latestRegion(ctx)
	if err != nil {
		return st, err
	}
	st.Installed = installed
	if latest != nil && (installed == nil || latest.ID != installed.ID) {
		st.Latest = latest
	}
	return st, nil
}

func isHTMX(r *http.Request) bool { return r.Header.Get("HX-Request") == "true" }

// writeBasemap answers the status: the panel's HTML to htmx, else JSON.
func (h *handler) writeBasemap(w http.ResponseWriter, r *http.Request, status int, st BasemapStatus) {
	if !isHTMX(r) {
		writeJSON(w, r, status, st)
		return
	}
	st.Admin = client.HasScope(client.GetScope(r.Context()), client.ScopeAdmin)
	st.Watching = st.Latest != nil && st.Latest.Status == basemapInstalling
	// The install watched ended installed: the page loads again to draw it.
	if watched := r.URL.Query().Get("watch"); watched != "" && st.Installed != nil && st.Installed.ID == watched {
		w.Header().Set("HX-Refresh", "true")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := pageTemplates.ExecuteTemplate(w, "basemap.html", st); err != nil {
		logger.Error("basemap panel not rendered", "error", err)
	}
}

// maxBasemapWait is the longest a status call waits for an install to end.
const maxBasemapWait = time.Minute

// handleBasemapStatus answers the basemap; with wait=<region ID> once that
// region's install ended, or after timeout (30s by default, at most a
// minute), as a long poll does.
func (h *handler) handleBasemapStatus(w http.ResponseWriter, r *http.Request) {
	if id := r.URL.Query().Get("wait"); id != "" {
		timeout := 30 * time.Second
		if v := r.URL.Query().Get("timeout"); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				writeErr(w, r, http.StatusBadRequest, "timeout %q is not a duration such as 30s", v)
				return
			}
			timeout = min(d, maxBasemapWait)
		}
		h.app.awaitInstall(r.Context(), id, timeout)
	}
	st, err := h.app.basemapStatus(r.Context())
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	h.writeBasemap(w, r, http.StatusOK, st)
}

// installRequestOf is the request's region: a JSON body, or the panel's
// form.
func installRequestOf(r *http.Request) (InstallRequest, error) {
	var q InstallRequest
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return q, fmt.Errorf("invalid body: %w", err)
		}
		return q, nil
	}
	if err := r.ParseForm(); err != nil {
		return q, err
	}
	num := func(name string) (float64, error) {
		v, err := strconv.ParseFloat(r.PostForm.Get(name), 64)
		if err != nil {
			return 0, fmt.Errorf("%s is not a number", name)
		}
		return v, nil
	}
	var err error
	for name, at := range map[string]*float64{"min_lon": &q.MinLon, "min_lat": &q.MinLat, "max_lon": &q.MaxLon, "max_lat": &q.MaxLat} {
		if *at, err = num(name); err != nil {
			return q, err
		}
	}
	z, err := num("max_zoom")
	if err != nil {
		return q, err
	}
	q.MaxZoom, q.Name, q.Source = int(z), r.PostForm.Get("name"), strings.TrimSpace(r.PostForm.Get("source"))
	return q, nil
}

func (h *handler) handleBasemapInstall(w http.ResponseWriter, r *http.Request) {
	if h.app.Store == nil {
		writeErr(w, r, http.StatusInternalServerError, "no store configured")
		return
	}
	q, err := installRequestOf(r)
	if err == nil {
		_, err = h.app.startInstall(r.Context(), q, client.GetUserID(r.Context()))
	}
	if err != nil && !isHTMX(r) {
		writeErr(w, r, errorStatus(err, http.StatusBadRequest), "%v", err)
		return
	}
	st, serr := h.app.basemapStatus(r.Context())
	if serr != nil {
		writeErr(w, r, http.StatusInternalServerError, "%v", serr)
		return
	}
	if err != nil {
		// htmx swaps only a 2xx answer: the refusal is shown in the panel.
		st.Refused = err.Error()
		h.writeBasemap(w, r, http.StatusOK, st)
		return
	}
	h.writeBasemap(w, r, http.StatusAccepted, st)
}

func (h *handler) handleBasemapRemove(w http.ResponseWriter, r *http.Request) {
	if h.app.Store == nil {
		writeErr(w, r, http.StatusInternalServerError, "no store configured")
		return
	}
	b, err := h.app.Store.basemapRegion(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	if b == nil {
		writeErr(w, r, http.StatusNotFound, "no region %s", r.PathValue("id"))
		return
	}
	if err := h.app.removeRegion(r.Context(), b); err != nil {
		writeErr(w, r, http.StatusBadGateway, "remove the region's file: %v", err)
		return
	}
	st, err := h.app.basemapStatus(r.Context())
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	h.writeBasemap(w, r, http.StatusOK, st)
}

// handleBasemapFile serves an installed region's archive with Range and
// conditional requests (http.ServeContent), its ETag the bytes' hash: the
// bytes are read from the cluster by the file's ID, a range at a time.
func (h *handler) handleBasemapFile(w http.ResponseWriter, r *http.Request) {
	id, ok := strings.CutSuffix(r.PathValue("file"), ".pmtiles")
	if !ok || h.app.Store == nil {
		http.NotFound(w, r)
		return
	}
	b, err := h.app.Store.basemapRegion(r.Context(), id)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	if b == nil || b.Status != basemapInstalled {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.pmtiles")
	w.Header().Set("ETag", `"`+b.FileHash+`"`)
	// A region's archive never changes: a new install is a new region.
	w.Header().Set("Cache-Control", "private, max-age=86400")
	src := fileBytes{ctx: r.Context(), c: h.app.client.WithHTTPClient(rangedHTTP), id: b.FileID, size: b.FileSize}
	http.ServeContent(w, r, "", time.Unix(b.UpdatedAt, 0).UTC(), io.NewSectionReader(src, 0, b.FileSize))
}
