package services

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/n0rdy/pooml/query"
)

func TestWebhookRenderJSON(t *testing.T) {
	m := webhookMessage{
		Kind:  "firing",
		Alert: `5xx "spike"`,
		Title: "🔥 5xx",
		// hostile log content: breaks out of a JSON string, and names a placeholder
		Message: "line one\n\"},{\"injected\":true} {{link}} \\",
		Link:    "https://pooml.example.com/war-room?from=1&to=2",
		Res: &query.Result{
			Columns: []string{"service", "cnt", "ratio", "note"},
			Rows:    [][]any{{"api", int64(42), math.Inf(1), nil}},
		},
	}
	body, ctype, err := renderWebhookBody(DefaultWebhookBody, m, 1766000000000)
	if err != nil {
		t.Fatal(err)
	}
	if ctype != "application/json" {
		t.Errorf("content type = %q", ctype)
	}
	var got struct {
		Kind, Alert, Title, Message, Link string
		SentAt                            int64 `json:"sent_at"`
		RowCount                          int   `json:"row_count"`
		Rows                              []map[string]any
		Injected                          *bool
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("default body is not JSON: %v\n%s", err, body)
	}
	if got.Message != m.Message {
		t.Errorf("message did not survive the round trip (or {{link}} inside it was expanded): %q", got.Message)
	}
	if got.Injected != nil {
		t.Error("log content injected a field")
	}
	if got.Alert != m.Alert || got.Link != m.Link || got.Kind != "firing" || got.SentAt != 1766000000000 || got.RowCount != 1 {
		t.Errorf("fields = %+v", got)
	}
	if len(got.Rows) != 1 || got.Rows[0]["service"] != "api" || got.Rows[0]["cnt"] != float64(42) {
		t.Errorf("rows = %v", got.Rows)
	}
	// Inf has no JSON form: it must degrade to text, not fail the delivery
	if got.Rows[0]["ratio"] != "+Inf" {
		t.Errorf("Inf cell = %v", got.Rows[0]["ratio"])
	}
	if !strings.Contains(body, `{"service":"api","cnt":42,`) {
		t.Errorf("columns not in query order: %s", body)
	}
}

func TestWebhookRenderText(t *testing.T) {
	m := webhookMessage{Title: `say "hi"`, Message: "a\nb", Link: ""}
	body, ctype, err := renderWebhookBody("{{title}}\n{{ message }}\n{{link}}", m, 1)
	if err != nil {
		t.Fatal(err)
	}
	if ctype != "text/plain; charset=utf-8" {
		t.Errorf("content type = %q", ctype)
	}
	if body != "say \"hi\"\na\nb\n" {
		t.Errorf("text body = %q", body)
	}

	if _, _, err := renderWebhookBody(`{"text": "{{titel}}"}`, m, 1); err == nil || !strings.Contains(err.Error(), "{{titel}}") {
		t.Errorf("unknown placeholder err = %v", err)
	}
}

func TestWebhookRowsAreBounded(t *testing.T) {
	res := &query.Result{Columns: []string{"message"}}
	for range 20 {
		res.Rows = append(res.Rows, []any{strings.Repeat("é", 5000)})
	}
	var rows []map[string]string
	if err := json.Unmarshal([]byte(webhookRows(res)), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != notifyMaxRows {
		t.Errorf("rows = %d, want %d", len(rows), notifyMaxRows)
	}
	if n := len(rows[0]["message"]); n > webhookMaxCell+len("…") {
		t.Errorf("cell is %d bytes", n)
	}
	if webhookRows(nil) != "[]" {
		t.Errorf("no result = %q", webhookRows(nil))
	}
}

func TestValidateWebhookBody(t *testing.T) {
	valid := []string{
		DefaultWebhookBody,
		`{"text": "{{ title }} at {{sent_at}}", "n": {{row_count}}, "rows": {{rows}}}`,
		"{{title}}: {{message}}",
		"plain text, no placeholders",
	}
	// the list Settings shows and the set the renderer knows are the same
	for _, p := range WebhookPlaceholders {
		valid = append(valid, "{{"+p.Name+"}}")
	}
	if _, _, err := renderWebhookBody("{{nope}}", webhookSample, 1); err == nil || strings.Count(err.Error(), "{{") != len(WebhookPlaceholders)+1 {
		t.Errorf("the refusal should list every placeholder: %v", err)
	}
	for _, body := range valid {
		if err := ValidateWebhookBody(body); err != nil {
			t.Errorf("refused %q: %v", body, err)
		}
	}

	refused := map[string]string{
		`{"text": {{title}}}`:      "valid JSON",     // text placeholder outside quotes
		`{"text": "{{rows}}"}`:     "valid JSON",     // JSON placeholder inside quotes
		`[pooml] {{title}}`:        "For plain text", // text that opens like JSON is told the way out
		`{"text": "{{Title}}"}`:    "{{Title}}",      // names are exact
		`{"text": "{{}}"}`:         "placeholder",    // empty name
		strings.Repeat("x", 20000): "larger",
	}
	for body, want := range refused {
		if err := ValidateWebhookBody(body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.40q: err = %v, want it to mention %q", body, err, want)
		}
	}
}

func TestSaveWebhook(t *testing.T) {
	n, settings := newNotifyFixture(t)
	ctx := context.Background()
	get := func(key string) string {
		t.Helper()
		v, err := settings.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	refused := func(in WebhookInput, want string) {
		t.Helper()
		if err := n.SaveWebhook(ctx, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: err = %v, want it to mention %q", in, err, want)
		}
	}
	saved := func(in WebhookInput) {
		t.Helper()
		if err := n.SaveWebhook(ctx, in); err != nil {
			t.Fatalf("%+v: %v", in, err)
		}
	}
	const hook = "https://example.com/hook/s3cret"

	refused(WebhookInput{}, "enter the URL")
	for _, bad := range []string{"ftp://example.com/x", "not a url", "https://"} {
		refused(WebhookInput{URL: bad}, "valid http(s) URL")
	}
	refused(WebhookInput{URL: hook, HeaderValue: "Bearer abc"}, "header name is missing")
	refused(WebhookInput{URL: hook, HeaderName: "Authorization"}, "header value is missing")
	refused(WebhookInput{URL: hook, HeaderName: "X-A", HeaderValue: "b\nX-C: d"}, "line breaks")
	for _, bad := range []string{"Authorization: Bearer", "two words", "X-Ünï"} {
		refused(WebhookInput{URL: hook, HeaderName: bad, HeaderValue: "v"}, "plain HTTP header name")
	}
	if settings.IsSet(ctx, SettingWebhookURL) {
		t.Fatal("a refused save stored the URL")
	}

	// browsers send CRLF; the untouched default is stored as "use the default"
	crlfDefault := strings.ReplaceAll(DefaultWebhookBody, "\n", "\r\n")
	saved(WebhookInput{URL: hook, HeaderName: " Authorization ", HeaderValue: " Bearer abc ", Body: crlfDefault})
	if get(SettingWebhookURL) != hook || get(SettingWebhookHeaderName) != "Authorization" || get(SettingWebhookHeaderValue) != "Bearer abc" {
		t.Error("URL or header not stored")
	}
	if settings.IsSet(ctx, SettingWebhookBody) {
		t.Error("the default body was stored as a custom one")
	}
	// only the secrets are ciphertext: the name is shown, so it is stored plain
	for key, secret := range map[string]string{SettingWebhookURL: "s3cret", SettingWebhookHeaderValue: "Bearer abc"} {
		var stored string
		if err := settings.metaDB.QueryRow("SELECT value FROM settings WHERE key = ?", key).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(stored, secret) {
			t.Errorf("%s stored in plaintext", key)
		}
	}
	st := n.WebhookState(ctx)
	if !st.Configured || st.Host != "example.com" || st.HeaderName != "Authorization" || !st.HeaderValueSet || st.Body != DefaultWebhookBody {
		t.Errorf("state = %+v", st)
	}

	// the form comes back with the name filled in and the value blank: that
	// keeps the value, also under a new name; a refused body changes nothing
	refused(WebhookInput{HeaderName: "Authorization", Body: `{"text": {{title}}}`}, "valid JSON")
	saved(WebhookInput{HeaderName: "X-Auth", Body: "{{title}}\r\n{{message}}"})
	if get(SettingWebhookHeaderName) != "X-Auth" || get(SettingWebhookHeaderValue) != "Bearer abc" || get(SettingWebhookBody) != "{{title}}\n{{message}}" {
		t.Errorf("name = %q, value = %q, body = %q", get(SettingWebhookHeaderName), get(SettingWebhookHeaderValue), get(SettingWebhookBody))
	}

	// a saved value never follows the webhook to another host, but survives a
	// change of path on the same one
	refused(WebhookInput{URL: "https://other.example.com/hook", HeaderName: "X-Auth"}, "different host")
	refused(WebhookInput{URL: "http://example.com/hook", HeaderName: "X-Auth"}, "different host")
	if get(SettingWebhookURL) != hook {
		t.Error("a refused save replaced the URL")
	}
	saved(WebhookInput{URL: "https://EXAMPLE.com/hook/v2", HeaderName: "X-Auth"})
	if get(SettingWebhookURL) != "https://EXAMPLE.com/hook/v2" || get(SettingWebhookHeaderValue) != "Bearer abc" {
		t.Error("same host, new path: the value should be kept")
	}
	saved(WebhookInput{URL: "https://other.example.com/hook", HeaderName: "X-Auth", HeaderValue: "Bearer other"})
	if get(SettingWebhookHeaderValue) != "Bearer other" {
		t.Error("a value typed for the new host was not stored")
	}

	// an empty name removes the header, and a blank body is the default again
	saved(WebhookInput{})
	st = n.WebhookState(ctx)
	if st.HeaderName != "" || st.HeaderValueSet || st.Body != DefaultWebhookBody || st.Host != "other.example.com" {
		t.Errorf("state after clearing the header = %+v", st)
	}
}

func TestWebhookSend(t *testing.T) {
	n, _ := newNotifyFixture(t)
	n.PublicURL = "https://pooml.example.com"
	ctx := context.Background()

	var gotMethod, gotAuth, gotType, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotAuth, gotType = r.Method, r.Header.Get("X-Api-Key"), r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	a := Alert{Name: "High errors", Query: "SELECT * FROM logs WHERE level >= 4", Target: `{"type":"webhook","war_room":true}`}
	res := &query.Result{Columns: []string{"service", "message"}, Rows: [][]any{{"payment-svc", `he said "boom"`}}}

	if err := n.SendAlert(ctx, a, res); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("unconfigured err = %v", err)
	}
	if err := n.SaveWebhook(ctx, WebhookInput{URL: srv.URL + "/hook/s3cret-token", HeaderName: "X-Api-Key", HeaderValue: "k123"}); err != nil {
		t.Fatal(err)
	}

	if err := n.SendAlert(ctx, a, res); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotAuth != "k123" || gotType != "application/json" {
		t.Errorf("method = %q, header = %q, content type = %q", gotMethod, gotAuth, gotType)
	}
	var payload struct {
		Kind, Alert, Title, Message, Link string
		Rows                              []map[string]any
	}
	if err := json.Unmarshal([]byte(gotBody), &payload); err != nil {
		t.Fatalf("body is not JSON: %v\n%s", err, gotBody)
	}
	if payload.Kind != "firing" || payload.Alert != "High errors" || !strings.Contains(payload.Message, `he said "boom"`) {
		t.Errorf("payload = %+v", payload)
	}
	if !strings.HasPrefix(payload.Link, "https://pooml.example.com/war-room?") || !strings.Contains(payload.Link, "q=SELECT") {
		t.Errorf("link = %q", payload.Link)
	}
	if len(payload.Rows) != 1 || payload.Rows[0]["service"] != "payment-svc" {
		t.Errorf("rows = %v", payload.Rows)
	}

	// without the War Room toggle the link is still there: it must not be
	// empty for some alerts and set for others
	plain := a
	plain.Target = `{"type":"webhook"}`
	if err := n.SendAlert(ctx, plain, res); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(gotBody), &payload)
	if payload.Link != "https://pooml.example.com/alerts" {
		t.Errorf("link without the War Room toggle = %q", payload.Link)
	}

	// an alert whose SQL makes the link too long keeps the time window only
	long := a
	long.Query = "SELECT * FROM logs WHERE message LIKE '" + strings.Repeat("x", 600) + "'"
	if err := n.SendAlert(ctx, long, res); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(gotBody), &payload)
	if strings.Contains(payload.Link, "q=") || !strings.Contains(payload.Link, "from=") {
		t.Errorf("over-long link = %q", payload.Link)
	}

	// a blind alert goes through the same body
	if err := n.SendAlertFailure(ctx, a, "no such column: nope", 1766000000000); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(gotBody), &payload)
	if payload.Kind != "blind" || !strings.Contains(payload.Title, "flying blind") || !strings.Contains(payload.Message, "no such column") ||
		len(payload.Rows) != 0 || payload.Link != "https://pooml.example.com/alerts" {
		t.Errorf("blind payload = %+v", payload)
	}

	// a custom text body is sent as plain text
	if err := n.SaveWebhook(ctx, WebhookInput{HeaderName: "X-Api-Key", Body: "{{title}}\n{{message}}"}); err != nil {
		t.Fatal(err)
	}
	if err := n.TestWebhook(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotType, "text/plain") || gotBody != "pooml test\nDon't panic - this is only a test." {
		t.Errorf("text send: content type = %q, body = %q", gotType, gotBody)
	}
}

// What a receiver answers must not reach an alert's stored error: error pages
// echo the request path, and the path can be the URL's secret.
func TestWebhookErrorsDoNotLeakTheURL(t *testing.T) {
	n, _ := newNotifyFixture(t)
	ctx := context.Background()
	a := Alert{Name: "x", Target: `{"type":"webhook"}`}
	res := &query.Result{}

	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Cannot POST "+r.URL.Path, http.StatusNotFound)
	}))
	defer echo.Close()
	if err := n.SaveWebhook(ctx, WebhookInput{URL: echo.URL + "/hook/s3cret-token"}); err != nil {
		t.Fatal(err)
	}
	err := n.SendAlert(ctx, a, res)
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("404 err = %v", err)
	}
	if strings.Contains(err.Error(), "s3cret-token") {
		t.Errorf("alert error leaks the URL: %v", err)
	}
	// the Settings test is the one place the answer is shown
	if err := n.TestWebhook(ctx); err == nil || !strings.Contains(err.Error(), "Cannot POST") {
		t.Errorf("test err = %v", err)
	}

	// a redirect is not a delivery (production client, no override)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirect.Close()
	if err := n.SaveWebhook(ctx, WebhookInput{URL: redirect.URL + "/hook/s3cret-token"}); err != nil {
		t.Fatal(err)
	}
	if err := n.SendAlert(ctx, a, res); err == nil {
		t.Fatal("3xx treated as success - lost notification counted as delivered")
	}

	// nothing listening: the transport error names the URL unless redacted
	redirect.Close()
	err = n.SendAlert(ctx, a, res)
	if err == nil || strings.Contains(err.Error(), "s3cret-token") || strings.Contains(err.Error(), "/hook") {
		t.Errorf("transport err = %v", err)
	}
}

// mockReceiver is the other end of a webhook: it records what arrives and can
// be told to refuse it.
type mockReceiver struct {
	*httptest.Server
	mu     sync.Mutex
	status int
	got    []mockRequest
}

type mockRequest struct {
	Method, Path, ContentType, Token, Body string
}

func newMockReceiver(t *testing.T) *mockReceiver {
	m := &mockReceiver{status: http.StatusOK}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.got = append(m.got, mockRequest{r.Method, r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("X-Token"), string(b)})
		w.WriteHeader(m.status)
		_, _ = io.WriteString(w, "receiver says: "+r.URL.Path)
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *mockReceiver) answerWith(status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status = status
}

// take returns what arrived since the last call.
func (m *mockReceiver) take() []mockRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	got := m.got
	m.got = nil
	return got
}

// The whole path with nothing faked but the receiver: a stored alert, the real
// evaluator, the real notifier, HTTP to the mock.
func TestWebhookThroughEvaluator(t *testing.T) {
	pools := newTestPools(t)
	enc, _ := NewEncryptionService("test-encryption-key-0123456789012345", pools.Meta)
	settings := NewSettingsService(pools.Meta, enc)
	notifier := NewNotificationService(settings)
	notifier.PublicURL = "https://pooml.example.com"
	store := NewAlertsService(pools.Meta)
	ev := NewEvaluator(store, pools.LogsRead, notifier)
	ctx := context.Background()

	receiver := newMockReceiver(t)
	if err := notifier.SaveWebhook(ctx, WebhookInput{URL: receiver.URL + "/hook/s3cret-path", HeaderName: "X-Token", HeaderValue: "abc"}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli()
	if _, err := pools.LogsWrite.Exec(
		`INSERT INTO logs (timestamp, ingested_at, level, service, host, message, raw) VALUES (?, ?, 4, 'payment-svc', 'h', ?, ?)`,
		now, now, `card "declined" {{link}}`, `card "declined" {{link}}`); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, Alert{
		Name: "payment errors", Query: "SELECT service, message FROM logs WHERE level >= 4",
		CheckIntervalMs: MinCheckIntervalMs, CooldownMs: 0,
		Target: `{"type":"webhook","war_room":true}`, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	// check makes the alert due, runs one evaluation and returns the row
	check := func() Alert {
		t.Helper()
		if _, err := pools.Meta.Exec("UPDATE alerts SET last_checked_at = last_checked_at - ?", MinCheckIntervalMs+1000); err != nil {
			t.Fatal(err)
		}
		ev.tick(ctx)
		ev.wg.Wait()
		alerts, err := store.List(ctx)
		if err != nil || len(alerts) != 1 {
			t.Fatalf("list: %v (%d alerts)", err, len(alerts))
		}
		return alerts[0]
	}
	type payload struct {
		Kind, Alert, Title, Message, Link string
		RowCount                          int `json:"row_count"`
		Rows                              []map[string]any
	}
	one := func() (mockRequest, payload) {
		t.Helper()
		got := receiver.take()
		if len(got) != 1 {
			t.Fatalf("receiver got %d requests, want 1", len(got))
		}
		var p payload
		if got[0].ContentType == "application/json" {
			if err := json.Unmarshal([]byte(got[0].Body), &p); err != nil {
				t.Fatalf("body is not JSON: %v\n%s", err, got[0].Body)
			}
		}
		return got[0], p
	}

	// firing: the row arrives intact, quotes and placeholder look-alike included
	a := check()
	req, p := one()
	if req.Method != http.MethodPost || req.Path != "/hook/s3cret-path" || req.Token != "abc" || req.ContentType != "application/json" {
		t.Errorf("request = %+v", req)
	}
	if p.Kind != "firing" || p.Alert != "payment errors" || p.Title != "🔥 payment errors" || p.RowCount != 1 {
		t.Errorf("firing payload = %+v", p)
	}
	if len(p.Rows) != 1 || p.Rows[0]["service"] != "payment-svc" || p.Rows[0]["message"] != `card "declined" {{link}}` {
		t.Errorf("rows = %v", p.Rows)
	}
	if !strings.Contains(p.Message, `card "declined" {{link}}`) || !strings.HasPrefix(p.Link, "https://pooml.example.com/war-room?") {
		t.Errorf("message = %q, link = %q", p.Message, p.Link)
	}
	if !a.CurrentlyFiring || !a.LastFiredAt.Valid || a.LastError.Valid {
		t.Errorf("state after delivery: firing=%v fired=%v err=%v", a.CurrentlyFiring, a.LastFiredAt.Valid, a.LastError)
	}
	firedAt := a.LastFiredAt.Int64

	// the receiver refuses: the alert says so without the URL or the answer,
	// and does not count as fired, so the next check tries again
	receiver.answerWith(http.StatusInternalServerError)
	a = check()
	receiver.take()
	if !a.LastError.Valid || !strings.Contains(a.LastError.String, "HTTP 500") {
		t.Fatalf("last_error = %v", a.LastError)
	}
	if strings.Contains(a.LastError.String, "s3cret-path") || strings.Contains(a.LastError.String, "receiver says") {
		t.Errorf("stored error leaks the URL or the receiver's answer: %s", a.LastError.String)
	}
	if a.LastFiredAt.Int64 != firedAt {
		t.Error("last_fired_at advanced despite the refusal")
	}
	receiver.answerWith(http.StatusNoContent)
	a = check()
	if _, p = one(); p.Kind != "firing" {
		t.Errorf("retry payload = %+v", p)
	}
	if a.LastError.Valid || a.LastFiredAt.Int64 == firedAt {
		t.Errorf("state after the retry: err=%v", a.LastError)
	}

	// a custom text body goes out as plain text
	if err := notifier.SaveWebhook(ctx, WebhookInput{HeaderName: "X-Token", Body: "{{title}}\n{{message}}"}); err != nil {
		t.Fatal(err)
	}
	check()
	req, _ = one()
	if !strings.HasPrefix(req.ContentType, "text/plain") || req.Token != "abc" ||
		req.Body != "🔥 payment errors\n1 matching row(s)\nservice=payment-svc message=card \"declined\" {{link}}" {
		t.Errorf("text request = %+v", req)
	}
	if err := notifier.SaveWebhook(ctx, WebhookInput{HeaderName: "X-Token"}); err != nil {
		t.Fatal(err)
	}

	// the query stops validating: the same webhook says the alert is blind
	if _, err := pools.Meta.Exec("UPDATE alerts SET query = ?", invalidQuery); err != nil {
		t.Fatal(err)
	}
	check()
	_, p = one()
	if p.Kind != "blind" || !strings.Contains(p.Title, "flying blind") || p.RowCount != 0 || len(p.Rows) != 0 ||
		p.Link != "https://pooml.example.com/alerts" {
		t.Errorf("blind payload = %+v", p)
	}
}
