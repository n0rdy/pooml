package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/n0rdy/pooml/db"
	"github.com/n0rdy/pooml/query"
)

// Metrics panels pick a chart shape; logs panels pick a KIND - stream is the
// primary logs use case ("show me my errors"), chart covers aggregations,
// number a single count.
var (
	metricsPanelKinds = map[string]bool{"": true, "line": true, "bar": true, "stat": true}
	logsPanelKinds    = map[string]bool{"stream": true, "chart": true, "number": true}
)

// Dashboard is TYPED: it shows one signal ("logs" or "metrics") and every
// panel in it validates against that signal's scope. Decided after the
// untyped design kept forcing the UI to ask "which signal?" per panel -
// architectural answer over UI patches; cross-signal screens are the future
// War Room's job.
type Dashboard struct {
	ID          int64
	Name        string
	Type        string
	Description string
	CreatedAt   int64
}

var dashboardTypes = map[string]bool{"logs": true, "metrics": true}

type Panel struct {
	ID          int64
	DashboardID int64
	Title       string
	Query       string
	ChartType   string // "" = auto-detect from result shape
	Position    int64
	Width       int64 // 1-3 grid columns

	// assisted inputs, remembered for editing parity with the explorer/logs
	// page. FTS combines into Query at render (logs). With a DSL (metrics),
	// the DSL is what runs: Query is a save-time snapshot, NEVER executed.
	DSL string
	FTS string
	Op  string // "and" (default) or "or": how FTS combines with the SQL
}

type DashboardsService struct {
	metaDB *sql.DB
}

func NewDashboardsService(metaDB *sql.DB) *DashboardsService {
	return &DashboardsService{metaDB: metaDB}
}

// NameTakenError: dashboard names are unique, ignoring ASCII case. The
// dashboards_name_unique index enforces it; this is that refusal, named.
type NameTakenError struct{ Name string }

func (e *NameTakenError) Error() string {
	return fmt.Sprintf("a dashboard named %q already exists", e.Name)
}

func nameTaken(err error, name string) error {
	if db.IsUniqueViolation(err) {
		return &NameTakenError{Name: name}
	}
	return err
}

func validateDashboardName(name string) error {
	if name == "" || len(name) > 100 {
		return errors.New("name must be 1-100 characters")
	}
	return nil
}

func validateDashboardType(dtype string) error {
	if !dashboardTypes[dtype] {
		return errors.New("a dashboard shows logs or metrics, pick one")
	}
	return nil
}

func validateDashboard(name, dtype string) error {
	if err := validateDashboardName(name); err != nil {
		return err
	}
	return validateDashboardType(dtype)
}

func (s *DashboardsService) CreateDashboard(ctx context.Context, name, dtype, description string) (int64, error) {
	name = strings.TrimSpace(name)
	if err := validateDashboard(name, dtype); err != nil {
		return 0, err
	}
	res, err := s.metaDB.ExecContext(ctx,
		"INSERT INTO dashboards (name, type, description, created_at) VALUES (?, ?, ?, ?)",
		name, dtype, strings.TrimSpace(description), time.Now().UnixMilli())
	if err != nil {
		return 0, nameTaken(err, name)
	}
	return res.LastInsertId()
}

// UpdateDashboard renames. The type never changes: every panel was validated
// against it.
func (s *DashboardsService) UpdateDashboard(ctx context.Context, id int64, name, description string) error {
	name = strings.TrimSpace(name)
	if err := validateDashboardName(name); err != nil {
		return err
	}
	res, err := s.metaDB.ExecContext(ctx, "UPDATE dashboards SET name = ?, description = ? WHERE id = ?",
		name, strings.TrimSpace(description), id)
	if err != nil {
		return nameTaken(err, name)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DashboardByName matches the way the unique index does; sql.ErrNoRows when
// the name is free.
func (s *DashboardsService) DashboardByName(ctx context.Context, name string) (Dashboard, error) {
	var d Dashboard
	err := s.metaDB.QueryRowContext(ctx,
		"SELECT id, name, type, COALESCE(description, ''), created_at FROM dashboards WHERE name = ? COLLATE NOCASE", strings.TrimSpace(name)).
		Scan(&d.ID, &d.Name, &d.Type, &d.Description, &d.CreatedAt)
	return d, err
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// freeName returns the first of candidate(1), candidate(2)... no dashboard has.
func freeName(ctx context.Context, q rowQuerier, candidate func(n int) string) (string, error) {
	for n := 1; ; n++ {
		name := candidate(n)
		var taken bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM dashboards WHERE name = ? COLLATE NOCASE)", name).Scan(&taken); err != nil {
			return "", err
		}
		if !taken {
			return name, nil
		}
	}
}

// FreeDashboardName is name if nobody has it, else "name (2)", "name (3)"...
func (s *DashboardsService) FreeDashboardName(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	return freeName(ctx, s.metaDB, func(n int) string {
		if n == 1 {
			return name
		}
		return withSuffix(name, fmt.Sprintf(" (%d)", n))
	})
}

// withSuffix trims name on a rune boundary so the result fits the 100-byte cap.
func withSuffix(name, suffix string) string {
	for len(name)+len(suffix) > 100 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.TrimSpace(name) + suffix
}

func (s *DashboardsService) ListDashboards(ctx context.Context) ([]Dashboard, error) {
	rows, err := s.metaDB.QueryContext(ctx,
		"SELECT id, name, type, COALESCE(description, ''), created_at FROM dashboards ORDER BY name, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Dashboard
	for rows.Next() {
		var d Dashboard
		if err := rows.Scan(&d.ID, &d.Name, &d.Type, &d.Description, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *DashboardsService) GetDashboard(ctx context.Context, id int64) (Dashboard, error) {
	return getDashboard(ctx, s.metaDB, id)
}

// getDashboard reads through q, so a transaction can read the row it is
// about to change (sql.ErrNoRows when it is gone).
func getDashboard(ctx context.Context, q rowQuerier, id int64) (Dashboard, error) {
	var d Dashboard
	err := q.QueryRowContext(ctx,
		"SELECT id, name, type, COALESCE(description, ''), created_at FROM dashboards WHERE id = ?", id).
		Scan(&d.ID, &d.Name, &d.Type, &d.Description, &d.CreatedAt)
	return d, err
}

// DeleteDashboard relies on ON DELETE CASCADE for the panels (foreign_keys=ON
// is a meta-pool pragma).
func (s *DashboardsService) DeleteDashboard(ctx context.Context, id int64) error {
	_, err := s.metaDB.ExecContext(ctx, "DELETE FROM dashboards WHERE id = ?", id)
	return err
}

// PanelScope maps a dashboard's type to the validation scope its panels get.
func PanelScope(dashboardType string) query.Scope {
	if dashboardType == "logs" {
		return query.ScopeLogs
	}
	return query.ScopeMetrics
}

func (s *DashboardsService) validatePanel(ctx context.Context, p *Panel) error {
	d, err := s.GetDashboard(ctx, p.DashboardID)
	if err != nil {
		return errors.New("dashboard not found")
	}
	return validatePanelFor(d.Type, p)
}

func validatePanelFor(dtype string, p *Panel) error {
	p.Title = strings.TrimSpace(p.Title)
	p.Query = strings.TrimSpace(p.Query)
	if p.Title == "" || len(p.Title) > 100 {
		return errors.New("title must be 1-100 characters")
	}
	if p.DSL != "" {
		if dtype == "logs" {
			return errors.New("the quick query is for metrics panels, a logs panel can't have one")
		}
		if _, err := query.ParseDSL(p.DSL); err != nil {
			return fmt.Errorf("quick query: %w", err)
		}
	}
	var v *query.Validated
	// a quick query that can't compile yet (no data to pivot on) has no snapshot
	if p.DSL == "" || p.Query != "" {
		var err error
		if v, err = query.ValidateIn(p.Query, PanelScope(dtype)); err != nil {
			return fmt.Errorf("query (this is a %s dashboard): %w", dtype, err)
		}
	}
	if dtype == "logs" {
		if p.ChartType == "" {
			p.ChartType = "stream"
		}
		if p.Op != "or" {
			p.Op = "and"
		}
		if !logsPanelKinds[p.ChartType] {
			return errors.New("a logs panel shows a stream, a chart, or a number")
		}
		if p.ChartType == "stream" && v.Shape != query.ShapeLogViewer {
			return errors.New("a stream panel lists raw log lines - aggregations belong in a chart or number panel")
		}
	} else if !metricsPanelKinds[p.ChartType] {
		return errors.New("chart type must be line, bar, stat, or auto")
	}
	if p.Width < 1 || p.Width > 3 {
		return errors.New("width must be 1-3 columns")
	}
	return nil
}

func (s *DashboardsService) CreatePanel(ctx context.Context, p Panel) error {
	if err := s.validatePanel(ctx, &p); err != nil {
		return err
	}
	_, err := s.metaDB.ExecContext(ctx,
		`INSERT INTO dashboard_panels (dashboard_id, title, query, chart_type, position, width, dsl, fts, op)
		 VALUES (?, ?, ?, ?, COALESCE((SELECT MAX(position) + 1 FROM dashboard_panels WHERE dashboard_id = ?), 0), ?, ?, ?, ?)`,
		p.DashboardID, p.Title, p.Query, nullIfEmpty(p.ChartType), p.DashboardID, p.Width, nullIfEmpty(p.DSL), nullIfEmpty(p.FTS), nullIfEmpty(p.Op))
	return err
}

func (s *DashboardsService) UpdatePanel(ctx context.Context, p Panel) error {
	if err := s.validatePanel(ctx, &p); err != nil {
		return err
	}
	res, err := s.metaDB.ExecContext(ctx,
		"UPDATE dashboard_panels SET title = ?, query = ?, chart_type = ?, width = ?, dsl = ?, fts = ?, op = ? WHERE id = ? AND dashboard_id = ?",
		p.Title, p.Query, nullIfEmpty(p.ChartType), p.Width, nullIfEmpty(p.DSL), nullIfEmpty(p.FTS), nullIfEmpty(p.Op), p.ID, p.DashboardID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("panel not found")
	}
	return nil
}

func (s *DashboardsService) DeletePanel(ctx context.Context, dashboardID, panelID int64) error {
	_, err := s.metaDB.ExecContext(ctx,
		"DELETE FROM dashboard_panels WHERE id = ? AND dashboard_id = ?", panelID, dashboardID)
	return err
}

const panelColumns = "id, dashboard_id, title, query, COALESCE(chart_type, ''), position, width, COALESCE(dsl, ''), COALESCE(fts, ''), COALESCE(op, '')"

func scanPanel(row interface{ Scan(...any) error }) (Panel, error) {
	var p Panel
	err := row.Scan(&p.ID, &p.DashboardID, &p.Title, &p.Query, &p.ChartType, &p.Position, &p.Width, &p.DSL, &p.FTS, &p.Op)
	return p, err
}

func (s *DashboardsService) GetPanel(ctx context.Context, dashboardID, panelID int64) (Panel, error) {
	return scanPanel(s.metaDB.QueryRowContext(ctx,
		"SELECT "+panelColumns+" FROM dashboard_panels WHERE id = ? AND dashboard_id = ?", panelID, dashboardID))
}

func (s *DashboardsService) ListPanels(ctx context.Context, dashboardID int64) ([]Panel, error) {
	rows, err := s.metaDB.QueryContext(ctx,
		"SELECT "+panelColumns+" FROM dashboard_panels WHERE dashboard_id = ? ORDER BY position, id", dashboardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Panel
	for rows.Next() {
		p, err := scanPanel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
