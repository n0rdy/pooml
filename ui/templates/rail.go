package templates

import "context"

type RailServiceRow struct {
	Service string
	Errors  int64
}

type railCtxKey struct{}

// WithRail hands the shell its service list through the request context, so
// no page template has to carry it.
func WithRail(ctx context.Context, rows []RailServiceRow) context.Context {
	return context.WithValue(ctx, railCtxKey{}, rows)
}

func railRows(ctx context.Context) []RailServiceRow {
	rows, _ := ctx.Value(railCtxKey{}).([]RailServiceRow)
	return rows
}
