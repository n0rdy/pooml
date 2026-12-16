package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

const oldDashboardsTable = `CREATE TABLE dashboards (id INTEGER PRIMARY KEY, name TEXT NOT NULL, type TEXT NOT NULL, description TEXT, created_at INTEGER NOT NULL)`

func namesByID(t *testing.T, conn *sql.DB) map[int]string {
	t.Helper()
	got := map[int]string{}
	rows, err := conn.Query("SELECT id, name FROM dashboards ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var name string
		rows.Scan(&id, &name)
		got[id] = name
	}
	return got
}

// 000005 has to cope with whatever names are already there. Its data half is
// dedupeDashboardNames, its SQL half only creates the index.
func TestUniqueDashboardNamesMigration(t *testing.T) {
	registerDrivers()
	path := filepath.Join(t.TempDir(), "meta.db")
	conn, err := sql.Open(driverMeta, "file:"+path+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(oldDashboardsTable); err != nil {
		t.Fatal(err)
	}
	accented := strings.Repeat("é", 50) // 50 characters, exactly the 100-byte cap
	names := []string{
		"Errors", "errors", "Errors (2)", "Errors (2) #3", // the reviewer's case: a fallback name that was already taken
		"ERRORS", "Errors (3)", // the next candidates are taken too
		"Shop", "Shop", "Solo",
		strings.Repeat("x", 100), strings.Repeat("x", 100),
		accented, accented, accented,
		// 100 bytes; making room for " (2)" takes 4 bytes off the end, which is
		// "z", one é, and HALF of the other: the cut must not split it
		strings.Repeat("y", 95) + "ééz", strings.Repeat("y", 95) + "ééz",
	}
	for i, n := range names {
		if _, err := conn.Exec("INSERT INTO dashboards (id, name, type, created_at) VALUES (?, ?, 'logs', 1)", i+1, n); err != nil {
			t.Fatal(err)
		}
	}

	if err := dedupeDashboardNames(path); err != nil {
		t.Fatal(err)
	}
	up, err := os.ReadFile("migrations/meta/000005_dashboard_unique_names.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(string(up)); err != nil {
		t.Fatalf("index creation failed after the rename: %v", err)
	}
	// a hand repair after a crash runs the same file again, with the index there
	if _, err := conn.Exec(string(up)); err != nil {
		t.Errorf("running the migration a second time: %v", err)
	}

	got := namesByID(t, conn)
	// the oldest of each name, and every name that was unique, is untouched
	for id, want := range map[int]string{1: "Errors", 3: "Errors (2)", 4: "Errors (2) #3", 6: "Errors (3)", 7: "Shop", 9: "Solo", 10: strings.Repeat("x", 100), 12: accented} {
		if got[id] != want {
			t.Errorf("dashboard %d = %q, want it untouched (%q)", id, got[id], want)
		}
	}
	// duplicates take the next number nobody has
	for id, want := range map[int]string{2: "errors (4)", 5: "ERRORS (5)", 8: "Shop (2)"} {
		if got[id] != want {
			t.Errorf("dashboard %d = %q, want %q", id, got[id], want)
		}
	}
	for id, name := range got {
		if len(name) > 100 {
			t.Errorf("dashboard %d: %d bytes, over the 100-byte cap the app enforces", id, len(name))
		}
		if !utf8.ValidString(name) {
			t.Errorf("dashboard %d: name was cut inside a character: %q", id, name)
		}
	}
	if got[13] == got[14] || !strings.HasSuffix(got[13], " (2)") || !strings.HasSuffix(got[14], " (3)") {
		t.Errorf("accented duplicates: %q / %q", got[13], got[14])
	}
	if want := strings.Repeat("y", 95) + " (2)"; got[16] != want {
		t.Errorf("cut next to a multi-byte character = %q, want %q", got[16], want)
	}
	var dups int
	conn.QueryRow("SELECT COUNT(*) FROM (SELECT 1 FROM dashboards GROUP BY name COLLATE NOCASE HAVING COUNT(*) > 1)").Scan(&dups)
	if dups != 0 {
		t.Errorf("%d names still duplicated", dups)
	}

	// from here on the engine refuses a duplicate, in any ASCII case
	if _, err := conn.Exec("INSERT INTO dashboards (name, type, created_at) VALUES ('SOLO', 'logs', 1)"); err == nil {
		t.Error("duplicate name accepted after the migration")
	}
	// and the rename never runs again
	if _, err := conn.Exec("UPDATE dashboards SET description = name"); err != nil {
		t.Fatal(err)
	}
	if err := dedupeDashboardNames(path); err != nil {
		t.Fatal(err)
	}
	for id, name := range namesByID(t, conn) {
		if name != got[id] {
			t.Errorf("second run renamed dashboard %d: %q -> %q", id, got[id], name)
		}
	}
}

func TestDedupeDashboardNamesIsSafeWithoutData(t *testing.T) {
	registerDrivers()
	dir := t.TempDir()
	// fresh install: no file, and the step must not create one
	missing := filepath.Join(dir, "meta.db")
	if err := dedupeDashboardNames(missing); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("the rename step created the database file")
	}
	// a file with no dashboards table yet
	conn, err := sql.Open(driverMeta, "file:"+missing+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec("CREATE TABLE other (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if err := dedupeDashboardNames(missing); err != nil {
		t.Errorf("no dashboards table: %v", err)
	}
}

// The real path: a database from before unique names, with duplicates, goes
// through MigrateAll and comes out upgraded (not half-migrated and dirty).
func TestUpgradeWithDuplicateDashboardNames(t *testing.T) {
	dir := t.TempDir()
	MigrateAll(dir)
	conn, err := sql.Open(driverMeta, "file:"+filepath.Join(dir, metaDBFile)+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// wind meta back to the version before 000005 and fill it like an old install
	for _, q := range []string{
		"DROP INDEX dashboards_name_unique",
		"UPDATE schema_migrations SET version = 4, dirty = 0",
		"INSERT INTO dashboards (id, name, type, created_at) VALUES (1, 'Errors', 'logs', 1), (2, 'errors', 'logs', 1), (3, 'Errors (2)', 'logs', 1), (4, 'Errors (2) #3', 'logs', 1)",
		"INSERT INTO dashboard_panels (dashboard_id, title, query, position) VALUES (2, 'p', 'SELECT * FROM logs', 0)",
	} {
		if _, err := conn.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	MigrateAll(dir) // log.Fatal on failure, which fails the test run

	var version int
	var dirty bool
	if err := conn.QueryRow("SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty); err != nil || version < 5 || dirty {
		t.Fatalf("after upgrade: version %d, dirty %v, %v", version, dirty, err)
	}
	if got := namesByID(t, conn); got[1] != "Errors" || got[2] != "errors (3)" || got[3] != "Errors (2)" || got[4] != "Errors (2) #3" {
		t.Errorf("names after upgrade: %v", got)
	}
	var panels int
	conn.QueryRow("SELECT COUNT(*) FROM dashboard_panels WHERE dashboard_id = 2").Scan(&panels)
	if panels != 1 {
		t.Error("the renamed dashboard lost its panels")
	}
}
