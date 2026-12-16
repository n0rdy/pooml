package services

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
)

// PanelError and FieldError say WHERE in a dashboard file an import error is,
// so the UI can point at it (LocateFileError).
type PanelError struct {
	Index int // 1-based, as shown to the user
	Title string
	Err   error
}

func (e *PanelError) Error() string { return fmt.Sprintf("panel %d (%q): %v", e.Index, e.Title, e.Err) }
func (e *PanelError) Unwrap() error { return e.Err }

type FieldError struct {
	Key string // top-level key of the file
	Err error
}

func (e *FieldError) Error() string { return e.Err.Error() }
func (e *FieldError) Unwrap() error { return e.Err }

// LocateFileError returns the 1-based line range of raw that err is about, or
// 0, 0 when it has no location (an empty file, a missing field).
func LocateFileError(raw []byte, err error) (from, to int) {
	lineOf := func(off int) int {
		off = max(0, min(off, len(raw)))
		return 1 + bytes.Count(raw[:off], []byte("\n"))
	}
	var syntax *json.SyntaxError
	var badType *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntax):
		return lineOf(int(syntax.Offset) - 1), lineOf(int(syntax.Offset) - 1)
	case errors.As(err, &badType):
		return lineOf(int(badType.Offset) - 1), lineOf(int(badType.Offset) - 1)
	case errors.Is(err, io.ErrUnexpectedEOF): // cut off: the end is where it breaks
		return lineOf(len(raw)), lineOf(len(raw))
	}

	spans := fileSpans(raw)
	var span *fileSpan
	var panel *PanelError
	var field *FieldError
	switch {
	case errors.As(err, &panel):
		span = spans.at(fmt.Sprintf("panels/%d", panel.Index-1))
	case errors.As(err, &field):
		span = spans.at(field.Key)
	default:
		// encoding/json reports an unknown field by name only
		if _, quoted, ok := strings.Cut(err.Error(), "json: unknown field "); ok {
			if key, uerr := strconv.Unquote(quoted); uerr == nil {
				span = spans.unknown(key)
			}
		}
	}
	if span == nil {
		return 0, 0
	}
	from = lineOf(span.from)
	return from, max(from, lineOf(span.to-1))
}

// fileSpan is the byte range of one member or array element; path is its
// keys and indexes joined by "/" ("type", "panels/0", "panels/0/show_as").
type fileSpan struct {
	path     string
	from, to int
}

type fileSpanList []fileSpan

func (l fileSpanList) at(path string) *fileSpan {
	for i := range l {
		if l[i].path == path {
			return &l[i]
		}
	}
	return nil
}

// unknown finds the first member named key that its level does not allow:
// the same name can be legal elsewhere ("query" in a panel, not at the top).
func (l fileSpanList) unknown(key string) *fileSpan {
	for i := range l {
		parent, name := "", l[i].path
		if j := strings.LastIndex(name, "/"); j >= 0 {
			parent, name = name[:j], name[j+1:]
		}
		if name != key {
			continue
		}
		allowed := dashboardFileKeys
		switch {
		case parent == "exported_from":
			allowed = dashboardSourceKeys
		case strings.HasPrefix(parent, "panels/"):
			allowed = panelFileKeys
		}
		if !allowed[key] {
			return &l[i]
		}
	}
	return nil
}

var (
	dashboardFileKeys   = jsonKeys(reflect.TypeOf(DashboardFile{}))
	dashboardSourceKeys = jsonKeys(reflect.TypeOf(DashboardSource{}))
	panelFileKeys       = jsonKeys(reflect.TypeOf(PanelFile{}))
)

func jsonKeys(t reflect.Type) map[string]bool {
	keys := map[string]bool{}
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		keys[name] = true
	}
	return keys
}

// fileSpans walks raw by token, in document order. Best effort: on broken
// JSON it returns what it saw before the break.
func fileSpans(raw []byte) fileSpanList {
	var spans fileSpanList
	dec := json.NewDecoder(bytes.NewReader(raw))
	next := func() int { // where the next token starts
		i := int(dec.InputOffset())
		for i < len(raw) && strings.IndexByte(" \t\r\n,:", raw[i]) >= 0 {
			i++
		}
		return i
	}
	join := func(path, child string) string {
		if path == "" {
			return child
		}
		return path + "/" + child
	}
	var value func(path string) bool
	value = func(path string) bool {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		switch tok {
		case json.Delim('{'):
			for dec.More() {
				from := next()
				key, err := dec.Token()
				name, isKey := key.(string)
				if err != nil || !isKey {
					return false
				}
				child := join(path, name)
				at := len(spans)
				spans = append(spans, fileSpan{path: child, from: from})
				if !value(child) {
					return false
				}
				spans[at].to = int(dec.InputOffset())
			}
			_, err = dec.Token()
		case json.Delim('['):
			for i := 0; dec.More(); i++ {
				child := join(path, strconv.Itoa(i))
				at := len(spans)
				spans = append(spans, fileSpan{path: child, from: next()})
				if !value(child) {
					return false
				}
				spans[at].to = int(dec.InputOffset())
			}
			_, err = dec.Token()
		}
		return err == nil
	}
	value("")
	return spans
}
