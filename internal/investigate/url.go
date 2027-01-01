// Package investigate is tops investigate without its reads: the workflow a Temporal UI URL
// names, and the report of what the cluster says about it. No network I/O: values in, values
// out.
package investigate

import (
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Target is the workflow a URL names: RunID is empty when it names none, the latest run.
type Target struct {
	Namespace  string
	WorkflowID string
	RunID      string
}

// Shape is what a workflow URL looks like, for the error of one that does not.
const Shape = "http://<ui>/namespaces/<namespace>/workflows/<workflow id>/<run id>/history"

// runID is a run id: the UUID Temporal gives every run.
var runID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ParseURL is the workflow raw names: the segments after /namespaces/ wherever the UI is
// served, each URL-decoded. The UI encodes a / of a workflow id as %2F; one pasted with a bare
// / is read up to the run id, the first segment after the id that is a UUID.
func ParseURL(raw string) (Target, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return Target{}, errors.New("not a URL: " + raw)
	}
	segments := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	i := slices.Index(segments, "namespaces")
	if i < 0 || len(segments) < i+4 || segments[i+2] != "workflows" {
		return Target{}, errors.New("not a workflow URL: " + raw)
	}
	decoded := make([]string, 0, len(segments)-i-1)
	for _, s := range slices.Delete(segments[i+1:], 1, 2) { // namespace, then the id onwards
		d, err := url.PathUnescape(s)
		if err != nil {
			return Target{}, errors.New("not a workflow URL: " + raw)
		}
		decoded = append(decoded, d)
	}
	t := Target{Namespace: decoded[0]}
	rest := decoded[1:]
	run := slices.IndexFunc(rest[1:], runID.MatchString) + 1
	if run == 0 {
		run = len(rest)
	} else {
		t.RunID = rest[run]
	}
	t.WorkflowID = strings.Join(rest[:run], "/")
	if t.Namespace == "" || t.WorkflowID == "" {
		return Target{}, errors.New("not a workflow URL: " + raw)
	}
	return t, nil
}

// unsafe is what does not belong in a file name.
var unsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// FileName is the report's file: investigate-<workflow id>-<UTC time>.md, each character of
// the id that does not belong in a file name as _, at most 64 of them.
func FileName(id string, at time.Time) string {
	safe := unsafe.ReplaceAllString(id, "_")
	return "investigate-" + safe[:min(len(safe), 64)] + "-" + at.UTC().Format("20060102T150405Z") + ".md"
}
