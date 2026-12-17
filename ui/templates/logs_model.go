package templates

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type LogsView struct {
	Q   string
	FTS string
	Op  string

	Error    string
	Snippets []QuerySnippet

	// log-viewer shape
	IsViewer     bool
	Rows         []LogRow // ascending by id: newest at the bottom
	HasMore      bool
	AtStart      bool // pagination probe found nothing older
	NextBeforeTs int64
	NextBeforeID int64

	// generic table shape
	Columns []string
	Cells   [][]string

	Truncated bool

	// Folded: the page opens with the editor folded to one line showing the
	// query that ran. Set for full-page renders only.
	Folded bool
}

// oneLine is a query as the folded line shows it.
func oneLine(q string) string { return strings.Join(strings.Fields(q), " ") }

type LogRow struct {
	ID      int64
	Ts      int64
	Level   *int
	Service string
	Host    string
	Message string
	Raw     string
}

type LogDetail struct {
	ID         int64
	Ts         int64
	IngestedAt int64
	Level      *int
	Service    string
	Host       string
	Raw        string
	Parsed     string
	// Fields is parsed flattened to dotted keys in document order when it is a
	// JSON object; Parsed then serves only as the fallback for other shapes.
	Fields []DetailField
	// RawIsParsed marks a JSON log, where raw and parsed hold the same text.
	RawIsParsed bool
}

type DetailField struct {
	Key   string
	Value string
}

var levelNames = map[int]string{0: "TRACE", 1: "DEBUG", 2: "INFO", 3: "WARN", 4: "ERROR", 5: "FATAL"}

// badge classes lean on the theme's semantic colors: the ANSI-ish register of
// the log viewer, per CONTEXT.md > UI Design Direction
// one visual family (badge-soft: tinted bg + border) so levels differ only
// by color, per field feedback that mixed styles read as inconsistency
var levelClasses = map[int]string{
	0: "badge-soft",
	1: "badge-soft",
	2: "badge-soft badge-info",
	3: "badge-soft badge-warning",
	4: "badge-soft badge-error",
	5: "badge-soft badge-error font-bold",
}

func levelName(l *int) string {
	if l == nil {
		return "-"
	}
	if n, ok := levelNames[*l]; ok {
		return n
	}
	return strconv.Itoa(*l)
}

// streamLevelWidth pins the level badge in flex stream rows (War Room, dashboard
// log panels) to the width of a five-letter level, so WARN/INFO rows line up
// with ERROR/DEBUG ones. The Logs page gets the same alignment from its table.
const streamLevelWidth = "w-14 justify-center shrink-0"

// Stream rows stack (metadata line, message below at full width) when their
// pane is narrow: a dashboard panel can be narrow on a wide screen, so the
// break follows the container (@2xl = 42rem), not the viewport. Stacked rows
// are a grid, not flex-wrap: a wide service badge must shrink, not wrap.
const (
	streamRowLayout = "grid grid-cols-[auto_auto_minmax(0,1fr)] @2xl:flex items-baseline gap-x-2 px-1 py-1 @2xl:py-0.5 rounded hover:bg-base-content/5 min-w-0 cursor-pointer"
	streamMsgLayout = "font-mono text-caption truncate min-w-0 col-span-full"
)

func levelClass(l *int) string {
	base := "badge badge-sm font-mono cursor-pointer"
	if l == nil {
		return base + " badge-soft opacity-40"
	}
	if c, ok := levelClasses[*l]; ok {
		return base + " " + c
	}
	return base + " badge-soft"
}

func filterURL(q, col, val string) string {
	return "/logs?" + url.Values{"q": {q}, col: {val}}.Encode()
}

func pageURL(v LogsView) string {
	vals := url.Values{
		"q":         {v.Q},
		"before_ts": {strconv.FormatInt(v.NextBeforeTs, 10)},
		"before_id": {strconv.FormatInt(v.NextBeforeID, 10)},
	}
	if v.FTS != "" {
		vals.Set("fts", v.FTS)
		vals.Set("op", v.Op)
	}
	return "/logs?" + vals.Encode()
}

func exportURL(v LogsView, format string) string {
	vals := url.Values{"q": {v.Q}, "format": {format}}
	if v.FTS != "" {
		vals.Set("fts", v.FTS)
		vals.Set("op", v.Op)
	}
	return "/logs/export?" + vals.Encode()
}

// utcTime is the no-JS fallback; the page script rewrites [data-ts] to the
// browser's local zone
func utcTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04:05.000")
}

func msString(ms int64) string { return strconv.FormatInt(ms, 10) }

func rowID(id int64) string { return fmt.Sprintf("%d", id) }

// ~14 chars is where the badge's max-w-28 starts ellipsizing; shorter names
// get no tooltip because there is nothing to reveal. Hover text is identity
// only - never action hints (those are affordance + feedback's job).
func serviceBadgeClass(name string) string {
	base := "badge badge-sm border-base-content/25 bg-transparent font-mono cursor-pointer max-w-28 min-w-0"
	if len(name) > 14 {
		return base + " tooltip"
	}
	return base
}

func serviceTip(name string) string {
	if len(name) > 14 {
		return name
	}
	return ""
}

func levelValue(l *int) string {
	if l == nil {
		return ""
	}
	return strconv.Itoa(*l)
}

// countOf reads as a count: "1 row", "31,449 datapoints".
func countOf(n int64, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return groupDigits(n) + " " + noun
}

func groupDigits(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func rowsLabel(n int, truncated bool) string {
	label := countOf(int64(n), "row")
	if truncated {
		label += " (capped at 10,000, narrow the query for the rest)"
	}
	return label
}

// splitFirstLine separates a value into its first line and the rest, with
// the count of remaining lines; a trailing newline does not count as a line.
func splitFirstLine(s string) (first, rest string, more int) {
	s = strings.TrimRight(s, "\r\n")
	first, rest, found := strings.Cut(s, "\n")
	if !found {
		return s, "", 0
	}
	return first, rest, strings.Count(rest, "\n") + 1
}

func moreLinesLabel(n int) string {
	if n == 1 {
		return "1 more line"
	}
	return fmt.Sprintf("%d more lines", n)
}
