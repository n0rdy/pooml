package ui

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/n0rdy/pooml/query"
	"github.com/n0rdy/pooml/ui/templates"

	"github.com/go-chi/chi/v5"
	"github.com/justinas/nosurf"
	"github.com/rs/zerolog/log"
)

const (
	defaultLogsQuery = "SELECT * FROM logs ORDER BY timestamp DESC LIMIT 100"
	logsPageSize     = 50
)

// logViewerColumns is the exact result shape that renders as the log viewer;
// anything else renders as a generic table.
var logViewerColumns = []string{"id", "timestamp", "ingested_at", "level", "service", "host", "message", "parsed", "raw"}

type logsRequest struct {
	Q   string
	FTS string
	Op  string
}

func parseLogsRequest(req *http.Request) logsRequest {
	qp := req.URL.Query()
	r := logsRequest{
		Q:   strings.TrimSpace(qp.Get("q")),
		FTS: strings.TrimSpace(qp.Get("fts")),
		Op:  qp.Get("op"),
	}
	if r.Q == "" {
		r.Q = defaultLogsQuery
	}
	if r.Op != "or" {
		r.Op = "and"
	}
	return r
}

// GET /logs - full page, results fragment (HX-Request), or pagination rows
// fragment (before param). See CONTEXT.md > Querying.
func (ur *Router) logsPage(w http.ResponseWriter, req *http.Request) {
	lr := parseLogsRequest(req)
	qp := req.URL.Query()

	view := templates.LogsView{Q: lr.Q, FTS: lr.FTS, Op: lr.Op, Snippets: logsSnippets}

	if strings.Contains(lr.Q, snippetPlaceholderMarker) {
		view.Error = placeholderErr(lr.Q)
		ur.renderLogs(w, req, view, false)
		return
	}

	v, err := query.ValidateIn(lr.Q, query.ScopeLogs)
	if err != nil {
		view.Error = humanizeSQLError(err)
		if line, col, msg, ok := sqlErrorPosition(err); ok {
			setTriggerHeader(w, map[string]any{
				"sqlError": map[string]any{"line": line, "col": col, "message": msg},
			})
		}
		ur.renderLogs(w, req, view, false)
		return
	}

	// quick filters merge into q; the merged form becomes the canonical query
	filterApplied := false
	for _, col := range []string{"service", "level", "host"} {
		if val := qp.Get(col); val != "" {
			if err := v.ApplyQuickFilter(col, val); err != nil {
				view.Error = "This filter doesn't fit the current query shape. Refine the SQL by hand instead."
				ur.renderLogs(w, req, view, false)
				return
			}
			filterApplied = true
		}
	}
	view.Q = v.SQL()

	var args []any
	if lr.FTS != "" {
		if err := v.CombineFTS(lr.Op); err != nil {
			view.Error = "Full-text search doesn't combine with aggregation queries. Write the FTS join into the SQL instead."
			ur.renderLogs(w, req, view, false)
			return
		}
		args = append(args, query.FTSMatch(lr.FTS))
	}

	isPageFetch := false
	if beforeTs := qp.Get("before_ts"); beforeTs != "" {
		ts, tsErr := strconv.ParseInt(beforeTs, 10, 64)
		id, idErr := strconv.ParseInt(qp.Get("before_id"), 10, 64)
		if tsErr != nil || idErr != nil || v.ApplyPagination(ts, id, logsPageSize) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		isPageFetch = true
	}

	res, err := query.Execute(req.Context(), ur.Pools.LogsRead, v.SQL(), args...)
	if err != nil {
		view.Error = "Query failed: " + err.Error()
		ur.renderLogs(w, req, view, false)
		return
	}
	fillResults(&view, res)
	view.AtStart = isPageFetch && len(view.Rows) == 0

	if filterApplied {
		// canonical state after a quick filter is ?q={merged}; the editor
		// follows via the setQuery event
		setTriggerHeader(w, map[string]map[string]string{"setQuery": {"q": view.Q}})
		w.Header().Set("HX-Push-Url", "/logs?q="+url.QueryEscape(view.Q))
	}
	ur.renderLogs(w, req, view, isPageFetch)
}

// setTriggerHeader sends an HX-Trigger payload as pure-ASCII JSON. Browsers
// decode response header bytes as Latin-1, so raw UTF-8 (a service name, a
// quoted token in a parse error) reached the editor as mojibake.
func setTriggerHeader(w http.ResponseWriter, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	var b strings.Builder
	for _, r := range string(raw) {
		switch {
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		case r > 0xFFFF:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, hi, lo)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	w.Header().Set("HX-Trigger", b.String())
}

func (ur *Router) renderLogs(w http.ResponseWriter, req *http.Request, view templates.LogsView, isPageFetch bool) {
	switch {
	case isPageFetch:
		ur.render(w, req, http.StatusOK, templates.LogRowsPage(view))
	case req.Header.Get("HX-Request") == "true" && req.Header.Get("HX-History-Restore-Request") != "true":
		ur.render(w, req, http.StatusOK, templates.LogsResults(view))
	default:
		// the page always opens on a query that just ran (the default one
		// included), so it opens folded. An error keeps the editor up.
		view.Folded = view.Error == ""
		ur.render(w, req, http.StatusOK, templates.LogsPage(view, nosurf.Token(req)))
	}
}

// fillResults classifies the result shape and builds the view model.
// Log-viewer rows are displayed oldest-to-newest (newest at bottom, like
// tail -f) regardless of the query's ORDER BY, which only governs selection.
func fillResults(view *templates.LogsView, res *query.Result) {
	view.Truncated = res.Truncated

	colIdx := make(map[string]int, len(res.Columns))
	for i, c := range res.Columns {
		colIdx[c] = i
	}
	isViewer := len(res.Columns) == len(logViewerColumns)
	for _, c := range logViewerColumns {
		if _, ok := colIdx[c]; !ok {
			isViewer = false
			break
		}
	}

	if !isViewer {
		view.Columns = res.Columns
		view.Cells = make([][]string, len(res.Rows))
		for i, row := range res.Rows {
			cells := make([]string, len(row))
			for j, cell := range row {
				cells[j] = cellString(cell)
			}
			view.Cells[i] = cells
		}
		return
	}

	view.IsViewer = true
	view.Rows = make([]templates.LogRow, 0, len(res.Rows))
	for _, row := range res.Rows {
		lr := templates.LogRow{
			ID:      asInt64(row[colIdx["id"]]),
			Ts:      asInt64(row[colIdx["timestamp"]]),
			Service: cellString(row[colIdx["service"]]),
			Host:    cellString(row[colIdx["host"]]),
			Raw:     cellString(row[colIdx["raw"]]),
		}
		if lv := row[colIdx["level"]]; lv != nil {
			n := int(asInt64(lv))
			lr.Level = &n
		}
		if msg := row[colIdx["message"]]; msg != nil {
			lr.Message = cellString(msg)
		} else {
			lr.Message = lr.Raw
		}
		view.Rows = append(view.Rows, lr)
	}
	// event-time order, id as tiebreak: the viewer contract is chronological
	// regardless of ingestion order (CLF embedded times, backfills)
	sort.Slice(view.Rows, func(i, j int) bool {
		if view.Rows[i].Ts != view.Rows[j].Ts {
			return view.Rows[i].Ts < view.Rows[j].Ts
		}
		return view.Rows[i].ID < view.Rows[j].ID
	})

	if len(view.Rows) > 0 {
		// always offer the sentinel; the probe that comes back empty renders
		// the beginning-of-history marker instead. One extra request at the
		// top of history beats guessing against the query's own LIMIT.
		view.NextBeforeTs = view.Rows[0].Ts
		view.NextBeforeID = view.Rows[0].ID
		view.HasMore = true
	}
}

// rowFromResult builds a viewer row from an executed result row; ok is false
// when the projection lacks the full logs.* column set.
func rowFromResult(colIdx map[string]int, row []any) (templates.LogRow, bool) {
	for _, c := range logViewerColumns {
		if _, ok := colIdx[c]; !ok {
			return templates.LogRow{}, false
		}
	}
	r := templates.LogRow{
		ID:      asInt64(row[colIdx["id"]]),
		Ts:      asInt64(row[colIdx["timestamp"]]),
		Service: cellString(row[colIdx["service"]]),
		Host:    cellString(row[colIdx["host"]]),
		Raw:     cellString(row[colIdx["raw"]]),
	}
	if lv := row[colIdx["level"]]; lv != nil {
		n := int(asInt64(lv))
		r.Level = &n
	}
	if msg := row[colIdx["message"]]; msg != nil {
		r.Message = cellString(msg)
	} else {
		r.Message = r.Raw
	}
	return r, true
}

// GET /logs/{id} - expanded detail fragment for one log row.
func (ur *Router) logDetailsPage(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(req, "id"), 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	var d templates.LogDetail
	var level, message, parsed any
	err = ur.Pools.LogsRead.QueryRowContext(req.Context(),
		"SELECT id, timestamp, ingested_at, level, service, host, message, parsed, raw FROM logs WHERE id = ?", id).
		Scan(&d.ID, &d.Ts, &d.IngestedAt, &level, &d.Service, &d.Host, &message, &parsed, &d.Raw)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if level != nil {
		n := int(asInt64(level))
		d.Level = &n
	}
	if parsed != nil {
		ps := cellString(parsed)
		d.RawIsParsed = ps == d.Raw
		if fields, ok := flattenJSONObject(ps); ok {
			d.Fields = fields
		} else {
			d.Parsed = prettyJSON(ps)
		}
	}
	// inline expansions: the logs page swaps in a table-row fragment, stream
	// panels a div-based one (frag=block); direct navigation gets a real page
	if req.Header.Get("HX-Request") == "true" && req.Header.Get("HX-History-Restore-Request") != "true" {
		if req.URL.Query().Get("frag") == "block" {
			ur.render(w, req, http.StatusOK, templates.LogDetailBlock(d))
			return
		}
		ur.render(w, req, http.StatusOK, templates.LogDetailRow(d))
		return
	}
	ur.render(w, req, http.StatusOK, templates.LogDetailPage(d, nosurf.Token(req)))
}

// GET /logs/export?format=csv|json - current results as a download.
func (ur *Router) exportLogs(w http.ResponseWriter, req *http.Request) {
	lr := parseLogsRequest(req)

	if strings.Contains(lr.Q, snippetPlaceholderMarker) {
		http.Error(w, placeholderErr(lr.Q), http.StatusBadRequest)
		return
	}

	v, err := query.ValidateIn(lr.Q, query.ScopeLogs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var args []any
	if lr.FTS != "" {
		if err := v.CombineFTS(lr.Op); err == nil {
			args = append(args, query.FTSMatch(lr.FTS))
		}
	}
	res, err := query.Execute(req.Context(), ur.Pools.LogsRead, v.SQL(), args...)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if req.URL.Query().Get("format") == "json" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="logs.json"`)
		out := make([]map[string]any, len(res.Rows))
		for i, row := range res.Rows {
			m := make(map[string]any, len(res.Columns))
			for j, col := range res.Columns {
				m[col] = row[j]
			}
			out[i] = m
		}
		if err := json.NewEncoder(w).Encode(out); err != nil {
			log.Error().Err(err).Msg("json export")
		}
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="logs.csv"`)
	if err := writeCSV(w, res); err != nil {
		log.Error().Err(err).Msg("csv export")
	}
}

// writeCSV guards the header row too: column names are aliases from the query
// text, which a crafted link controls just like log content controls cells.
func writeCSV(w io.Writer, res *query.Result) error {
	cw := csv.NewWriter(w)
	header := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		header[i] = csvSafe(c)
	}
	_ = cw.Write(header)
	for _, row := range res.Rows {
		cells := make([]string, len(row))
		for j, cell := range row {
			cells[j] = csvSafe(cellString(cell))
		}
		_ = cw.Write(cells)
	}
	cw.Flush()
	return cw.Error()
}

// rqlite parse errors look like `invalid SQL: 3:27: expected semicolon or
// EOF, found 100` - precise, but hostile as user-facing text.
var sqlErrPosRe = regexp.MustCompile(`(\d+):(\d+): (.+)$`)

var sqlErrTranslations = [][2]string{
	{"expected semicolon or EOF, found", "the query should end here, but found"},
	{"expected expression, found", "an expression is missing, found"},
}

func sqlErrorPosition(err error) (line, col int, msg string, ok bool) {
	m := sqlErrPosRe.FindStringSubmatch(err.Error())
	if m == nil {
		return 0, 0, "", false
	}
	line, _ = strconv.Atoi(m[1])
	col, _ = strconv.Atoi(m[2])
	msg = m[3]
	for _, tr := range sqlErrTranslations {
		msg = strings.ReplaceAll(msg, tr[0], tr[1])
	}
	return line, col, msg, true
}

func humanizeSQLError(err error) string {
	if line, col, msg, ok := sqlErrorPosition(err); ok {
		return fmt.Sprintf("Line %d, col %d: %s", line, col, msg)
	}
	return err.Error()
}

func asInt64(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case float64:
		return int64(t)
	}
	return 0
}

// csvSafe neutralizes spreadsheet formula injection: log content is hostile,
// and a cell starting with =, +, -, @, tab or CR is executed as a formula by
// Excel/Sheets/LibreOffice on open (encoding/csv quotes for CSV correctness,
// not for this). Prefixing a single quote defuses it. Genuine numbers
// (including negatives like -1.5) are left alone so they still import numeric.
func csvSafe(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return s
		}
		return "'" + s
	}
	return s
}

func cellString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'g', -1, 64)
	default:
		return fmt.Sprint(t)
	}
}

// Each nesting level re-decodes a copy of what remains below it, so depth
// multiplies memory: uncapped, one deeply nested 1 MB line held gigabytes.
// Past the caps a subtree stays verbatim and extra fields are cut.
const (
	maxFlattenDepth  = 8
	maxFlattenFields = 500
)

// flattenJSONObject renders a JSON object as dotted-key fields in document
// order (a map would lose it), nesting objects and keeping arrays verbatim.
func flattenJSONObject(s string) ([]templates.DetailField, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var out []templates.DetailField
	err := flattenObjectBody(dec, "", 1, &out)
	if errors.Is(err, errFlattenFull) {
		out = append(out, templates.DetailField{Key: "…", Value: "more fields than fit here, the raw line has them all"})
		return out, true
	}
	if err != nil || len(out) == 0 {
		return nil, false
	}
	return out, true
}

var errFlattenFull = errors.New("field cap reached")

func flattenObjectBody(dec *json.Decoder, prefix string, depth int, out *[]templates.DetailField) error {
	for dec.More() {
		if len(*out) >= maxFlattenFields {
			return errFlattenFull
		}
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := tok.(string)
		if !ok {
			return fmt.Errorf("object key is %T", tok)
		}
		if prefix != "" {
			key = prefix + "." + key
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		raw = bytes.TrimSpace(raw)
		switch {
		case len(raw) > 0 && raw[0] == '{' && depth < maxFlattenDepth:
			sub := json.NewDecoder(bytes.NewReader(raw))
			sub.UseNumber()
			if _, err := sub.Token(); err != nil {
				return err
			}
			if err := flattenObjectBody(sub, key, depth+1, out); err != nil {
				return err
			}
		case len(raw) > 0 && raw[0] == '"':
			var str string
			if err := json.Unmarshal(raw, &str); err != nil {
				return err
			}
			*out = append(*out, templates.DetailField{Key: key, Value: str})
		default:
			var compact bytes.Buffer
			if err := json.Compact(&compact, raw); err != nil {
				return err
			}
			*out = append(*out, templates.DetailField{Key: key, Value: compact.String()})
		}
	}
	_, err := dec.Token()
	return err
}

func prettyJSON(s string) string {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return s
	}
	pretty, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return s
	}
	return string(pretty)
}
