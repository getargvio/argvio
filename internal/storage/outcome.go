package storage

// Outcomes a CLI can declare for a run (cli.command.outcome).
const (
	OutcomeSuccess = "success"
	OutcomeFailure = "failure"
)

// failedExpr is the SQL for whether a run failed, over the outcome and
// exit_code columns: its declared outcome, else a non-zero exit code. NULL
// when it reported neither.
const failedExpr = `CASE outcome WHEN '` + OutcomeSuccess + `' THEN false WHEN '` + OutcomeFailure + `' THEN true ELSE exit_code <> 0 END`

// succeeded is the Go counterpart of failedExpr: false for a run that failed
// and for one that reported neither an outcome nor an exit code.
func succeeded(outcome *string, exitCode *int32) bool {
	if outcome != nil {
		return *outcome == OutcomeSuccess
	}
	return exitCode != nil && *exitCode == 0
}
