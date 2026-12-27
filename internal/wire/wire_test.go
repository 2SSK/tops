package wire

import (
	"errors"
	"testing"
	"time"
)

func TestErrorIsAnError(t *testing.T) {
	var err error = &Error{Code: "helper.failed", Message: "read meminfo"}
	var we *Error
	if !errors.As(err, &we) || we.Code != "helper.failed" {
		t.Fatalf("errors.As: %v", err)
	}
	if got := err.Error(); got != "helper.failed: read meminfo" {
		t.Errorf("Error() = %q", got)
	}
}

// TestTimeout: every op gets the TRD's 60 s, except stage, which downloads releases, schema,
// which migrates the databases, service, whose restart may stop for 90 s and start for 90, and
// journal, which follows until stdin ends: none.
func TestTimeout(t *testing.T) {
	for op, want := range map[Op]time.Duration{
		OpHello:    time.Minute,
		OpFacts:    time.Minute,
		OpValidate: time.Minute,
		OpLock:     time.Minute,
		OpStage:    30 * time.Minute,
		OpSchema:   10 * time.Minute,
		OpWrite:    time.Minute,
		OpRestore:  time.Minute,
		OpService:  5 * time.Minute,
		OpHistory:  time.Minute,
		OpTop:      time.Minute,
		OpJournal:  0,
	} {
		if got := Timeout(op); got != want {
			t.Errorf("Timeout(%s) = %v, want %v", op, got, want)
		}
	}
}
