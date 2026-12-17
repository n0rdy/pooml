package ui

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"

	"github.com/n0rdy/pooml/common"
	"github.com/n0rdy/pooml/services"
	"github.com/n0rdy/pooml/ui/templates"
	"github.com/n0rdy/pooml/utils"

	"github.com/a-h/templ"
	"github.com/justinas/nosurf"
	"github.com/rs/zerolog/log"
)

func newNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand failure means the process is unusable anyway
	}
	return base64.StdEncoding.EncodeToString(b)
}

// securityHeaders middleware sets HTTP security headers on every UI response.
// script-src is nonce-based (no 'unsafe-inline'): every inline <script> in
// the templates carries nonce={ templ.GetNonce(ctx) }, so an injected script
// from a hypothetical escaping gap never executes. htmx needs no inline
// allowance (we use none of its eval-dependent features). style-src keeps
// 'unsafe-inline' for the template <style> blocks - style injection is not
// the threat CSP is load-bearing for here.
func securityHeaders(env string) func(http.Handler) http.Handler {
	cspTemplate := strings.Join([]string{
		"default-src 'self'",
		// no CDN hosts anywhere: every asset is vendored + embedded, so a
		// page that tries to reach one is a bug (or an injection)
		"script-src 'self' 'nonce-%s'",
		"style-src 'self' 'unsafe-inline'",
		"img-src 'self' data:",
		"font-src 'self' data:",
		"connect-src 'self'",
		"object-src 'none'",
		"frame-src 'none'",
		"frame-ancestors 'none'",
		"base-uri 'self'",
		"form-action 'self'",
	}, "; ")

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			nonce := newNonce()
			req = req.WithContext(templ.WithNonce(req.Context(), nonce))
			h := w.Header()
			h.Set("Content-Security-Policy", fmt.Sprintf(cspTemplate, nonce))
			h.Set("X-Frame-Options", "DENY")
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Referrer-Policy", "same-origin")
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
			// authenticated pages carry API-key labels, log content, channel
			// config; keep them out of the disk cache so Back after logout on a
			// shared machine can't re-render them. Static assets reset this to a
			// public max-age in their own handler.
			h.Set("Cache-Control", "no-store")
			if env == common.ProEnv {
				h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			}
			next.ServeHTTP(w, req)
		})
	}
}

// maxUIBodyBytes caps UI request bodies. UI forms are tiny (secrets, SQL,
// settings); without this, handlers fall back to net/http's 10 MB form default
// (5x the ingest cap), and nosurf reads the whole body for its token before the
// CSRF check runs - an unauthenticated 10 MB parse on /login.
const maxUIBodyBytes = 1 << 20

// bodyLimit refuses a body declared over the cap before anything reads it, and
// caps the rest (chunked, no declared length) at read time. Must sit before
// csrfPrevention: nosurf reads the body for its token, so the cap has to be
// in place first, and a cap tripping THERE surfaced as a fake CSRF failure.
func bodyLimit(max int64) func(http.Handler) http.Handler {
	tooLarge := fmt.Sprintf("request too large: the limit is %d KiB", max>>10)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.ContentLength > max {
				http.Error(w, tooLarge, http.StatusRequestEntityTooLarge)
				return
			}
			if req.Body != nil {
				req.Body = http.MaxBytesReader(w, req.Body, max)
			}
			next.ServeHTTP(w, req)
		})
	}
}

// loginThrottle blocks login attempts from IPs past the failure threshold.
// Renders the full login page at 429 rather than a bare error, so a locked-out
// human still sees a recognizable screen.
func loginThrottle(throttlingService *services.ThrottlingService, trustProxyHeaders bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ip := utils.ClientIP(req, trustProxyHeaders)
			if throttlingService.IsLocked(ip) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusTooManyRequests)
				page := templates.LoginPage("throttled",
					"Too many attempts. The door is locked for a minute - catch your breath.",
					nosurf.Token(req))
				if err := page.Render(req.Context(), w); err != nil {
					log.Error().Err(err).Msg("throttle page render failed")
				}
				return
			}
			next.ServeHTTP(w, req)
		})
	}
}

// sameOriginOnly refuses requests another site initiated. The session cookie is
// SameSite=Lax, so it rides cross-site top-level GETs: a foreign page could
// point a popup at an export URL and read log content one bit at a time from
// "errored page vs download". Absent header (old browser, curl) passes.
// Browsers send it only in secure contexts, so this rests on session cookies
// being Secure in pro; under the local env over plain HTTP it does nothing.
func sameOriginOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Header.Get("Sec-Fetch-Site") {
		case "", "same-origin", "none":
			next.ServeHTTP(w, req)
		default:
			http.Error(w, "open this from inside pooml", http.StatusForbidden)
		}
	})
}

// sessionAuth middleware for UI routes
func sessionAuth(sessionsService *services.SessionsService) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			sessionCookie, err := req.Cookie("PoomlSession")
			if err != nil || !sessionsService.IsSessionValid(sessionCookie.Value) {
				toLogin(w, req)
				return
			}
			next.ServeHTTP(w, req)
		})
	}
}

// toLogin sends a signed-out caller to the login page. An HTMX fragment
// request must not get a 3xx: fetch follows it and the login page is swapped
// INTO the card that asked. HX-Redirect on a non-3xx moves the whole page.
func toLogin(w http.ResponseWriter, req *http.Request) {
	if req.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", "/login")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(w, req, "/login", http.StatusFound)
}

// csrfPrevention middleware to protect against CSRF attacks.
// Note: nosurf v1.2 additionally requires every unsafe request to carry one of
// Sec-Fetch-Site/Origin/Referer and match the host. Browsers always send one
// on form posts and HTMX requests; bare HTTP clients (tests, curl) must set
// Origin explicitly or they fail with ErrNoReferer.
func csrfPrevention(csrfFailureHandler func(w http.ResponseWriter, r *http.Request), env string) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		csrfHandler := nosurf.New(next)
		csrfHandler.SetBaseCookie(http.Cookie{
			HttpOnly: true,
			Path:     "/",
			Secure:   env == common.ProEnv,
			SameSite: http.SameSiteLaxMode,
		})

		csrfHandler.SetFailureHandler(http.HandlerFunc(csrfFailureHandler))

		// we are using HTTP in local env, so we need to disable the Secure flag check
		if env == common.LocalEnv {
			csrfHandler.SetIsTLSFunc(func(r *http.Request) bool {
				return false
			})
		}
		return csrfHandler
	}
}
