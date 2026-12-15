package maps

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/oklog/ulid/v2"
)

// openTestStore opens a fresh SQLite database migrated with the app's own
// embedded migrations.
func openTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "maps.sqlitedb"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	files, err := fs.Glob(migrationsFS, "_migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	for _, f := range files {
		b, err := fs.ReadFile(migrationsFS, f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(b)); err != nil {
			t.Fatalf("migration %s: %v", f, err)
		}
	}
	return NewStore(db)
}

// assertULIDsInCreationOrder fails unless every id is a ULID and the ids,
// listed in the order they were made, are strictly increasing: distinct, and
// sorting them gives creation order.
func assertULIDsInCreationOrder(t *testing.T, kind string, ids []string) {
	t.Helper()
	if len(ids) == 0 {
		t.Fatalf("no %s ids", kind)
	}
	for i, id := range ids {
		if _, err := ulid.ParseStrict(id); err != nil {
			t.Fatalf("%s id %q is not a ULID: %v", kind, id, err)
		}
		if i > 0 && ids[i-1] >= id {
			t.Fatalf("%s ids out of creation order or repeated: %q then %q", kind, ids[i-1], id)
		}
	}
}

func poiIDsInInsertOrder(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.Query("SELECT id FROM poi_cache ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// Places cached back to back get distinct ULIDs that sort in the order they
// were cached.
func TestCachePOI_IDsAreULIDsInCreationOrder(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const n = 200
	for i := range n {
		if err := s.CachePOI(ctx, fmt.Sprintf("Cafe %d", i), "", 37.0+float64(i)/1000, -122.0, "cafe", "node", int64(i), "nominatim"); err != nil {
			t.Fatal(err)
		}
	}
	ids := poiIDsInInsertOrder(t, s)
	if len(ids) != n {
		t.Fatalf("cached %d places, want %d", len(ids), n)
	}
	assertULIDsInCreationOrder(t, "place", ids)
}

// A bulk import gives each place its own ULID, in import order, and search
// finds them by the ID they were stored under.
func TestBulkInsertPOIs_IDsAreULIDsInImportOrder(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	pois := make([]POI, 100)
	for i := range pois {
		pois[i] = POI{Name: fmt.Sprintf("Library %d", i), Lat: 40, Lon: -74, Category: "library", OSMType: "way", OSMID: int64(i), Source: "overpass"}
	}
	count, err := s.BulkInsertPOIs(ctx, pois)
	if err != nil || count != len(pois) {
		t.Fatalf("bulk insert: %d %v, want %d", count, err, len(pois))
	}
	ids := poiIDsInInsertOrder(t, s)
	assertULIDsInCreationOrder(t, "place", ids)

	found, err := s.SearchPOI(ctx, "library", len(pois))
	if err != nil {
		t.Fatal(err)
	}
	stored := make(map[string]bool, len(ids))
	for _, id := range ids {
		stored[id] = true
	}
	if len(found) != len(pois) {
		t.Fatalf("search found %d places, want %d", len(found), len(pois))
	}
	for _, p := range found {
		if !stored[p.ID] {
			t.Fatalf("search returned id %q that was not stored", p.ID)
		}
	}
}
