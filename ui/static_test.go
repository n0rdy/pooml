package ui_test

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"slices"
	"testing"
)

func TestStaticGzip(t *testing.T) {
	cl := newClient(t)
	raw, err := os.ReadFile("static/styles.css") // the embedded file, read from the package dir
	if err != nil {
		t.Fatal(err)
	}
	// DisableCompression: the client must not ask for gzip on its own, or
	// undo it, so the test sees exactly what goes over the wire
	hc := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	fetch := func(path string, hdr map[string]string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, cl.srv.URL+path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	resp, body := fetch("/static/styles.css", map[string]string{"Accept-Encoding": "gzip"})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "gzip" || !slices.Contains(resp.Header.Values("Vary"), "Accept-Encoding") {
		t.Fatalf("gzip response: %d, headers %v", resp.StatusCode, resp.Header)
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if !bytes.Equal(plain, raw) {
		t.Errorf("gunzipped stylesheet differs from the embedded file (%d vs %d bytes)", len(plain), len(raw))
	}
	if len(body) >= len(raw)/2 {
		t.Errorf("gzip saved too little: %d of %d bytes", len(body), len(raw))
	}

	// a client that did not ask, or refused, gets the file as is. Vary rides
	// on that answer too, so a shared cache keeps the two apart.
	for _, enc := range []string{"", "gzip;q=0", "br, gzip; q=0.0", "identity, *;q=0"} {
		hdr := map[string]string{}
		if enc != "" {
			hdr["Accept-Encoding"] = enc
		}
		resp, body = fetch("/static/styles.css", hdr)
		if resp.Header.Get("Content-Encoding") != "" || !bytes.Equal(body, raw) {
			t.Errorf("Accept-Encoding %q: encoding %q, %d bytes", enc, resp.Header.Get("Content-Encoding"), len(body))
		}
		if !slices.Contains(resp.Header.Values("Vary"), "Accept-Encoding") {
			t.Errorf("Accept-Encoding %q: plain response has no Vary", enc)
		}
	}
	for _, enc := range []string{"GZIP", "br;q=1.0, gzip;q=0.5", "*", "deflate, gzip;q=1"} {
		if resp, _ = fetch("/static/styles.css", map[string]string{"Accept-Encoding": enc}); resp.Header.Get("Content-Encoding") != "gzip" {
			t.Errorf("Accept-Encoding %q: want gzip", enc)
		}
	}
	// a range of the compressed bytes would be useless to the caller
	resp, _ = fetch("/static/styles.css", map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-9"})
	if resp.Header.Get("Content-Encoding") != "" {
		t.Errorf("ranged request came back gzipped")
	}
	// images are already compressed, and a miss is still a 404
	resp, _ = fetch("/static/logo.png", map[string]string{"Accept-Encoding": "gzip"})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "" {
		t.Errorf("logo: %d, encoding %q", resp.StatusCode, resp.Header.Get("Content-Encoding"))
	}
	for _, p := range []string{"/static/nope.js", "/static/../static.go", "/static/%2e%2e/static.go"} {
		if resp, _ = fetch(p, map[string]string{"Accept-Encoding": "gzip"}); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, resp.StatusCode)
		}
	}
}
