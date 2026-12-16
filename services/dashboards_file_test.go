package services

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func panelTitles(t *testing.T, s *DashboardsService, id int64) string {
	t.Helper()
	panels, err := s.ListPanels(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, p := range panels {
		titles = append(titles, p.Title)
	}
	return strings.Join(titles, ",")
}

func newDashboardWithPanels(t *testing.T, s *DashboardsService, dtype string, titles ...string) int64 {
	t.Helper()
	ctx := context.Background()
	// names are unique: "d", then "d2", "d3"...
	existing, _ := s.ListDashboards(ctx)
	name := "d"
	if len(existing) > 0 {
		name = fmt.Sprintf("d%d", len(existing)+1)
	}
	id, err := s.CreateDashboard(ctx, name, dtype, "")
	if err != nil {
		t.Fatal(err)
	}
	q := "SELECT COUNT(*) FROM metrics"
	if dtype == "logs" {
		q = "SELECT * FROM logs ORDER BY timestamp DESC LIMIT 10"
	}
	for _, title := range titles {
		if err := s.CreatePanel(ctx, Panel{DashboardID: id, Title: title, Query: q, Width: 1}); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestMovePanel(t *testing.T) {
	pools := newTestPools(t)
	s := NewDashboardsService(pools.Meta)
	ctx := context.Background()
	id := newDashboardWithPanels(t, s, "metrics", "a", "b", "c")
	panels, _ := s.ListPanels(ctx, id)
	a, c := panels[0].ID, panels[2].ID

	if err := s.MovePanel(ctx, id, c, true, 0); err != nil {
		t.Fatal(err)
	}
	if got := panelTitles(t, s, id); got != "a,c,b" {
		t.Errorf("c earlier = %s, want a,c,b", got)
	}
	if err := s.MovePanel(ctx, id, a, false, 0); err != nil {
		t.Fatal(err)
	}
	if got := panelTitles(t, s, id); got != "c,a,b" {
		t.Errorf("a later = %s, want c,a,b", got)
	}
	// past either end: no-op, no error
	if err := s.MovePanel(ctx, id, c, true, 0); err != nil {
		t.Fatal(err)
	}
	if got := panelTitles(t, s, id); got != "c,a,b" {
		t.Errorf("first earlier = %s, want unchanged", got)
	}

	// duplicate positions (the pre-renumbering world) still move predictably
	if _, err := pools.Meta.Exec("UPDATE dashboard_panels SET position = 0 WHERE dashboard_id = ?", id); err != nil {
		t.Fatal(err)
	}
	if err := s.MovePanel(ctx, id, a, false, 0); err != nil { // ties fall back to id: a,b,c
		t.Fatal(err)
	}
	if got := panelTitles(t, s, id); got != "b,a,c" {
		t.Errorf("after healing = %s, want b,a,c", got)
	}
	var distinct int
	pools.Meta.QueryRow("SELECT COUNT(DISTINCT position) FROM dashboard_panels WHERE dashboard_id = ?", id).Scan(&distinct)
	if distinct != 3 {
		t.Errorf("positions not renumbered: %d distinct", distinct)
	}

	// a caller that says which neighbour it saw is refused when the stored
	// order disagrees (a stale tab), and then nothing moves
	now, _ := s.ListPanels(ctx, id) // b, a, c
	bID, aID, cID := now[0].ID, now[1].ID, now[2].ID
	if err := s.MovePanel(ctx, id, aID, false, bID); !errors.Is(err, ErrOrderChanged) {
		t.Errorf("stale neighbour = %v, want ErrOrderChanged", err)
	}
	if err := s.MovePanel(ctx, id, cID, false, aID); !errors.Is(err, ErrOrderChanged) {
		t.Errorf("stale move past the end = %v, want ErrOrderChanged", err)
	}
	if got := panelTitles(t, s, id); got != "b,a,c" {
		t.Errorf("refused moves changed the order: %s", got)
	}
	if err := s.MovePanel(ctx, id, aID, false, cID); err != nil {
		t.Errorf("move with the right neighbour: %v", err)
	}
	if got := panelTitles(t, s, id); got != "b,c,a" {
		t.Errorf("checked move = %s, want b,c,a", got)
	}

	other := newDashboardWithPanels(t, s, "metrics", "x")
	if err := s.MovePanel(ctx, other, a, true, 0); !errors.Is(err, ErrPanelNotFound) {
		t.Errorf("panel of another dashboard = %v, want ErrPanelNotFound", err)
	}
}

func TestParseDashboardFile(t *testing.T) {
	valid := `{"pooml_dashboard": 1, "name": "n", "type": "metrics", "panels": [{"title": "t", "query": "SELECT 1 FROM metrics"}]}`
	f, err := ParseDashboardFile([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if f.Panels[0].Width != 1 {
		t.Errorf("missing width = %d, want default 1", f.Panels[0].Width)
	}
	// a query is a string or an array of lines
	lines := `{"pooml_dashboard": 1, "name": "n", "type": "metrics", "panels": [{"title": "t", "query": ["SELECT 1", "FROM metrics"]}]}`
	if f, err := ParseDashboardFile([]byte(lines)); err != nil || f.Panels[0].Query != "SELECT 1\nFROM metrics" {
		t.Errorf("query as lines = %q, %v", f.Panels[0].Query, err)
	}

	// a panel is a quick query or SQL: both, or neither, is refused by name
	for _, panel := range []string{`{"title": "t", "quick_query": "avg(x)", "query": "SELECT 1 FROM metrics"}`, `{"title": "t"}`, `{"title": "t", "query": []}`} {
		in := `{"pooml_dashboard": 1, "name": "n", "type": "metrics", "panels": [` + panel + `]}`
		if _, err := ParseDashboardFile([]byte(in)); err == nil || !strings.Contains(err.Error(), `panel 1 ("t")`) {
			t.Errorf("%s: %v", panel, err)
		}
	}

	for name, in := range map[string]string{
		"unknown field":   `{"pooml_dashboard": 1, "name": "n", "type": "metrics", "panels": [{"title": "t", "query": "q", "show-as": "bar"}]}`,
		"old field name":  `{"pooml_dashboard": 1, "name": "n", "type": "metrics", "panels": [{"title": "t", "query": "q", "dsl": "avg(x)"}]}`,
		"negative format": `{"pooml_dashboard": -1, "name": "n", "type": "metrics", "panels": []}`,
		"query a number":  `{"pooml_dashboard": 1, "name": "n", "type": "metrics", "panels": [{"title": "t", "query": 7}]}`,
		"query mixed":     `{"pooml_dashboard": 1, "name": "n", "type": "metrics", "panels": [{"title": "t", "query": ["a", 7]}]}`,
		"no format":       `{"name": "n", "type": "metrics", "panels": []}`,
		"newer format":    `{"pooml_dashboard": 2, "name": "n", "type": "metrics", "panels": []}`,
		"trailing":        valid + `{}`,
		"bad type":        `{"pooml_dashboard": 1, "name": "n", "type": "traces", "panels": []}`,
		"empty name":      `{"pooml_dashboard": 1, "name": " ", "type": "logs", "panels": []}`,
		"not json":        `name: n`,
		"too many panels": `{"pooml_dashboard": 1, "name": "n", "type": "metrics", "panels": [` + strings.Repeat(`{"title":"t","query":"q"},`, maxImportPanels) + `{"title":"t","query":"q"}]}`,
	} {
		if _, err := ParseDashboardFile([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestExportImportRoundTrip(t *testing.T) {
	pools := newTestPools(t)
	s := NewDashboardsService(pools.Meta)
	ctx := context.Background()
	id := newDashboardWithPanels(t, s, "logs", "first", "second", "third")
	panels, _ := s.ListPanels(ctx, id)
	p := panels[1]
	p.FTS, p.Op, p.ChartType, p.Width = "timeout", "or", "stream", 3
	p.Query = "SELECT * FROM logs\nWHERE level >= 4 AND message <> ''\nORDER BY timestamp DESC LIMIT 10"
	if err := s.UpdatePanel(ctx, p); err != nil {
		t.Fatal(err)
	}

	f, err := s.ExportDashboard(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WriteDashboardFile(&buf, f); err != nil {
		t.Fatal(err)
	}
	// multi-line SQL is an array of lines, unescaped; the vocabulary is the UI's
	for _, want := range []string{
		`"WHERE level >= 4 AND message <> ''",`, `"show_as": "stream"`, `"search": "timeout"`, `"search_mode": "or"`,
		`"exported_from": {`, `"query": "SELECT * FROM logs ORDER BY timestamp DESC LIMIT 10"`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("export missing %s:\n%s", want, buf.String())
		}
	}
	// "and" is the default and stays out; column names never leak
	for _, not := range []string{`"search_mode": "and"`, `"chart_type"`, `"fts"`, `"op"`, `"dsl"`, `"position"`} {
		if strings.Contains(buf.String(), not) {
			t.Errorf("export should not contain %s", not)
		}
	}

	// reorder by editing the file, then import as new
	parsed, err := ParseDashboardFile(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	parsed.Panels[0], parsed.Panels[2] = parsed.Panels[2], parsed.Panels[0]
	// its own name is taken by the dashboard it came from
	var taken *NameTakenError
	if _, err := s.ImportDashboard(ctx, parsed, 0); !errors.As(err, &taken) || taken.Name != "d" {
		t.Fatalf("import under a taken name = %v, want NameTakenError", err)
	}
	parsed.Name = "d reordered"
	newID, err := s.ImportDashboard(ctx, parsed, 0)
	if err != nil {
		t.Fatal(err)
	}
	if newID == id {
		t.Fatal("import as new reused the id")
	}
	// identity: the file matches its source, never a copy, never a lookalike
	src, _ := s.GetDashboard(ctx, id)
	fresh, _ := s.GetDashboard(ctx, newID)
	if !parsed.Matches(src) || parsed.Matches(fresh) {
		t.Errorf("Matches: source %v, new import %v", parsed.Matches(src), parsed.Matches(fresh))
	}
	lookalike := src
	lookalike.CreatedAt++ // same id on another instance, or reused after a delete
	retyped := src
	retyped.Type = "metrics"
	if parsed.Matches(lookalike) || parsed.Matches(retyped) || (DashboardFile{Type: "logs"}).Matches(src) {
		t.Error("Matches accepted a different dashboard")
	}
	if got := panelTitles(t, s, newID); got != "third,second,first" {
		t.Errorf("imported order = %s", got)
	}
	imported, _ := s.ListPanels(ctx, newID)
	if g := imported[1]; g.FTS != "timeout" || g.Op != "or" || g.Width != 3 || g.Query != p.Query {
		t.Errorf("panel fields lost in round trip: %+v", g)
	}

	// replace keeps the id, swaps name and panels
	parsed.Name = "renamed"
	parsed.Panels = parsed.Panels[:1]
	if got, err := s.ImportDashboard(ctx, parsed, id); err != nil || got != id {
		t.Fatalf("replace = %d, %v", got, err)
	}
	d, _ := s.GetDashboard(ctx, id)
	if d.Name != "renamed" || panelTitles(t, s, id) != "third" {
		t.Errorf("replace result: %q, panels %s", d.Name, panelTitles(t, s, id))
	}
	// a replace cannot take another dashboard's name, and then changes nothing
	parsed.Name = "D Reordered"
	if _, err := s.ImportDashboard(ctx, parsed, id); !errors.As(err, &taken) {
		t.Errorf("replace onto another's name = %v, want NameTakenError", err)
	}
	if d, _ := s.GetDashboard(ctx, id); d.Name != "renamed" || panelTitles(t, s, id) != "third" {
		t.Error("refused replace still changed the dashboard")
	}
	parsed.Name = "renamed"

	// a bad panel anywhere writes nothing, and the error names it
	before := panelTitles(t, s, id)
	parsed.Panels = append(parsed.Panels, PanelFile{Title: "evil", Query: "DELETE FROM logs", Width: 1})
	if _, err := s.ImportDashboard(ctx, parsed, id); err == nil || !strings.Contains(err.Error(), `panel 2 ("evil")`) {
		t.Errorf("bad panel error = %v", err)
	}
	if panelTitles(t, s, id) != before {
		t.Error("failed replace touched the dashboard")
	}
	var n int
	pools.Meta.QueryRow("SELECT COUNT(*) FROM dashboards").Scan(&n)
	if _, err := s.ImportDashboard(ctx, parsed, 0); err == nil {
		t.Error("bad panel imported as new")
	}
	var after int
	pools.Meta.QueryRow("SELECT COUNT(*) FROM dashboards").Scan(&after)
	if after != n {
		t.Error("failed import left a dashboard behind")
	}

	metricsID := newDashboardWithPanels(t, s, "metrics")
	parsed.Panels = parsed.Panels[:1]
	if _, err := s.ImportDashboard(ctx, parsed, metricsID); err == nil || !strings.Contains(err.Error(), "can't replace") {
		t.Errorf("type-mismatched replace = %v", err)
	}
	if _, err := s.ImportDashboard(ctx, parsed, 999999); err == nil {
		t.Error("replacing a missing dashboard succeeded")
	}
}

func TestImportRejectsCrossSignalFields(t *testing.T) {
	pools := newTestPools(t)
	s := NewDashboardsService(pools.Meta)
	ctx := context.Background()

	logs := DashboardFile{Format: 1, Name: "l", Type: "logs", Panels: []PanelFile{
		{Title: "t", Query: "SELECT * FROM logs LIMIT 1", Width: 1, QuickQuery: "avg(x)"},
	}}
	if _, err := s.ImportDashboard(ctx, logs, 0); err == nil {
		t.Error("logs panel with a quick query accepted")
	}
	logs.Panels[0] = PanelFile{Title: "t", Query: "SELECT * FROM logs LIMIT 1", Width: 1, Search: "boom", SearchMode: "xor"}
	if _, err := s.ImportDashboard(ctx, logs, 0); err == nil || !strings.Contains(err.Error(), "search_mode") {
		t.Errorf("bad search_mode = %v", err)
	}
	metrics := DashboardFile{Format: 1, Name: "m", Type: "metrics", Panels: []PanelFile{
		{Title: "t", Query: "SELECT COUNT(*) FROM metrics", Width: 1, Search: "boom"},
	}}
	if _, err := s.ImportDashboard(ctx, metrics, 0); err == nil {
		t.Error("metrics panel with search accepted")
	}
	// "auto" is the file's word for the stored empty chart type
	metrics.Panels[0] = PanelFile{Title: "t", Query: "SELECT COUNT(*) FROM metrics", Width: 1, ShowAs: "auto"}
	id, err := s.ImportDashboard(ctx, metrics, 0)
	if err != nil {
		t.Fatal(err)
	}
	if panels, _ := s.ListPanels(ctx, id); panels[0].ChartType != "" {
		t.Errorf("auto stored as %q", panels[0].ChartType)
	}
	if f, _ := s.ExportDashboard(ctx, id); f.Panels[0].ShowAs != "auto" {
		t.Errorf("auto exported as %q", f.Panels[0].ShowAs)
	}
	// signal isolation holds on the import path too
	metrics.Panels[0] = PanelFile{Title: "t", Query: "SELECT * FROM logs LIMIT 1", Width: 1}
	if _, err := s.ImportDashboard(ctx, metrics, 0); err == nil {
		t.Error("metrics dashboard imported a logs query")
	}
}

func TestQuickQueryPanelValidation(t *testing.T) {
	pools := newTestPools(t)
	s := NewDashboardsService(pools.Meta)
	ctx := context.Background()
	metricsID := newDashboardWithPanels(t, s, "metrics")
	logsID := newDashboardWithPanels(t, s, "logs")

	// no snapshot yet (nothing to pivot on): the quick query alone is enough
	if err := s.CreatePanel(ctx, Panel{DashboardID: metricsID, Title: "t", Width: 1, DSL: "avg(x) per 10m by service"}); err != nil {
		t.Errorf("quick query without a snapshot: %v", err)
	}
	if err := s.CreatePanel(ctx, Panel{DashboardID: metricsID, Title: "t", Width: 1, DSL: "averg(x)"}); err == nil {
		t.Error("unparseable quick query accepted")
	}
	if err := s.CreatePanel(ctx, Panel{DashboardID: metricsID, Title: "t", Width: 1}); err == nil {
		t.Error("panel with neither SQL nor quick query accepted")
	}
	// a snapshot, when present, still has to be valid metrics SQL
	if err := s.CreatePanel(ctx, Panel{DashboardID: metricsID, Title: "t", Width: 1, DSL: "avg(x)", Query: "SELECT * FROM logs"}); err == nil {
		t.Error("cross-signal snapshot accepted")
	}
	if err := s.CreatePanel(ctx, Panel{DashboardID: logsID, Title: "t", Width: 1, DSL: "avg(x)", Query: "SELECT * FROM logs LIMIT 1"}); err == nil {
		t.Error("logs panel with a quick query accepted")
	}

	// export: the quick query alone, never this instance's snapshot
	if err := s.CreatePanel(ctx, Panel{DashboardID: metricsID, Title: "snap", Width: 1, DSL: "avg(x)", Query: "SELECT AVG(value) FROM metrics"}); err != nil {
		t.Fatal(err)
	}
	f, err := s.ExportDashboard(ctx, metricsID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range f.Panels {
		if p.Query != "" || p.QuickQuery == "" {
			t.Errorf("exported quick-query panel %q: query %q", p.Title, p.Query)
		}
	}
}

// ImportDashboard enforces the name and type itself: its caller may have
// changed them after ParseDashboardFile (the import page's name field does).
func TestImportDashboardValidatesNameAndType(t *testing.T) {
	pools := newTestPools(t)
	s := NewDashboardsService(pools.Meta)
	ctx := context.Background()
	f := DashboardFile{Format: 1, Name: "ok", Type: "metrics", Panels: []PanelFile{{Title: "t", Query: "SELECT COUNT(*) FROM metrics", Width: 1}}}
	count := func() (n int) {
		pools.Meta.QueryRow("SELECT COUNT(*) FROM dashboards").Scan(&n)
		return n
	}
	var field *FieldError
	for label, name := range map[string]string{"over 100 bytes in under 100 characters": strings.Repeat("é", 51), "blank": "   "} {
		bad := f
		bad.Name = name
		if _, err := s.ImportDashboard(ctx, bad, 0); !errors.As(err, &field) || field.Key != "name" {
			t.Errorf("%s: %v, want a name FieldError", label, err)
		}
	}
	bad := f
	bad.Type = "traces"
	if _, err := s.ImportDashboard(ctx, bad, 0); !errors.As(err, &field) || field.Key != "type" {
		t.Errorf("bad type: %v, want a type FieldError", err)
	}
	if count() != 0 {
		t.Fatal("an invalid import wrote a dashboard")
	}
	// whatever gets stored can be exported and read back
	f.Name = "  " + strings.Repeat("é", 50) + "  "
	id, err := s.ImportDashboard(ctx, f, 0)
	if err != nil {
		t.Fatal(err)
	}
	exported, _ := s.ExportDashboard(ctx, id)
	var buf bytes.Buffer
	WriteDashboardFile(&buf, exported)
	if back, err := ParseDashboardFile(buf.Bytes()); err != nil || back.Name != strings.Repeat("é", 50) {
		t.Errorf("a stored dashboard's own export does not read back: %v", err)
	}
	// replace is held to the same rule
	f.Name = strings.Repeat("é", 51)
	if _, err := s.ImportDashboard(ctx, f, id); !errors.As(err, &field) {
		t.Errorf("replace with an over-long name: %v", err)
	}
}

func TestDuplicateDashboard(t *testing.T) {
	pools := newTestPools(t)
	s := NewDashboardsService(pools.Meta)
	ctx := context.Background()
	id := newDashboardWithPanels(t, s, "metrics", "a", "b")
	panels, _ := s.ListPanels(ctx, id)
	if err := s.MovePanel(ctx, id, panels[1].ID, true, 0); err != nil {
		t.Fatal(err)
	}

	copyID, err := s.DuplicateDashboard(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := s.GetDashboard(ctx, copyID)
	if d.Name != "d (copy)" || d.Type != "metrics" {
		t.Errorf("copy = %+v", d)
	}
	// names are unique, so a second copy gets the next free one
	second, err := s.DuplicateDashboard(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := s.GetDashboard(ctx, second); d.Name != "d (copy 2)" {
		t.Errorf("second copy = %q, want \"d (copy 2)\"", d.Name)
	}
	if got := panelTitles(t, s, copyID); got != "b,a" {
		t.Errorf("copy order = %s, want b,a", got)
	}

	long := strings.Repeat("é", 50) // 100 bytes
	if got := copyName(long, 1); len(got) > 100 || !strings.HasSuffix(got, " (copy)") || !strings.HasPrefix(got, "éé") {
		t.Errorf("copyName(long) = %q (%d bytes)", got, len(got))
	}
}

// An import error points into the file: the lines the UI selects for the user.
func TestLocateFileError(t *testing.T) {
	pools := newTestPools(t)
	s := NewDashboardsService(pools.Meta)

	const good = `{
  "pooml_dashboard": 1,
  "name": "Shop",
  "type": "metrics",
  "panels": [
    {
      "title": "first",
      "query": "SELECT COUNT(*) FROM metrics"
    },
    {
      "title": "second",
      "show_as": "line",
      "query": [
        "SELECT timestamp, value",
        "FROM metrics"
      ]
    }
  ]
}`
	edit := func(old, new string) string {
		t.Helper()
		if !strings.Contains(good, old) {
			t.Fatalf("fixture has no %q", old)
		}
		return strings.Replace(good, old, new, 1)
	}
	for name, tc := range map[string]struct {
		file     string
		from, to int
	}{
		"typo in a panel key":           {edit(`"show_as": "line"`, `"show-as": "line"`), 12, 12},
		"a panel key at the top level":  {edit(`"name": "Shop",`, "\"name\": \"Shop\",\n  \"query\": \"x\","), 4, 4},
		"syntax: missing comma":         {edit(`"title": "second",`, `"title": "second"`), 12, 12},
		"syntax: cut off":               {good[:strings.Index(good, `"second"`)], 11, 11},
		"wrong type for a value":        {edit(`"title": "first"`, `"title": 7`), 7, 7},
		"bad dashboard type":            {edit(`"type": "metrics"`, `"type": "traces"`), 4, 4},
		"bad name":                      {edit(`"name": "Shop"`, `"name": "  "`), 3, 3},
		"newer format":                  {edit(`"pooml_dashboard": 1`, `"pooml_dashboard": 9`), 2, 2},
		"second panel: bad SQL":         {edit(`"SELECT timestamp, value"`, `"DROP TABLE metrics"`), 10, 17},
		"second panel: bad show_as":     {edit(`"show_as": "line"`, `"show_as": "pie"`), 10, 17},
		"first panel: both fields":      {edit(`"title": "first",`, `"title": "first", "quick_query": "avg(x)",`), 6, 9},
		"first panel: one-line, no SQL": {edit("{\n      \"title\": \"first\",\n      \"query\": \"SELECT COUNT(*) FROM metrics\"\n    }", `{"title": "first"}`), 6, 6},
		"no location: not a dashboard":  {`{"name": "x"}`, 0, 0},
		"not an object at all":          {`[]`, 1, 1},
		"no location: empty object":     {`{}`, 0, 0},
	} {
		f, err := ParseDashboardFile([]byte(tc.file))
		if err == nil {
			_, err = s.ImportDashboard(context.Background(), f, 0)
		}
		if err == nil {
			t.Errorf("%s: imported fine, fixture is wrong", name)
			continue
		}
		if from, to := LocateFileError([]byte(tc.file), err); from != tc.from || to != tc.to {
			t.Errorf("%s: lines %d-%d, want %d-%d (%v)", name, from, to, tc.from, tc.to, err)
		}
	}
	// the fixture itself is valid, so every failure above is the edit
	if f, err := ParseDashboardFile([]byte(good)); err != nil {
		t.Fatal(err)
	} else if _, err := s.ImportDashboard(context.Background(), f, 0); err != nil {
		t.Fatal(err)
	}
}

// Names are unique ignoring ASCII case, enforced by the index, not by callers.
func TestDashboardNamesAreUnique(t *testing.T) {
	pools := newTestPools(t)
	s := NewDashboardsService(pools.Meta)
	ctx := context.Background()
	errorsID, err := s.CreateDashboard(ctx, "Errors", "logs", "")
	if err != nil {
		t.Fatal(err)
	}
	var taken *NameTakenError
	for _, name := range []string{"Errors", "errors", "  ERRORS "} {
		// across types too: the name alone tells dashboards apart
		if _, err := s.CreateDashboard(ctx, name, "metrics", ""); !errors.As(err, &taken) {
			t.Errorf("create %q = %v, want NameTakenError", name, err)
		}
	}
	if taken == nil || taken.Error() != `a dashboard named "  ERRORS " already exists` && taken.Error() != `a dashboard named "ERRORS" already exists` {
		t.Errorf("message: %v", taken)
	}
	shopID, err := s.CreateDashboard(ctx, "Shop", "metrics", "old description")
	if err != nil {
		t.Fatal(err)
	}

	// rename: onto a free name, onto its own name in another case, never onto another's
	if err := s.UpdateDashboard(ctx, shopID, " Shop overview ", " what the shop does "); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.GetDashboard(ctx, shopID); d.Name != "Shop overview" || d.Description != "what the shop does" || d.Type != "metrics" {
		t.Errorf("after rename: %+v", d)
	}
	if err := s.UpdateDashboard(ctx, shopID, "SHOP OVERVIEW", ""); err != nil {
		t.Errorf("re-casing its own name refused: %v", err)
	}
	if err := s.UpdateDashboard(ctx, shopID, "errors", ""); !errors.As(err, &taken) {
		t.Errorf("rename onto another's name = %v, want NameTakenError", err)
	}
	if d, _ := s.GetDashboard(ctx, shopID); d.Name != "SHOP OVERVIEW" {
		t.Errorf("refused rename changed the name to %q", d.Name)
	}
	if err := s.UpdateDashboard(ctx, shopID, "  ", ""); err == nil {
		t.Error("empty name accepted")
	}
	if err := s.UpdateDashboard(ctx, 999999, "ghost", ""); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("rename of a missing dashboard = %v, want sql.ErrNoRows", err)
	}

	// lookup and suggestions follow the same case rule as the index
	if d, err := s.DashboardByName(ctx, "eRRors"); err != nil || d.ID != errorsID {
		t.Errorf("DashboardByName = %+v, %v", d, err)
	}
	if _, err := s.DashboardByName(ctx, "nobody"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("free name lookup = %v", err)
	}
	for want, given := range map[string]string{"Errors (2)": "errors", "Fresh": "Fresh"} {
		if got, _ := s.FreeDashboardName(ctx, given); !strings.EqualFold(got, want) {
			t.Errorf("FreeDashboardName(%q) = %q, want %q", given, got, want)
		}
	}
	if _, err := s.CreateDashboard(ctx, "Errors (2)", "logs", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.FreeDashboardName(ctx, "Errors"); got != "Errors (3)" {
		t.Errorf("next free name = %q, want Errors (3)", got)
	}
	long := strings.Repeat("é", 50) // exactly the 100-byte cap
	if _, err := s.CreateDashboard(ctx, long, "logs", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.FreeDashboardName(ctx, long); len(got) > 100 || !strings.HasSuffix(got, " (2)") {
		t.Errorf("suggestion for a full-length name: %q (%d bytes)", got, len(got))
	}
}
