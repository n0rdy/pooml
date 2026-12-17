package ui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/n0rdy/pooml/ui/templates"
)

// All frontend assets ship inside the binary: styles.css (built by
// ui/assets, committed) and vendor/ (tools/vendor-assets.sh, committed).
// No CDN is ever contacted - pooml works fully offline.
//
//go:embed static
var staticFS embed.FS

//go:embed static/logo.png
var logoPNG []byte

func init() {
	if b, err := staticFS.ReadFile("static/styles.css"); err == nil {
		sum := sha256.Sum256(b)
		templates.StaticVersion = hex.EncodeToString(sum[:8])
	}
}

func (ur *Router) logo(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(logoPNG)
}

func (ur *Router) staticHandler() http.Handler {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err) // embed guarantees the directory exists
	}
	files := http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		if serveGzipped(w, req, sub) {
			return
		}
		files.ServeHTTP(w, req)
	})
}

var gzipTypes = map[string]string{
	".js":  "text/javascript; charset=utf-8",
	".css": "text/css; charset=utf-8",
}

// path -> gzipped bytes. Compressed on first request, not at startup: the
// editor and chart code is 1.9 MB raw, and not every install sits behind a
// compressing proxy.
var gzipCache sync.Map

func acceptsGzip(headers []string) bool {
	star := false
	for _, h := range headers {
		for part := range strings.SplitSeq(h, ",") {
			coding, params, _ := strings.Cut(part, ";")
			coding = strings.ToLower(strings.TrimSpace(coding))
			if coding != "gzip" && coding != "*" {
				continue
			}
			ok := true
			if q, found := strings.CutPrefix(strings.ToLower(strings.TrimSpace(params)), "q="); found {
				f, err := strconv.ParseFloat(strings.TrimSpace(q), 64)
				ok = err == nil && f > 0
			}
			if coding == "gzip" {
				return ok
			}
			star = ok
		}
	}
	return star
}

func serveGzipped(w http.ResponseWriter, req *http.Request, sub fs.FS) bool {
	name := strings.TrimPrefix(req.URL.Path, "/static/")
	ctype, ok := gzipTypes[path.Ext(name)]
	if !ok || !fs.ValidPath(name) {
		return false
	}
	// on the plain response too, or a shared cache hands one to the other
	w.Header().Add("Vary", "Accept-Encoding")
	if req.Header.Get("Range") != "" || !acceptsGzip(req.Header.Values("Accept-Encoding")) {
		return false
	}
	body, hit := gzipCache.Load(name)
	if !hit {
		raw, err := fs.ReadFile(sub, name)
		if err != nil {
			return false // the file server answers the 404
		}
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		zw.Write(raw)
		zw.Close()
		body, _ = gzipCache.LoadOrStore(name, buf.Bytes())
	}
	b := body.([]byte)
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	if req.Method != http.MethodHead {
		w.Write(b)
	}
	return true
}
