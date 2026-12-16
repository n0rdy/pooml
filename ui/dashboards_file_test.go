package ui_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/n0rdy/pooml/services"
)

// postMultipart submits like the import form: fields plus an optional file.
func (cl *client) postMultipart(path string, fields map[string]string, file string) (*http.Response, string) {
	cl.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	if file != "" {
		fw, _ := mw.CreateFormFile("file", "dash.json")
		fw.Write([]byte(file))
	}
	mw.Close()
	req, _ := http.NewRequest(http.MethodPost, cl.srv.URL+path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", cl.srv.URL)
	resp, err := cl.c.Do(req)
	if err != nil {
		cl.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func (cl *client) panelTitles(dashboardID string) string {
	cl.t.Helper()
	rows, err := cl.pools.Meta.Query("SELECT title FROM dashboard_panels WHERE dashboard_id = ? ORDER BY position, id", dashboardID)
	if err != nil {
		cl.t.Fatal(err)
	}
	defer rows.Close()
	var titles []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		titles = append(titles, s)
	}
	return strings.Join(titles, ",")
}

func newMetricsDashboard(t *testing.T, cl *client, token, name string, titles ...string) string {
	t.Helper()
	resp := cl.postForm("/dashboards", url.Values{"csrf_token": {token}, "name": {name}, "type": {"metrics"}})
	loc := resp.Header.Get("Location")
	for _, title := range titles {
		if r := cl.postForm(loc+"/panels", url.Values{
			"csrf_token": {token}, "title": {title}, "width": {"1"},
			"query": {"SELECT COUNT(*) FROM metrics WHERE value < 100"},
		}); r.StatusCode != http.StatusSeeOther {
			t.Fatalf("add panel %q = %d", title, r.StatusCode)
		}
	}
	return loc
}

func TestDashboardExport(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	_, body := cl.get("/dashboards")
	token := csrfRe.FindStringSubmatch(body)[1]
	loc := newMetricsDashboard(t, cl, token, "Ödön's shop", "one", "two")

	_, page := cl.get(loc)
	for _, want := range []string{loc + "/export", loc + "/duplicate", "js-move-earlier", "js-move-later"} {
		if !strings.Contains(page, want) {
			t.Errorf("dashboard page missing %q", want)
		}
	}

	resp, err := cl.c.Get(cl.srv.URL + loc + "/export")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export = %d", resp.StatusCode)
	}
	// header bytes must stay ASCII (browsers decode them as Latin-1)
	if cd := resp.Header.Get("Content-Disposition"); cd != `attachment; filename="pooml-dashboard-d-n-s-shop.json"` {
		t.Errorf("Content-Disposition = %q", cd)
	}
	if !strings.Contains(string(raw), "value < 100") {
		t.Errorf("export escapes SQL: %s", raw)
	}
	var f services.DashboardFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if f.Format != 1 || f.Name != "Ödön's shop" || f.Type != "metrics" || len(f.Panels) != 2 || f.Panels[0].Title != "one" ||
		f.ExportedFrom == nil || f.ExportedFrom.CreatedAt == 0 {
		t.Errorf("export content = %+v", f)
	}

	if status, _ := cl.get("/dashboards/999/export"); status != http.StatusNotFound {
		t.Errorf("missing dashboard export = %d", status)
	}
	req, _ := http.NewRequest(http.MethodGet, cl.srv.URL+loc+"/export", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if resp, _ := cl.c.Do(req); resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site export = %d, want 403", resp.StatusCode)
	}
}

func TestDashboardImportFlow(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	_, body := cl.get("/dashboards")
	token := csrfRe.FindStringSubmatch(body)[1]
	// the list page links to import, and keeps Create as its one form
	if !strings.Contains(body, `href="/dashboards/import"`) || strings.Contains(body, `id="import-form"`) {
		t.Fatal("list page should link to the import page, not embed the form")
	}
	if status, page := cl.get("/dashboards/import"); status != http.StatusOK || !strings.Contains(page, `id="import-form"`) {
		t.Fatalf("import page = %d", status)
	}
	loc := newMetricsDashboard(t, cl, token, "shop", "one", "two", "three")
	id := strings.TrimPrefix(loc, "/dashboards/")
	_, exported := cl.get(loc + "/export")
	imp := func(file string, fields map[string]string) (*http.Response, string) {
		t.Helper()
		f := map[string]string{"csrf_token": token}
		for k, v := range fields {
			f[k] = v
		}
		resp, page := cl.postMultipart("/dashboards/import", f, file)
		return resp, html.UnescapeString(page)
	}
	name := func(dashboardLoc string) (n string) {
		cl.pools.Meta.QueryRow("SELECT name FROM dashboards WHERE id = ?", strings.TrimPrefix(dashboardLoc, "/dashboards/")).Scan(&n)
		return n
	}

	// file edited externally: reordered, renamed
	var f services.DashboardFile
	json.Unmarshal([]byte(exported), &f)
	f.Name = "shop v2"
	f.Panels[0], f.Panels[2] = f.Panels[2], f.Panels[0]
	edited, _ := json.Marshal(f)

	// exported from a dashboard still here: nothing happens until the user chooses
	resp, page := imp(string(edited), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("choice step = %d: %.300s", resp.StatusCode, page)
	}
	for _, want := range []string{"This file was exported from", ">shop</a>", `value="replace"`, `value="new"`, "3 panels", `name="name" value="shop v2"`, loc + "/export"} {
		if !strings.Contains(page, want) {
			t.Errorf("choice page missing %q", want)
		}
	}
	// one filled button: Replace. Keeping both is the bordered alternative.
	if strings.Contains(page, `class="btn btn-primary`) {
		t.Error("the replace choice should have no second filled button")
	}
	if cl.panelTitles(id) != "one,two,three" {
		t.Fatal("choice step already changed the dashboard")
	}

	// replace: same id, file's name and order
	resp, _ = imp("", map[string]string{"mode": "replace", "json": string(edited)})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != loc {
		t.Fatalf("replace = %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if got := cl.panelTitles(id); got != "three,two,one" || name(loc) != "shop v2" {
		t.Errorf("replaced: order %s, name %q", got, name(loc))
	}

	// a replace whose file was renamed onto ANOTHER dashboard's name is a 400
	// on the import page, pointing at the file's name line (that is the fix)
	other := cl.postForm("/dashboards", url.Values{"csrf_token": {token}, "name": {"taken elsewhere"}, "type": {"metrics"}}).Header.Get("Location")
	f.Name = "Taken Elsewhere"
	renamed, _ := json.MarshalIndent(f, "", "  ")
	nameLine := 1 + strings.Count(string(renamed[:strings.Index(string(renamed), `"name"`)]), "\n")
	resp, page = imp("", map[string]string{"mode": "replace", "json": string(renamed)})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(page, fmt.Sprintf(`a dashboard named "Taken Elsewhere" already exists (line %d)`, nameLine)) ||
		!strings.Contains(page, fmt.Sprintf(`data-err-from="%d"`, nameLine)) || !strings.Contains(page, `id="import-json"`) {
		t.Errorf("replace onto a taken name = %d, want 400 on the import page with the name line (%d) marked", resp.StatusCode, nameLine)
	}
	if got := cl.panelTitles(id); got != "three,two,one" || name(loc) != "shop v2" || name(other) != "taken elsewhere" {
		t.Errorf("a refused replace changed something: %s / %q", got, name(loc))
	}
	f.Name = "shop v2"

	// keep both: the original export goes in as a new dashboard. "shop" is
	// free again now, so it keeps its own name
	resp, _ = imp("", map[string]string{"mode": "new", "json": exported})
	newLoc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusSeeOther || newLoc == loc || !dashboardURLRe.MatchString(newLoc) || name(newLoc) != "shop" {
		t.Fatalf("import as new = %d -> %q (%q)", resp.StatusCode, newLoc, name(newLoc))
	}
	if got := cl.panelTitles(strings.TrimPrefix(newLoc, "/dashboards/")); got != "one,two,three" {
		t.Errorf("new import order = %s", got)
	}

	// names are unique: the same file again has to pick another, a free one
	// is suggested, and a taken one comes back with the reason beside the field
	resp, page = imp(exported, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, `name="name" value="shop (2)"`) {
		t.Fatalf("second import of the same file = %d, want a suggested free name", resp.StatusCode)
	}
	// an explicit value both ways: a bare aria-invalid tells a screen reader nothing
	if !strings.Contains(page, `aria-invalid="false"`) {
		t.Error("a name field with no error should say aria-invalid=\"false\"")
	}
	resp, page = imp("", map[string]string{"mode": "new", "name": "SHOP", "json": exported})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(page, `a dashboard named "SHOP" already exists. Pick another.`) || !strings.Contains(page, `aria-invalid="true"`) {
		t.Errorf("taken name = %d: want the reason beside the field", resp.StatusCode)
	}
	resp, _ = imp("", map[string]string{"mode": "new", "name": "shop (2)", "json": exported})
	if resp.StatusCode != http.StatusSeeOther || name(resp.Header.Get("Location")) != "shop (2)" {
		t.Errorf("import under the suggested name = %d", resp.StatusCode)
	}

	// another instance's file: its id is unknown here, its name is free
	source := *f.ExportedFrom
	f.ExportedFrom.ID, f.Name = 424242, "from elsewhere"
	foreign, _ := json.Marshal(f)
	if resp, _ := imp(string(foreign), nil); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("foreign file = %d, want a straight import", resp.StatusCode)
	}

	// the id collides but it is another dashboard (other instance, or the id
	// was reused after a delete): no replace offer, and a forged one refuses
	f.ExportedFrom, f.Name = &services.DashboardSource{ID: source.ID, CreatedAt: source.CreatedAt - 1}, "lookalike"
	lookalike, _ := json.Marshal(f)
	resp, _ = imp(string(lookalike), nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") == loc {
		t.Errorf("colliding id = %d -> %q, want a new dashboard", resp.StatusCode, resp.Header.Get("Location"))
	}
	f.Name = "lookalike 2"
	lookalike, _ = json.Marshal(f)
	if resp, _ := imp("", map[string]string{"mode": "replace", "json": string(lookalike)}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("forged replace of a lookalike = %d, want 400", resp.StatusCode)
	}
	if got := cl.panelTitles(id); got != "three,two,one" {
		t.Errorf("lookalike import touched the dashboard: %s", got)
	}
	if resp, _ := imp("", map[string]string{"mode": "sideways", "json": string(lookalike)}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown mode = %d, want 400", resp.StatusCode)
	}

	// a hand-written file whose name is taken (in any case): there is nothing
	// to replace, so the only way in is another name
	f.ExportedFrom, f.Name = nil, "Shop V2"
	clash, _ := json.Marshal(f)
	before := cl.panelTitles(id)
	resp, page = imp(string(clash), nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(page, `value="replace"`) {
		t.Fatalf("name clash = %d, replace offered: %v", resp.StatusCode, strings.Contains(page, `value="replace"`))
	}
	for _, want := range []string{">shop v2</a>", "names are unique", `name="name" value="Shop V2 (2)"`, `class="btn btn-primary btn-sm">Import<`} {
		if !strings.Contains(page, want) {
			t.Errorf("name-clash page missing %q", want)
		}
	}
	// a forged replace by name alone is refused: only the source can be replaced
	if resp, _ := imp("", map[string]string{"mode": "replace", "json": string(clash)}); resp.StatusCode != http.StatusBadRequest || cl.panelTitles(id) != before {
		t.Errorf("replace by name alone = %d, want 400 and no change", resp.StatusCode)
	}
	if resp, _ := imp("", map[string]string{"mode": "new", "name": "Shop third", "json": string(clash)}); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("import under a chosen name = %d", resp.StatusCode)
	}

	// a name typed on the choice page is held to the same rules as any other:
	// 51 accented letters pass the field's maxlength but are over 100 bytes
	tooLong := strings.Repeat("é", 51)
	dashboardsBefore := 0
	cl.pools.Meta.QueryRow("SELECT COUNT(*) FROM dashboards").Scan(&dashboardsBefore)
	resp, page = imp("", map[string]string{"mode": "new", "name": tooLong, "json": string(clash)})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(page, "name must be 1-100 characters. Pick another.") || !strings.Contains(page, `name="name" value="`+tooLong+`"`) {
		t.Errorf("over-long typed name = %d, want it refused beside the field with the input kept", resp.StatusCode)
	}
	if strings.Contains(page, `id="import-json"`) {
		t.Error("a bad typed name is not a problem in the file: it should not land on the import page")
	}
	dashboardsAfter := 0
	cl.pools.Meta.QueryRow("SELECT COUNT(*) FROM dashboards").Scan(&dashboardsAfter)
	if dashboardsAfter != dashboardsBefore {
		t.Error("an over-long name was stored")
	}

	// pasted text works without a file; a plain urlencoded post too
	f.Name = "pasted"
	pasted, _ := json.Marshal(f)
	if resp := cl.postForm("/dashboards/import", url.Values{"csrf_token": {token}, "json": {string(pasted)}}); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("pasted import = %d", resp.StatusCode)
	}

	// a file retyped by hand is not the same dashboard any more
	retyped := fmt.Sprintf(`{"pooml_dashboard": 1, "exported_from": {"id": %d, "created_at": %d}, "name": "l", "type": "logs", "panels": []}`, source.ID, source.CreatedAt)
	if resp, _ := imp("", map[string]string{"mode": "replace", "json": retyped}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("retyped replace = %d, want 400", resp.StatusCode)
	}

	// errors render on the import page, naming the panel, right above the
	// payload, which is back in the box ready to fix
	bad := `{"pooml_dashboard": 1, "name": "b", "type": "metrics", "panels": [{"title": "ok", "query": "SELECT 1 FROM metrics"}, {"title": "evil", "query": "DROP TABLE metrics"}]}`
	resp, page = imp(bad, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(page, `panel 2 ("evil")`) {
		t.Errorf("bad import = %d: %.300s", resp.StatusCode, page)
	}
	alertAt, boxAt := strings.Index(page, `role="alert" class="alert alert-error`), strings.Index(page, `id="import-json"`)
	if alertAt < 0 || boxAt < alertAt || boxAt-alertAt > 600 || !strings.Contains(page, `"query": "DROP TABLE metrics"`) {
		t.Errorf("error should sit right above the refilled box (alert at %d, box at %d)", alertAt, boxAt)
	}
	if resp, page := imp("", nil); resp.StatusCode != http.StatusBadRequest || !strings.Contains(page, "paste its JSON") {
		t.Errorf("empty import = %d", resp.StatusCode)
	}
}

// Names are unique, so create refuses a taken one and rename is how a
// dashboard gets another.
func TestDashboardCreateAndRename(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	_, body := cl.get("/dashboards")
	token := csrfRe.FindStringSubmatch(body)[1]
	shop := newMetricsDashboard(t, cl, token, "Shop", "one")
	errorsLoc := cl.postForm("/dashboards", url.Values{"csrf_token": {token}, "name": {"Errors"}, "type": {"logs"}}).Header.Get("Location")

	// create under a taken name: refused, with what was typed still in the form
	resp, page := cl.postMultipart("/dashboards", map[string]string{"csrf_token": token, "name": "shop", "type": "logs", "description": "second try"}, "")
	page = html.UnescapeString(page)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(page, `a dashboard named "shop" already exists`) {
		t.Fatalf("duplicate create = %d", resp.StatusCode)
	}
	if !strings.Contains(page, `name="name" value="shop"`) || !strings.Contains(page, `value="second try"`) || !strings.Contains(page, `value="logs" aria-label="logs" checked`) {
		t.Error("refused create lost what was typed")
	}

	// the header offers Rename; the form arrives as a fragment
	_, page = cl.get(shop)
	if !strings.Contains(page, `hx-get="`+shop+`/rename"`) || !strings.Contains(page, `id="dashboard-header"`) {
		t.Fatal("dashboard header has no rename")
	}
	status, frag := cl.get(shop + "/rename")
	if status != http.StatusOK || !strings.Contains(frag, `action="`+shop+`/rename"`) || !strings.Contains(frag, `name="name" value="Shop"`) || strings.Contains(frag, "<html") {
		t.Fatalf("rename form = %d", status)
	}

	resp = cl.postForm(shop+"/rename", url.Values{"csrf_token": {token}, "name": {"  Shop overview "}, "description": {"what sells"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != shop {
		t.Fatalf("rename = %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, page = cl.get(shop)
	if !strings.Contains(page, "<title>Shop overview · pooml</title>") || !strings.Contains(page, "what sells") {
		t.Error("rename not shown on the page")
	}
	// its panels are untouched
	if got := cl.panelTitles(strings.TrimPrefix(shop, "/dashboards/")); got != "one" {
		t.Errorf("rename touched panels: %s", got)
	}

	// onto another dashboard's name: refused, form kept open with the reason
	req, _ := http.NewRequest(http.MethodPost, cl.srv.URL+shop+"/rename", strings.NewReader(url.Values{"csrf_token": {token}, "name": {"ERRORS"}, "description": {"typed"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", cl.srv.URL)
	r, err := cl.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(r.Body)
	r.Body.Close()
	page = html.UnescapeString(string(raw))
	if r.StatusCode != http.StatusBadRequest || !strings.Contains(page, `a dashboard named "ERRORS" already exists`) || !strings.Contains(page, `name="name" value="ERRORS"`) || !strings.Contains(page, `value="typed"`) || !strings.Contains(page, `aria-invalid="true"`) {
		t.Errorf("rename onto a taken name = %d", r.StatusCode)
	}
	if _, page = cl.get(shop); !strings.Contains(page, "<title>Shop overview · pooml</title>") {
		t.Error("refused rename changed the name")
	}
	if status, _ := cl.get("/dashboards/999/rename"); status != http.StatusNotFound {
		t.Errorf("rename form of a missing dashboard = %d", status)
	}
	_ = errorsLoc
}

func TestDashboardImportQuickQuery(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	_, body := cl.get("/dashboards")
	token := csrfRe.FindStringSubmatch(body)[1]

	n := 0
	importOne := func(panel string) (status int, loc, page string) {
		t.Helper()
		n++ // names are unique
		file := fmt.Sprintf(`{"pooml_dashboard": 1, "name": "m%d", "type": "metrics", "panels": [%s]}`, n, panel)
		resp, page := cl.postMultipart("/dashboards/import", map[string]string{"csrf_token": token}, file)
		return resp.StatusCode, resp.Header.Get("Location"), page
	}
	stored := func(loc string) (q, dsl string) {
		t.Helper()
		if err := cl.pools.Meta.QueryRow("SELECT query, COALESCE(dsl, '') FROM dashboard_panels WHERE dashboard_id = ?",
			strings.TrimPrefix(loc, "/dashboards/")).Scan(&q, &dsl); err != nil {
			t.Fatal(err)
		}
		return q, dsl
	}
	byService := `{"title": "p", "quick_query": "avg(queue_depth) per 10m last 1h by service"}`

	// a template on a fresh instance: no data to pivot on yet, imports anyway
	// and waits (this used to need the source instance's SQL as a stand-in)
	status, loc, page := importOne(byService)
	if status != http.StatusSeeOther {
		t.Fatalf("no-data import = %d: %.300s", status, page)
	}
	if q, dsl := stored(loc); q != "" || dsl != "avg(queue_depth) per 10m last 1h by service" {
		t.Errorf("no-data import stored query %q, dsl %q", q, dsl)
	}
	if _, frag := cl.get(loc + "/panels/1"); !strings.Contains(frag, "No rows right now") {
		t.Errorf("waiting panel should be empty, not an error: %.200s", frag)
	}

	// a panel is a quick query or SQL, never both: an edit to the wrong one
	// must not be silently ignored
	status, _, page = importOne(`{"title": "p", "quick_query": "avg(queue_depth)", "query": "SELECT 1 FROM metrics"}`)
	if status != http.StatusBadRequest || !strings.Contains(page, "has both quick_query and query") {
		t.Errorf("both = %d", status)
	}
	if status, _, _ := importOne(`{"title": "p"}`); status != http.StatusBadRequest {
		t.Errorf("neither = %d, want 400", status)
	}
	if status, _, _ := importOne(`{"title": "p", "quick_query": "averg(queue_depth)"}`); status != http.StatusBadRequest {
		t.Errorf("broken quick query = %d, want 400", status)
	}

	// with data, the stored snapshot is THIS instance's compile
	seedMetrics(cl)
	_, loc, _ = importOne(byService)
	if q, _ := stored(loc); !strings.Contains(q, "service = 'shop'") {
		t.Errorf("snapshot not compiled here: %q", q)
	}

	// export carries the quick query alone, and that file imports back
	_, exported := cl.get(loc + "/export")
	if strings.Contains(exported, `"query"`) || !strings.Contains(exported, `"quick_query": "avg(queue_depth) per 10m last 1h by service"`) {
		t.Errorf("quick-query panel export:\n%s", exported)
	}
	resp, _ := cl.postMultipart("/dashboards/import", map[string]string{"csrf_token": token, "mode": "new", "name": "re-imported", "json": exported}, "")
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("re-import of an export = %d", resp.StatusCode)
	}
}

var panelChartRe = regexp.MustCompile(`(?s)<script[^>]*id="chart-data-p\d+"[^>]*>(.*?)</script>`)

// Quick-query panels compile when they render, like the explorer and the War
// Room: the stored SQL is a snapshot nothing runs.
func TestQuickQueryPanelCompilesAtRender(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	_, body := cl.get("/dashboards")
	token := csrfRe.FindStringSubmatch(body)[1]
	resp := cl.postForm("/dashboards", url.Values{"csrf_token": {token}, "name": {"m"}, "type": {"metrics"}})
	loc := resp.Header.Get("Location")

	seed := func(metric, service string) {
		t.Helper()
		if _, err := cl.pools.Metrics.Exec(`INSERT INTO metrics(timestamp, name, type, value, service, host) VALUES (?, ?, 1, 7, ?, 'h1')`,
			time.Now().UnixMilli()-1000, metric, service); err != nil {
			t.Fatal(err)
		}
	}
	chart := func(frag string) (buckets int, series []string) {
		t.Helper()
		m := panelChartRe.FindStringSubmatch(frag)
		if m == nil {
			t.Fatalf("no chart in fragment: %.300s", frag)
		}
		var payload struct {
			LabelsMs []int64 `json:"labelsMs"`
			Datasets []struct {
				Label string `json:"label"`
			} `json:"datasets"`
		}
		if err := json.Unmarshal([]byte(m[1]), &payload); err != nil {
			t.Fatal(err)
		}
		for _, d := range payload.Datasets {
			series = append(series, d.Label)
		}
		return len(payload.LabelsMs), series
	}
	addPanel := func(title, dsl string) int {
		return cl.postForm(loc+"/panels", url.Values{
			"csrf_token": {token}, "title": {title}, "width": {"1"}, "chart_type": {""}, "dsl": {dsl},
		}).StatusCode
	}
	const dsl = "avg(queue_depth) per 10m last 1h by service"

	seed("queue_depth", "shop")
	if s := addPanel("depth", dsl); s != http.StatusSeeOther {
		t.Fatalf("add panel = %d", s)
	}
	_, frag := cl.get(loc + "/panels/1")
	// the whole requested window (1h of 10m buckets), as in the explorer
	if buckets, series := chart(frag); buckets != 7 || strings.Join(series, ",") != "shop" {
		t.Fatalf("first render: %d buckets, series %v (want 7, [shop])", buckets, series)
	}

	// a service that shows up later appears without re-saving the panel
	seed("queue_depth", "billing")
	_, frag = cl.get(loc + "/panels/1")
	if _, series := chart(frag); strings.Join(series, ",") != "billing,shop" {
		t.Errorf("new service not picked up: %v", series)
	}

	// the stored SQL is never what runs
	if _, err := cl.pools.Meta.Exec("UPDATE dashboard_panels SET query = 'SELECT 424242 AS poisoned FROM metrics LIMIT 1' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	_, frag = cl.get(loc + "/panels/1")
	if strings.Contains(frag, "424242") || strings.Contains(frag, "poisoned") {
		t.Error("panel ran its stored snapshot instead of the quick query")
	}
	// ...nor what the edit form or the card shows
	_, edit := cl.get(loc + "/panels/1?edit=1")
	if strings.Contains(edit, "poisoned") || !strings.Contains(html.UnescapeString(edit), "service = 'billing'") {
		t.Error("edit form should mirror today's compile")
	}
	_, card := cl.get(loc + "/panels/1?card=1")
	if !strings.Contains(card, `title="`+dsl+`"`) {
		t.Error("card tooltip should show the quick query")
	}

	// nothing to pivot on yet: the panel saves and waits, then comes alive
	if s := addPanel("later", "avg(arriving_soon) per 10m last 1h by service"); s != http.StatusSeeOther {
		t.Fatalf("no-data quick query = %d, want it to save", s)
	}
	if _, frag = cl.get(loc + "/panels/2"); !strings.Contains(frag, "No rows right now") {
		t.Errorf("waiting panel: %.200s", frag)
	}
	seed("arriving_soon", "shop")
	_, frag = cl.get(loc + "/panels/2")
	if _, series := chart(frag); strings.Join(series, ",") != "shop" {
		t.Errorf("panel did not come alive: %v", series)
	}

	// a quick query that no longer parses says so, in the panel
	if _, err := cl.pools.Meta.Exec("UPDATE dashboard_panels SET dsl = 'averg(queue_depth)' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	if _, frag = cl.get(loc + "/panels/2"); !strings.Contains(frag, "quick query:") {
		t.Errorf("broken stored quick query: %.200s", frag)
	}
}

func TestPanelMoveAndDuplicate(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	_, body := cl.get("/dashboards")
	token := csrfRe.FindStringSubmatch(body)[1]
	loc := newMetricsDashboard(t, cl, token, "shop", "one", "two", "three")
	id := strings.TrimPrefix(loc, "/dashboards/")
	var third string
	cl.pools.Meta.QueryRow("SELECT id FROM dashboard_panels WHERE title = 'three'").Scan(&third)

	move := func(pid, dir string) int {
		resp := cl.postForm(loc+"/panels/"+pid+"/move", url.Values{"csrf_token": {token}, "dir": {dir}})
		return resp.StatusCode
	}
	if s := move(third, "earlier"); s != http.StatusNoContent {
		t.Fatalf("move = %d", s)
	}
	if got := cl.panelTitles(id); got != "one,three,two" {
		t.Errorf("after move = %s", got)
	}
	// the page renders in the stored order
	_, page := cl.get(loc)
	if strings.Index(page, ">three<") > strings.Index(page, ">two<") {
		t.Error("page ignores stored order")
	}
	if s := move(third, "sideways"); s != http.StatusBadRequest {
		t.Errorf("bad dir = %d", s)
	}
	// the page says which neighbour it shows. A stale one (another tab moved
	// things) is a 409, which the page answers by reloading, and nothing moves
	var one, two string
	cl.pools.Meta.QueryRow("SELECT id FROM dashboard_panels WHERE title = 'one'").Scan(&one)
	cl.pools.Meta.QueryRow("SELECT id FROM dashboard_panels WHERE title = 'two'").Scan(&two)
	moveNextTo := func(pid, dir, neighbour string) int {
		return cl.postForm(loc+"/panels/"+pid+"/move", url.Values{"csrf_token": {token}, "dir": {dir}, "neighbour": {neighbour}}).StatusCode
	}
	if s := moveNextTo(one, "later", two); s != http.StatusConflict { // stored: one, three, two
		t.Errorf("stale neighbour = %d, want 409", s)
	}
	if got := cl.panelTitles(id); got != "one,three,two" {
		t.Errorf("a refused move changed the order: %s", got)
	}
	if s := moveNextTo(one, "later", third); s != http.StatusNoContent || cl.panelTitles(id) != "three,one,two" {
		t.Errorf("move with the right neighbour = %d, order %s", s, cl.panelTitles(id))
	}
	if s := moveNextTo(one, "earlier", third); s != http.StatusNoContent { // back, for the checks below
		t.Fatalf("move back = %d", s)
	}
	if s := moveNextTo(one, "later", "abc"); s != http.StatusBadRequest {
		t.Errorf("garbage neighbour = %d, want 400", s)
	}
	if s := move("99999", "earlier"); s != http.StatusNotFound {
		t.Errorf("unknown panel = %d", s)
	}

	resp := cl.postForm(loc+"/duplicate", url.Values{"csrf_token": {token}})
	copyLoc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusSeeOther || copyLoc == loc {
		t.Fatalf("duplicate = %d -> %q", resp.StatusCode, copyLoc)
	}
	if got := cl.panelTitles(strings.TrimPrefix(copyLoc, "/dashboards/")); got != "one,three,two" {
		t.Errorf("copy order = %s", got)
	}
	_, page = cl.get(copyLoc)
	if !strings.Contains(page, "shop (copy)") {
		t.Error("copy not named")
	}
}

// The body cap answers for itself, before CSRF: it used to trip inside
// nosurf's token read and come back as a fake CSRF failure (a redirect that
// dropped a logged-in user on Home with no message).
func TestOversizedBodyRefused(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	_, body := cl.get("/dashboards")
	token := csrfRe.FindStringSubmatch(body)[1]
	const limit = 1 << 20

	// a valid import padded with whitespace to n bytes of JSON
	multipartBody := func(n int) (*bytes.Buffer, string) {
		doc := `{"pooml_dashboard": 1, "name": "big", "type": "metrics", "panels": []}`
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		mw.WriteField("csrf_token", token)
		mw.WriteField("json", doc+strings.Repeat(" ", n-len(doc)))
		mw.Close()
		return &buf, mw.FormDataContentType()
	}
	post := func(path string, body io.Reader, contentType string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, cl.srv.URL+path, body)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Origin", cl.srv.URL)
		resp, err := cl.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp
	}
	dashboards := func() (n int) {
		cl.pools.Meta.QueryRow("SELECT COUNT(*) FROM dashboards").Scan(&n)
		return n
	}

	// just under the cap: an ordinary import
	buf, ct := multipartBody(limit - 4096)
	if resp := post("/dashboards/import", buf, ct); resp.StatusCode != http.StatusSeeOther || !dashboardURLRe.MatchString(resp.Header.Get("Location")) {
		t.Fatalf("under the cap = %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	before := dashboards()

	// declared over the cap: 413 with a reason, still behind the security headers
	buf, ct = multipartBody(2 * limit)
	resp := post("/dashboards/import", buf, ct)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("declared oversize = %d, want 413", resp.StatusCode)
	}
	if resp.Header.Get("Content-Security-Policy") == "" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Error("413 lost the security headers")
	}

	// NOT declaring the size (chunked) is no way around the cap: the read-time
	// limit still trips, the token is never read, the request fails closed
	buf, ct = multipartBody(2 * limit)
	resp = post("/dashboards/import", struct{ io.Reader }{buf}, ct)
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login") {
		t.Errorf("undeclared oversize = %d -> %q, want the CSRF-failure redirect", resp.StatusCode, resp.Header.Get("Location"))
	}
	if dashboards() != before {
		t.Error("an oversized import was applied")
	}

	// an oversized login attempt is refused outright, never evaluated
	anon := newClient(t)
	form := url.Values{"csrf_token": {anon.csrfToken()}, "secret": {testSecret}, "pad": {strings.Repeat("x", 2*limit)}}
	resp = func() *http.Response {
		req, _ := http.NewRequest(http.MethodPost, anon.srv.URL+"/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", anon.srv.URL)
		r, err := anon.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r
	}()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized login = %d, want 413", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "PoomlSession" {
			t.Error("oversized login was evaluated and issued a session")
		}
	}

	// the import form carries its own limit, below the server's
	if _, page := cl.get("/dashboards/import"); !strings.Contains(page, `data-max-bytes="1040384"`) {
		t.Error("import form has no client-side size limit")
	}
}

// A failed import comes back with its payload in the paste box and the lines
// the error is about marked for the page to select.
func TestImportErrorPointsAtLines(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	_, body := cl.get("/dashboards")
	token := csrfRe.FindStringSubmatch(body)[1]

	const typo = `{
  "pooml_dashboard": 1,
  "name": "Typo",
  "type": "metrics",
  "panels": [
    { "title": "Queue depth", "show-as": "line", "quick_query": "avg(queue_depth) per 10m" }
  ]
}`
	check := func(name, file string, wantMsg, wantFrom, wantTo string) {
		t.Helper()
		resp, page := cl.postMultipart("/dashboards/import", map[string]string{"csrf_token": token}, file)
		page = html.UnescapeString(page)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: status %d", name, resp.StatusCode)
		}
		if !strings.Contains(page, wantMsg) {
			t.Errorf("%s: message missing %q", name, wantMsg)
		}
		if !strings.Contains(page, `data-err-from="`+wantFrom+`"`) || !strings.Contains(page, `data-err-to="`+wantTo+`"`) {
			t.Errorf("%s: want lines %s-%s marked", name, wantFrom, wantTo)
		}
	}
	check("typo", typo, `unknown field "show-as" (line 6)`, "6", "6")
	// a BOM and blank lines before the JSON must not shift the numbers: the
	// paste box shows the trimmed text
	check("BOM and leading blank lines", "\xef\xbb\xbf\n\n"+typo+"\n", `(line 6)`, "6", "6")
	check("a whole panel", strings.Replace(typo, `"show-as": "line", `, `"query": "SELECT 1 FROM metrics", `, 1), `(line 6)`, "6", "6")
	multi := strings.Replace(typo, `{ "title": "Queue depth", "show-as": "line", "quick_query": "avg(queue_depth) per 10m" }`,
		"{\n      \"title\": \"Queue depth\",\n      \"query\": \"DROP TABLE metrics\"\n    }", 1)
	check("a panel over several lines", multi, `(lines 6 to 9)`, "6", "9")

	// nothing to point at: no line in the message, nothing marked
	resp, page := cl.postMultipart("/dashboards/import", map[string]string{"csrf_token": token}, `{}`)
	if resp.StatusCode != http.StatusBadRequest || strings.Contains(page, "(line") || !strings.Contains(page, `data-err-from="0"`) {
		t.Errorf("unlocated error should mark nothing: %d", resp.StatusCode)
	}
}
