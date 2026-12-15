package maps

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	client "github.com/localitas/localitas-go"
	"github.com/localitas/localitas-go/identitytest"
)

var signer *identitytest.Signer

func TestMain(m *testing.M) {
	var err error
	if signer, err = identitytest.Install(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func asCaller(mux *http.ServeMux, method, path, token string) int {
	req := httptest.NewRequest(method, path, strings.NewReader(`{"lat":1,"lon":2}`))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w.Code
}

// Every route that does work answers only a caller core vouches for: a
// person, or core's own job. The import, which fetches from OpenStreetMap
// and writes the places every person reads, needs write scope or core's
// nightly job. Any process reaching the app's port could run it before.
func TestRoutes_AnswerOnlyACallerCoreVouchesFor(t *testing.T) {
	mux := http.NewServeMux()
	New(nil, "/").RegisterRoutes(mux)
	reader := signer.Token(client.TokenInfo{UserID: "u1", Email: "u1@test.local", Permission: "read"})
	writer := signer.Token(client.TokenInfo{UserID: "u2", Email: "u2@test.local", Permission: "write"})
	core := signer.Token(client.TokenInfo{System: true, Permission: "admin", Job: "import-places", Run: "r1", Try: "r1/import/1"})

	for _, route := range []struct{ method, path string }{
		{"GET", "/api/geocode?q=x"},
		{"GET", "/api/directions?from=1,2&to=3,4"},
		{"GET", "/api/poi/search?q=x"},
		{"GET", "/api/poi/autocomplete?q=x"},
		{"POST", "/api/poi/import"},
	} {
		if code := asCaller(mux, route.method, route.path, ""); code != http.StatusUnauthorized {
			t.Errorf("%s %s with no one vouched for: %d, want 401", route.method, route.path, code)
		}
	}
	if code := asCaller(mux, "GET", "/api/poi/search?q=x", reader); code == http.StatusUnauthorized || code == http.StatusForbidden {
		t.Errorf("a reader searches places: %d", code)
	}
	if code := asCaller(mux, "POST", "/api/poi/import", reader); code != http.StatusForbidden {
		t.Errorf("a reader imports places: %d, want 403", code)
	}
	for who, token := range map[string]string{"a writer": writer, "core's nightly job": core} {
		if code := asCaller(mux, "POST", "/api/poi/import", token); code == http.StatusUnauthorized || code == http.StatusForbidden {
			t.Errorf("%s imports places: %d, want let in", who, code)
		}
	}
}
