package maps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	client "github.com/localitas/localitas-go"
)

// testAppID is the ID core gave the app in these tests: its own files are
// kept in the area app:<it>.
const testAppID = "app_01KMAPSTEST0000000000000000"

// coreFiles stands in for core's filesystem node API, which a unit test
// cannot run: files made in a folder of the app's own area, served by ID
// with Range as core serves them (http.ServeContent), and moved to the
// trash; a request naming another area finds nothing.
type coreFiles struct {
	*httptest.Server
	mu      sync.Mutex
	files   map[string][]byte
	made    []url.Values
	removed []string
	n       int
}

func serveCoreFiles(t *testing.T) *coreFiles {
	t.Helper()
	c := &coreFiles{files: map[string][]byte{}}
	mux := http.NewServeMux()
	ownArea := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer lt_app" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return false
		}
		if r.URL.Query().Get("owner_id") != "app:"+testAppID {
			http.NotFound(w, r)
			return false
		}
		return true
	}
	mux.HandleFunc("POST /apps/filesystem/api/nodes", func(w http.ResponseWriter, r *http.Request) {
		if !ownArea(w, r) {
			return
		}
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.n++
		id := fmt.Sprintf("file-%d", c.n)
		c.files[id] = b
		c.made = append(c.made, r.URL.Query())
		c.mu.Unlock()
		sum := sha256.Sum256(b)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(client.FileNode{ID: id, Name: r.URL.Query().Get("name"), Size: int64(len(b)), Hash: hex.EncodeToString(sum[:]), OwnerID: r.URL.Query().Get("owner_id")})
	})
	mux.HandleFunc("GET /apps/filesystem/api/nodes/{id}/content", func(w http.ResponseWriter, r *http.Request) {
		if !ownArea(w, r) {
			return
		}
		c.mu.Lock()
		b, ok := c.files[r.PathValue("id")]
		c.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "region.pmtiles", time.Unix(1_700_000_000, 0), bytes.NewReader(b))
	})
	mux.HandleFunc("DELETE /apps/filesystem/api/nodes/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !ownArea(w, r) {
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if _, ok := c.files[r.PathValue("id")]; !ok {
			http.NotFound(w, r)
			return
		}
		delete(c.files, r.PathValue("id"))
		c.removed = append(c.removed, r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	})
	c.Server = httptest.NewServer(mux)
	t.Cleanup(c.Close)
	return c
}

func (c *coreFiles) file(id string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.files[id]
}

// basemapApp is the app with its own store, its files kept by the core
// stand-in, its builds listed and served by the build stand-in, and its
// routes; and the people who call it.
type basemapApp struct {
	app                   *App
	mux                   *http.ServeMux
	core                  *coreFiles
	build                 *buildServer
	admin, writer, reader string
}

func newBasemapApp(t *testing.T) *basemapApp {
	t.Helper()
	t.Setenv(client.AppIDVar, testAppID)
	core := serveCoreFiles(t)
	build := serveBuild(t, readFixture(t))
	list := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"key":"20261229.pmtiles","version":"4.15.2"},{"key":"20261230.pmtiles","version":"4.15.2"}]`))
	}))
	t.Cleanup(list.Close)
	oldList, oldBuild, oldRetry := protomapsBuildsURL, protomapsBuildURL, extractRetry
	protomapsBuildsURL, protomapsBuildURL, extractRetry = list.URL, build.URL+"/", fastRetry
	t.Cleanup(func() { protomapsBuildsURL, protomapsBuildURL, extractRetry = oldList, oldBuild, oldRetry })

	a := New(client.New(core.URL).WithToken("lt_app"), "/")
	a.Store = openTestStore(t)
	t.Cleanup(a.basemaps.wg.Wait)
	mux := http.NewServeMux()
	a.RegisterRoutes(mux)
	return &basemapApp{app: a, mux: mux, core: core, build: build,
		admin:  signer.Token(client.TokenInfo{UserID: "u-admin", Email: "admin@test.local", Permission: "admin", Audience: "app:" + testAppID}),
		writer: signer.Token(client.TokenInfo{UserID: "u-writer", Email: "writer@test.local", Permission: "write", Audience: "app:" + testAppID}),
		reader: signer.Token(client.TokenInfo{UserID: "u-reader", Email: "reader@test.local", Permission: "read", Audience: "app:" + testAppID}),
	}
}

func (b *basemapApp) call(method, path, token string, body io.Reader, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	b.mux.ServeHTTP(w, req)
	return w
}

func (b *basemapApp) install(t *testing.T, q InstallRequest) BasemapRegion {
	t.Helper()
	body, _ := json.Marshal(q)
	w := b.call("POST", "/api/basemap", b.admin, bytes.NewReader(body), "Content-Type", "application/json")
	if w.Code != http.StatusAccepted {
		t.Fatalf("install %s: %d %s", q.Name, w.Code, w.Body)
	}
	var st BasemapStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil || st.Latest == nil {
		t.Fatalf("install %s answered %s (%v)", q.Name, w.Body, err)
	}
	// The install runs in the background: its end is the goroutine's.
	b.app.basemaps.wg.Wait()
	return *st.Latest
}

func (b *basemapApp) status(t *testing.T) BasemapStatus {
	t.Helper()
	w := b.call("GET", "/api/basemap", b.reader, nil)
	var st BasemapStatus
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	return st
}

var scilly = InstallRequest{Name: "Scilly", MinLon: -6.32, MinLat: 49.905, MaxLon: -6.28, MaxLat: 49.935, MaxZoom: 14}

// An admin installs the area on screen: the app cuts it out of the newest
// Protomaps build, keeps it as the app's own file in its folder Maps,
// held by ID, and the page draws it, read from the app; the region before
// it goes to the trash once the new one is installed.
func TestBasemap_InstallKeepsTheRegionInTheClusterAndThePageDrawsIt(t *testing.T) {
	b := newBasemapApp(t)
	if page := b.call("GET", "/", "", nil).Body.String(); strings.Contains(page, "data-basemap-url") {
		t.Fatal("the page draws a basemap before any is installed")
	}
	first := b.install(t, scilly)
	st := b.status(t)
	if st.Installed == nil || st.Installed.ID != first.ID || st.Latest != nil {
		t.Fatalf("after the install the status is %+v, want %s installed", st, first.ID)
	}
	got := st.Installed
	if got.SourceURL != protomapsBuildURL+"20261230.pmtiles" || got.FileID == "" || got.BytesDone != got.BytesTotal || got.BytesTotal == 0 {
		t.Errorf("installed region %+v: want the newest build, a file ID, all bytes done", got)
	}
	stored := b.core.file(got.FileID)
	sum := sha256.Sum256(stored)
	if int64(len(stored)) != got.FileSize || hex.EncodeToString(sum[:]) != got.FileHash {
		t.Errorf("core holds %d bytes for %s; the region records %d bytes, hash %s", len(stored), got.FileID, got.FileSize, got.FileHash)
	}
	if made := b.core.made[0]; made.Get("owner_id") != "app:"+testAppID || made.Get("folder") != basemapFolder || made.Get("name") != "Scilly.pmtiles" || made.Get("conflict") != "rename" {
		t.Errorf("the file was made with %v; want the app's own, in Maps, named Scilly.pmtiles", made)
	}
	_, tiles := archiveTiles(t, stored)
	if len(tiles) == 0 {
		t.Fatal("the stored region holds no tiles")
	}

	page := b.call("GET", "/", "", nil).Body.String()
	if !strings.Contains(page, `data-basemap-url="basemaps/`+got.ID+`.pmtiles"`) || !strings.Contains(page, `data-basemap-max-zoom="14"`) {
		t.Fatalf("the page does not draw the installed region %s", got.ID)
	}
	w := b.call("GET", "/basemaps/"+got.ID+".pmtiles", b.reader, nil)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), stored) {
		t.Fatalf("the region's archive through the app: %d, %d bytes, want the %d stored", w.Code, w.Body.Len(), len(stored))
	}

	second := b.install(t, InstallRequest{Name: "Scilly again", MinLon: -6.33, MinLat: 49.90, MaxLon: -6.27, MaxLat: 49.94, MaxZoom: 13})
	st = b.status(t)
	if st.Installed == nil || st.Installed.ID != second.ID {
		t.Fatalf("after a second install the status is %+v", st)
	}
	if len(b.core.removed) != 1 || b.core.removed[0] != got.FileID {
		t.Errorf("files removed %v; want the first region's %s", b.core.removed, got.FileID)
	}
	if old, _ := b.app.Store.basemapRegion(context.Background(), first.ID); old != nil {
		t.Errorf("the first region is still recorded: %+v", old)
	}
	if w := b.call("GET", "/basemaps/"+first.ID+".pmtiles", b.reader, nil); w.Code != http.StatusNotFound {
		t.Errorf("the removed region's archive: %d, want 404", w.Code)
	}

	if w := b.call("DELETE", "/api/basemap/"+second.ID, b.admin, nil); w.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	if st := b.status(t); st.Installed != nil || st.Latest != nil {
		t.Errorf("after removing the region the status is %+v", st)
	}
	if strings.Contains(b.call("GET", "/", "", nil).Body.String(), "data-basemap-url") {
		t.Error("the page still draws a removed region")
	}
}

// The build's connection dropped in the middle of the tiles: the install
// asks again from where it stopped and the region is installed whole.
func TestBasemap_InstallResumesACutDownload(t *testing.T) {
	b := newBasemapApp(t)
	workers := extractWorkers
	extractWorkers = 1
	t.Cleanup(func() { extractWorkers = workers })
	b.build.cutRequest, b.build.cutAfter = 3, 2048
	b.install(t, scilly)
	st := b.status(t)
	if st.Installed == nil {
		t.Fatalf("a cut download was not resumed: %+v", st.Latest)
	}
	if n := b.build.requests.Load(); n < 4 {
		t.Errorf("the build was asked %d times; want the cut range asked again", n)
	}
	if !strings.HasPrefix(b.build.headers()[3].Get("Range"), "bytes=") || b.build.headers()[3].Get("If-Range") != `"build-1"` {
		t.Errorf("the resumed request: Range %q If-Range %q", b.build.headers()[3].Get("Range"), b.build.headers()[3].Get("If-Range"))
	}
	_, tiles := archiveTiles(t, b.core.file(st.Installed.FileID))
	_, src := archiveTiles(t, readFixture(t))
	for id, tile := range tiles {
		if !bytes.Equal(tile, src[id]) {
			t.Fatalf("tile %d differs from the build's after the resume", id)
		}
	}
}

// An install that cannot finish is recorded failed with why, and the map
// keeps the region it had; one refused at once is never recorded.
func TestBasemap_AFailedInstallIsRecordedAndTheMapKeepsItsRegion(t *testing.T) {
	b := newBasemapApp(t)
	kept := b.install(t, scilly)
	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	q := scilly
	q.Name, q.Source = "Elsewhere", gone.URL+"/missing.pmtiles"
	failed := b.install(t, q)
	st := b.status(t)
	if st.Installed == nil || st.Installed.ID != kept.ID {
		t.Fatalf("the map lost its region to a failed install: %+v", st.Installed)
	}
	if st.Latest == nil || st.Latest.ID != failed.ID || st.Latest.Status != basemapFailed || !strings.Contains(st.Latest.Error, "404") {
		t.Fatalf("the failed install shows as %+v", st.Latest)
	}
	if len(b.core.removed) != 0 {
		t.Errorf("a failed install removed %v", b.core.removed)
	}

	for name, q := range map[string]InstallRequest{
		"no name":         {MinLon: -6.32, MinLat: 49.905, MaxLon: -6.28, MaxLat: 49.935, MaxZoom: 14},
		"too detailed":    {Name: "x", MinLon: -6.32, MinLat: 49.905, MaxLon: -6.28, MaxLat: 49.935, MaxZoom: 18},
		"not a URL":       {Name: "x", MinLon: -6.32, MinLat: 49.905, MaxLon: -6.28, MaxLat: 49.935, MaxZoom: 14, Source: "file:///etc/passwd"},
		"west of the box": {Name: "x", MinLon: -6.28, MinLat: 49.905, MaxLon: -6.32, MaxLat: 49.935, MaxZoom: 14},
	} {
		body, _ := json.Marshal(q)
		if w := b.call("POST", "/api/basemap", b.admin, bytes.NewReader(body), "Content-Type", "application/json"); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, w.Code, w.Body)
		}
	}
	if st := b.status(t); st.Latest == nil || st.Latest.ID != failed.ID {
		t.Errorf("a refused install was recorded: %+v", st.Latest)
	}
}

// The region's archive is served as a PMTiles reader asks for it: a 206 of
// the range asked, If-Range on its ETag (a stale one gets the whole file),
// a 416 for a range past its end, a 304 for the copy a browser holds.
func TestBasemap_TheArchiveIsServedByRange(t *testing.T) {
	b := newBasemapApp(t)
	region := b.install(t, scilly)
	st := b.status(t)
	if st.Installed == nil {
		t.Fatalf("not installed: %+v", st.Latest)
	}
	stored := b.core.file(st.Installed.FileID)
	path := "/basemaps/" + region.ID + ".pmtiles"
	etag := `"` + st.Installed.FileHash + `"`

	w := b.call("GET", path, b.reader, nil, "Range", "bytes=0-16383")
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), stored[:16384]) {
		t.Fatalf("bytes=0-16383: %d, %d bytes", w.Code, w.Body.Len())
	}
	if cr := w.Header().Get("Content-Range"); cr != fmt.Sprintf("bytes 0-16383/%d", len(stored)) {
		t.Errorf("Content-Range %q", cr)
	}
	if w.Header().Get("ETag") != etag || w.Header().Get("Accept-Ranges") != "bytes" || w.Header().Get("Content-Type") != "application/vnd.pmtiles" {
		t.Errorf("headers %v", w.Header())
	}
	// A range across the 32 KiB reads the app makes of core.
	from, to := 30000, 100000
	w = b.call("GET", path, b.reader, nil, "Range", fmt.Sprintf("bytes=%d-%d", from, to))
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), stored[from:to+1]) {
		t.Fatalf("bytes=%d-%d: %d, %d bytes", from, to, w.Code, w.Body.Len())
	}
	w = b.call("GET", path, b.reader, nil, "Range", fmt.Sprintf("bytes=-%d", 500))
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), stored[len(stored)-500:]) {
		t.Fatalf("the last 500 bytes: %d, %d bytes", w.Code, w.Body.Len())
	}
	w = b.call("GET", path, b.reader, nil, "Range", "bytes=100-199", "If-Range", etag)
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), stored[100:200]) {
		t.Fatalf("If-Range the ETag: %d, %d bytes", w.Code, w.Body.Len())
	}
	w = b.call("GET", path, b.reader, nil, "Range", "bytes=100-199", "If-Range", `"another"`)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), stored) {
		t.Fatalf("If-Range a stale ETag: %d, %d bytes, want the whole file", w.Code, w.Body.Len())
	}
	for _, bad := range []string{fmt.Sprintf("bytes=%d-", len(stored)), fmt.Sprintf("bytes=%d-%d", len(stored)+10, len(stored)+20)} {
		if w := b.call("GET", path, b.reader, nil, "Range", bad); w.Code != http.StatusRequestedRangeNotSatisfiable || w.Header().Get("Content-Range") != fmt.Sprintf("bytes */%d", len(stored)) {
			t.Errorf("Range %s: %d %q, want 416 naming the size", bad, w.Code, w.Header().Get("Content-Range"))
		}
	}
	if w := b.call("GET", path, b.reader, nil, "If-None-Match", etag); w.Code != http.StatusNotModified {
		t.Errorf("If-None-Match the ETag: %d, want 304", w.Code)
	}
	for _, p := range []string{"/basemaps/" + region.ID, "/basemaps/NOPE.pmtiles"} {
		if w := b.call("GET", p, b.reader, nil); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, w.Code)
		}
	}
}

// Every person reads the basemap; installing or removing a region is an
// admin's; no one core does not vouch for reaches any of it.
func TestBasemap_RoutesAnswerByScope(t *testing.T) {
	b := newBasemapApp(t)
	region := b.install(t, scilly)
	file := "/basemaps/" + region.ID + ".pmtiles"
	for _, r := range []struct{ method, path string }{{"GET", "/api/basemap"}, {"GET", file}, {"POST", "/api/basemap"}, {"DELETE", "/api/basemap/" + region.ID}} {
		if w := b.call(r.method, r.path, "", nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with no one vouched for: %d, want 401", r.method, r.path, w.Code)
		}
	}
	for _, who := range []string{b.reader, b.writer} {
		if w := b.call("GET", file, who, nil, "Range", "bytes=0-99"); w.Code != http.StatusPartialContent {
			t.Errorf("a person reads the archive: %d", w.Code)
		}
		if w := b.call("POST", "/api/basemap", who, strings.NewReader(`{}`), "Content-Type", "application/json"); w.Code != http.StatusForbidden {
			t.Errorf("a non-admin installs: %d, want 403", w.Code)
		}
		if w := b.call("DELETE", "/api/basemap/"+region.ID, who, nil); w.Code != http.StatusForbidden {
			t.Errorf("a non-admin removes: %d, want 403", w.Code)
		}
	}
	if w := b.call("DELETE", "/api/basemap/NOPE", b.admin, nil); w.Code != http.StatusNotFound {
		t.Errorf("removing no region: %d, want 404", w.Code)
	}
}

// The app stopped in the middle of an install: started again, it installs
// the region it was installing, from the first byte, and nothing older.
func TestBasemap_AnInstallTheAppStoppedInIsResumed(t *testing.T) {
	b := newBasemapApp(t)
	ctx := context.Background()
	now := time.Now().UTC().Unix()
	if err := b.app.ResumeInstalls(ctx); err != nil {
		t.Fatalf("resume with no region: %v", err)
	}
	cut := &BasemapRegion{ID: "01KD0000000000000000000001", Name: "Cut short", Region: scilly.region(), SourceURL: b.build.URL + "/20261230.pmtiles",
		Status: basemapInstalling, BytesDone: 100, BytesTotal: 1000, CreatedAt: now, UpdatedAt: now}
	if err := b.app.Store.insertRegion(ctx, cut); err != nil {
		t.Fatal(err)
	}
	if err := b.app.ResumeInstalls(ctx); err != nil {
		t.Fatal(err)
	}
	b.app.basemaps.wg.Wait()
	st := b.status(t)
	if st.Installed == nil || st.Installed.ID != cut.ID || st.Installed.FileID == "" {
		t.Fatalf("after the restart the status is %+v / %+v", st.Installed, st.Latest)
	}
	if n := b.build.requests.Load(); n < 3 {
		t.Errorf("the build was asked %d times; want the region read again", n)
	}
	if err := b.app.ResumeInstalls(ctx); err != nil {
		t.Fatal(err)
	}
	b.app.basemaps.wg.Wait()
	if len(b.core.made) != 1 {
		t.Errorf("an installed region was installed again: %d files made", len(b.core.made))
	}
}

// A status call waiting on an install answers when it ends, as a long poll
// does, or at its timeout with the install still running; a wait on a
// region no install runs for answers at once.
func TestBasemap_AStatusCallWaitsForTheInstallToEnd(t *testing.T) {
	b := newBasemapApp(t)
	b.build.hold = make(chan struct{})
	body, _ := json.Marshal(scilly)
	w := b.call("POST", "/api/basemap", b.admin, bytes.NewReader(body), "Content-Type", "application/json")
	var started BasemapStatus
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &started) != nil || started.Latest == nil {
		t.Fatalf("install: %d %s", w.Code, w.Body)
	}
	id := started.Latest.ID
	status := func(query string) BasemapStatus {
		w := b.call("GET", "/api/basemap?"+query, b.reader, nil)
		var st BasemapStatus
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil {
			t.Fatalf("status ?%s: %d %s", query, w.Code, w.Body)
		}
		return st
	}
	begun := time.Now()
	if st := status("wait=" + id + "&timeout=100ms"); st.Latest == nil || st.Latest.Status != basemapInstalling || time.Since(begun) < 100*time.Millisecond {
		t.Fatalf("a wait that timed out after %v answered %+v", time.Since(begun), st.Latest)
	}
	begun = time.Now()
	if st := status("wait=NOT-RUNNING&timeout=10s"); time.Since(begun) > 5*time.Second || st.Latest == nil {
		t.Fatalf("a wait on no running install took %v", time.Since(begun))
	}
	answered := make(chan BasemapStatus)
	go func() { answered <- status("wait=" + id + "&timeout=30s") }()
	close(b.build.hold)
	st := <-answered
	if st.Installed == nil || st.Installed.ID != id {
		t.Fatalf("the wait answered before the install ended: %+v / %+v", st.Installed, st.Latest)
	}
	if w := b.call("GET", "/api/basemap?wait="+id+"&timeout=soon", b.reader, nil); w.Code != http.StatusBadRequest {
		t.Errorf("a timeout that is no duration: %d", w.Code)
	}
}

func TestRegionFileName(t *testing.T) {
	for in, want := range map[string]string{"Home": "Home.pmtiles", "a/b\\c:d": "a-b-c-d.pmtiles", " ..hidden. ": "hidden.pmtiles", "tab\there": "tab-here.pmtiles"} {
		if got := regionFileName(in); got != want {
			t.Errorf("regionFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

// The panel htmx loads: the install form for an admin only, a refusal in
// the panel (htmx swaps only a 2xx), the install's progress refreshed while
// it runs, and the page loaded again once the install it watched ended.
func TestBasemap_ThePanel(t *testing.T) {
	b := newBasemapApp(t)
	hx := []string{"HX-Request", "true"}
	if body := b.call("GET", "/api/basemap", b.writer, nil, hx...).Body.String(); strings.Contains(body, "<form") || !strings.Contains(body, "openstreetmap.org") {
		t.Errorf("a writer's panel with no region: %s", body)
	}
	if body := b.call("GET", "/api/basemap", b.admin, nil, hx...).Body.String(); !strings.Contains(body, `hx-post="api/basemap"`) || !strings.Contains(body, "js:{...basemapView()}") {
		t.Errorf("an admin's panel has no install form: %s", body)
	}
	form := url.Values{"name": {"Scilly"}, "min_lon": {"-6.32"}, "min_lat": {"49.905"}, "max_lon": {"-6.28"}, "max_lat": {"49.935"}, "max_zoom": {"14"}, "source": {""}}
	w := b.call("POST", "/api/basemap", b.admin, strings.NewReader(form.Encode()), "HX-Request", "true", "Content-Type", "application/x-www-form-urlencoded")
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), "Scilly") {
		t.Fatalf("the form's install: %d %s", w.Code, w.Body)
	}
	b.app.basemaps.wg.Wait()
	st := b.status(t)
	if st.Installed == nil {
		t.Fatalf("the form's install did not install: %+v", st.Latest)
	}
	w = b.call("GET", "/api/basemap?watch="+st.Installed.ID, b.admin, nil, hx...)
	if w.Header().Get("HX-Refresh") != "true" || !strings.Contains(w.Body.String(), `id="basemap-installed"`) {
		t.Errorf("the watched install ended: HX-Refresh %q, %s", w.Header().Get("HX-Refresh"), w.Body)
	}
	if w := b.call("GET", "/api/basemap", b.admin, nil, hx...); w.Header().Get("HX-Refresh") != "" {
		t.Error("the panel reloads the page when no install was watched")
	}
	form.Set("max_zoom", "19")
	w = b.call("POST", "/api/basemap", b.admin, strings.NewReader(form.Encode()), "HX-Request", "true", "Content-Type", "application/x-www-form-urlencoded")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `id="basemap-refused"`) || !strings.Contains(w.Body.String(), "at most 15") {
		t.Errorf("a refused install in the panel: %d %s", w.Code, w.Body)
	}

	now := time.Now().UTC().Unix()
	running := &BasemapRegion{ID: "01ZZZZZZZZZZZZZZZZZZZZZZZZ", Name: "Running", Region: testRegion, SourceURL: "https://example.test/b.pmtiles",
		Status: basemapInstalling, BytesDone: 50, BytesTotal: 200, CreatedAt: now, UpdatedAt: now}
	if err := b.app.Store.insertRegion(context.Background(), running); err != nil {
		t.Fatal(err)
	}
	body := b.call("GET", "/api/basemap", b.reader, nil, hx...).Body.String()
	if !strings.Contains(body, `hx-trigger="every 2s"`) || !strings.Contains(body, `?watch=`+running.ID) || !strings.Contains(body, `value="25"`) {
		t.Errorf("the panel of a running install does not refresh its progress: %s", body)
	}
}
