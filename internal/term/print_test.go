package term

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
)

func TestPrintError(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		runLog string
		want   string
	}{
		{
			name: "plain error",
			err:  errors.New("dial tcp 10.80.0.11:22: connection refused"),
			want: "✗ dial tcp 10.80.0.11:22: connection refused\n",
		},
		{
			name: "user error with why and fix",
			err: &UserError{
				Code: "secrets.mode",
				What: "secrets.env is readable by others",
				Why:  "mode 0644, must be 0600",
				Fix:  "chmod 600 secrets.env",
			},
			want: "✗ secrets.env is readable by others\n" +
				"  why: mode 0644, must be 0600\n" +
				"  fix: chmod 600 secrets.env\n" +
				"  (code: secrets.mode)\n",
		},
		{
			name: "wrapped user error without fix",
			err: fmt.Errorf("load spec: %w", &UserError{
				Code: "spec.invalid",
				What: "cluster.yaml has 2 errors"}),
			want: "✗ cluster.yaml has 2 errors\n" +
				"  (code: spec.invalid)\n",
		},
		{
			name: "user error of a run with a log",
			err: &UserError{
				Code: "rollout.role_unhealthy",
				What: "history on vps-02 is not back after 3m0s",
				Fix:  "look at journalctl -u temporal@history on vps-02",
			},
			runLog: "/home/ssk/.local/state/tops/runs/r-20261204T101500Z-9c1e.jsonl",
			want: "✗ history on vps-02 is not back after 3m0s\n" +
				"  fix: look at journalctl -u temporal@history on vps-02\n" +
				"  (code: rollout.role_unhealthy, run log: /home/ssk/.local/state/tops/runs/r-20261204T101500Z-9c1e.jsonl)\n",
		},
		{
			name:   "plain error of a run with a log",
			err:    errors.New("dial tcp 10.80.0.11:22: connection refused"),
			runLog: "/state/tops/runs/r-20261204T101500Z-9c1e.jsonl",
			want: "✗ dial tcp 10.80.0.11:22: connection refused\n" +
				"  (run log: /state/tops/runs/r-20261204T101500Z-9c1e.jsonl)\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := PrintError(&out, Style{Unicode: true}, tt.err, tt.runLog); err != nil {
				t.Fatalf("PrintError: %v", err)
			}
			if got := out.String(); got != tt.want {
				t.Errorf("PrintError() = \n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}
