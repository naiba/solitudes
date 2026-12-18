package router

// noBatchRecord makes no audit records, for tests that run one batch
// operation outside a request.
func noBatchRecord(string, string) moderationRecord { return nil }
