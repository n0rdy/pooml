package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 000005 has to cope with whatever is already there: duplicates in any case,
// and a renamed duplicate landing on a name that is itself taken.
func TestUniqueDashboardNamesMigration(t *testing.T) {
	registerDrivers()
	conn, err := sql.Open(driverMeta, "file:"+filepath.Join(t.TempDir(), "meta.db")+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	if _, err := conn.Exec(`CREATE TABLE dashboards (id INTEGER PRIMARY KEY, name TEXT NOT NULL, type TEXT NOT NULL, description TEXT, created_at INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	names := []string{"Errors", "Shop", "errors", "Errors (2)", "ERRORS", "Shop", "Solo", strings.Repeat("x", 100), strings.Repeat("x", 100)}
	for i, n := range names {
		if _, err := conn.Exec("INSERT INTO dashboards (id, name, type, created_at) VALUES (?, ?, 'logs', 1)", i+1, n); err != nil {
			t.Fatal(err)
		}
	}
	up, err := os.ReadFile("migrations/meta/000005_dashboard_unique_names.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(string(up)); err != nil {
		t.Fatalf("migration failed on existing duplicates: %v", err)
	}

	got := map[int]string{}
	rows, _ := conn.Query("SELECT id, name FROM dashboards ORDER BY id")
	for rows.Next() {
		var id int
		var name string
		rows.Scan(&id, &name)
		got[id] = name
	}
	rows.Close()
	// the oldest of each name is untouched; later ones are numbered; "errors"
	// (id 3) collides with the existing "Errors (2)" and falls back to its id
	for id, want := range map[int]string{1: "Errors", 2: "Shop", 3: "errors (2)", 4: "Errors (2) #4", 5: "ERRORS (3)", 6: "Shop (2)", 7: "Solo"} {
		if got[id] != want {
			t.Errorf("dashboard %d = %q, want %q", id, got[id], want)
		}
	}
	if got[8] != strings.Repeat("x", 100) || len(got[9]) > 100 || got[9] == got[8] {
		t.Errorf("long duplicate: %q", got[9])
	}
	// and from here on the engine refuses a duplicate, in any ASCII case
	if _, err := conn.Exec("INSERT INTO dashboards (name, type, created_at) VALUES ('SOLO', 'logs', 1)"); err == nil {
		t.Error("duplicate name accepted after the migration")
	}
	if _, err := conn.Exec("INSERT INTO dashboards (name, type, created_at) VALUES ('Solo 2', 'logs', 1)"); err != nil {
		t.Errorf("distinct name refused: %v", err)
	}
}
