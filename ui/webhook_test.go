package ui_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestWebhookChannel(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())

	var gotBody, gotHeader string
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody, gotHeader = string(b), r.Header.Get("X-Token")
	}))
	defer receiver.Close()
	hookURL := receiver.URL + "/hook/s3cret-path"

	_, page := cl.get("/settings")
	token := csrfRe.FindStringSubmatch(page)[1]
	if !strings.Contains(page, `id="webhook-section"`) || !strings.Contains(page, "&#34;kind&#34;: &#34;{{kind}}&#34;") {
		t.Fatal("webhook section should open with the default body")
	}
	// the URL is read while it is typed: only the header's value is masked
	if !strings.Contains(page, `<input type="url" name="url"`) || !strings.Contains(page, `<input type="text" name="header_name"`) ||
		!strings.Contains(page, `<input type="password" name="header_value"`) {
		t.Error("webhook fields: want a readable URL and header name, a masked header value")
	}

	// a refused save answers with the status line alone, aimed at its own
	// slot: the form in the browser keeps everything that was typed
	req, _ := http.NewRequest(http.MethodPost, cl.srv.URL+"/settings/webhook", strings.NewReader(url.Values{
		"url":          {hookURL},
		"header_name":  {"X-Token"},
		"header_value": {"abc"},
		"body":         {`{"text": {{title}}}`},
	}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-CSRF-Token", token)
	req.Header.Set("Origin", cl.srv.URL)
	req.Header.Set("HX-Request", "true")
	resp, err := cl.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	refusal := readBody(t, resp)
	if resp.StatusCode != http.StatusUnprocessableEntity || resp.Header.Get("HX-Retarget") != "#webhook-status" || resp.Header.Get("HX-Reswap") != "innerHTML" {
		t.Fatalf("refused save: %d, retarget %q, reswap %q", resp.StatusCode, resp.Header.Get("HX-Retarget"), resp.Header.Get("HX-Reswap"))
	}
	if !strings.Contains(refusal, "not valid JSON") || strings.Contains(refusal, "<form") || strings.Contains(refusal, "s3cret-path") {
		t.Errorf("refusal should be the message and nothing else: %.300s", refusal)
	}
	if _, alerts := cl.get("/alerts"); strings.Contains(alerts, `<option value="webhook"`) {
		t.Error("a refused save configured the channel")
	}

	status, section := cl.htmxForm(http.MethodPost, "/settings/webhook", token, url.Values{
		"url":          {hookURL},
		"header_name":  {"X-Token"},
		"header_value": {"abc"},
		"body":         {"{\"text\": \"{{title}}\\n{{message}}\"}"},
	})
	if status != http.StatusOK || !strings.Contains(section, "Saved.") || !strings.Contains(section, "configured - enter to replace") {
		t.Fatalf("save: %d %.600s", status, section)
	}
	_, page = cl.get("/settings")
	if strings.Contains(page, "s3cret-path") || strings.Contains(page, `"abc"`) {
		t.Error("the URL's path or the header's value is echoed back to the page")
	}
	// what is not a secret is shown: where it goes, and under which header
	host := strings.TrimPrefix(receiver.URL, "http://")
	if !strings.Contains(page, host) || !strings.Contains(page, `name="header_name" value="X-Token"`) {
		t.Error("the saved webhook should show its host and its header name")
	}
	if !strings.Contains(page, "{&#34;text&#34;: &#34;{{title}}\\n{{message}}&#34;}") {
		t.Error("the saved body is not shown for editing")
	}

	// saving the form as it came back (name filled, value blank) keeps the value
	body := "{\"text\": \"{{title}}\\n{{message}}\"}"
	if status, section = cl.htmxForm(http.MethodPost, "/settings/webhook", token, url.Values{"header_name": {"X-Token"}, "body": {body}}); status != http.StatusOK || !strings.Contains(section, "Saved.") {
		t.Fatalf("unchanged save: %d %.300s", status, section)
	}

	status, result := cl.htmxForm(http.MethodPost, "/settings/webhook/test", token, url.Values{})
	if status != http.StatusOK || !strings.Contains(result, "Sent.") {
		t.Fatalf("test send: %d %s", status, result)
	}
	if gotHeader != "abc" || gotBody != `{"text": "pooml test\nDon't panic - this is only a test."}` {
		t.Errorf("receiver got header %q, body %q", gotHeader, gotBody)
	}

	// the alert form offers the channel, and an alert on it lists as such
	_, alerts := cl.get("/alerts")
	if !strings.Contains(alerts, `<option value="webhook"`) {
		t.Fatal("selector does not offer the configured webhook")
	}
	form := createAlertForm("errors to webhook", "SELECT * FROM logs WHERE level >= 4")
	form.Set("csrf_token", csrfRe.FindStringSubmatch(alerts)[1])
	form.Set("target_type", "webhook")
	if resp := cl.postForm("/alerts", form); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create = %d", resp.StatusCode)
	}
	_, alerts = cl.get("/alerts")
	if !strings.Contains(alerts, "errors to webhook") || !strings.Contains(alerts, ">webhook<") {
		t.Errorf("webhook alert not listed: %.300s", alerts)
	}
}

// Without JS the save is a plain POST: a refusal must still be told.
func TestWebhookSaveWithoutHTMX(t *testing.T) {
	cl := newClient(t)
	cl.login(testSecret, cl.csrfToken())
	_, page := cl.get("/settings")
	token := csrfRe.FindStringSubmatch(page)[1]

	resp := cl.postForm("/settings/webhook", url.Values{"csrf_token": {token}, "url": {"ftp://example.com"}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("refused plain save = %d, want 400", resp.StatusCode)
	}
	resp = cl.postForm("/settings/webhook", url.Values{"csrf_token": {token}, "url": {"https://example.com/hook"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("plain save = %d, want 303", resp.StatusCode)
	}
}
