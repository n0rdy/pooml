package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/n0rdy/pooml/query"
)

// DefaultWebhookBody is what the webhook sends until the body is edited.
const DefaultWebhookBody = `{
  "kind": "{{kind}}",
  "alert": "{{alert}}",
  "title": "{{title}}",
  "message": "{{message}}",
  "link": "{{link}}",
  "sent_at": {{sent_at}},
  "row_count": {{row_count}},
  "rows": {{rows}}
}`

// WebhookPlaceholders is the whole set, with the Settings page's words for
// each. Every one always has a value: the two that can be empty say when.
var WebhookPlaceholders = []struct{ Name, Holds string }{
	{"title", "The alert's name as a heading, marked as firing or as flying blind."},
	{"message", "The matching rows as text, five at most. For a blind alert, why its query fails."},
	{"link", "The War Room link if the alert has one, otherwise the Alerts page. Empty unless POOML_PUBLIC_URL is set."},
	{"alert", "The alert's name."},
	{"kind", "firing, blind (the alert's query stopped working) or test."},
	{"sent_at", "When it was sent, in Unix milliseconds."},
	{"row_count", "How many rows matched. 0 for a blind alert."},
	{"rows", "The first five matching rows as a JSON array. Empty for a blind alert."},
}

const (
	webhookMaxBody = 16 << 10
	// same cut as Pushover's, so the whole message stays near 2 KB
	webhookMaxLink = 512
	webhookMaxCell = 1024
)

// webhookMessage is finished text: the template only places it, so it needs
// no conditionals or loops. See CONTEXT.md > Webhook.
type webhookMessage struct {
	Kind    string // "firing" | "blind" | "test"
	Alert   string
	Title   string
	Message string
	Link    string
	Res     *query.Result // nil when there are no rows to carry
}

var webhookPlaceholder = regexp.MustCompile(`\{\{([^{}]*)\}\}`)

// a text body may open with a placeholder, a JSON document never does
func webhookBodyIsJSON(tmpl string) bool {
	t := strings.TrimSpace(tmpl)
	return strings.HasPrefix(t, "[") || (strings.HasPrefix(t, "{") && !strings.HasPrefix(t, "{{"))
}

func renderWebhookBody(tmpl string, m webhookMessage, sentAtMs int64) (body, contentType string, err error) {
	isJSON := webhookBodyIsJSON(tmpl)
	contentType = "text/plain; charset=utf-8"
	if isJSON {
		contentType = "application/json"
	}
	text := func(s string) string {
		if !isJSON {
			return s
		}
		b, _ := json.Marshal(s)
		return string(b[1 : len(b)-1])
	}
	rowCount := 0
	if m.Res != nil {
		rowCount = len(m.Res.Rows)
	}
	values := map[string]string{
		"title":     text(m.Title),
		"message":   text(m.Message),
		"link":      text(m.Link),
		"alert":     text(m.Alert),
		"kind":      text(m.Kind),
		"sent_at":   fmt.Sprint(sentAtMs),
		"row_count": fmt.Sprint(rowCount),
		"rows":      webhookRows(m.Res),
	}
	unknown, bad := "", false
	// one pass: log content that looks like a placeholder is never expanded
	body = webhookPlaceholder.ReplaceAllStringFunc(tmpl, func(match string) string {
		name := strings.TrimSpace(match[2 : len(match)-2])
		v, ok := values[name]
		if !ok && !bad {
			unknown, bad = name, true
		}
		return v
	})
	if bad {
		names := make([]string, len(WebhookPlaceholders))
		for i, p := range WebhookPlaceholders {
			names[i] = "{{" + p.Name + "}}"
		}
		return "", "", fmt.Errorf("there is no {{%s}} placeholder. The body can use %s.", unknown, strings.Join(names, ", "))
	}
	return body, contentType, nil
}

// webhookRows writes objects by hand to keep the columns in query order.
func webhookRows(res *query.Result) string {
	var b strings.Builder
	b.WriteByte('[')
	if res != nil {
		for i, row := range res.Rows {
			if i >= notifyMaxRows {
				break
			}
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('{')
			for j, col := range res.Columns {
				if j >= len(row) {
					break
				}
				if j > 0 {
					b.WriteByte(',')
				}
				b.Write(webhookJSON(col))
				b.WriteByte(':')
				b.Write(webhookJSON(row[j]))
			}
			b.WriteByte('}')
		}
	}
	b.WriteByte(']')
	return b.String()
}

// webhookJSON cannot fail: SQLite returns Inf (SELECT 9e999), JSON has none.
func webhookJSON(v any) []byte {
	if s, ok := v.(string); ok && len(s) > webhookMaxCell {
		v = truncateAtRune(s, webhookMaxCell) + "…"
	}
	b, err := json.Marshal(v)
	if err != nil {
		b, _ = json.Marshal(fmt.Sprint(v))
	}
	return b
}

// quotes, a backslash and a line break: what a real log line will bring
var webhookSample = webhookMessage{
	Kind:    "firing",
	Alert:   `sample "alert"`,
	Title:   `sample "title" \ with` + "\na line break",
	Message: `sample "message" \ with` + "\na line break",
	Link:    "https://pooml.example.com/war-room?from=1&to=2",
	Res:     &query.Result{Columns: []string{"message"}, Rows: [][]any{{`sample "cell"`}}},
}

// ValidateWebhookBody renders the template with hostile sample values, so a
// body that would break on a real log line is refused at save instead. Its
// errors, like SaveWebhook's, are shown beside the form as written.
func ValidateWebhookBody(tmpl string) error {
	if len(tmpl) > webhookMaxBody {
		return fmt.Errorf("body cannot be larger than %d KB", webhookMaxBody>>10)
	}
	body, _, err := renderWebhookBody(tmpl, webhookSample, 1)
	if err != nil {
		return err
	}
	if webhookBodyIsJSON(tmpl) && !json.Valid([]byte(body)) {
		return errors.New("this body starts with { or [, so it is sent as JSON, but it is not valid JSON once the placeholders are filled in. " +
			"Text placeholders go inside quotes. {{rows}}, {{row_count}} and {{sent_at}} go outside. " +
			"For plain text, start the body with another character.")
	}
	return nil
}

// WebhookInput is the Settings form as submitted.
type WebhookInput struct {
	URL, HeaderName, HeaderValue, Body string
}

// checkHeader takes a header the way the forms do: a name and a value, both
// or neither.
func checkHeader(name, value string) error {
	switch {
	case name == "" && value == "":
		return nil
	case name == "":
		return errors.New("header name is missing: say which header the value goes in")
	case value == "":
		return errors.New("header value is missing")
	case strings.ContainsAny(value, "\r\n\x00"):
		return errors.New("header value cannot contain line breaks")
	}
	for _, r := range name {
		if r <= ' ' || r >= 0x7f || strings.ContainsRune(`:"(),/;<=>?@[\]{}`, r) {
			return errors.New("header name must be a plain HTTP header name, such as Authorization")
		}
	}
	return nil
}

func sameHost(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	return errA == nil && errB == nil && ua.Host != "" &&
		strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// SaveWebhook keeps the stored URL and header value when theirs are blank. A
// stored value is never carried to another host: there it must be typed
// again. An empty header name removes the header.
func (n *NotificationService) SaveWebhook(ctx context.Context, in WebhookInput) error {
	rawURL, name, value := strings.TrimSpace(in.URL), strings.TrimSpace(in.HeaderName), strings.TrimSpace(in.HeaderValue)
	// browsers submit a textarea with CRLF line ends
	body := strings.TrimSpace(strings.ReplaceAll(in.Body, "\r\n", "\n"))

	if rawURL == "" && !n.settings.IsSet(ctx, SettingWebhookURL) {
		return errors.New("enter the URL to send alerts to")
	}
	if rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("url must be a valid http(s) URL")
		}
	}
	keepValue := name != "" && value == "" && n.settings.IsSet(ctx, SettingWebhookHeaderValue)
	if keepValue && rawURL != "" {
		if stored, err := n.settings.Get(ctx, SettingWebhookURL); err != nil || !sameHost(rawURL, stored) {
			return errors.New("this URL is on a different host, so enter the header value again. " +
				"A saved value is only sent to the host it was saved for.")
		}
	}
	if !keepValue {
		if err := checkHeader(name, value); err != nil {
			return err
		}
	}
	if body == DefaultWebhookBody {
		body = ""
	}
	if body != "" {
		if err := ValidateWebhookBody(body); err != nil {
			return err
		}
	}

	if rawURL != "" {
		if err := n.settings.Set(ctx, SettingWebhookURL, rawURL, true); err != nil {
			return err
		}
	}
	if err := n.settings.Set(ctx, SettingWebhookHeaderName, name, false); err != nil {
		return err
	}
	if !keepValue {
		// an empty value is stored plain: encrypted, it would count as set
		if err := n.settings.Set(ctx, SettingWebhookHeaderValue, value, value != ""); err != nil {
			return err
		}
	}
	return n.settings.Set(ctx, SettingWebhookBody, body, false)
}

// WebhookState is what Settings may show of the stored webhook: the URL's
// host and the header's name, never the rest of the URL or the value.
type WebhookState struct {
	Configured     bool
	Host           string
	HeaderName     string
	HeaderValueSet bool
	Body           string
}

func (n *NotificationService) WebhookState(ctx context.Context) WebhookState {
	st := WebhookState{
		Configured:     n.settings.IsSet(ctx, SettingWebhookURL),
		HeaderValueSet: n.settings.IsSet(ctx, SettingWebhookHeaderValue),
		Body:           DefaultWebhookBody,
	}
	if raw, err := n.settings.Get(ctx, SettingWebhookURL); err == nil {
		if u, err := url.Parse(raw); err == nil {
			st.Host = u.Host
		}
	}
	st.HeaderName, _ = n.settings.Get(ctx, SettingWebhookHeaderName)
	if body, err := n.settings.Get(ctx, SettingWebhookBody); err == nil && body != "" {
		st.Body = body
	}
	return st
}

func (n *NotificationService) TestWebhook(ctx context.Context) error {
	const text = "Don't panic - this is only a test."
	return n.sendWebhook(ctx, webhookMessage{
		Kind:    "test",
		Alert:   "pooml test",
		Title:   "pooml test",
		Message: text,
		Link:    n.alertsLink(),
		Res:     &query.Result{Columns: []string{"service", "message"}, Rows: [][]any{{"pooml", text}}},
	}, true)
}

// sendWebhook quotes the receiver's answer only when showResponse is set (the
// Settings test): error pages echo the request path, which can be the URL's
// secret, and an alert's delivery error is stored and displayed.
func (n *NotificationService) sendWebhook(ctx context.Context, m webhookMessage, showResponse bool) error {
	endpoint, err := n.settings.Get(ctx, SettingWebhookURL)
	if err != nil {
		return err
	}
	if endpoint == "" {
		return errors.New("webhook is not configured (Settings > Webhook)")
	}
	headerName, err := n.settings.Get(ctx, SettingWebhookHeaderName)
	if err != nil {
		return err
	}
	headerValue, err := n.settings.Get(ctx, SettingWebhookHeaderValue)
	if err != nil {
		return err
	}
	tmpl, err := n.settings.Get(ctx, SettingWebhookBody)
	if err != nil {
		return err
	}
	if tmpl == "" {
		tmpl = DefaultWebhookBody
	}
	body, contentType, err := renderWebhookBody(tmpl, m, time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("webhook: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return errors.New("webhook: building request failed")
	}
	req.Header.Set("Content-Type", contentType)
	if headerName != "" && headerValue != "" {
		req.Header.Set(headerName, headerValue)
	}

	resp, err := n.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("webhook: %w", redactURLError(err))
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		said := strings.Join(strings.Fields(strings.ToValidUTF8(string(answer), "")), " ")
		if showResponse && said != "" {
			if len(said) > 200 {
				said = truncateAtRune(said, 200) + "…"
			}
			return fmt.Errorf("webhook rejected the message: HTTP %d: %s", resp.StatusCode, said)
		}
		return fmt.Errorf("webhook rejected the message: HTTP %d", resp.StatusCode)
	}
	return nil
}
