package repository

// CadenceBranchForward / CadenceBranchUnconditional select which cadence
// UPDATE SQL the CadenceUpdater dispatches. Branch values mirror the
// CHECK constraint string values in the original cadence observation
// table migration (039) so any historical rows keep the same wire-level
// branch label.
//
//   - CadenceBranchForward:       forward-only; each cadence column is
//     updated only if the incoming value is strictly newer than the
//     existing value. Used by every interaction-driven path, whatever the
//     interaction's source (CAD-063), and by merge (BulkApply).
//   - CadenceBranchUnconditional: the incoming value is written as-is,
//     allowing clears and backdates. Used by writers that decide a value
//     rather than record an interaction: user cadence edits
//     (ApplyContactByOverride), the end of an awaiting-reply wait
//     (EndAwaitingReplyTx), and the correction recompute
//     (RecomputeAfterCorrection, and the creation state replayTx starts from).
const (
	CadenceBranchForward       = "forward"
	CadenceBranchUnconditional = "unconditional"
)
