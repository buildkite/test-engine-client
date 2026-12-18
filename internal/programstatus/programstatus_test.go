package programstatus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"testing"

	"github.com/buildkite/osc7501"
	"github.com/google/go-cmp/cmp"
)

func TestEnabled(t *testing.T) {
	tests := []struct {
		name       string
		env        map[string]string
		isTerminal bool
		want       bool
	}{
		{"terminal", map[string]string{"TERM": "xterm"}, true, true},
		{"not a terminal", map[string]string{"TERM": "xterm"}, false, false},
		{"dumb terminal", map[string]string{"TERM": "dumb"}, true, false},
		{"CI", map[string]string{"TERM": "xterm", "CI": "true"}, true, false},
		{"Buildkite job", map[string]string{"TERM": "xterm", "BUILDKITE": "true"}, true, false},
		{"forced on in CI without a terminal", map[string]string{"CI": "true", "BUILDKITE_PROGRAM_STATUS": "1"}, false, true},
		{"forced off", map[string]string{"TERM": "xterm", "BUILDKITE_PROGRAM_STATUS": "false"}, true, false},
		{"invalid override is ignored", map[string]string{"TERM": "xterm", "BUILDKITE_PROGRAM_STATUS": "maybe"}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookupEnv := func(name string) (string, bool) {
				v, ok := tt.env[name]
				return v, ok
			}
			if got := Enabled(lookupEnv, tt.isTerminal); got != tt.want {
				t.Errorf("Enabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReporterLifecycle(t *testing.T) {
	tests := []struct {
		name string
		err  error
		msg  string
		want osc7501.Report
	}{
		{"done", nil, "120 passed", osc7501.Report{State: "done", Msg: "120 passed"}},
		{"error with message", errors.New("exit status 1"), "3 failed", osc7501.Report{State: "error", Msg: "3 failed"}},
		{
			"error summarised from a colored multi-line error",
			fmt.Errorf("\033[31m\033[1m❌ Authentication Failed: bad token\n  check it\033[0m"), "",
			osc7501.Report{State: "error", Msg: "❌ Authentication Failed: bad token check it"},
		},
		{
			"error wrapping a cancellation",
			errors.Join(context.Canceled, errors.New("lease ownership lost before accounting")), "",
			osc7501.Report{State: "error", Msg: "context canceled lease ownership lost before accounting"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			r := New(&out, "bktest/run")
			r.Working("Running tests")
			r.Finish(tt.err, tt.msg)
			// Only the first outcome is reported, and nothing after it.
			r.Finish(errors.New("later"), "")
			r.Working("later")

			want := []osc7501.Report{
				{State: "working", ID: r.id, App: App, Progress: -1, Msg: "Running tests"},
			}
			if tt.err != nil {
				want = append(want, osc7501.Report{State: "idle", ID: r.id, App: App, Progress: -1})
			}
			tt.want.ID, tt.want.App, tt.want.Progress = r.id, App, -1
			want = append(want, tt.want)
			if diff := cmp.Diff(want, scan(t, out.Bytes())); diff != "" {
				t.Errorf("reports (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRunParentID(t *testing.T) {
	defer func() { std = nil }()
	for _, id := range []string{"bktest/run", "bktest/pool/run", "bktest/pool/exec", "bktest/pool/consume"} {
		t.Run(id, func(t *testing.T) {
			t.Setenv("BUILDKITE_PROGRAM_STATUS", "true")
			t.Setenv("BKTEST_PROGRAM_STATUS_PARENT_ID", "")
			Init(id)
			parent := os.Getenv("BKTEST_PROGRAM_STATUS_PARENT_ID")
			if parent != std.id || !regexp.MustCompile("^"+id+"/[0-9a-f]{32}$").MatchString(parent) {
				t.Errorf("parent ID = %q, reporter ID = %q", parent, std.id)
			}
			Init(id)
			if os.Getenv("BKTEST_PROGRAM_STATUS_PARENT_ID") == parent {
				t.Errorf("second run reused %q", parent)
			}
		})
	}
}

func TestReporterInterrupted(t *testing.T) {
	var out bytes.Buffer
	r := New(&out, "bktest/run")
	r.Working("Running tests")
	r.Interrupted()
	r.Finish(errors.New("later"), "")

	want := []osc7501.Report{
		{State: "working", ID: r.id, App: App, Progress: -1, Msg: "Running tests"},
		{State: "idle", ID: r.id, App: App, Progress: -1},
	}
	if diff := cmp.Diff(want, scan(t, out.Bytes())); diff != "" {
		t.Errorf("reports (-want +got):\n%s", diff)
	}
}

func TestNilReporter(t *testing.T) {
	var r *Reporter
	r.Working("Running tests")
	r.Finish(errors.New("failed"), "")
	r.Interrupted()
}

func scan(t *testing.T, b []byte) []osc7501.Report {
	t.Helper()
	var reports []osc7501.Report
	s := &osc7501.Scanner{W: &bytes.Buffer{}, OnReport: func(r osc7501.Report) { reports = append(reports, r) }}
	if _, err := s.Write(b); err != nil {
		t.Fatal(err)
	}
	return reports
}
