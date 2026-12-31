package maps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fixturePath is a real Protomaps basemap archive: zooms 12 to 14 of the
// Isles of Scilly (-6.33,49.90 to -6.27,49.94), 24 tiles, cut by this
// app's extract from the daily build 20261230 and checked whole by
// `pmtiles verify` (go-pmtiles 1.31.2). Its data is © OpenStreetMap
// contributors, ODbL, as its metadata says.
const fixturePath = "testdata/scilly-z12-14.pmtiles"

func readFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// archiveTiles is every tile of archive b by ID, its runs spread out, and
// its header.
func archiveTiles(t *testing.T, b []byte) (pmHeader, map[uint64][]byte) {
	t.Helper()
	h, err := parsePMHeader(b)
	if err != nil {
		t.Fatal(err)
	}
	tiles := map[uint64][]byte{}
	var walk func(off, n uint64)
	walk = func(off, n uint64) {
		dir, err := decodeEntries(b[off:off+n], h.InternalCompression)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range dir {
			if e.RunLength == 0 {
				walk(h.LeafDirectoryOffset+e.Offset, uint64(e.Length))
				continue
			}
			at := h.TileDataOffset + e.Offset
			for i := range uint64(e.RunLength) {
				tiles[e.TileID+i] = b[at : at+uint64(e.Length)]
			}
		}
	}
	walk(h.RootOffset, h.RootLength)
	return h, tiles
}

// buildServer serves archive b as a build server does: byte ranges, If-Range
// on its ETag. cutAfter, when set, makes it drop its connection after that
// many bytes of its cutRequest'th answer; changeAfter, when set, makes it
// another build after that many answers; hold, when set, holds its answers
// from the third, the tiles', until it is closed.
type buildServer struct {
	*httptest.Server
	b           []byte
	etag        atomic.Value
	cutRequest  int32
	cutAfter    int
	changeAfter int32
	hold        chan struct{}
	held        chan struct{}
	heldOnly    sync.Once
	requests    atomic.Int32
	mu          sync.Mutex
	asked       []http.Header
}

func serveBuild(t *testing.T, b []byte) *buildServer {
	t.Helper()
	s := &buildServer{b: b, held: make(chan struct{})}
	s.etag.Store(`"build-1"`)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := s.requests.Add(1)
		s.mu.Lock()
		s.asked = append(s.asked, r.Header.Clone())
		s.mu.Unlock()
		if s.hold != nil && n >= 3 {
			s.heldOnly.Do(func() { close(s.held) })
			<-s.hold
		}
		if s.changeAfter > 0 && n > s.changeAfter {
			s.etag.Store(`"build-2"`)
		}
		w.Header().Set("ETag", s.etag.Load().(string))
		var out http.ResponseWriter = w
		if s.cutAfter > 0 && n == s.cutRequest {
			out = &cutWriter{ResponseWriter: w, left: s.cutAfter}
		}
		http.ServeContent(out, r, "build.pmtiles", time.Unix(1_700_000_000, 0), bytes.NewReader(s.b))
	}))
	t.Cleanup(s.Close)
	return s
}

// heldOnce is closed once the build holds its first request.
func (s *buildServer) heldOnce() <-chan struct{} { return s.held }

func (s *buildServer) headers() []http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

// cutWriter writes left bytes of the body, then drops the connection.
type cutWriter struct {
	http.ResponseWriter
	left int
}

func (c *cutWriter) Write(p []byte) (int, error) {
	if len(p) >= c.left {
		c.ResponseWriter.Write(p[:c.left])
		c.ResponseWriter.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	c.left -= len(p)
	return c.ResponseWriter.Write(p)
}

var fastRetry = retryPolicy{Attempts: 4, Wait: 10 * time.Millisecond}

// The fixture's middle at zooms 12 and 13.
var testRegion = Region{MinLon: -6.32, MinLat: 49.905, MaxLon: -6.28, MaxLat: 49.935, MinZoom: 0, MaxZoom: 13}

func extractTo(t *testing.T, url string, r Region, retry retryPolicy) ([]byte, int64, int64, error) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "region.pmtiles"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var total atomic.Int64
	var done progressTotal
	err = extractRegion(context.Background(), url, r, f, retry, func(n int64) { total.Store(n) }, &done)
	b, rerr := os.ReadFile(f.Name())
	if rerr != nil {
		t.Fatal(rerr)
	}
	return b, total.Load(), done.n.Load(), err
}

type progressTotal struct{ n atomic.Int64 }

func (p *progressTotal) Add(n int64) { p.n.Add(n) }

// Tile IDs follow the spec's numbering: each zoom after the ones before it,
// along a Hilbert curve; every ID goes back to its tile.
func TestPMTiles_TileIDs(t *testing.T) {
	for _, c := range []struct {
		z    uint8
		x, y uint32
		id   uint64
	}{{0, 0, 0, 0}, {1, 0, 0, 1}, {1, 0, 1, 2}, {1, 1, 1, 3}, {1, 1, 0, 4}, {2, 0, 0, 5}} {
		if got := zxyToID(c.z, c.x, c.y); got != c.id {
			t.Errorf("zxyToID(%d,%d,%d) = %d, want %d", c.z, c.x, c.y, got, c.id)
		}
		if z, x, y := idToZxy(c.id); z != c.z || x != c.x || y != c.y {
			t.Errorf("idToZxy(%d) = %d/%d/%d, want %d/%d/%d", c.id, z, x, y, c.z, c.x, c.y)
		}
	}
	for z := uint8(0); z <= 15; z++ {
		n := uint32(1) << z
		for _, xy := range [][2]uint32{{0, 0}, {n - 1, n - 1}, {n / 3, n / 2}, {n - 1, 0}} {
			id := zxyToID(z, xy[0], xy[1])
			if gz, gx, gy := idToZxy(id); gz != z || gx != xy[0] || gy != xy[1] {
				t.Fatalf("%d/%d/%d -> %d -> %d/%d/%d", z, xy[0], xy[1], id, gz, gx, gy)
			}
		}
		if first := zxyToID(z, 0, 0); first != (uint64(1)<<(2*z)-1)/3 {
			t.Fatalf("zoom %d starts at %d", z, first)
		}
	}
}

// Directories read back as written, compressed or not, the root alone or
// with leaves when the entries are too many for it; a directory cut short
// or compressed another way is an error, not entries.
func TestPMTiles_Directories(t *testing.T) {
	var entries []pmEntry
	off := uint64(0)
	for i := range 40000 {
		e := pmEntry{TileID: uint64(i * 3), Offset: off, Length: uint32(100 + i%7), RunLength: uint32(1 + i%3)}
		if i%10 == 9 {
			e.Offset = 0
		} else {
			off += uint64(e.Length)
		}
		entries = append(entries, e)
	}
	for _, c := range []pmCompression{pmCompressionNone, pmCompressionGzip} {
		b, err := encodeEntries(entries[:50], c)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeEntries(b, c)
		if err != nil || !slices.Equal(got, entries[:50]) {
			t.Fatalf("compression %d: %v, entries equal %v", c, err, slices.Equal(got, entries[:50]))
		}
		if _, err := decodeEntries(b[:len(b)/2], c); err == nil {
			t.Errorf("compression %d: half a directory read without an error", c)
		}
	}
	root, leaves, err := buildDirectories(entries, pmRootSpan-pmHeaderLen, pmCompressionGzip)
	if err != nil {
		t.Fatal(err)
	}
	if len(root) > pmRootSpan-pmHeaderLen || len(leaves) == 0 {
		t.Fatalf("root %d bytes, leaves %d bytes: want a root within the first 16 KiB pointing at leaves", len(root), len(leaves))
	}
	pointers, err := decodeEntries(root, pmCompressionGzip)
	if err != nil {
		t.Fatal(err)
	}
	var all []pmEntry
	for _, p := range pointers {
		if p.RunLength != 0 {
			t.Fatalf("root entry %+v is not a leaf pointer", p)
		}
		leaf, err := decodeEntries(leaves[p.Offset:p.Offset+uint64(p.Length)], pmCompressionGzip)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, leaf...)
	}
	if !slices.Equal(all, entries) {
		t.Fatalf("the leaves hold %d entries, not the %d written", len(all), len(entries))
	}
	if _, err := decodeEntries([]byte{1, 2, 3}, 3); err == nil {
		t.Error("brotli directories read without an error")
	}
	if _, err := parsePMHeader([]byte("PMTiles\x02" + strings.Repeat("\x00", 119))); err == nil {
		t.Error("a version 2 header read without an error")
	}
}

// A region cut from a real build holds exactly the build's tiles of its
// box and zooms, byte for byte, under a header that names the box and
// zooms; the requests read what they said they would.
func TestExtract_TheRegionsTilesByteForByte(t *testing.T) {
	src := readFixture(t)
	build := serveBuild(t, src)
	out, total, done, err := extractTo(t, build.URL, testRegion, fastRetry)
	if err != nil {
		t.Fatal(err)
	}
	_, srcTiles := archiveTiles(t, src)
	h, tiles := archiveTiles(t, out)
	r := testRegion
	r.MinZoom = 12
	want := 0
	for _, id := range r.tileIDs() {
		b, ok := srcTiles[id]
		if !ok {
			continue
		}
		want++
		if !bytes.Equal(tiles[id], b) {
			z, x, y := idToZxy(id)
			t.Errorf("tile %d/%d/%d: %d bytes in the region, %d in the build", z, x, y, len(tiles[id]), len(b))
		}
	}
	if len(tiles) != want || want == 0 {
		t.Fatalf("the region holds %d tiles, want the build's %d of its box", len(tiles), want)
	}
	if h.MinZoom != 12 || h.MaxZoom != 13 || !h.Clustered || h.MinLonE7 != -63200000 || h.MaxLatE7 != 499350000 {
		t.Errorf("header: zooms %d-%d clustered %v box %d,%d", h.MinZoom, h.MaxZoom, h.Clustered, h.MinLonE7, h.MaxLatE7)
	}
	if h.TileDataOffset+h.TileDataLength != uint64(len(out)) || h.TileEntries == 0 {
		t.Errorf("header says %d bytes and %d entries; the file is %d bytes", h.TileDataOffset+h.TileDataLength, h.TileEntries, len(out))
	}
	if total == 0 || done != total {
		t.Errorf("progress: %d of %d bytes", done, total)
	}
}

// A tile request cut short is asked again from the byte it stopped at, of
// the same build (If-Range its ETag), and the region comes out as an uncut
// extract does.
func TestExtract_ACutDownloadResumesFromWhereItStopped(t *testing.T) {
	src := readFixture(t)
	whole, _, _, err := extractTo(t, serveBuild(t, src).URL, testRegion, fastRetry)
	if err != nil {
		t.Fatal(err)
	}
	build := serveBuild(t, src)
	// Requests: the header and root, the metadata, then the tiles, one at
	// a time.
	build.cutRequest, build.cutAfter = 3, 1000
	workers := extractWorkers
	extractWorkers = 1
	t.Cleanup(func() { extractWorkers = workers })
	got, _, _, err := extractTo(t, build.URL, testRegion, fastRetry)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, whole) {
		t.Fatalf("the resumed region (%d bytes) is not the uncut one (%d bytes)", len(got), len(whole))
	}
	asked := build.headers()
	if len(asked) < 4 {
		t.Fatalf("%d requests; want the cut one asked again", len(asked))
	}
	cut, again := asked[2].Get("Range"), asked[3].Get("Range")
	var from, to, againFrom, againTo int
	if _, err := fmt.Sscanf(cut, "bytes=%d-%d", &from, &to); err != nil {
		t.Fatalf("cut request's Range %q: %v", cut, err)
	}
	if _, err := fmt.Sscanf(again, "bytes=%d-%d", &againFrom, &againTo); err != nil {
		t.Fatalf("resumed request's Range %q: %v", again, err)
	}
	if againFrom != from+1000 || againTo != to {
		t.Errorf("cut after 1000 bytes of %s, asked again for %s; want bytes=%d-%d", cut, again, from+1000, to)
	}
	if ir := asked[3].Get("If-Range"); ir != `"build-1"` {
		t.Errorf("the resumed request's If-Range is %q, want the build's ETag", ir)
	}
}

// A build that changes between requests (If-Range no longer matching, so a
// whole 200 comes back) ends the extract: its bytes are not put together
// from two builds. A build that refuses is not asked again and again.
func TestExtract_ABuildChangedOrGoneFails(t *testing.T) {
	src := readFixture(t)
	build := serveBuild(t, src)
	build.changeAfter = 1
	if _, _, _, err := extractTo(t, build.URL, testRegion, fastRetry); !errors.Is(err, errBuildChanged) {
		t.Fatalf("extract across a changed build = %v, want errBuildChanged", err)
	}

	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	start := time.Now()
	_, _, _, err := extractTo(t, gone.URL, testRegion, retryPolicy{Attempts: 5, Wait: time.Second})
	if err == nil || !strings.Contains(err.Error(), "404") || time.Since(start) > 900*time.Millisecond {
		t.Fatalf("extract of a missing build = %v after %v, want a 404 at once", err, time.Since(start))
	}

	noRanges := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(src) }))
	defer noRanges.Close()
	if _, _, _, err := extractTo(t, noRanges.URL, testRegion, fastRetry); err == nil || !strings.Contains(err.Error(), "byte ranges") {
		t.Fatalf("extract from a server without ranges = %v", err)
	}
}

// A region is a box west of east and south of north, at zooms up to 15,
// of at most maxRegionTiles tiles.
func TestRegion_Check(t *testing.T) {
	for name, c := range map[string]struct {
		r    Region
		want string
	}{
		"fine":                 {Region{MinLon: -6.4, MinLat: 49.8, MaxLon: -6.2, MaxLat: 50, MaxZoom: 15}, ""},
		"across the date line": {Region{MinLon: 179, MinLat: 0, MaxLon: -179, MaxLat: 1, MaxZoom: 5}, "west must be less than east"},
		"upside down":          {Region{MinLon: 0, MinLat: 2, MaxLon: 1, MaxLat: 1, MaxZoom: 5}, "south must be less than north"},
		"too detailed":         {Region{MinLon: 0, MinLat: 0, MaxLon: 1, MaxLat: 1, MaxZoom: 16}, "at most 15"},
		"too big":              {Region{MinLon: -120, MinLat: 30, MaxLon: -70, MaxLat: 50, MaxZoom: 15}, "choose a smaller area"},
		"past the edge":        {Region{MinLon: -181, MinLat: 0, MaxLon: 1, MaxLat: 1, MaxZoom: 5}, "within -180 to 180"},
	} {
		err := c.r.check()
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if n := (Region{MinLon: -180, MinLat: -85, MaxLon: 180, MaxLat: 85, MaxZoom: 2}).tileCount(); n != 1+4+16 {
		t.Errorf("the world to zoom 2 is %d tiles, want 21", n)
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 282318: "275.7 KiB", 3 << 30: "3.0 GiB"} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}
