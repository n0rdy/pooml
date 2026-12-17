package ui

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/n0rdy/pooml/services"
	"github.com/n0rdy/pooml/ui/templates"

	"github.com/go-chi/chi/v5"
	"github.com/justinas/nosurf"
	"github.com/rs/zerolog/log"
)

func (ur *Router) exportDashboard(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(req, "id"), 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f, err := ur.Dashboards.ExportDashboard(req.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		log.Error().Err(err).Int64("id", id).Msg("export dashboard")
		http.Error(w, "something went sideways, try again", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, exportFilename(f.Name, id)))
	if err := services.WriteDashboardFile(w, f); err != nil {
		log.Error().Err(err).Int64("id", id).Msg("write dashboard export")
	}
}

// exportFilename must be ASCII: header bytes decode as Latin-1 in browsers
// (CONTEXT.md > Static Assets).
func exportFilename(name string, id int64) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	slug := strings.TrimSuffix(b.String(), "-")
	if slug == "" {
		slug = strconv.FormatInt(id, 10)
	}
	return "pooml-dashboard-" + slug + ".json"
}

func (ur *Router) importPage(w http.ResponseWriter, req *http.Request) {
	ur.renderImport(w, req, "", templates.ImportDraft{}, http.StatusOK)
}

func (ur *Router) renderImport(w http.ResponseWriter, req *http.Request, errMsg string, draft templates.ImportDraft, status int) {
	ur.render(w, req, status, templates.DashboardImportPage(errMsg, draft, importMaxBytes, nosurf.Token(req)))
}

// importDashboard imports straight away when nothing is in the way. It stops
// on a choice page (carrying the raw file, re-parsed on the second POST) when
// the file was exported from a dashboard still here, or its name is taken.
func (ur *Router) importDashboard(w http.ResponseWriter, req *http.Request) {
	raw, err := importPayload(req)
	if err != nil {
		ur.renderImport(w, req, err.Error(), templates.ImportDraft{}, http.StatusBadRequest)
		return
	}
	// the payload goes back into the paste box with the lines the error is
	// about marked, so a typo is found and fixed in place
	fail := func(err error) {
		draft := templates.ImportDraft{Text: string(raw)}
		draft.ErrFrom, draft.ErrTo = services.LocateFileError(raw, err)
		msg := "Import failed: " + err.Error()
		switch {
		case draft.ErrFrom > 0 && draft.ErrTo > draft.ErrFrom:
			msg += fmt.Sprintf(" (lines %d to %d)", draft.ErrFrom, draft.ErrTo)
		case draft.ErrFrom > 0:
			msg += fmt.Sprintf(" (line %d)", draft.ErrFrom)
		}
		ur.renderImport(w, req, msg, draft, http.StatusBadRequest)
	}
	oops := func(err error, what string) {
		log.Error().Err(err).Msg("import: " + what)
		http.Error(w, "something went sideways, try again", http.StatusInternalServerError)
	}
	mode := req.PostFormValue("mode")
	if mode != "" && mode != "replace" && mode != "new" {
		fail(errors.New("unknown import mode"))
		return
	}
	f, err := services.ParseDashboardFile(raw)
	if err == nil && f.Type == "metrics" {
		err = ur.snapshotImportDSL(req, &f)
	}
	if err != nil {
		fail(err)
		return
	}
	ctx := req.Context()

	var source *services.Dashboard
	if f.ExportedFrom != nil {
		d, err := ur.Dashboards.GetDashboard(ctx, f.ExportedFrom.ID)
		switch {
		case err == nil && f.Matches(d):
			source = &d
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			oops(err, "look up the source dashboard")
			return
		}
	}

	// choose renders the choice page; nameErr is why the last name was refused
	choose := func(nameErr string) {
		choice := templates.ImportChoice{File: f, Source: source, Raw: string(raw), NameErr: nameErr}
		if source != nil {
			panels, err := ur.Dashboards.ListPanels(ctx, source.ID)
			if err != nil {
				oops(err, "list the source's panels")
				return
			}
			choice.SourcePanels = len(panels)
		}
		if holder, err := ur.Dashboards.DashboardByName(ctx, f.Name); err == nil {
			choice.NameHolder = &holder
		} else if !errors.Is(err, sql.ErrNoRows) {
			oops(err, "look up the name")
			return
		}
		if choice.NewName, err = ur.Dashboards.FreeDashboardName(ctx, f.Name); err != nil {
			oops(err, "find a free name")
			return
		}
		status := http.StatusOK
		if nameErr != "" {
			status = http.StatusBadRequest
		}
		ur.render(w, req, status, templates.DashboardImportChoicePage(choice, nosurf.Token(req)))
	}

	var replaceID int64
	nameFromForm := false
	switch mode {
	case "replace":
		if source == nil {
			fail(errors.New("the dashboard this file was exported from no longer exists here"))
			return
		}
		replaceID = source.ID
	case "new":
		if name := strings.TrimSpace(req.PostFormValue("name")); name != "" {
			f.Name, nameFromForm = name, true
		}
	default:
		_, err := ur.Dashboards.DashboardByName(ctx, f.Name)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			oops(err, "look up the name")
			return
		}
		if source != nil || err == nil {
			choose("")
			return
		}
	}

	id, err := ur.Dashboards.ImportDashboard(ctx, f, replaceID)
	var taken *services.NameTakenError
	var field *services.FieldError
	switch {
	case errors.As(err, &taken) && mode == "new":
		choose(err.Error())
		return
	case errors.As(err, &field) && field.Key == "name" && nameFromForm:
		// the typed name is the problem, not the file: say so beside the field
		choose(err.Error())
		return
	case errors.As(err, &taken):
		// a replace whose file was renamed onto another dashboard's name: the
		// fix is in the file, so point at its name line
		fail(&services.FieldError{Key: "name", Err: err})
		return
	case err != nil:
		fail(err)
		return
	}
	http.Redirect(w, req, fmt.Sprintf("/dashboards/%d", id), http.StatusSeeOther)
}

// importPayload takes the uploaded file, else the pasted text. Size is not
// checked here: bodyLimit refuses anything over 1 MiB before this runs.
func importPayload(req *http.Request) ([]byte, error) {
	if err := req.ParseMultipartForm(1 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return nil, errors.New("couldn't read the upload")
	}
	file, _, err := req.FormFile("file")
	if err == nil {
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil {
			return nil, errors.New("couldn't read the uploaded file")
		}
		// trimmed and BOM-free: line numbers must match what the paste box
		// shows, and HTML drops a newline that opens a textarea
		if data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))); len(data) > 0 {
			return data, nil
		}
	}
	if text := strings.TrimSpace(req.PostFormValue("json")); text != "" {
		return []byte(text), nil
	}
	return nil, errors.New("choose an exported dashboard file, or paste its JSON")
}

// snapshotImportDSL gives quick-query panels the same stored snapshot the
// panel form would (the file carries none: see services.PanelFile).
func (ur *Router) snapshotImportDSL(req *http.Request, f *services.DashboardFile) error {
	for i := range f.Panels {
		pf := &f.Panels[i]
		p := services.Panel{DSL: strings.TrimSpace(pf.QuickQuery)}
		if err := ur.applyPanelDSL(req, &p); err != nil {
			return &services.PanelError{Index: i + 1, Title: pf.Title, Err: err}
		}
		if p.DSL != "" {
			pf.Query = services.SQLText(p.Query)
		}
	}
	return nil
}

func (ur *Router) duplicateDashboard(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(req, "id"), 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	newID, err := ur.Dashboards.DuplicateDashboard(req.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		log.Error().Err(err).Int64("id", id).Msg("duplicate dashboard")
		http.Error(w, "something went sideways, try again", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, req, fmt.Sprintf("/dashboards/%d", newID), http.StatusSeeOther)
}

// movePanel answers 204: the client moves the card node itself, so no panel
// re-runs its query and no chart canvas is swapped out. 409 means the page's
// order is stale, and the client reloads.
func (ur *Router) movePanel(w http.ResponseWriter, req *http.Request) {
	dashboardID, err1 := strconv.ParseInt(chi.URLParam(req, "id"), 10, 64)
	panelID, err2 := strconv.ParseInt(chi.URLParam(req, "pid"), 10, 64)
	dir := req.PostFormValue("dir")
	// neighbour is the panel the page shows next to this one; absent = unchecked
	neighbour, err3 := int64(0), error(nil)
	if v := req.PostFormValue("neighbour"); v != "" {
		neighbour, err3 = strconv.ParseInt(v, 10, 64)
	}
	if err1 != nil || err2 != nil || err3 != nil || (dir != "earlier" && dir != "later") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	err := ur.Dashboards.MovePanel(req.Context(), dashboardID, panelID, dir == "earlier", neighbour)
	if errors.Is(err, services.ErrPanelNotFound) {
		http.NotFound(w, req)
		return
	}
	if errors.Is(err, services.ErrOrderChanged) {
		// the page is stale (another tab): it reloads on anything but 204
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		log.Error().Err(err).Int64("panel", panelID).Msg("move panel")
		http.Error(w, "something went sideways, try again", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// renameForm swaps the dashboard header for its edit form.
func (ur *Router) renameForm(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(req, "id"), 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	d, err := ur.Dashboards.GetDashboard(req.Context(), id)
	if err != nil {
		http.NotFound(w, req)
		return
	}
	edit := templates.DashboardEdit{Name: d.Name, Description: d.Description}
	ur.render(w, req, http.StatusOK, templates.DashboardHeader(d, &edit, nosurf.Token(req)))
}

func (ur *Router) renameDashboard(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(req, "id"), 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	edit := templates.DashboardEdit{Name: strings.TrimSpace(req.PostFormValue("name")), Description: req.PostFormValue("description")}
	err = ur.Dashboards.UpdateDashboard(req.Context(), id, edit.Name, edit.Description)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		// the form comes back as typed, with the reason beside the field
		edit.Err = err.Error()
		ur.renderDashboardWith(w, req, "", &edit, nil, http.StatusBadRequest)
		return
	}
	http.Redirect(w, req, fmt.Sprintf("/dashboards/%d", id), http.StatusSeeOther)
}
