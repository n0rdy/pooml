package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/n0rdy/pooml/query"
)

// Target is the per-alert routing config stored in alerts.target.
type Target struct {
	Type     string `json:"type"` // "pushover" | "campfire" | "webhook"
	Device   string `json:"device,omitempty"`
	Priority int    `json:"priority,omitempty"`
	Sound    string `json:"sound,omitempty"`
	RoomID   int64  `json:"room_id,omitempty"`
	// notifications carry a War Room link centered on the firing time
	// (needs PublicURL to build an absolute link)
	WarRoom bool `json:"war_room,omitempty"`
}

func ParseTarget(raw string) (Target, error) {
	var t Target
	if err := json.Unmarshal([]byte(raw), &t); err != nil {
		return t, fmt.Errorf("target config: %w", err)
	}
	switch t.Type {
	case "pushover":
		if t.Priority < -2 || t.Priority > 2 {
			return t, errors.New("pushover priority must be between -2 and 2")
		}
	case "campfire":
		if t.RoomID <= 0 {
			return t, errors.New("campfire target needs a room_id")
		}
	case "webhook":
	default:
		return t, fmt.Errorf("unknown target type %q", t.Type)
	}
	return t, nil
}

// NotificationService delivers alert notifications. Base URLs are fields so
// tests point them at fakes.
type NotificationService struct {
	settings        *SettingsService
	httpClient      *http.Client
	PushoverBaseURL string
	// where THIS pooml lives from the outside (POOML_PUBLIC_URL); empty
	// disables War Room links - the server cannot guess its public address
	PublicURL string
}

func NewNotificationService(settings *SettingsService) *NotificationService {
	return &NotificationService{
		settings: settings,
		// no redirect following: a 301 would silently convert the POST to a
		// bodyless GET whose 200 counts as "delivered" - the worst alerting
		// failure mode. A 3xx must surface as a delivery error instead.
		httpClient: &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse },
		},
		PushoverBaseURL: "https://api.pushover.net",
	}
}

// SendAlert routes by the alert's target. Message content is built from the
// matched rows: plain text for Pushover and the webhook, escaped HTML for
// Campfire (log content is untrusted text).
func (n *NotificationService) SendAlert(ctx context.Context, a Alert, res *query.Result) error {
	t, err := ParseTarget(a.Target)
	if err != nil {
		return err
	}
	link := ""
	if t.WarRoom && n.PublicURL != "" {
		link = n.warRoomLink(a.Query, time.Now().UnixMilli())
	}
	switch t.Type {
	case "pushover":
		return n.sendPushover(ctx, t, "🔥 "+a.Name, plainRows(res), n.fitLink(link, pushoverMaxURL), "Open the War Room")
	case "webhook":
		// the body places {{link}} for every alert, so it must not come and go
		// with the War Room toggle: a receiver may refuse an empty one
		if link == "" {
			link = n.alertsLink()
		}
		return n.sendWebhook(ctx, webhookMessage{
			Kind: "firing", Alert: a.Name, Title: "🔥 " + a.Name, Message: plainRows(res),
			Link: n.fitLink(link, webhookMaxLink), Res: res,
		}, false)
	case "campfire":
		msg := campfireHTML(a.Name, res)
		if link != "" {
			msg += fmt.Sprintf(`<br><a href="%s">Open the War Room</a>`, html.EscapeString(link))
		}
		return n.sendCampfire(ctx, t.RoomID, msg)
	}
	return fmt.Errorf("unknown target type %q", t.Type)
}

const failureReasonMaxLen = 300

// SendAlertFailure says an alert has gone blind: its query cannot run, so it
// cannot fire. Same channel as the alert itself; the reason is escaped for
// Campfire like everything else (SQLite errors can quote query text).
func (n *NotificationService) SendAlertFailure(ctx context.Context, a Alert, reason string, failingSinceMs int64) error {
	t, err := ParseTarget(a.Target)
	if err != nil {
		return err
	}
	if len(reason) > failureReasonMaxLen {
		reason = truncateAtRune(reason, failureReasonMaxLen) + "…"
	}
	since := time.UnixMilli(failingSinceMs).UTC().Format("2006-01-02 15:04 UTC")
	link := n.alertsLink()
	title := "⚠️ " + a.Name + " is flying blind"
	body := fmt.Sprintf("Its query has been failing since %s, so it cannot fire.\n%s", since, reason)
	switch t.Type {
	case "pushover":
		return n.sendPushover(ctx, t, title, body, link, "Open alerts")
	case "webhook":
		return n.sendWebhook(ctx, webhookMessage{Kind: "blind", Alert: a.Name, Title: title, Message: body, Link: link}, false)
	case "campfire":
		msg := fmt.Sprintf("<b>⚠️ %s is flying blind</b><br>Its query has been failing since %s, so it cannot fire.<br><code>%s</code>",
			html.EscapeString(a.Name), since, html.EscapeString(reason))
		if link != "" {
			msg += fmt.Sprintf(`<br><a href="%s">Open alerts</a>`, html.EscapeString(link))
		}
		return n.sendCampfire(ctx, t.RoomID, msg)
	}
	return fmt.Errorf("unknown target type %q", t.Type)
}

// warRoomLink centers a 30-minute window on the firing moment and prefills
// the logs pane with the alert's query.
func (n *NotificationService) warRoomLink(alertQuery string, firedAtMs int64) string {
	const halfWindowMs = 15 * 60 * 1000
	vals := url.Values{
		"from": {fmt.Sprint(firedAtMs - halfWindowMs)},
		"to":   {fmt.Sprint(firedAtMs + halfWindowMs)},
	}
	if alertQuery != "" {
		vals.Set("q", alertQuery)
	}
	return strings.TrimSuffix(n.PublicURL, "/") + "/war-room?" + vals.Encode()
}

func (n *NotificationService) alertsLink() string {
	if n.PublicURL == "" {
		return ""
	}
	return strings.TrimSuffix(n.PublicURL, "/") + "/alerts"
}

// fitLink: the link carries the alert's SQL, so past a channel's limit it
// keeps only the time window (the part that matters mid-incident).
func (n *NotificationService) fitLink(link string, max int) string {
	if len(link) > max {
		return n.warRoomLink("", time.Now().UnixMilli())
	}
	return link
}

func (n *NotificationService) TestPushover(ctx context.Context) error {
	return n.sendPushover(ctx, Target{}, "pooml test", "Don't panic - this is only a test.", "", "")
}

func (n *NotificationService) TestCampfire(ctx context.Context, roomID int64) error {
	return n.sendCampfire(ctx, roomID, "<b>pooml test</b> - don't panic, this is only a test.")
}

func (n *NotificationService) sendPushover(ctx context.Context, t Target, title, message, link, linkTitle string) error {
	token, err := n.settings.Get(ctx, SettingPushoverAppToken)
	if err != nil {
		return err
	}
	user, err := n.settings.Get(ctx, SettingPushoverUserKey)
	if err != nil {
		return err
	}
	if token == "" || user == "" {
		return errors.New("pushover is not configured (Settings > Pushover)")
	}

	form := url.Values{
		"token":   {token},
		"user":    {user},
		"title":   {truncateRunes(title, pushoverMaxTitle)},
		"message": {truncateRunes(message, pushoverMaxMessage)},
	}
	if t.Device != "" {
		form.Set("device", t.Device)
	}
	if t.Priority != 0 {
		form.Set("priority", fmt.Sprint(t.Priority))
	}
	if t.Sound != "" {
		form.Set("sound", t.Sound)
	}
	// the supplementary-URL slot renders as a tappable link under the message
	if link != "" && len(link) <= pushoverMaxURL {
		form.Set("url", link)
		form.Set("url_title", linkTitle)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		n.PushoverBaseURL+"/1/messages.json", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := n.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("pushover: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	var parsed struct {
		Status int      `json:"status"`
		Errors []string `json:"errors"`
	}
	_ = json.Unmarshal(body, &parsed)
	if resp.StatusCode != http.StatusOK || parsed.Status != 1 {
		if len(parsed.Errors) > 0 {
			return fmt.Errorf("pushover rejected the message: %s", strings.Join(parsed.Errors, "; "))
		}
		return fmt.Errorf("pushover rejected the message: HTTP %d", resp.StatusCode)
	}
	return nil
}

// sendCampfire posts to Once Campfire. Contract per CONTEXT.md > Campfire
// Integration: the bot key is a path segment, so errors must never include
// the URL; success is 201 and 2xx must be asserted explicitly (a swallowed
// 3xx would count a lost notification as delivered).
func (n *NotificationService) sendCampfire(ctx context.Context, roomID int64, messageHTML string) error {
	base, err := n.settings.Get(ctx, SettingCampfireBaseURL)
	if err != nil {
		return err
	}
	botKey, err := n.settings.Get(ctx, SettingCampfireBotKey)
	if err != nil {
		return err
	}
	if base == "" || botKey == "" {
		return errors.New("campfire is not configured (Settings > Campfire)")
	}

	endpoint := fmt.Sprintf("%s/rooms/%d/%s/messages", strings.TrimSuffix(base, "/"), roomID, botKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(messageHTML))
	if err != nil {
		return errors.New("campfire: building request failed")
	}
	req.Header.Set("Content-Type", "text/html; charset=utf-8")

	resp, err := n.httpClient.Do(req)
	if err != nil {
		// url.Error would embed the endpoint (and the bot key); redact
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return fmt.Errorf("campfire: %s request failed: %w", uerr.Op, uerr.Err)
		}
		return errors.New("campfire: request failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("campfire rejected the message: HTTP %d", resp.StatusCode)
	}
	return nil
}

// Pushover's documented limits (pushover.net/api); it does not say whether an
// overflow is truncated or rejected, and a rejected alert is a lost alert.
// Five matched rows of 200 bytes alone come to just over the message limit.
const (
	pushoverMaxMessage = 1024 // characters
	pushoverMaxTitle   = 250
	pushoverMaxURL     = 512
)

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

const notifyMaxRows = 5

// plainRows renders matched rows as compact plain text for Pushover.
func plainRows(res *query.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d matching row(s)\n", len(res.Rows))
	for i, row := range res.Rows {
		if i >= notifyMaxRows {
			fmt.Fprintf(&b, "… and %d more", len(res.Rows)-notifyMaxRows)
			break
		}
		b.WriteString(compactRow(res.Columns, row, 200))
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// campfireHTML renders the alert as Campfire's sanitized HTML subset; every
// interpolated value is escaped because log content is untrusted.
func campfireHTML(name string, res *query.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<b>🔥 %s</b><br>%d matching row(s)", html.EscapeString(name), len(res.Rows))
	for i, row := range res.Rows {
		if i >= notifyMaxRows {
			fmt.Fprintf(&b, "<br>… and %d more", len(res.Rows)-notifyMaxRows)
			break
		}
		fmt.Fprintf(&b, "<br><code>%s</code>", html.EscapeString(compactRow(res.Columns, row, 200)))
	}
	return b.String()
}

func compactRow(cols []string, row []any, maxLen int) string {
	parts := make([]string, 0, len(cols))
	for i, c := range cols {
		if i >= len(row) || row[i] == nil {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%v", c, row[i]))
	}
	s := strings.Join(parts, " ")
	if len(s) > maxLen {
		s = truncateAtRune(s, maxLen) + "…"
	}
	return s
}

// truncateAtRune cuts at a rune boundary at or below maxLen bytes: a naive
// byte slice can split a UTF-8 sequence and emit a replacement character.
func truncateAtRune(s string, maxLen int) string {
	cut := maxLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
