package ui_test

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// The rail rides on every full page, with the services already in it: a
// lazy fetch blinked on each navigation.
func TestShellRail(t *testing.T) {
	cl := newClient(t)
	if _, login := cl.get("/login"); strings.Contains(login, `id="rail"`) {
		t.Error("the login page has no business showing the rail")
	}
	cl.login(testSecret, cl.csrfToken())
	seedLogs(cl, 6) // before the first authed page: the list is cached for a few seconds

	for _, path := range []string{"/", "/logs", "/metrics-explorer", "/dashboards", "/alerts", "/settings", "/war-room"} {
		status, body := cl.get(path)
		if status != http.StatusOK {
			t.Fatalf("%s: %d", path, status)
		}
		for _, want := range []string{`id="rail"`, `data-rail-toggle`, `href="/dashboards"`, "errors, 24h", "auth-svc", "payment-svc"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: shell missing %q", path, want)
			}
		}
		if strings.Contains(body, "/rail/services") {
			t.Errorf("%s: the services list is fetched after load again", path)
		}
	}
	// auth-svc has the seeded errors: it leads, with its count
	_, body := cl.get("/logs")
	rail := body[strings.Index(body, "errors, 24h"):]
	if a, p := strings.Index(rail, "auth-svc"), strings.Index(rail, "payment-svc"); a < 0 || p < 0 || a > p {
		t.Errorf("erroring service should come first in the rail")
	}
	// two targets per row: the name is the service's logs, the count its errors
	if !regexp.MustCompile(`<a href="/logs\?q=[^"]*auth-svc[^"]*level[^"]*" class="rail-link rail-count"`).MatchString(rail) {
		t.Error("the error count should link to that service's errors")
	}
	if !regexp.MustCompile(`<a href="/logs\?q=[^"]*payment-svc[^"]*" class="rail-link font-mono`).MatchString(rail) {
		t.Error("the service name should link to its logs")
	}
	// a fragment carries no shell
	resp := cl.getWith("/logs", map[string]string{"HX-Request": "true"})
	if frag := readBody(t, resp); strings.Contains(frag, `id="rail"`) {
		t.Error("a results fragment rendered the shell")
	}
}

// The Logs page opens on a query that already ran, so it opens folded. A
// query that failed keeps the editor up: that is where it gets fixed.
func TestLogsOpenFolded(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	seedLogs(cl, 4)

	_, body := cl.get("/logs")
	if !strings.Contains(body, `class="sql-summary on"`) || !strings.Contains(body, "hidden sm:flex flex-col gap-2 folded") {
		t.Error("the default query should open folded")
	}
	if !strings.Contains(body, "<code>SELECT * FROM logs ORDER BY timestamp DESC LIMIT 100</code>") {
		t.Error("the folded line should show the query that ran")
	}
	_, body = cl.get("/logs?q=" + url.QueryEscape("SELEC nope"))
	if strings.Contains(body, `class="sql-summary on"`) || strings.Contains(body, "flex-col gap-2 folded") {
		t.Error("a failed query must open with the editor up")
	}
}

// Running the explorer's own opening query must show what the page opened
// with. It used to open as a table and turn into a bar chart on Run.
func TestExplorerRunMatchesLoad(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	now := time.Now().UnixMilli()
	if _, err := cl.pools.Metrics.Exec(`INSERT INTO metrics(timestamp, name, type, value, service, host, labels) VALUES
		(?, 'queue_depth', 1, 7, 'shop', 'h1', NULL), (?, 'queue_depth', 1, 9, 'billing', 'h1', NULL)`, now-60000, now-30000); err != nil {
		t.Fatal(err)
	}
	_, landing := cl.get("/metrics-explorer")
	q := regexp.MustCompile(`(?s)<textarea name="q"[^>]*>(.*?)</textarea>`).FindStringSubmatch(landing)
	if q == nil {
		t.Fatal("no query on the landing page")
	}
	query := strings.NewReplacer("&gt;", ">", "&lt;", "<", "&amp;", "&", "&#39;", "'", "&#34;", `"`).Replace(q[1])
	_, rerun := cl.get("/metrics-explorer?view=auto&q=" + url.QueryEscape(query))
	for name, page := range map[string]string{"landing": landing, "run unchanged": rerun} {
		if strings.Contains(page, "data-chart=") || !strings.Contains(page, "queue_depth") || !strings.Contains(page, "<table") {
			t.Errorf("%s: want the metric listing as a table, no chart", name)
		}
		if !strings.Contains(page, `class="sql-summary any on"`) {
			t.Errorf("%s: the explorer should open folded", name)
		}
	}
	// Run executes the editor's SQL: its own columns, not the catalog's
	if !strings.Contains(rerun, "<th>points</th>") || strings.Contains(landing, "<th>points</th>") {
		t.Error("run unchanged should show the query's result, the bare page the catalog")
	}
	// asking for a chart explicitly is still honoured
	if _, bar := cl.get("/metrics-explorer?view=bar&q=" + url.QueryEscape(query)); !strings.Contains(bar, "data-chart=") {
		t.Error("an explicit bar view of the opening query should chart")
	}
}

// The rail list is refreshed by one request while the others take what is
// cached: run with -race, this is the check that they do not trip each other.
func TestRailConcurrentPages(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	seedLogs(cl, 6)
	var wg sync.WaitGroup
	codes := make([]int, 12)
	for i := range codes {
		wg.Go(func() {
			resp, err := cl.c.Get(cl.srv.URL + "/alerts")
			if err != nil {
				return
			}
			resp.Body.Close()
			codes[i] = resp.StatusCode
		})
	}
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("request %d: status %d", i, code)
		}
	}
	if _, body := cl.get("/alerts"); !strings.Contains(body, "auth-svc") {
		t.Error("the rail lost its services after concurrent loads")
	}
}

// A detail's meta line says what the row above it does not, and always
// says when the line was ingested.
func TestLogDetailMeta(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	seedLogs(cl, 2)
	var id string
	if err := cl.pools.LogsRead.QueryRow("SELECT id FROM logs ORDER BY id LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	hx := map[string]string{"HX-Request": "true"}
	meta := func(body string) string {
		end := strings.Index(body, "js-close-detail")
		if end < 0 {
			end = len(body)
		}
		return body[:end]
	}
	row := meta(readBody(t, cl.getWith("/logs/"+id, hx)))
	for _, want := range []string{">host<", ">ingested<", ">id<"} {
		if !strings.Contains(row, want) {
			t.Errorf("row detail missing %s", want)
		}
	}
	for _, not := range []string{">event<", ">service<"} { // the row itself shows these
		if strings.Contains(row, not) {
			t.Errorf("row detail repeats %s", not)
		}
	}
	block := meta(readBody(t, cl.getWith("/logs/"+id+"?frag=block", hx)))
	if !strings.Contains(block, ">service<") || !strings.Contains(block, ">ingested<") {
		t.Error("a stream row does not show the service, so its detail must")
	}
	_, page := cl.get("/logs/" + id)
	for _, want := range []string{">event<", ">service<", ">host<", ">ingested<", ">id<"} {
		if !strings.Contains(page, want) {
			t.Errorf("standalone log page missing %s", want)
		}
	}
}

// Dashboards are tiles that say Open, and a dashboard's header carries its
// kind and description on one line under the name.
func TestDashboardsListAndHeader(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	_, body := cl.get("/dashboards")
	token := csrfRe.FindStringSubmatch(body)[1]
	resp := cl.postForm("/dashboards", url.Values{"csrf_token": {token}, "name": {"Shop overview"}, "type": {"logs"}, "description": {"what the shop is doing"}})
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusSeeOther || loc == "" {
		t.Fatalf("create dashboard: %d", resp.StatusCode)
	}
	_, list := cl.get("/dashboards")
	for _, want := range []string{`class="dash-tile`, `href="` + loc + `"`, "Shop overview", "Logs dashboard. what the shop is doing", "Open"} {
		if !strings.Contains(list, want) {
			t.Errorf("dashboards list missing %q", want)
		}
	}
	_, page := cl.get(loc)
	if !strings.Contains(page, "Logs dashboard. what the shop is doing") || !strings.Contains(page, `<h1 class="text-title`) {
		t.Error("dashboard header should be the name plus one line of kind and description")
	}
}
