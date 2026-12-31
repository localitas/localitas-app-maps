package maps

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	client "github.com/localitas/localitas-go"
)

// What the basemap does with the cluster's files (an install kept as the
// app's own file, the archive served by Range, a failed install, the
// install resumed after the app stopped, the scopes of the routes that
// read a region) runs on the real cluster, in core's app-assets scenario
// (core's internal/integration/app_assets_basemap_test.go). The tests here
// are what needs no core: the routes' refusals, the long poll, the panel and
// the build list, read from real HTTP servers standing for Protomaps.

// testAppID is the ID core gave the app in these tests.
const testAppID = "app_01KMAPSTEST0000000000000000"

// basemapApp is the app with its own store, a client of a core that is not
// there (nothing here reaches core), its builds listed and served by real
// HTTP servers, and its routes; and the people who call it.
type basemapApp struct {
	app                   *App
	mux                   *http.ServeMux
	build                 *buildServer
	admin, writer, reader string
}

// noCore is an address no core answers at: a port listened on and closed.
func noCore(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}

func newBasemapApp(t *testing.T) *basemapApp {
	t.Helper()
	t.Setenv(client.AppIDVar, testAppID)
	build := serveBuild(t, readFixture(t))
	list := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"key":"20261229.pmtiles","version":"4.15.2"},{"key":"20261230.pmtiles","version":"4.15.2"},{"key":"notes.txt"}]`))
	}))
	t.Cleanup(list.Close)
	oldList, oldBuild, oldRetry := protomapsBuildsURL, protomapsBuildURL, extractRetry
	protomapsBuildsURL, protomapsBuildURL, extractRetry = list.URL, build.URL+"/", fastRetry
	t.Cleanup(func() { protomapsBuildsURL, protomapsBuildURL, extractRetry = oldList, oldBuild, oldRetry })

	a := New(client.New(noCore(t)).WithToken("lt_app"), "/")
	a.Store = openTestStore(t)
	t.Cleanup(a.basemaps.wg.Wait)
	mux := http.NewServeMux()
	a.RegisterRoutes(mux)
	return &basemapApp{app: a, mux: mux, build: build,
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

func (b *basemapApp) status(t *testing.T) BasemapStatus {
	t.Helper()
	w := b.call("GET", "/api/basemap", b.reader, nil)
	var st BasemapStatus
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	return st
}

// record puts region r in the app's store as an install would leave it.
func (b *basemapApp) record(t *testing.T, r *BasemapRegion) {
	t.Helper()
	if err := b.app.Store.insertRegion(context.Background(), r); err != nil {
		t.Fatal(err)
	}
}

var scilly = InstallRequest{Name: "Scilly", MinLon: -6.32, MinLat: 49.905, MaxLon: -6.28, MaxLat: 49.935, MaxZoom: 14}

// An install with no build named is cut from the newest Protomaps daily
// build: the last archive the list names.
func TestBasemap_TheNewestBuildIsTheLastListed(t *testing.T) {
	b := newBasemapApp(t)
	got, err := newestBuild(context.Background())
	if err != nil || got != protomapsBuildURL+"20261230.pmtiles" {
		t.Fatalf("the newest build is %q (%v), want 20261230.pmtiles", got, err)
	}
	region, err := b.app.startInstall(context.Background(), scilly, "u-admin")
	if err != nil || region.SourceURL != protomapsBuildURL+"20261230.pmtiles" {
		t.Fatalf("an install naming no build is cut from %+v (%v)", region, err)
	}
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`[{"key":"notes.txt"}]`)) }))
	defer empty.Close()
	protomapsBuildsURL = empty.URL
	if _, err := newestBuild(context.Background()); err == nil {
		t.Fatal("a list naming no build named one")
	}
}

// Every person reads the basemap; installing or removing a region is an
// admin's; no one core does not vouch for reaches any of it. (A person
// reading a region's archive needs core: the app-assets scenario.)
func TestBasemap_RoutesAnswerByScope(t *testing.T) {
	b := newBasemapApp(t)
	const region = "01KD0000000000000000000001"
	for _, r := range []struct{ method, path string }{{"GET", "/api/basemap"}, {"GET", "/basemaps/" + region + ".pmtiles"}, {"POST", "/api/basemap"}, {"DELETE", "/api/basemap/" + region}} {
		if w := b.call(r.method, r.path, "", nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with no one vouched for: %d, want 401", r.method, r.path, w.Code)
		}
	}
	for _, who := range []string{b.reader, b.writer} {
		if w := b.call("GET", "/api/basemap", who, nil); w.Code != http.StatusOK {
			t.Errorf("a person reads the basemap: %d", w.Code)
		}
		if w := b.call("POST", "/api/basemap", who, strings.NewReader(`{}`), "Content-Type", "application/json"); w.Code != http.StatusForbidden {
			t.Errorf("a non-admin installs: %d, want 403", w.Code)
		}
		if w := b.call("DELETE", "/api/basemap/"+region, who, nil); w.Code != http.StatusForbidden {
			t.Errorf("a non-admin removes: %d, want 403", w.Code)
		}
	}
	if w := b.call("DELETE", "/api/basemap/NOPE", b.admin, nil); w.Code != http.StatusNotFound {
		t.Errorf("removing no region: %d, want 404", w.Code)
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
	if st := b.status(t); st.Installed != nil || st.Latest != nil {
		t.Errorf("a refused install was recorded: %+v", st.Latest)
	}
}

// A status call waiting on an install answers when it ends, as a long poll
// does, or at its timeout with the install still running; a wait on a
// region no install runs for answers at once. Here the install ends failed,
// as one does that cannot keep its region in the cluster: no core answers.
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
			t.Errorf("status ?%s: %d %s", query, w.Code, w.Body)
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
	select {
	case st := <-answered:
		t.Fatalf("the wait answered before the install ended: %+v", st.Latest)
	case <-b.build.heldOnce():
	}
	close(b.build.hold)
	st := <-answered
	if st.Latest == nil || st.Latest.ID != id || st.Latest.Status != basemapFailed || !strings.Contains(st.Latest.Error, "store the region in the cluster") {
		t.Fatalf("the wait answered before the install ended: %+v", st.Latest)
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
	form.Set("max_zoom", "19")
	w = b.call("POST", "/api/basemap", b.admin, strings.NewReader(form.Encode()), "HX-Request", "true", "Content-Type", "application/x-www-form-urlencoded")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `id="basemap-refused"`) || !strings.Contains(w.Body.String(), "at most 15") {
		t.Errorf("a refused install in the panel: %d %s", w.Code, w.Body)
	}

	now := time.Now().UTC().Unix()
	installed := &BasemapRegion{ID: "01ZZZZZZZZZZZZZZZZZZZZZZZY", Name: "Installed", Region: testRegion, SourceURL: "https://example.test/a.pmtiles",
		Status: basemapInstalled, BytesDone: 200, BytesTotal: 200, FileID: "file-1", FileSize: 200, FileHash: "abc", CreatedAt: now, UpdatedAt: now}
	b.record(t, installed)
	w = b.call("GET", "/api/basemap?watch="+installed.ID, b.admin, nil, hx...)
	if w.Header().Get("HX-Refresh") != "true" || !strings.Contains(w.Body.String(), `id="basemap-installed"`) {
		t.Errorf("the watched install ended: HX-Refresh %q, %s", w.Header().Get("HX-Refresh"), w.Body)
	}
	if w := b.call("GET", "/api/basemap", b.admin, nil, hx...); w.Header().Get("HX-Refresh") != "" {
		t.Error("the panel reloads the page when no install was watched")
	}
	if page := b.call("GET", "/", "", nil).Body.String(); !strings.Contains(page, `data-basemap-url="basemaps/`+installed.ID+`.pmtiles"`) || !strings.Contains(page, `data-basemap-max-zoom="13"`) {
		t.Errorf("the page does not draw the installed region %s", installed.ID)
	}

	running := &BasemapRegion{ID: "01ZZZZZZZZZZZZZZZZZZZZZZZZ", Name: "Running", Region: testRegion, SourceURL: "https://example.test/b.pmtiles",
		Status: basemapInstalling, BytesDone: 50, BytesTotal: 200, CreatedAt: now, UpdatedAt: now}
	b.record(t, running)
	body := b.call("GET", "/api/basemap", b.reader, nil, hx...).Body.String()
	if !strings.Contains(body, `hx-trigger="every 2s"`) || !strings.Contains(body, `?watch=`+running.ID) || !strings.Contains(body, `value="25"`) {
		t.Errorf("the panel of a running install does not refresh its progress: %s", body)
	}
}
