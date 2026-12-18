package runner

import (
	"fmt"

	"github.com/buildkite/test-engine-client/v3/internal/runnerplugin"
	"github.com/buildkite/test-engine-client/v3/internal/runners"
)

type ReportedTest = runnerplugin.BatchTest
type ParsedReport = runnerplugin.ParseBatchReportResponse

// Persistent runners identify reports by format, independently of the
// configured test command and the format used for uploads.
var batchReportRunners = map[string]string{
	"rspec-json":      "rspec",
	"jest-json":       "jest",
	"vitest-json":     "vitest",
	"playwright-json": "playwright",
	"pytest-json":     "pytest",
	"pytest-junit":    "pytest",
}

func ParseNativeReport(format string, data []byte) (ParsedReport, error) {
	name, ok := batchReportRunners[format]
	if !ok {
		return ParsedReport{}, fmt.Errorf("unsupported runner report format %q", format)
	}
	parser := runners.Builtin[name]().(runnerplugin.BatchReportParser)
	return parser.ParseBatchReport(runnerplugin.ParseBatchReportRequest{Format: format, Data: data})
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
