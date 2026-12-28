package audit

// Threshold is where a figure starts to warn, and where it fails.
type Threshold struct {
	Warn float64 `json:"warn"`
	Fail float64 `json:"fail"`
}

// Thresholds are each layer's: latencies and ages in seconds, ratios from 0 to 1. A figure warns
// at or past Warn and fails at or past Fail; for SyncRatio, lower is worse.
type Thresholds struct {
	FrontendP99       Threshold
	FrontendErrors    Threshold
	HistoryQueueP99   Threshold
	SyncRatio         Threshold
	PersistenceP99    Threshold
	PersistenceErrors Threshold
	PoolShare         Threshold
}

// Measured are the lab's, from the runs in testdata: each latency and the
// sync ratio between the healthy run at 5 workflows/s and the one at double the rate, warn
// near the first and fail near the second. Neither run had an error, a backlog or a pool
// near full: those are rules, not measurements.
var Measured = Thresholds{
	FrontendP99:       Threshold{Warn: 0.150, Fail: 0.250}, // healthy 95 ms, double 310 ms
	FrontendErrors:    Threshold{Warn: 0.001, Fail: 0.01},  // healthy 150 ms, double 476 ms
	HistoryQueueP99:   Threshold{Warn: 0.250, Fail: 0.400}, // healthy 150 ms, double 476 ms
	SyncRatio:         Threshold{Warn: 0.97, Fail: 0.92},   // healthy 100%, double 88%
	PersistenceP99:    Threshold{Warn: 0.080, Fail: 0.140}, // healthy 48 ms, double 165 ms
	PersistenceErrors: Threshold{Warn: 0.001, Fail: 0.01},  // rule
	PoolShare:         Threshold{Warn: 0.8, Fail: 1},       // rule: healthy 7%, double under it
}
