package db

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

// dedupeDashboardNames is the data half of meta migration 000005, whose SQL
// only creates the unique index. Renaming needs a loop (a new name can itself
// be taken) and byte-aware trimming, neither of which a SQL file can express.
func dedupeDashboardNames(dbPath string) error {
	if _, err := os.Stat(dbPath); err != nil {
		return nil // fresh install: no dashboards yet
	}
	conn, err := sql.Open("sqlite3", "file:"+dbPath+"?mode=rw&_txlock=immediate")
	if err != nil {
		return err
	}
	defer conn.Close()
	// one transaction: a crash or an error leaves every name as it was
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var tableOrIndex int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master
		WHERE (type = 'table' AND name = 'dashboards') OR (type = 'index' AND name = 'dashboards_name_unique')`).Scan(&tableOrIndex); err != nil {
		return err
	}
	if tableOrIndex != 1 {
		return nil // no table yet, or the index already guards it
	}

	type dashboard struct {
		id   int64
		name string
	}
	var all []dashboard
	rows, err := tx.Query("SELECT id, name FROM dashboards ORDER BY id")
	if err != nil {
		return err
	}
	for rows.Next() {
		var d dashboard
		if err := rows.Scan(&d.id, &d.name); err != nil {
			rows.Close()
			return err
		}
		all = append(all, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// taken holds EVERY name in use, including ones further down the table: a
	// duplicate of "Errors" must not become "Errors (2)" if that exists too
	taken := make(map[string]bool, len(all))
	for _, d := range all {
		taken[foldLikeNOCASE(d.name)] = true
	}
	kept := make(map[string]bool, len(all))
	for _, d := range all {
		key := foldLikeNOCASE(d.name)
		if !kept[key] {
			kept[key] = true // the oldest dashboard of a name keeps it
			continue
		}
		var name string
		for n := 2; ; n++ {
			if name = fitDashboardName(d.name, fmt.Sprintf(" (%d)", n)); !taken[foldLikeNOCASE(name)] {
				break
			}
		}
		taken[foldLikeNOCASE(name)] = true
		if _, err := tx.Exec("UPDATE dashboards SET name = ? WHERE id = ?", name, d.id); err != nil {
			return err
		}
		log.Info().Int64("id", d.id).Str("was", d.name).Str("now", name).Msg("renamed a dashboard: names are unique from this version on")
	}
	return tx.Commit()
}

// foldLikeNOCASE folds A-Z only, as SQLite's NOCASE does: the index decides
// what a duplicate is, so this must agree with it and not with Unicode.
func foldLikeNOCASE(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// fitDashboardName keeps name+suffix within the 100-BYTE cap the app
// enforces, cutting name on a character boundary. The cap is frozen here on
// purpose: a migration must not change meaning when the app's limit does.
func fitDashboardName(name, suffix string) string {
	for len(name)+len(suffix) > 100 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.TrimRight(name, " ") + suffix
}
