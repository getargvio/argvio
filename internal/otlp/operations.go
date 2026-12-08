package otlp

import (
	"context"
	"regexp"
	"strings"

	"github.com/getargvio/argvio/internal/storage"
)

// The operation metric of long-running processes (allowlist
// cli.operation.duration). Its name's format is enforced by the schema's
// pattern; that it is a template and its cardinality per tenant are enforced
// here.
const (
	metricOperation   = "cli.operation.duration"
	attrOperationName = "cli.operation.name"
)

// defaultMaxOperationNames stands in for an unset Bounds cap.
const defaultMaxOperationNames = 200

var (
	uuidSegment = regexp.MustCompile(`^[0-9a-fA-F]{8}-?[0-9a-fA-F]{4}-?[0-9a-fA-F]{4}-?[0-9a-fA-F]{4}-?[0-9a-fA-F]{12}$`)
	hexSegment  = regexp.MustCompile(`^[0-9a-fA-F]{16,}$`)
)

// looksConcrete reports whether an operation name holds a segment that is a
// value rather than part of a template: a run of digits, a UUID, or a long
// hex string (a hash, an object id). Such a name means the SDK or the
// product sent a raw path ("/users/42") instead of its route
// ("/users/{id}"), and every value would otherwise become its own operation.
// Segments are split on "/", " " and ":" so "GET /users/42" and
// "/orders:9001" are caught; versions such as "v2" are not digits only.
func looksConcrete(name string) bool {
	for _, seg := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == ' ' || r == ':' }) {
		if isDigits(seg) || uuidSegment.MatchString(seg) || (hexSegment.MatchString(seg) && strings.ContainsAny(seg, "0123456789")) {
			return true
		}
	}
	return false
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// capOperations rewrites the name of every cli.operation.duration row that
// looks concrete, or that its tenant's vocabulary has no room for, to
// storage.OperationOther before the rows are stored. Like capCounters, an
// error fails the export before anything is stored.
func (p *Pipeline) capOperations(ctx context.Context, rows []storage.MetricRow) error {
	counts := map[string]int64{}
	var concrete int64
	for _, r := range rows {
		if r.MetricName != metricOperation {
			continue
		}
		name, _ := r.DatapointAttributes[attrOperationName].(string)
		if looksConcrete(name) {
			r.DatapointAttributes[attrOperationName] = storage.OperationOther
			concrete++
			continue
		}
		counts[name]++
	}
	if concrete > 0 {
		p.Log.Warn("otlp: "+metricOperation+" names that look like raw paths stored as \"other\": send route templates",
			"tenant_id", p.tenantUUID(), "data_points", concrete)
	}
	if len(counts) == 0 {
		return nil
	}
	limit := p.metricCaps().operationNames
	adm, err := p.Writer.AdmitOperations(ctx, p.tenantUUID(), counts, limit, p.now())
	if err != nil {
		return err
	}
	if adm.FoldedNames > 0 {
		p.Log.Warn("otlp: "+metricOperation+" names stored as \"other\": tenant reached its cap",
			"tenant_id", p.tenantUUID(), "folded_names", adm.FoldedNames, "max_operation_names_per_tenant", limit)
	}
	for _, r := range rows {
		if r.MetricName != metricOperation {
			continue
		}
		if name, _ := r.DatapointAttributes[attrOperationName].(string); !adm.Names[name] {
			r.DatapointAttributes[attrOperationName] = storage.OperationOther
		}
	}
	return nil
}
