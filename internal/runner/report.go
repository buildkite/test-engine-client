package runner

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"

	"github.com/buildkite/test-engine-client/v3/internal/runnerplugin"
	"github.com/buildkite/test-engine-client/v3/internal/runners"
)

type ReportedTest = runnerplugin.BatchTest
type ParsedReport = runnerplugin.ParseBatchReportResponse

// Persistent runners identify reports by format, independently of the
// configured test command and the format used for uploads.
func ParsePoolReport(format string, data []byte) (ParsedReport, runnerplugin.PoolRunner, error) {
	for _, newHandler := range runners.Builtin {
		h, ok := newHandler().(runnerplugin.PoolRunner)
		if !ok {
			continue
		}
		if slices.Contains(h.PoolSupport().ReportFormats, format) {
			report, err := h.ParseBatchReport(runnerplugin.ParseBatchReportRequest{Format: format, Data: data})
			return report, h, err
		}
	}
	return ParsedReport{}, nil, fmt.Errorf("unsupported runner report format %q", format)
}

// CheckBatchExit rejects command failures that the native report can't explain.
// An unreadable report errors the batch when its result is absorbed.
func (p *PluginRunner) CheckBatchExit(data []byte, exitErr error) error {
	if exitErr == nil {
		return nil
	}
	failureCode := p.info.BatchFailureExitCode
	var exit *exec.ExitError
	if failureCode != 0 && errors.As(exitErr, &exit) && exit.ExitCode() != failureCode {
		return fmt.Errorf("%s exited with %w", p.Name(), exitErr)
	}
	report, _, err := ParsePoolReport(p.BatchReportFormat(), data)
	if err == nil && !report.ErrorsOutsideTests && len(report.ErroredFiles) == 0 && !slices.ContainsFunc(report.Tests, func(test ReportedTest) bool { return test.Status == TestStatusFailed }) {
		return fmt.Errorf("%s exited with %w but reported no failed tests", p.Name(), exitErr)
	}
	return nil
}

func (p *PluginRunner) MultiProcessRunner() (MultiProcessRunner, bool) {
	processes, ok := p.newHandler().(MultiProcessRunner)
	return processes, ok
}

// RecordRetryNames keeps the original suite boundaries for pool retries,
// which don't go through Run and InterpretAttempt.
func (p *PluginRunner) RecordRetryNames(data []byte) {
	if h, ok := p.newHandler().(runnerplugin.RetryNameRecorder); ok {
		_ = h.RecordRetryNames(p.info.RetryNames, data)
	}
}
