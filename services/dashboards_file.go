package services

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// DashboardFile is the export/import format: a public contract, so its field
// names are the UI's words, not the meta.db columns. Panel order IS the array
// order (no ids, no positions): reordering a file is moving entries.
type DashboardFile struct {
	Format       int              `json:"pooml_dashboard"`
	ExportedFrom *DashboardSource `json:"exported_from,omitempty"`
	Name         string           `json:"name"`
	Type         string           `json:"type"`
	Description  string           `json:"description,omitempty"`
	Panels       []PanelFile      `json:"panels"`
}

// DashboardSource identifies the exported dashboard so import can offer to
// replace it. The id alone is no identity: ids are small, sequential and
// reused, so another instance's #3 is unrelated. See Matches.
type DashboardSource struct {
	ID        int64 `json:"id"`
	CreatedAt int64 `json:"created_at"`
}

// Matches: d is the very dashboard this file was exported from. Replacing
// keeps created_at; a copy or an import-as-new gets its own.
func (f DashboardFile) Matches(d Dashboard) bool {
	return f.ExportedFrom != nil && f.ExportedFrom.ID == d.ID &&
		f.ExportedFrom.CreatedAt == d.CreatedAt && f.Type == d.Type
}

// PanelFile carries QuickQuery OR Query, never both: a quick query compiles
// on whichever instance renders it, so SQL next to it could only be a stale
// copy that a hand edit would silently lose to.
type PanelFile struct {
	Title      string  `json:"title"`
	ShowAs     string  `json:"show_as,omitempty"`
	Width      int64   `json:"width,omitempty"`
	QuickQuery string  `json:"quick_query,omitempty"`
	Search     string  `json:"search,omitempty"`
	SearchMode string  `json:"search_mode,omitempty"`
	Query      SQLText `json:"query,omitempty"`
}

// SQLText is a string in Go and, in the file, a string or an array of lines:
// multi-line SQL as one escaped JSON string is unreadable and diffs as one line.
type SQLText string

func (q SQLText) MarshalJSON() ([]byte, error) {
	var v any = string(q)
	if strings.Contains(string(q), "\n") {
		v = strings.Split(string(q), "\n")
	}
	// not json.Marshal: it would escape <, > and & inside every query
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimSpace(buf.Bytes()), err
}

func (q *SQLText) UnmarshalJSON(data []byte) error {
	var one string
	if err := json.Unmarshal(data, &one); err == nil {
		*q = SQLText(one)
		return nil
	}
	var lines []string
	if err := json.Unmarshal(data, &lines); err != nil {
		return errors.New("query must be a string or an array of lines")
	}
	*q = SQLText(strings.Join(lines, "\n"))
	return nil
}

const (
	dashboardFileFormat = 1
	showAsAuto          = "auto" // metrics panels: pick line/bar/stat from the result shape
)

var (
	ErrPanelNotFound = errors.New("panel not found")
	// ErrOrderChanged: the caller's view of the order is stale (another tab
	// moved or deleted a panel), so the move it asked for is not the one it saw.
	ErrOrderChanged = errors.New("the panel order changed elsewhere")
	// ErrNotSource: Replace is only for the dashboard a file was exported from.
	ErrNotSource = errors.New("this file was not exported from the dashboard it would replace")
)

// ParseDashboardFile is strict about unknown fields: a typo in a hand-edited
// file ("chart-type") must fail loudly, not import as a silent default.
func ParseDashboardFile(data []byte) (DashboardFile, error) {
	var f DashboardFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return f, fmt.Errorf("not a readable dashboard file: %w", err)
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		return f, errors.New("not a readable dashboard file: extra content after the JSON object")
	}
	switch {
	case f.Format == 0:
		return f, errors.New("not a pooml dashboard file (no \"pooml_dashboard\" field)")
	case f.Format > dashboardFileFormat:
		return f, &FieldError{"pooml_dashboard", fmt.Errorf("this file is format %d, from a newer pooml. This one reads format %d", f.Format, dashboardFileFormat)}
	case f.Format < 0:
		return f, &FieldError{"pooml_dashboard", fmt.Errorf("\"pooml_dashboard\": %d is not a format this pooml knows", f.Format)}
	}
	f.Name = strings.TrimSpace(f.Name)
	if err := validateDashboardName(f.Name); err != nil {
		return f, &FieldError{"name", err}
	}
	if err := validateDashboardType(f.Type); err != nil {
		return f, &FieldError{"type", err}
	}
	// no panel-count cap: the UI has none, and a dashboard must be able to
	// import its own export. The 1 MiB request cap bounds the work.
	for i := range f.Panels {
		pf := &f.Panels[i]
		if pf.Width == 0 {
			pf.Width = 1
		}
		hasQQ, hasSQL := strings.TrimSpace(pf.QuickQuery) != "", strings.TrimSpace(string(pf.Query)) != ""
		switch {
		case hasQQ && hasSQL:
			return f, &PanelError{i + 1, pf.Title, errors.New("has both quick_query and query - keep one (a quick query compiles its own SQL)")}
		case !hasQQ && !hasSQL:
			return f, &PanelError{i + 1, pf.Title, errors.New("needs a query (or, on a metrics dashboard, a quick_query)")}
		}
	}
	return f, nil
}

// WriteDashboardFile leaves <, > and & unescaped: SQL full of < would
// make the file miserable to edit by hand.
func WriteDashboardFile(w io.Writer, f DashboardFile) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(f)
}

func (s *DashboardsService) ExportDashboard(ctx context.Context, id int64) (DashboardFile, error) {
	d, err := s.GetDashboard(ctx, id)
	if err != nil {
		return DashboardFile{}, err
	}
	panels, err := s.ListPanels(ctx, id)
	if err != nil {
		return DashboardFile{}, err
	}
	f := DashboardFile{
		Format:       dashboardFileFormat,
		ExportedFrom: &DashboardSource{ID: d.ID, CreatedAt: d.CreatedAt},
		Name:         d.Name, Type: d.Type, Description: d.Description,
		Panels: []PanelFile{},
	}
	for _, p := range panels {
		pf := PanelFile{Title: p.Title, ShowAs: p.ChartType, Width: p.Width, QuickQuery: p.DSL, Search: p.FTS, Query: SQLText(p.Query)}
		if p.DSL != "" {
			pf.Query = "" // the stored SQL is this instance's snapshot, not the panel
		}
		if pf.ShowAs == "" {
			pf.ShowAs = showAsAuto
		}
		if p.Op == "or" {
			pf.SearchMode = "or" // "and" is the default: left out
		}
		f.Panels = append(f.Panels, pf)
	}
	return f, nil
}

// panel maps file vocabulary onto the stored panel; validation happens after.
func (pf PanelFile) panel() Panel {
	p := Panel{Title: pf.Title, Query: string(pf.Query), ChartType: pf.ShowAs, Width: pf.Width, DSL: strings.TrimSpace(pf.QuickQuery), FTS: strings.TrimSpace(pf.Search), Op: pf.SearchMode}
	if p.ChartType == showAsAuto {
		p.ChartType = ""
	}
	return p
}

// ImportDashboard creates a dashboard from f, or with replaceID != 0 swaps
// that dashboard's name, description and panels for f's, keeping its id (and
// so its URL). All or nothing: every panel validates before anything is written.
func (s *DashboardsService) ImportDashboard(ctx context.Context, f DashboardFile, replaceID int64) (int64, error) {
	// not only ParseDashboardFile's job: a caller may change the name after
	// parsing (the import page's "another name" field does)
	f.Name = strings.TrimSpace(f.Name)
	if err := validateDashboardName(f.Name); err != nil {
		return 0, &FieldError{"name", err}
	}
	if err := validateDashboardType(f.Type); err != nil {
		return 0, &FieldError{"type", err}
	}
	panels := make([]Panel, 0, len(f.Panels))
	for i, pf := range f.Panels {
		p := pf.panel()
		var err error
		switch {
		case f.Type == "metrics" && (p.FTS != "" || p.Op != ""):
			err = errors.New("search and search_mode are for logs panels, a metrics panel can't use them")
		case p.Op != "" && p.Op != "and" && p.Op != "or":
			err = errors.New("search_mode must be \"and\" or \"or\"")
		default:
			err = validatePanelFor(f.Type, &p)
		}
		if err != nil {
			return 0, &PanelError{i + 1, pf.Title, err}
		}
		panels = append(panels, p)
	}

	tx, err := s.metaDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	id := replaceID
	var oldPanelsUpTo int64
	if replaceID == 0 {
		res, err := tx.ExecContext(ctx,
			"INSERT INTO dashboards (name, type, description, created_at) VALUES (?, ?, ?, ?)",
			f.Name, f.Type, strings.TrimSpace(f.Description), time.Now().UnixMilli())
		if err != nil {
			return 0, nameTaken(err, f.Name)
		}
		if id, err = res.LastInsertId(); err != nil {
			return 0, err
		}
	} else {
		// checked HERE, inside the transaction, not only by the caller: ids are
		// reused, so between a caller's check and this write the id could have
		// become another dashboard. Only the file's own source is replaced.
		cur, err := getDashboard(ctx, tx, replaceID)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, errors.New("the dashboard to replace no longer exists")
		}
		if err != nil {
			return 0, err
		}
		if cur.Type != f.Type {
			return 0, fmt.Errorf("can't replace a %s dashboard with a %s one", cur.Type, f.Type)
		}
		if !f.Matches(cur) {
			return 0, ErrNotSource
		}
		if _, err := tx.ExecContext(ctx, "UPDATE dashboards SET name = ?, description = ? WHERE id = ?",
			f.Name, strings.TrimSpace(f.Description), replaceID); err != nil {
			return 0, nameTaken(err, f.Name)
		}
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM dashboard_panels").Scan(&oldPanelsUpTo); err != nil {
			return 0, err
		}
	}
	for i, p := range panels {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO dashboard_panels (dashboard_id, title, query, chart_type, position, width, dsl, fts, op)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, p.Title, p.Query, nullIfEmpty(p.ChartType), i, p.Width, nullIfEmpty(p.DSL), nullIfEmpty(p.FTS), nullIfEmpty(p.Op)); err != nil {
			return 0, err
		}
	}
	if replaceID != 0 {
		// the old panels go AFTER the new ones are in. SQLite hands a freed id
		// out again once it is the highest: deleting first gave the new panels
		// the old ids, and a stale tab's Edit or Delete then hit a different panel.
		if _, err := tx.ExecContext(ctx, "DELETE FROM dashboard_panels WHERE dashboard_id = ? AND id <= ?", replaceID, oldPanelsUpTo); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// DuplicateDashboard copies panels verbatim, without revalidating: a panel the
// validator has since tightened against stays as broken as its original.
func (s *DashboardsService) DuplicateDashboard(ctx context.Context, id int64) (int64, error) {
	tx, err := s.metaDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	// the source is read in the same transaction that copies its panels: read
	// before it, a rename, replace or delete in between gave a mismatched copy
	d, err := getDashboard(ctx, tx, id)
	if err != nil {
		return 0, err
	}

	// inside the (immediate) tx, so the name stays free until the insert
	name, err := freeName(ctx, tx, func(n int) string { return copyName(d.Name, n) })
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx,
		"INSERT INTO dashboards (name, type, description, created_at) VALUES (?, ?, ?, ?)",
		name, d.Type, d.Description, time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO dashboard_panels (dashboard_id, title, query, chart_type, position, width, dsl, fts, op)
		 SELECT ?, title, query, chart_type, position, width, dsl, fts, op
		 FROM dashboard_panels WHERE dashboard_id = ? ORDER BY position, id`,
		newID, id); err != nil {
		return 0, err
	}
	return newID, tx.Commit()
}

// copyName: "X (copy)", then "X (copy 2)", "X (copy 3)"...
func copyName(name string, n int) string {
	if n == 1 {
		return withSuffix(name, " (copy)")
	}
	return withSuffix(name, fmt.Sprintf(" (copy %d)", n))
}

// MovePanel swaps a panel with its neighbour in display order and renumbers
// the dashboard 0..n-1, which also heals duplicate or gapped positions.
// expectNeighbour (0 = don't check) is the panel the caller saw next to it:
// a different stored neighbour is ErrOrderChanged and nothing moves.
func (s *DashboardsService) MovePanel(ctx context.Context, dashboardID, panelID int64, earlier bool, expectNeighbour int64) error {
	tx, err := s.metaDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx,
		"SELECT id FROM dashboard_panels WHERE dashboard_id = ? ORDER BY position, id", dashboardID)
	if err != nil {
		return err
	}
	var ids []int64
	at := -1
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if id == panelID {
			at = len(ids)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if at < 0 {
		return ErrPanelNotFound
	}
	to := at + 1
	if earlier {
		to = at - 1
	}
	atEnd := to < 0 || to >= len(ids)
	if expectNeighbour != 0 && (atEnd || ids[to] != expectNeighbour) {
		return ErrOrderChanged
	}
	if atEnd {
		return nil // moving past either end is a no-op
	}
	ids[at], ids[to] = ids[to], ids[at]
	for pos, id := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE dashboard_panels SET position = ? WHERE id = ?", pos, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
