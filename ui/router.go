package ui

import (
	"context"
	"net/http"
	"strconv"

	"github.com/n0rdy/pooml/common"
	"github.com/n0rdy/pooml/db"
	"github.com/n0rdy/pooml/ingestion"
	"github.com/n0rdy/pooml/services"
	"github.com/n0rdy/pooml/ui/templates"
	"github.com/n0rdy/pooml/utils"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"
	"github.com/justinas/nosurf"
	"github.com/rs/zerolog/log"
)

const (
	sessionCookieName   = "PoomlSession"
	sessionCookieMaxAge = 7 * 24 * 60 * 60 // seconds; matches the sessions service expiry
)

// Deps is everything the UI router needs; a struct because the positional
// constructor stopped scaling around the sixth parameter.
type Deps struct {
	Sessions      *services.SessionsService
	Throttling    *services.ThrottlingService
	ApiKeys       *services.ApiKeysService
	Settings      *services.SettingsService
	Alerts        *services.AlertsService
	Notifier      *services.NotificationService
	ScrapeTargets *services.ScrapeTargetsService
	Dashboards    *services.DashboardsService
	Backup        *services.BackupService
	Pools         *db.Pools
	Broadcaster   *ingestion.Broadcaster
	// batch-writer health for the Home attention card; nil reads as healthy
	LogWriter    *common.WriterHealth
	MetricWriter *common.WriterHealth
	// StreamCtx closes open SSE connections; main cancels it via the UI
	// server's RegisterOnShutdown. appCtx (stage 4) would fire too late:
	// Server.Shutdown waits on handlers first.
	StreamCtx         context.Context
	AuthSecret        string
	Env               string
	TrustProxyHeaders bool
	// POOML_PUBLIC_URL; empty = War Room links in notifications unavailable
	PublicURL string
}

type Router struct {
	Deps
	rail railCache
}

func NewRouter(d Deps) *Router {
	return &Router{Deps: d}
}

func (ur *Router) NewRouter() *chi.Mux {
	router := chi.NewRouter()

	router.Use(securityHeaders(ur.Env))
	router.Use(bodyLimit(maxUIBodyBytes))
	router.Use(csrfPrevention(ur.csrfErrorHandler, ur.Env))

	// unprotected: login + static assets (the login page needs CSS and the
	// favicon before any session exists; assets contain nothing sensitive)
	router.Get("/login", ur.loginPage)
	router.Get("/logo.png", ur.logo)
	router.Handle("/static/*", ur.staticHandler())
	router.With(loginThrottle(ur.Throttling, ur.TrustProxyHeaders)).Post("/login", ur.processLogin)

	// protected routes:
	router.With(sessionAuth(ur.Sessions)).
		Get("/", ur.homePage)

	router.With(sessionAuth(ur.Sessions)).
		Post("/logout", ur.processLogout)

	router.Route("/home", func(r chi.Router) {
		r.Use(sessionAuth(ur.Sessions)) // session auth for all home routes

		r.Get("/volume", ur.homePageVolumeSegment)
		r.Get("/errors", ur.homePageErrorsSegment)
		r.Get("/services", ur.homePageServicesSegment)
		r.Get("/metrics", ur.homePageMetricsSegment)
		r.Get("/metrics-services", ur.homePageMetricsServicesSegment)
		r.Get("/attention", ur.homePageAttentionSegment)
	})

	router.Route("/logs", func(r chi.Router) {
		r.Use(sessionAuth(ur.Sessions)) // session auth for all logs routes

		r.Get("/", ur.logsPage)
		r.With(sameOriginOnly).Get("/stream", ur.streamLogs)
		r.With(sameOriginOnly).Get("/export", ur.exportLogs)
		r.Get("/{id:[0-9]+}", ur.logDetailsPage)
	})

	router.Route("/alerts", func(r chi.Router) {
		r.Use(sessionAuth(ur.Sessions)) // session auth for all alerts routes

		r.Get("/", ur.alertsPage)
		r.Post("/", ur.createAlert)
		r.Get("/open", ur.openAlertQuery)
		r.Get("/{id}/edit", ur.editAlertPage)
		r.Put("/{id}", ur.updateAlert)
		r.Delete("/{id}", ur.deleteAlert)
		r.Post("/{id}/test", ur.dryRunAlert)
	})

	router.Route("/settings", func(r chi.Router) {
		r.Use(sessionAuth(ur.Sessions)) // session auth for all settings routes

		r.Get("/", ur.settingsPage)
		r.Put("/retention", ur.updateRetentionSettings)
		r.Put("/backup", ur.updateBackupSettings)
		r.Post("/backup/run", ur.runBackupNow)
		r.Post("/api-keys", ur.createApiKey)
		r.Delete("/api-keys/{id}", ur.deleteApiKey)
		r.Post("/pushover", ur.savePushover)
		r.Post("/pushover/test", ur.testPushover)
		r.Post("/campfire", ur.saveCampfire)
		r.Post("/campfire/test", ur.testCampfire)
		r.Post("/webhook", ur.saveWebhook)
		r.Post("/webhook/test", ur.testWebhook)
		r.Post("/scrape-targets", ur.createScrapeTarget)
		r.Post("/scrape-targets/{id}/toggle", ur.toggleScrapeTarget)
		r.Delete("/scrape-targets/{id}", ur.deleteScrapeTarget)
	})

	router.Route("/metrics-explorer", func(r chi.Router) {
		r.Use(sessionAuth(ur.Sessions))

		r.Get("/", ur.metricsExplorerPage)
		r.With(sameOriginOnly).Get("/export", ur.exportMetrics)
		r.With(sameOriginOnly).Get("/compile", ur.compileDSL)
		r.With(sameOriginOnly).Get("/filter-options", ur.filterOptions)
		r.Post("/save-panel", ur.saveExplorerPanel)
	})

	router.With(sessionAuth(ur.Sessions)).
		Get("/war-room", ur.warRoomPage)

	router.Route("/dashboards", func(r chi.Router) {
		r.Use(sessionAuth(ur.Sessions))

		r.Get("/", ur.dashboardsPage)
		r.Post("/", ur.createDashboard)
		r.Get("/import", ur.importPage)
		r.Post("/import", ur.importDashboard)
		r.Get("/{id:[0-9]+}/rename", ur.renameForm)
		r.Post("/{id:[0-9]+}/rename", ur.renameDashboard)
		r.Get("/{id:[0-9]+}", ur.dashboardPage)
		r.Delete("/{id:[0-9]+}", ur.deleteDashboard)
		r.With(sameOriginOnly).Get("/{id:[0-9]+}/export", ur.exportDashboard)
		r.Post("/{id:[0-9]+}/duplicate", ur.duplicateDashboard)
		r.Post("/{id:[0-9]+}/panels", ur.createPanel)
		r.Post("/{id:[0-9]+}/panels/{pid:[0-9]+}/move", ur.movePanel)
		r.Get("/{id:[0-9]+}/panels/{pid:[0-9]+}", ur.panelFragment)
		r.Put("/{id:[0-9]+}/panels/{pid:[0-9]+}", ur.updatePanel)
		r.Delete("/{id:[0-9]+}/panels/{pid:[0-9]+}", ur.deletePanel)
	})

	return router
}

// render writes a templ component with the given status. Render errors after
// the header is sent can only be logged.
func (ur *Router) render(w http.ResponseWriter, req *http.Request, status int, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	ctx := req.Context()
	// full pages carry the rail's service list; fragments have no shell
	if (req.Header.Get("HX-Request") != "true" || req.Header.Get("HX-History-Restore-Request") == "true") && ur.isAuthed(req) {
		ctx = templates.WithRail(ctx, ur.railServices(ctx))
	}
	if err := c.Render(ctx, w); err != nil {
		log.Error().Err(err).Str("path", req.URL.Path).Msg("template render failed")
	}
}

func (ur *Router) isAuthed(req *http.Request) bool {
	cookie, err := req.Cookie(sessionCookieName)
	return err == nil && ur.Sessions.IsSessionValid(cookie.Value)
}

func (ur *Router) setSessionCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   ur.Env == common.ProEnv,
		SameSite: http.SameSiteLaxMode,
	})
}

// Auth

func (ur *Router) loginPage(w http.ResponseWriter, req *http.Request) {
	if ur.isAuthed(req) {
		http.Redirect(w, req, "/", http.StatusSeeOther)
		return
	}
	kind, message := "", ""
	if req.URL.Query().Get("err") == "stale" {
		kind, message = "info", "That page went stale while you were away. Log in and you're right back."
	}
	ur.render(w, req, http.StatusOK, templates.LoginPage(kind, message, nosurf.Token(req)))
}

func (ur *Router) processLogin(w http.ResponseWriter, req *http.Request) {
	if err := req.ParseForm(); err != nil {
		ur.render(w, req, http.StatusBadRequest,
			templates.LoginPage("error", "That didn't come through right. Try again.", nosurf.Token(req)))
		return
	}
	secret := req.PostFormValue("secret")
	if !utils.SecureCompare(secret, ur.AuthSecret) {
		ur.Throttling.RecordFailure(utils.ClientIP(req, ur.TrustProxyHeaders))
		ur.render(w, req, http.StatusUnauthorized,
			templates.LoginPage("error", "That's not it. Deep breath, try again.", nosurf.Token(req)))
		return
	}

	sessionID, _ := ur.Sessions.CreateSession()
	ur.setSessionCookie(w, sessionID, sessionCookieMaxAge)
	http.Redirect(w, req, "/", http.StatusSeeOther)
}

func (ur *Router) processLogout(w http.ResponseWriter, req *http.Request) {
	if cookie, err := req.Cookie(sessionCookieName); err == nil {
		ur.Sessions.InvalidateSession(cookie.Value)
	}
	ur.setSessionCookie(w, "", -1)
	http.Redirect(w, req, "/login", http.StatusSeeOther)
}

// Home

func (ur *Router) homePage(w http.ResponseWriter, req *http.Request) {
	ur.render(w, req, http.StatusOK, templates.HomePage(nosurf.Token(req)))
}

// ----------------------------------------------------------------------------
// Handler stubs - implemented in their milestones (settings M4, logs M5,
// home fragments M7, alerts M8). All return 501 until wired.
// ----------------------------------------------------------------------------

// Home fragments live in ui/home.go; logs handlers in ui/logs.go and
// ui/stream.go.

// Alert handlers live in ui/alerts.go.

// Settings handlers (page + api keys here; channels in ui/settings.go).

func (ur *Router) settingsPage(w http.ResponseWriter, req *http.Request) {
	v, err := ur.settingsView(req, "", "")
	if err != nil {
		http.Error(w, "something went sideways, try again", http.StatusInternalServerError)
		return
	}
	ur.render(w, req, http.StatusOK, templates.SettingsPage(v, nosurf.Token(req)))
}

func (ur *Router) createApiKey(w http.ResponseWriter, req *http.Request) {
	if err := req.ParseForm(); err != nil {
		http.Redirect(w, req, "/settings", http.StatusSeeOther)
		return
	}
	newKey, createErr := ur.ApiKeys.Create(req.Context(), req.PostFormValue("label"))

	errMsg, status := "", http.StatusOK
	if createErr != nil {
		errMsg, status = createErr.Error(), http.StatusBadRequest
	}
	v, err := ur.settingsView(req, newKey, errMsg)
	if err != nil {
		http.Error(w, "something went sideways, try again", http.StatusInternalServerError)
		return
	}
	ur.render(w, req, status, templates.SettingsPage(v, nosurf.Token(req)))
}

func (ur *Router) deleteApiKey(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(req, "id"), 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := ur.ApiKeys.Revoke(req.Context(), id); err != nil {
		log.Error().Err(err).Int64("id", id).Msg("revoke api key")
		http.Error(w, "something went sideways, try again", http.StatusInternalServerError)
		return
	}
	keys, err := ur.ApiKeys.List(req.Context())
	if err != nil {
		http.Error(w, "something went sideways, try again", http.StatusInternalServerError)
		return
	}
	// HTMX swaps just the section
	ur.render(w, req, http.StatusOK, templates.ApiKeysSection(keys, "", "", nosurf.Token(req)))
}

func notImplemented(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotImplemented)
}
