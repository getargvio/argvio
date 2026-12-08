package storage

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// OperationOther is what a cli.operation.name is stored as once the tenant's
// vocabulary is full, or when it looks like a concrete path rather than a
// template.
const OperationOther = "other"

// operationVocabulary caps cli.operation.name per tenant (migration 0026).
// Operations carry no label, so admission only ever uses the names and
// overflow tables; labels and dims name no table.
var operationVocabulary = vocabulary{
	noun: "operation", names: "operation_names", overflow: "operation_overflow", nameColumn: "operation_name",
}

// AdmitOperations is AdmitCounters for cli.operation.name, against
// operation_names and operation_overflow. counts' keys never carry a label.
func (w *Writer) AdmitOperations(ctx context.Context, tenantID uuid.UUID, names map[string]int64, nameLimit int, at time.Time) (CounterAdmission, error) {
	counts := make(map[CounterKey]int64, len(names))
	for n, c := range names {
		counts[CounterKey{Name: n}] = c
	}
	return w.admit(ctx, operationVocabulary, tenantID, counts, nameLimit, 1, at)
}
