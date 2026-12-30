package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/git"
	"github.com/buildkite/test-engine-client/v3/internal/otlprelay"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/programstatus"
	"github.com/buildkite/test-engine-client/v3/internal/runner"
	"github.com/buildkite/test-engine-client/v3/internal/version"
	"github.com/google/go-cmp/cmp"
	"github.com/kballard/go-shellquote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

// Job logs combine the report on stdout with status records on stderr.
func captureJobLog(t *testing.T, command string) string {
	t.Helper()
	output, err := os.CreateTemp(t.TempDir(), "log")
	require.NoError(t, err)
	t.Setenv("BUILDKITE_PROGRAM_STATUS", "true")
	t.Setenv("BKTEST_PROGRAM_STATUS_PARENT_ID", "")
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = output, output
	programstatus.Init(command)
	t.Cleanup(func() {
		os.Stdout, os.Stderr = stdout, stderr
		output.Close()
		t.Setenv("BUILDKITE_PROGRAM_STATUS", "false")
		programstatus.Init(command)
	})
	return output.Name()
}

func TestFailureRangeEndsBeforeSkippedTests(t *testing.T) {
	logPath := captureJobLog(t, "bktest/run")
	result := runner.NewRunResult(nil)
	result.RecordTestResult(testCase("one"), runner.TestStatusFailed)
	result.RecordTestResult(testCase("two"), runner.TestStatusFailed)
	result.RecordTestResult(testCase("three"), runner.TestStatusSkipped)
	err := errors.New("exit status 1")
	programstatus.Working("Running tests")
	printReport(*result, nil, "RSpec", err, runStatusMessage(*result, err))
	programstatus.Finish(err, "")

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "state=idle")
	assert.Equal(t, 1, bytes.Count(data, []byte("state=error")))
	parent := os.Getenv("BKTEST_PROGRAM_STATUS_PARENT_ID")
	assert.Regexp(t, `\+\+\+ Failed Tests:\n-  \w+\n-  \w+\x1b\]7501;state=error:id=`+parent+`:[^\n]+\n\n\+\+\+ Skipped by RSpec:`, string(data))
}

func TestStartOTLPRelayWiresTestEnvironmentAndOIDCForwarding(t *testing.T) {
	t.Setenv("BUILDKITE_ANALYTICS_KEY", "custom-run-key")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=example")

	received := make(chan *http.Request, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		received <- req.Clone(context.Background())
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := &config.Config{
		OTLPRelay:                 true,
		OTLPRelayUpstreamEndpoint: upstream.URL,
		OIDC:                      true,
		OIDCLifetime:              time.Hour,
		BuildkiteAgentCommand:     "../config/mock-buildkite-agent",
		ServerBaseURL:             "https://api.buildkite.com",
		OrganizationSlug:          "organization",
		SuiteSlug:                 "suite",
		BuildID:                   "build-id",
	}
	relay, err := startOTLPRelay(cfg)
	if err != nil {
		t.Fatalf("startOTLPRelay() error = %v", err)
	}

	localToken := cfg.TestProcessEnv["BUILDKITE_TESTS_OTLP_TOKEN"]
	req, err := http.NewRequest(http.MethodPost, cfg.TestProcessEnv["BUILDKITE_ANALYTICS_OTLP_ENDPOINT"], bytes.NewReader([]byte("protobuf")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", `Token token="`+localToken+`"`)
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST local OTLP request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("local OTLP status = %d, want 200", resp.StatusCode)
	}

	drainCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	report := relay.Drain(drainCtx)
	if report.ForwardedRequests != 1 {
		t.Errorf("Drain report = %+v, want one forwarded request", report)
	}

	upstreamRequest := <-received
	if got := upstreamRequest.Header.Get("Authorization"); got != `Token token="mocktoken"` {
		t.Errorf("upstream Authorization = %q, want refreshed OIDC token", got)
	}
	if got := upstreamRequest.Header.Get("Buildkite-Tests-Run-Key"); got != "custom-run-key" {
		t.Errorf("upstream run key = %q, want custom-run-key", got)
	}
	if got := cfg.TestProcessEnv["OTEL_RESOURCE_ATTRIBUTES"]; !strings.Contains(got, "buildkite.otlp.endpoint=http://127.0.0.1:") {
		t.Errorf("OTEL_RESOURCE_ATTRIBUTES = %q, want relay endpoint", got)
	}
}

// When the collector upload token was OIDC-minted it seeds the relay's
// upstream credential: no second mint happens (the agent command here would
// fail if invoked), and the relay starts even though the OIDC endpoint is
// unreachable.
func TestStartOTLPRelaySeedsUpstreamCredentialFromOIDCUploadToken(t *testing.T) {
	received := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		received <- req.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := &config.Config{
		OTLPRelay:                 true,
		OTLPRelayUpstreamEndpoint: upstream.URL,
		OIDC:                      true,
		OIDCLifetime:              time.Hour,
		BuildkiteAgentCommand:     "/nonexistent/buildkite-agent",
		ServerBaseURL:             "https://api.buildkite.com",
		OrganizationSlug:          "organization",
		SuiteSlug:                 "suite",
		BuildID:                   "build-id",
		UploadToken:               "upload-token",
		UploadTokenIsOIDC:         true,
	}
	relay, err := startOTLPRelay(cfg)
	if err != nil {
		t.Fatalf("startOTLPRelay() error = %v", err)
	}

	localToken := cfg.TestProcessEnv["BUILDKITE_TESTS_OTLP_TOKEN"]
	req, err := http.NewRequest(http.MethodPost, cfg.TestProcessEnv["BUILDKITE_ANALYTICS_OTLP_ENDPOINT"], bytes.NewReader([]byte("protobuf")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", `Token token="`+localToken+`"`)
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST local OTLP request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("local OTLP status = %d, want 200", resp.StatusCode)
	}

	drainCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	report := relay.Drain(drainCtx)
	if report.ForwardedRequests != 1 {
		t.Errorf("Drain report = %+v, want one forwarded request", report)
	}

	if got := <-received; got != `Token token="upload-token"` {
		t.Errorf("upstream Authorization = %q, want seeded upload token", got)
	}
}

func TestPrintOTLPRelayReport(t *testing.T) {
	var buf bytes.Buffer
	printOTLPRelayReport(&buf, otlprelay.Report{
		ForwardedRequests:                 495,
		ForwardedBytes:                    2381932,
		ForwardedSize:                     otlprelay.Stats[int64]{P50: 4812, P90: 14206, Max: 88410},
		ForwardedLatency:                  otlprelay.Stats[time.Duration]{P50: 38123456, P90: 91400000, Max: 412871900},
		DroppedPermanentRequests:          3,
		DroppedDeadlineRequests:           4,
		DroppedDeadlineTestRequests:       2,
		DroppedDeadlineUnlabelledRequests: 1,
		DroppedBytes:                      10240,
	})
	want := "bktec OTLP relay: 495 request(s) (2.3MiB) forwarded, 3 dropped permanently, 4 dropped at drain deadline, 10KiB dropped\n" +
		"TEST RESULTS MISSING: bktec OTLP relay dropped 2 test-result request(s) still queued at the drain deadline. Those test executions were not uploaded to Buildkite Test Engine.\n" +
		"TEST RESULTS MAY BE MISSING: bktec OTLP relay dropped 1 unlabelled request(s) still queued at the drain deadline. These requests may have carried test results that were not uploaded to Buildkite Test Engine.\n" +
		"bktec OTLP relay: request size: p50 4.7KiB, p90 13.9KiB, max 86.3KiB\n" +
		"bktec OTLP relay: upstream latency: p50 38.12ms, p90 91.4ms, max 412.87ms\n"
	if buf.String() != want {
		t.Errorf("printOTLPRelayReport output = %q, want %q", buf.String(), want)
	}
	t.Logf("output:\n%s", buf.String())

	buf.Reset()
	printOTLPRelayReport(&buf, otlprelay.Report{})
	want = "bktec OTLP relay: 0 request(s) (0B) forwarded, 0 dropped permanently, 0 dropped at drain deadline, 0B dropped\n"
	if buf.String() != want {
		t.Errorf("printOTLPRelayReport output = %q, want no distribution lines: %q", buf.String(), want)
	}
	t.Logf("output (nothing forwarded):\n%s", buf.String())

	buf.Reset()
	printOTLPRelayReport(&buf, otlprelay.Report{Batching: true, UpstreamUploads: 3, Streams: []otlprelay.StreamReport{
		{Stream: "test", RequestsIn: 7, UploadsOut: 2, RequestsPerUpload: otlprelay.Stats[int64]{P50: 3, Max: 4}, QueueWait: otlprelay.Stats[time.Duration]{P50: 250 * time.Millisecond, Max: 300 * time.Millisecond}, DrainTime: 20 * time.Millisecond},
		{Stream: "child", RequestsIn: 5, UploadsOut: 1, RequestsPerUpload: otlprelay.Stats[int64]{P50: 5, Max: 5}, QueueWait: otlprelay.Stats[time.Duration]{P50: time.Second, Max: 1100 * time.Millisecond}, DrainTime: 120 * time.Millisecond},
		{Stream: "unlabelled"},
	}})
	want = "bktec OTLP relay: 0 request(s) (0B) forwarded, 3 upstream upload attempt(s), 0 dropped permanently, 0 dropped at drain deadline, 0B dropped\n" +
		"bktec OTLP relay: test: 7 requests in, 2 uploads out (attempts), requests per upload: p50 3, max 4; queue wait: p50 250ms, max 300ms; drain time: 20ms\n" +
		"bktec OTLP relay: child: 5 requests in, 1 uploads out (attempts), requests per upload: p50 5, max 5; queue wait: p50 1s, max 1.1s; drain time: 120ms\n" +
		"bktec OTLP relay: unlabelled: 0 requests in, 0 uploads out (attempts), requests per upload: p50 0, max 0; queue wait: p50 0s, max 0s; drain time: 0s\n"
	if buf.String() != want {
		t.Errorf("printOTLPRelayReport output = %q, want batch attempts even without success: %q", buf.String(), want)
	}
}

func TestPrintOTLPRelayRefusals(t *testing.T) {
	const planMessage = "OTel trace ingest is not available on your organization's plan"
	const capMessage = "OTel trace ingest limit reached for this billing period"
	cases := []struct {
		name    string
		refusal otlprelay.Refusal
		want    string
	}{
		{
			name: "plan refuses all streams",
			refusal: otlprelay.Refusal{Status: 403, Message: planMessage, Requests: 6,
				TestRequests: 3, ChildRequests: 2, UnlabelledRequests: 1},
			want: "bktec OTLP relay: Buildkite refused 6 request(s) (3 test, 2 child, 1 unlabelled): HTTP 403: " + planMessage + "\n" +
				"TEST RESULTS MISSING: Buildkite refused 3 test-result request(s): HTTP 403: " + planMessage + ". Those test executions were not uploaded to Buildkite Test Engine.\n" +
				"TEST RESULTS MAY BE MISSING: Buildkite refused 1 unlabelled request(s): HTTP 403: " + planMessage + ". These requests may have carried test results that were not uploaded to Buildkite Test Engine.\n",
		},
		{
			name:    "child cap does not warn about test results",
			refusal: otlprelay.Refusal{Status: 403, Message: capMessage, Requests: 2, ChildRequests: 2},
			want:    "bktec OTLP relay: Buildkite refused 2 request(s) (0 test, 2 child, 0 unlabelled): HTTP 403: " + capMessage + "\n",
		},
		{
			name:    "undecodable test refusal still warns",
			refusal: otlprelay.Refusal{Status: 403, Requests: 1, TestRequests: 1},
			want: "bktec OTLP relay: Buildkite refused 1 request(s) (1 test, 0 child, 0 unlabelled): HTTP 403\n" +
				"TEST RESULTS MISSING: Buildkite refused 1 test-result request(s): HTTP 403. Those test executions were not uploaded to Buildkite Test Engine.\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			printOTLPRelayReport(&buf, otlprelay.Report{
				DroppedPermanentRequests: tc.refusal.Requests,
				Refusals:                 []otlprelay.Refusal{tc.refusal},
			})
			want := fmt.Sprintf("bktec OTLP relay: 0 request(s) (0B) forwarded, %d dropped permanently, 0 dropped at drain deadline, 0B dropped\n", tc.refusal.Requests) + tc.want
			if buf.String() != want {
				t.Errorf("refusal output = %q, want %q", buf.String(), want)
			}
			t.Logf("output:\n%s", buf.String())
		})
	}
}

func TestFormatBytes(t *testing.T) {
	cases := map[int64]string{
		0:         "0B",
		512:       "512B",
		1023:      "1023B",
		1024:      "1KiB",
		1500:      "1.5KiB",
		10240:     "10KiB",
		999_949:   "976.5KiB",
		1_048_576: "1MiB",
		2_381_932: "2.3MiB",
		5e9:       "4.7GiB",
		7_200e9:   "6.5TiB", // implausible for a relay, but must not panic
	}
	for input, want := range cases {
		if got := formatBytes(input); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", input, got, want)
		}
	}
}

func TestRunTestsWithRetry(t *testing.T) {
	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand: "rspec --format json --out {{resultPath}}",
		ResultPath:  "tmp/rspec.json",
	})
	maxRetries := 3
	testCases := []plan.TestCase{
		{
			Path: "./testdata/rspec/spec/fruits/apple_spec.rb",
		},
	}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, maxRetries, []plan.TestCase{}, &timeline, true, false)

	t.Cleanup(func() {
		os.Remove(testRunner.ResultFilePath())
	})

	if err != nil {
		t.Errorf("runTestsWithRetry(...) error = %v", err)
	}

	if testResult.Status() != runner.RunStatusPassed {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusPassed)
	}

	if len(timeline) != 2 {
		t.Errorf("timeline length = %v, want %d", len(timeline), 2)
	}

	events := []string{}
	for _, event := range timeline {
		events = append(events, event.Event)
	}
	if diff := cmp.Diff(events, []string{"test_start", "test_end"}); diff != "" {
		t.Errorf("timeline events diff (-got +want):\n%s", diff)
	}
}

func TestRunTestsWithRetry_TestPassedAfterRetry(t *testing.T) {
	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand: "rspec --format json --out {{resultPath}}",
		// Simulate test passing on the second retry
		RetryTestCommand: "./testdata/retry.sh rspec --format json --out {{resultPath}}",
		ResultPath:       "tmp/rspec.json",
	})
	maxRetries := 2
	testCases := []plan.TestCase{
		{
			Path: "./testdata/rspec/spec/fruits/apple_spec.rb",
		},
		{
			Path: "./testdata/rspec/spec/fruits/tomato_spec.rb",
		},
	}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, maxRetries, []plan.TestCase{}, &timeline, true, false)

	t.Cleanup(func() {
		os.Remove(testRunner.ResultFilePath())
	})

	if err != nil {
		t.Errorf("runTestsWithRetry(...) error = %v", err)
	}

	if testResult.Status() != runner.RunStatusPassed {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusPassed)
	}

	retriedTestCases := []plan.TestCase{
		{
			Scope:      "Tomato",
			Name:       "is vegetable",
			Path:       "./testdata/rspec/spec/fruits/tomato_spec.rb[1:2]",
			Identifier: "./testdata/rspec/spec/fruits/tomato_spec.rb[1:2]",
		},
	}

	if diff := cmp.Diff(testCases, retriedTestCases); diff != "" {
		t.Errorf("testCases diff (-got +want):\n%s", diff)
	}

	if len(timeline) != 4 {
		t.Errorf("timeline length = %v, want %d", len(timeline), 4)
	}

	events := []string{}
	for _, event := range timeline {
		events = append(events, event.Event)
	}
	if diff := cmp.Diff(events, []string{"test_start", "test_end", "retry_1_start", "retry_1_end"}); diff != "" {
		t.Errorf("timeline events diff (-got +want):\n%s", diff)
	}
}

func TestRunTestsWithRetry_JestKeepsResultsOfTestsNotRetried(t *testing.T) {
	jest, err := filepath.Abs("../runner/testdata/node_modules/.bin/jest")
	require.NoError(t, err)
	nodeModules, err := filepath.Abs("../runner/testdata/node_modules")
	require.NoError(t, err)

	dir := t.TempDir()
	require.NoError(t, os.Symlink(nodeModules, filepath.Join(dir, "node_modules")))
	// "flaky" fails on its first run only; the retry runs the whole file with
	// a name pattern, so Jest reports "passes" as pending.
	fixture := `const fs = require('fs');
describe('a', () => {
  test('passes', () => {});
  test('flaky', () => {
    if (!fs.existsSync('marker')) {
      fs.writeFileSync('marker', '');
      throw new Error('first run');
    }
  });
});
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "flaky.test.js"), []byte(fixture), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "package.json"), []byte("{}"), 0o644))
	t.Chdir(dir)

	testRunner := runner.NewJest(runner.RunnerConfig{
		TestCommand:      jest + " --runTestsByPath {{testExamples}} --json --testLocationInResults --outputFile {{resultPath}}",
		RetryTestCommand: jest + " --runTestsByPath {{testExamples}} --testNamePattern '{{testNamePattern}}' --json --testLocationInResults --outputFile {{resultPath}}",
		ResultPath:       "jest.json",
	})
	testCases := []plan.TestCase{{Path: "flaky.test.js"}}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, 1, []plan.TestCase{}, &timeline, true, false)
	require.NoError(t, err)

	assert.Equal(t, runner.RunStatusPassed, testResult.Status())
	assert.Equal(t, runner.RunStatistics{Total: 2, PassedOnFirstRun: 1, PassedOnRetry: 1}, testResult.Statistics())
}

func TestRun_GotestsumNativeRetryExitZero(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("packages.txt", []byte("example.com/hello\n"), 0600))
	// gotestsum retains both attempts in its JSONL report, but exits zero
	// when its native retry passes. The Go parser intentionally retains failures.
	report := `{"Action":"start","Package":"example.com/hello"}
{"Action":"fail","Package":"example.com/hello","Test":"TestFlaky"}
{"Action":"fail","Package":"example.com/hello"}
{"Action":"start","Package":"example.com/hello"}
{"Action":"pass","Package":"example.com/hello","Test":"TestFlaky"}
{"Action":"pass","Package":"example.com/hello"}
`
	require.NoError(t, os.WriteFile("native-retry.jsonl", []byte(report), 0600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"fallback":true,"tasks":{"0":{"node_number":0,"tests":[{"format":"selector","value":"example.com/hello"}]}}}`)
	}))
	defer server.Close()
	cfg := &config.Config{
		TestRunner: "gotest", ResultPath: "gotest.jsonl", MaxRetries: 0,
		TestCommand:   shellquote.Join("sh", "-c", `cp native-retry.jsonl "$1"`, "sh", "gotest.jsonl", "--jsonfile=gotest.jsonl"),
		ServerBaseURL: server.URL, Identifier: "plan", OrganizationSlug: "org", SuiteSlug: "suite", Parallelism: 1,
	}
	require.NoError(t, Run(context.Background(), cfg, "packages.txt"))
}

func TestRun_VitestRetryExitZeroWithRemainingFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		muted  bool
	}{
		{name: "failed retry", status: "failed"},
		{name: "skipped retry", status: "skipped"},
		{name: "omitted retry", status: "omitted"},
		{name: "missing retry report", status: "missing"},
		{name: "invalid retry report", status: "invalid"},
		{name: "passing retry", status: "passed"},
		{name: "muted failure", status: "failed", muted: true},
		{name: "muted missing retry report", status: "missing", muted: true},
		{name: "muted invalid retry report", status: "invalid", muted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			require.NoError(t, os.WriteFile("multi.spec.js", nil, 0600))
			first := fmt.Sprintf(`{"testResults":[{"name":%q,"assertionResults":[{"status":"failed","title":"fails","ancestorTitles":["suite"]}]}]}`, filepath.Join(dir, "multi.spec.js"))
			retry := strings.Replace(first, `"status":"failed"`, `"status":"`+tc.status+`"`, 1)
			if tc.status == "omitted" {
				retry = `{"testResults":[]}`
			}
			require.NoError(t, os.WriteFile("first.json", []byte(first), 0600))
			require.NoError(t, os.WriteFile("retry.json", []byte(retry), 0600))
			retryScript := `cp retry.json "$1"`
			switch tc.status {
			case "missing":
				retryScript = `:`
			case "invalid":
				retryScript = `printf 'invalid JSON' > "$1"`
			}
			muted := "[]"
			if tc.muted {
				muted = `[{"scope":"suite","name":"fails","path":"multi.spec.js"}]`
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"fallback":true,"muted_tests":%s,"tasks":{"0":{"node_number":0,"tests":[{"path":"multi.spec.js","format":"file"}]}}}`, muted)
			}))
			defer server.Close()
			cfg := &config.Config{
				TestRunner: "vitest", ResultPath: "vitest.json", MaxRetries: 1, RetryForMutedTest: true,
				TestCommand:   shellquote.Join("sh", "-c", `cp first.json "$1"; exit 1`, "sh", "{{resultPath}}"),
				RetryCommand:  shellquote.Join("sh", "-c", retryScript, "sh", "{{resultPath}}", "{{testNamePattern}}"),
				ServerBaseURL: server.URL, Identifier: "plan", OrganizationSlug: "org", SuiteSlug: "suite", Parallelism: 1,
			}
			err := Run(context.Background(), cfg, "")
			if tc.status == "missing" {
				require.NoFileExists(t, cfg.ResultPath)
			}
			// A retry that exits zero is not proof that a failed test passed.
			if tc.status == "passed" || tc.muted {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "Vitest finished with failed tests")
				var coded cli.ExitCoder
				require.ErrorAs(t, err, &coded)
				assert.Equal(t, 1, coded.ExitCode())
			}
		})
	}
}

func TestRunRetriesWithSymlinkedReport(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	report := fmt.Sprintf(`{"testResults":[{"name":%q,"assertionResults":[{"status":"failed","title":"fails"}]}]}`, filepath.Join(dir, "a.spec.js"))
	require.NoError(t, os.WriteFile("first.json", []byte(report), 0600))
	passed := strings.Replace(report, `"failed"`, `"passed"`, 1)
	require.NoError(t, os.WriteFile("retry.json", []byte(passed), 0600))
	testRunner := runner.NewVitest(runner.RunnerConfig{
		ResultPath:       "report.json",
		TestCommand:      `sh -c 'ln -s first.json "$1"' sh {{resultPath}}`,
		RetryTestCommand: `sh -c 'test -L "$1" && test -f "$1" && cp retry.json "$1"' sh {{resultPath}} {{testNamePattern}}`,
	})
	var uploads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/uploads", r.URL.Path)
		uploads.Add(1)
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	client := api.NewClient(api.ClientConfig{UploadBaseURL: server.URL})
	cfg := &config.Config{TestRunner: "vitest", UploadResults: true, UploadToken: "test-token"}
	cases := []plan.TestCase{{Path: "a.spec.js"}}
	var timeline []api.Timeline
	getStderr := captureStderr(t)

	_, err := runTestsWithRetry(t.Context(), client, cfg, testRunner, &cases, 2, nil, &timeline, false, false)

	assert.Contains(t, getStderr(), `Warning: report path "report.json" is a symlink`)
	require.NoError(t, err)
	assert.EqualValues(t, 2, uploads.Load())
	got, err := os.ReadFile("first.json")
	require.NoError(t, err)
	assert.Equal(t, passed, string(got))
}

func TestRun_PlaywrightSkippedTests(t *testing.T) {
	modules, err := filepath.Abs("../runner/testdata/node_modules")
	require.NoError(t, err)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"fallback":true,"tasks":{"0":{"node_number":0,"tests":[{"path":"serial.spec.js","format":"file"}]}}}`)
	}))
	defer server.Close()

	for _, tc := range []struct {
		name        string
		retries     int
		intentional bool
		nativeRetry bool
	}{
		{name: "no retries"},
		{name: "passing retry", retries: 1},
		{name: "intentional skips", retries: 1, intentional: true},
		{name: "native retry runs whole group", nativeRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.Symlink(modules, filepath.Join(dir, "node_modules")))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "playwright.config.js"), []byte(`module.exports = {
  reporter: [['json', { outputFile: './results.json' }]],
}`), 0600))
			fixture := `const { test } = require('@playwright/test');
test.describe.serial('group', () => {
  test('first', () => {
    const fs = require('fs');
    if (!fs.existsSync('ran')) {
      fs.writeFileSync('ran', '');
      throw new Error('flaky');
    }
  });
  test('second', () => { throw new Error('always'); });
  test('third', () => { throw new Error('also always'); });
});
test('independent', () => {});
`
			if tc.intentional {
				fixture = strings.Replace(fixture, "test('second'", "test.skip('second'", 1)
				fixture = strings.Replace(fixture, "test('third'", "test.skip('third'", 1)
				fixture += "test.fixme('not ready', () => {});\n"
			}
			if tc.nativeRetry {
				fixture = strings.Replace(fixture, "throw new Error('always');", "", 1)
				fixture = strings.Replace(fixture, "throw new Error('also always');", "", 1)
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "serial.spec.js"), []byte(fixture), 0600))
			t.Chdir(dir)

			cfg := &config.Config{
				TestRunner: "playwright", TestCommand: filepath.Join(modules, ".bin", "playwright") + " test",
				ResultPath: "results.json", MaxRetries: tc.retries,
				ServerBaseURL: server.URL, Identifier: "plan", OrganizationSlug: "org", SuiteSlug: "suite",
				Parallelism: 1,
			}
			if tc.nativeRetry {
				cfg.TestCommand += " --retries=1"
			}
			output, err := os.CreateTemp(t.TempDir(), "stdout")
			require.NoError(t, err)
			stdout := os.Stdout
			os.Stdout = output
			t.Cleanup(func() { os.Stdout = stdout; output.Close() })
			err = Run(context.Background(), cfg, "")
			os.Stdout = stdout
			data, readErr := os.ReadFile(output.Name())
			require.NoError(t, readErr)
			report := string(data)

			assert.NotContains(t, report, "Errored test files:")
			if tc.intentional || tc.nativeRetry {
				require.NoError(t, err)
				assert.Contains(t, report, "✅ All tests passed.")
				assert.NotContains(t, report, "+++ Failed to run:")
				if tc.intentional {
					assert.Contains(t, report, "+++ Skipped by Playwright:")
				} else {
					assert.NotContains(t, report, "+++ Skipped by Playwright:")
				}
			} else {
				var coded cli.ExitCoder
				require.ErrorAs(t, err, &coded)
				assert.Equal(t, 1, coded.ExitCode())
				assert.Contains(t, report, "+++ Failed to run:")
				assert.Contains(t, report, "Playwright skipped these tests even though they were expected to run:")
				assert.Contains(t, report, "second (serial.spec.js:10)")
				assert.Contains(t, report, "third (serial.spec.js:11)")
				assert.NotContains(t, report, "+++ Skipped by Playwright:")
				assert.NotContains(t, report, "✅ All tests passed.")
				assert.Regexp(t, `Failed to run\s+\|\s+\|\s+2`, report)
				assert.Regexp(t, `first run\s+\|\s+1`, report)
				if tc.retries > 0 {
					assert.Contains(t, report, "❌ Some tests failed to run.")
					assert.Regexp(t, `on retry\s+\|\s+1`, report)
				} else {
					assert.Contains(t, report, "❌ Some tests failed.")
				}
			}
		})
	}
}

func TestRunTestsWithRetry_TestFailedAfterRetry(t *testing.T) {
	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand:      "rspec --format json --out {{resultPath}}",
		RetryTestCommand: "rspec --format json --out {{resultPath}}",
		ResultPath:       "tmp/rspec.json",
	})
	maxRetries := 2
	testCases := []plan.TestCase{
		{
			Path: "testdata/rspec/spec/fruits/apple_spec.rb",
		},
		{
			Path: "testdata/rspec/spec/fruits/tomato_spec.rb",
		},
	}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, maxRetries, []plan.TestCase{}, &timeline, true, false)

	t.Cleanup(func() {
		os.Remove(testRunner.ResultFilePath())
	})

	exitErr := new(exec.ExitError)
	assert.ErrorAs(t, err, &exitErr)

	if testResult.Status() != runner.RunStatusFailed {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusFailed)
	}

	wantFailedTests := []plan.TestCase{
		{
			Scope:      "Tomato",
			Name:       "is vegetable",
			Path:       "./testdata/rspec/spec/fruits/tomato_spec.rb[1:2]",
			Identifier: "./testdata/rspec/spec/fruits/tomato_spec.rb[1:2]",
		},
	}

	if diff := cmp.Diff(testResult.FailedTests(), wantFailedTests); diff != "" {
		t.Errorf("runTestsWithRetry(...) testResult.FailedTests diff (-got +want):\n%s", diff)
	}

	if diff := cmp.Diff(testCases, wantFailedTests); diff != "" {
		t.Errorf("testCases diff (-got +want):\n%s", diff)
	}

	if len(timeline) != 6 {
		t.Errorf("timeline length = %v, want %d", len(timeline), 6)
	}

	events := []string{}
	for _, event := range timeline {
		events = append(events, event.Event)
	}
	if diff := cmp.Diff(events, []string{"test_start", "test_end", "retry_1_start", "retry_1_end", "retry_2_start", "retry_2_end"}); diff != "" {
		t.Errorf("timeline events diff (-got +want):\n%s", diff)
	}
}

func TestRunTestsWithRetry_NoRetryForMutedTest(t *testing.T) {
	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand:      "rspec --format json --out {{resultPath}}  --format documentation",
		ResultPath:       "tmp/rspec.json",
		RetryTestCommand: "rspec --format json --out {{resultPath}}",
	})
	maxRetries := 1
	testCases := []plan.TestCase{
		{
			Path: "./testdata/rspec/spec/fruits/apple_spec.rb",
		},
		{
			// File with failed tests that are muted
			Path: "./testdata/rspec/spec/fruits/tomato_spec.rb",
		},
	}
	mutedTests := []plan.TestCase{
		{Path: "apple_spec.rb:6", Scope: "Apple", Name: "is red"},
		{Path: "tomato_spec.rb:6", Scope: "Tomato", Name: "is vegetable"},
	}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, maxRetries, mutedTests, &timeline, false, false)

	t.Cleanup(func() {
		os.Remove(testRunner.ResultFilePath())
	})

	exitErr := new(exec.ExitError)
	assert.ErrorAs(t, err, &exitErr)

	if testResult.Status() != runner.RunStatusPassed {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusPassed)
	}

	if len(timeline) != 2 {
		t.Errorf("timeline length = %v, want %d", len(timeline), 2)
	}

	events := []string{}
	for _, event := range timeline {
		events = append(events, event.Event)
	}
	if diff := cmp.Diff(events, []string{"test_start", "test_end"}); diff != "" {
		t.Errorf("timeline events diff (-got +want):\n%s", diff)
	}
}

func TestRunTestsWithRetry_RetryForMutedTest(t *testing.T) {
	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand:      "rspec --format json --out {{resultPath}}  --format documentation",
		ResultPath:       "tmp/rspec.json",
		RetryTestCommand: "rspec --format json --out {{resultPath}}",
	})
	maxRetries := 1
	testCases := []plan.TestCase{
		{
			Path: "./testdata/rspec/spec/fruits/apple_spec.rb",
		},
		{
			// File with failed tests that are muted
			Path: "./testdata/rspec/spec/fruits/tomato_spec.rb",
		},
	}
	mutedTests := []plan.TestCase{
		{Path: "tomato_spec.rb:6", Scope: "Tomato", Name: "is vegetable"},
	}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, maxRetries, mutedTests, &timeline, true, false)

	t.Cleanup(func() {
		os.Remove(testRunner.ResultFilePath())
	})

	assert.Error(t, err)

	if testResult.Status() != runner.RunStatusPassed {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusPassed)
	}

	wantFailedTests := []plan.TestCase{
		{
			Scope:      "Tomato",
			Name:       "is vegetable",
			Path:       "./testdata/rspec/spec/fruits/tomato_spec.rb[1:2]",
			Identifier: "./testdata/rspec/spec/fruits/tomato_spec.rb[1:2]",
		},
	}

	if diff := cmp.Diff(testResult.FailedMutedTests(), wantFailedTests); diff != "" {
		t.Errorf("runTestsWithRetry(...) testResult.FailedTests diff (-got +want):\n%s", diff)
	}

	if diff := cmp.Diff(testCases, wantFailedTests); diff != "" {
		t.Errorf("testCases diff (-got +want):\n%s", diff)
	}

	if len(timeline) != 4 {
		t.Errorf("timeline length = %v, want %d", len(timeline), 4)
	}

	events := []string{}
	for _, event := range timeline {
		events = append(events, event.Event)
	}
	if diff := cmp.Diff(events, []string{"test_start", "test_end", "retry_1_start", "retry_1_end"}); diff != "" {
		t.Errorf("timeline events diff (-got +want):\n%s", diff)
	}
}

func TestRunTestsWithRetry_ExecError(t *testing.T) {
	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand: "foobar",
	})
	testCases := []plan.TestCase{
		{Path: "testdata/rspec/spec/fruits/fig_spec.rb"},
	}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, 0, []plan.TestCase{}, &timeline, true, false)

	var execError *exec.Error
	if !errors.As(err, &execError) {
		t.Errorf("runTestsWithRetry(%v) error type = %T (%v), want *exec.Error", testCases, err, err)
	}

	if testResult.Status() != runner.RunStatusUnknown {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusUnknown)
	}
}

func TestRunTestsWithRetry_CommandError(t *testing.T) {
	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand: "rspec --invalid-option",
	})
	maxRetries := 2
	testCases := []plan.TestCase{
		{Path: "testdata/rspec/spec/fruits/fig_spec.rb"},
	}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, maxRetries, []plan.TestCase{}, &timeline, true, false)

	exitError := new(exec.ExitError)
	if !errors.As(err, &exitError) {
		t.Errorf("runTestsWithRetry(...) error type = %T (%v), want *exec.ExitError", err, err)
	}

	if testResult.Status() != runner.RunStatusUnknown {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusUnknown)
	}

	if len(timeline) != 2 {
		t.Errorf("timeline length = %v, want %d", len(timeline), 2)
	}

	events := []string{}
	for _, event := range timeline {
		events = append(events, event.Event)
	}
	if diff := cmp.Diff(events, []string{"test_start", "test_end"}); diff != "" {
		t.Errorf("timeline events diff (-got +want):\n%s", diff)
	}
}

func TestRunTestsWithRetry_RunResultError(t *testing.T) {
	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand:      "rspec --format json --out {{resultPath}}",
		RetryTestCommand: "rspec --format json --out {{resultPath}}",
		ResultPath:       "tmp/rspec.json",
	})
	maxRetries := 2
	testCases := []plan.TestCase{
		{
			Path: "testdata/rspec/spec/fruits/apple_spec.rb",
		},
		{
			Path: "testdata/rspec/spec/fruits/bad_syntax.rb",
		},
	}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, maxRetries, []plan.TestCase{}, &timeline, true, false)

	t.Cleanup(func() {
		os.Remove(testRunner.ResultFilePath())
	})

	exitErr := new(exec.ExitError)
	assert.ErrorAs(t, err, &exitErr)

	if testResult.Status() != runner.RunStatusError {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusError)
	}

	// If RunResult.Status() is RunStatusError, and there are no failed tests, it shouldn't do retry.
	if len(timeline) != 2 {
		t.Errorf("timeline length = %v, want %d", len(timeline), 2)
	}
}

func TestRunTestsWithRetry_TestFileErrored(t *testing.T) {
	modules, err := filepath.Abs(filepath.Join("..", "runner", "testdata", "node_modules"))
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.Symlink(modules, filepath.Join(dir, "node_modules")))
	for name, source := range map[string]string{
		"jest.config.js": `module.exports = {}`,
		"broken.spec.js": `boom()`,
		// Fails on its first run only.
		"flaky.spec.js": `test('flaky', () => {
  const marker = __dirname + '/flaky.marker'
  if (!require('fs').existsSync(marker)) {
    require('fs').writeFileSync(marker, '')
    throw new Error('first run')
  }
})`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(source), 0600))
	}
	t.Chdir(dir)

	testRunner := runner.NewJest(runner.RunnerConfig{
		TestCommand: filepath.Join(modules, ".bin", "jest") + " --runTestsByPath {{testExamples}} --json --outputFile {{resultPath}}",
		// Runs only the retried test's file, so the retry passes.
		RetryTestCommand: filepath.Join(modules, ".bin", "jest") + " --runTestsByPath {{testExamples}} --testNamePattern '{{testNamePattern}}' --json --outputFile {{resultPath}}",
		ResultPath:       filepath.Join(dir, "jest.json"),
	})
	testCases := []plan.TestCase{{Path: "broken.spec.js"}, {Path: "flaky.spec.js"}}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, 1, []plan.TestCase{}, &timeline, false, false)

	// The broken file errors the run, so it still fails after the retry passes.
	exitErr := new(exec.ExitError)
	assert.ErrorAs(t, err, &exitErr)
	assert.Equal(t, runner.RunStatusError, testResult.Status())
	assert.Equal(t, 1, testResult.Statistics().PassedOnRetry)
}

func TestRunTestsWithRetry_GoTestBuildFailed(t *testing.T) {
	t.Chdir("../runner/testdata/go")

	testRunner := runner.NewGoTest(runner.RunnerConfig{
		ResultPath: filepath.Join(t.TempDir(), "gotest.xml"),
	})
	maxRetries := 2
	testCases := []plan.TestCase{
		// A package with a real failing test, which on its own would be retried...
		{Path: "example.com/hello/bad"},
		// ...and a package that fails to build, which must make the run
		// terminal: retrying cannot fix a build failure.
		{Path: "example.com/hello/broken"},
	}
	timeline := []api.Timeline{}
	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, maxRetries, []plan.TestCase{}, &timeline, false, false)

	exitErr := new(exec.ExitError)
	assert.ErrorAs(t, err, &exitErr)

	if testResult.Status() != runner.RunStatusError {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusError)
	}

	// A build failure is terminal: no retry should happen, so the timeline
	// should only contain test_start and test_end.
	if len(timeline) != 2 {
		t.Errorf("timeline length = %v, want %d", len(timeline), 2)
	}
}

func TestFetchOrCreateTestPlan(t *testing.T) {
	files := []string{"apple"}
	testRunner := runner.NewRspec(runner.RunnerConfig{})

	// mock server to return a test plan
	response := `{
	"tasks": {
		"0": {
			"node_number": 0,
			"tests": [
				{
					"path": "apple",
					"format": "file"
				}
			]
		}
	}
}`
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// simulate cache miss for GET test_plan so it will trigger the test plan creation
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message": "Not Found"}`)
		} else {
			fmt.Fprint(w, response)
		}
	}))
	defer svr.Close()

	ctx := context.Background()
	cfg := config.Config{
		NodeIndex:     0,
		Parallelism:   10,
		Identifier:    "identifier",
		ServerBaseURL: svr.URL,
	}
	apiClient := api.NewClient(api.ClientConfig{
		ServerBaseURL: cfg.ServerBaseURL,
	})

	// we want the function to return the test plan fetched from the server
	want := plan.TestPlan{
		Tasks: map[string]*plan.Task{
			"0": {
				NodeNumber: 0,
				Tests:      []plan.TestCase{{Path: "apple", Format: plan.TestCaseFormatFile}},
			},
		},
	}

	got, raw, err := fetchOrCreateTestPlan(ctx, apiClient, &cfg, files, testRunner)
	if err != nil {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) error = %v", cfg, files, err)
	}
	assert.JSONEq(t, response, string(raw))
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) diff (-got +want):\n%s", cfg, files, diff)
	}
}

// withGitRunner overrides the package git-runner seam for the duration of a
// test and restores it on cleanup.
func withGitRunner(t *testing.T, r git.GitRunner) {
	t.Helper()
	prev := newGitRunner
	newGitRunner = func() git.GitRunner { return r }
	t.Cleanup(func() { newGitRunner = prev })
}

func TestFetchOrCreateTestPlanPlanningSummary(t *testing.T) {
	const body = `{"identifier":"existing","parallelism":1,"tasks":{"0":{"tests":[{"format":"selector","value":"apple"}]}},"selection":{"applied":true,"strategy":"manual","candidate_count":4,"selected_count":1,"proportion_cutoff":0.25,"duration_estimates":{"estimator":"mean_with_candidate_median_fallbacks_v1","candidate_total_duration_ms":14000,"selected_total_duration_ms":5000,"candidate_timing_coverage":1.0}},"settings":{"target_time":60,"max_parallelism":2},"sizing":{"method":"timing","target_time_source":"explicit","target_time_ms":60000,"estimated_required_parallelism":1,"runnable_units":1,"max_parallelism_binding":false,"runnable_units_binding":false,"estimator":"p90_with_median_fallbacks_v1","estimated_max_task_duration_ms":8000},"server_only":"unchanged"}`
	for _, mode := range []string{"cached", "create", "old cached", "fetch fallback", "create fallback", "error plan"} {
		t.Run(mode, func(t *testing.T) {
			posts := 0
			svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/filter_tests") {
					fmt.Fprint(w, `{"tests":[]}`)
					return
				}
				if r.Method == http.MethodGet && (mode == "create" || mode == "create fallback") {
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"message":"Not Found"}`)
					return
				}
				if r.Method == http.MethodPost {
					posts++
				}
				switch mode {
				case "fetch fallback", "create fallback":
					w.WriteHeader(http.StatusUnprocessableEntity)
					fmt.Fprint(w, `{"message":"API disabled"}`)
				case "old cached":
					fmt.Fprint(w, `{"parallelism":2,"tasks":{"0":{"tests":[]},"1":{"tests":[]}}}`)
				case "error plan":
					fmt.Fprint(w, `{"parallelism":0,"tasks":{}}`)
				default:
					fmt.Fprint(w, body)
				}
			}))
			defer svr.Close()
			cfg := &config.Config{Identifier: "invocation", Parallelism: 2, SelectionStrategy: "OFF", SelectionParams: map[string]string{"proportion_cutoff": "0.9"}}
			client := api.NewClient(api.ClientConfig{ServerBaseURL: svr.URL})
			getStderr := captureStderr(t)
			printPlanningRequest(os.Stderr, cfg)
			p, raw, err := fetchOrCreateTestPlan(context.Background(), client, cfg, []string{"apple", "banana"}, runner.NewRspec(runner.RunnerConfig{}))
			stderr := getStderr()
			if err != nil {
				t.Fatal(err)
			}
			wants := []string{"Selection: none requested", "proportion_cutoff = 0.9 (not sent)"}
			switch mode {
			case "cached", "create":
				wants = append(wants, "Applied strategy: manual", "Selected: 1 of 4 test selectors (25%)", "Returned parameter: proportion_cutoff = 0.25", "Target time: 60s", "Estimated compute: 5s of 14s (35.7%)", "Estimated nodes needed: 1 (basis unavailable)", "Estimated longest node: 8s (P90 durations; within target)")
				if string(raw) != body {
					t.Errorf("raw plan changed: %s", raw)
				}
			case "old cached":
				wants = append(wants, "No selection metadata returned")
			default:
				wants = append(wants, "Using local fallback", "Not applied: local fallback", "2 test selectors across 2 nodes")
				if !p.Fallback || raw != nil {
					t.Errorf("expected unchanged local fallback contract: %+v, %s", p, raw)
				}
			}
			switch mode {
			case "cached", "old cached":
				wants = append(wants, "Using existing plan")
				if posts != 0 {
					t.Errorf("cache hit created a plan")
				}
			case "create":
				if strings.Contains(stderr, "Using existing plan") || strings.Contains(stderr, "Plan source:") {
					t.Errorf("create response must not claim cache provenance: %s", stderr)
				}
				if posts != 1 {
					t.Errorf("expected one creation request, got %d", posts)
				}
			}
			for _, want := range wants {
				if !strings.Contains(stderr, want) {
					t.Errorf("missing %q:\n%s", want, stderr)
				}
			}
			if strings.Count(stderr, "+++ ") != 1 || strings.Count(stderr, "Selection summary") != 1 || strings.Contains(stderr, "\n\n\n") {
				t.Errorf("redundant planning output:\n%s", stderr)
			}
		})
	}
}

// captureRequestBody serves a cache-miss on GET and records the POST body used
// to create the plan, returning the server and a getter for the captured body.
func captureRequestBody(t *testing.T) (*httptest.Server, func() []byte) {
	t.Helper()
	var body []byte
	response := `{"tasks": {"0": {"node_number": 0, "tests": [{"path": "apple", "format": "file"}]}}}`
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message": "Not Found"}`)
			return
		}
		body, _ = io.ReadAll(r.Body)
		fmt.Fprint(w, response)
	}))
	t.Cleanup(svr.Close)
	return svr, func() []byte { return body }
}

func requestMetadata(t *testing.T, body []byte) map[string]any {
	t.Helper()
	if len(body) == 0 {
		return nil
	}
	var params map[string]any
	if err := json.Unmarshal(body, &params); err != nil {
		t.Fatalf("failed to unmarshal request body: %v", err)
	}
	metadata, _ := params["metadata"].(map[string]any)
	return metadata
}

func TestFetchOrCreateTestPlan_CollectsGitMetadataWhenSelectionActive(t *testing.T) {
	files := []string{"apple"}
	testRunner := runner.NewRspec(runner.RunnerConfig{})

	svr, getBody := captureRequestBody(t)

	// Deterministic git responses: a repo that resolves its default branch and
	// reports a current branch, so collection produces at least one metadata key
	// regardless of the host checkout state.
	withGitRunner(t, &git.FakeGitRunner{Responses: map[string]string{
		"rev-parse --git-dir":                           ".git\n",
		"symbolic-ref --short refs/remotes/origin/HEAD": "origin/main\n",
		"merge-base origin/main HEAD":                   "abc123\n",
		"branch --show-current":                         "my-feature\n",
	}})

	ctx := context.Background()
	cfg := config.Config{
		NodeIndex:         0,
		Parallelism:       10,
		Identifier:        "identifier",
		ServerBaseURL:     svr.URL,
		Remote:            "origin",
		SelectionStrategy: "least-reliable",
	}
	apiClient := api.NewClient(api.ClientConfig{ServerBaseURL: cfg.ServerBaseURL})

	if _, _, err := fetchOrCreateTestPlan(ctx, apiClient, &cfg, files, testRunner); err != nil {
		t.Fatalf("fetchOrCreateTestPlan(...) error = %v", err)
	}

	metadata := requestMetadata(t, getBody())
	if metadata["branch"] != "my-feature" {
		t.Errorf("expected collected git metadata in request body, got metadata = %v", metadata)
	}
}

func TestFetchOrCreateTestPlan_NoGitMetadataWithoutSelection(t *testing.T) {
	files := []string{"apple"}
	testRunner := runner.NewRspec(runner.RunnerConfig{})

	svr, getBody := captureRequestBody(t)

	// The runner must never be consulted when no selection strategy is set.
	withGitRunner(t, &failingGitRunner{t: t})

	ctx := context.Background()
	cfg := config.Config{
		NodeIndex:     0,
		Parallelism:   10,
		Identifier:    "identifier",
		ServerBaseURL: svr.URL,
		// SelectionStrategy intentionally unset.
	}
	apiClient := api.NewClient(api.ClientConfig{ServerBaseURL: cfg.ServerBaseURL})

	if _, _, err := fetchOrCreateTestPlan(ctx, apiClient, &cfg, files, testRunner); err != nil {
		t.Fatalf("fetchOrCreateTestPlan(...) error = %v", err)
	}

	if metadata := requestMetadata(t, getBody()); metadata != nil {
		t.Errorf("expected no metadata in request when SelectionStrategy is unset, got: %v", metadata)
	}
}

// failingGitRunner fails the test if any git command is run.
type failingGitRunner struct{ t *testing.T }

func (f *failingGitRunner) Output(ctx context.Context, args ...string) (string, error) {
	f.t.Helper()
	f.t.Fatalf("git runner unexpectedly invoked with args: %v", args)
	return "", nil
}

func (f *failingGitRunner) OutputWithStdin(ctx context.Context, stdin string, args ...string) (string, error) {
	f.t.Helper()
	f.t.Fatalf("git runner unexpectedly invoked with args: %v", args)
	return "", nil
}

func TestFetchOrCreateTestPlan_CachedPlan(t *testing.T) {
	cachedPlan := `{
	"tasks": {
		"0": {
			"node_number": 0,
			"tests": [
				{
					"path": "apple",
					"format": "file"
				}
			]
		}
	}
}`

	newPlan := `{
	"tasks": {
		"0": {
			"node_number": 0,
			"tests": [
				{
					"path": "banana",
					"format": "file"
				}
			]
		}
	}
}`

	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, cachedPlan)
		} else {
			fmt.Fprint(w, newPlan)
		}
	}))
	defer svr.Close()

	cfg := config.Config{
		NodeIndex:        0,
		Parallelism:      10,
		Identifier:       "identifier",
		ServerBaseURL:    svr.URL,
		OrganizationSlug: "org",
		SuiteSlug:        "suite",
		Branch:           "tat-123/my-cool-feature",
	}
	apiClient := api.NewClient(api.ClientConfig{
		ServerBaseURL:    cfg.ServerBaseURL,
		OrganizationSlug: cfg.OrganizationSlug,
	})

	tests := []string{"banana"}
	testRunner := runner.NewRspec(runner.RunnerConfig{})

	want := plan.TestPlan{
		Tasks: map[string]*plan.Task{
			"0": {
				NodeNumber: 0,
				Tests:      []plan.TestCase{{Path: "apple", Format: plan.TestCaseFormatFile}},
			},
		},
	}

	got, raw, err := fetchOrCreateTestPlan(context.Background(), apiClient, &cfg, tests, testRunner)
	if err != nil {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) error = %v", cfg, tests, err)
	}
	assert.JSONEq(t, cachedPlan, string(raw))
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) diff (-got +want):\n%s", cfg, tests, diff)
	}
}

func TestFetchOrCreateTestPlan_PlanError(t *testing.T) {
	for name, response := range map[string]string{
		"empty-tasks": `{"tasks":{}}`,
		"null-task":   planWithNullTask,
	} {
		t.Run(name, func(t *testing.T) {
			svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, response)
			}))
			defer svr.Close()

			getStderr := captureStderr(t)
			cfg := config.Config{Parallelism: 2, Identifier: "identifier", ServerBaseURL: svr.URL}
			client := api.NewClient(api.ClientConfig{ServerBaseURL: svr.URL})
			files := []string{"apple", "banana", "cherry", "mango"}

			got, raw, err := fetchOrCreateTestPlan(t.Context(), client, &cfg, files, runner.NewRspec(runner.RunnerConfig{}))
			stderr := getStderr()
			require.NoError(t, err)
			assert.Nil(t, raw)
			assert.Equal(t, plan.CreateFallbackPlan(files, 2), got)
			assert.Contains(t, stderr, "Test Engine API failed to generate a plan")
		})
	}
}

func TestRun_PlanWithoutParallelism(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("tests.txt", []byte("apple\nbanana\n"), 0600))
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, planWithoutParallelism)
	}))
	defer svr.Close()
	cfg := getConfig()
	cfg.ServerBaseURL = svr.URL
	cfg.Parallelism = 1
	cfg.TestRunner = "custom"
	cfg.TestCommand = `sh -c 'echo "$@" > ran' sh {{testExamples}}`

	getStderr := captureStderr(t)
	require.NoError(t, Run(t.Context(), cfg, "tests.txt"))
	require.NotContains(t, getStderr(), "Falling back to non-intelligent splitting")
	ran, err := os.ReadFile("ran")
	require.NoError(t, err)
	assert.Equal(t, "apple\n", string(ran))
}

// A selection that matched no tests also has empty tasks, but its selection
// metadata distinguishes it from an error plan, so there is nothing to run
// rather than a full-suite fallback.
func TestFetchOrCreateTestPlan_ZeroMatchSelection(t *testing.T) {
	const response = `{"identifier":"identifier","parallelism":0,"tasks":{},"selection":{"applied":true,"strategy":"manual","candidate_count":4,"selected_count":0}}`
	for _, cached := range []bool{true, false} {
		t.Run(fmt.Sprintf("cached=%v", cached), func(t *testing.T) {
			svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && !cached {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"message": "Not Found"}`)
					return
				}
				fmt.Fprint(w, response)
			}))
			defer svr.Close()

			getStderr := captureStderr(t)
			cfg := config.Config{Parallelism: 2, Identifier: "identifier", ServerBaseURL: svr.URL}
			apiClient := api.NewClient(api.ClientConfig{ServerBaseURL: cfg.ServerBaseURL})

			got, raw, err := fetchOrCreateTestPlan(context.Background(), apiClient, &cfg, []string{"apple", "banana"}, runner.NewRspec(runner.RunnerConfig{}))
			if err != nil {
				t.Fatalf("fetchOrCreateTestPlan() error = %v", err)
			}
			assert.JSONEq(t, response, string(raw))
			assert.False(t, got.Fallback)
			assert.Empty(t, got.Tasks)
			assert.NotContains(t, getStderr(), "failed to generate a plan")
		})
	}
}

// A manual selection that lists selectors but matches none fails before running
// anything, unless --fail-on-no-tests=false opts out. An empty list passes.
func TestRun_ZeroMatchSelection(t *testing.T) {
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"identifier":"identifier","parallelism":0,"tasks":{},"selection":{"applied":true,"strategy":"manual","candidate_count":4,"selected_count":0}}`)
	}))
	defer svr.Close()

	for _, tc := range []struct {
		name          string
		params        map[string]string
		failOnNoTests *bool
		wantErr       string
	}{
		{name: "selectors listed", params: map[string]string{"selectors": "spec/a_spec.rb\n\nspec/b_spec.rb\n"}, wantErr: "(2 listed) matched a test"},
		{name: "legacy files listed", params: map[string]string{"files": "spec/a_spec.rb"}, wantErr: "(1 listed) matched a test"},
		{name: "selectors listed, fail-on-no-tests", params: map[string]string{"selectors": "spec/a_spec.rb"}, failOnNoTests: new(true), wantErr: "(1 listed) matched a test"},
		{name: "selectors listed, opted out", params: map[string]string{"selectors": "spec/a_spec.rb"}, failOnNoTests: new(false)},
		{name: "empty list", params: map[string]string{"selectors": " \n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := getConfig()
			cfg.ServerBaseURL = svr.URL
			cfg.Identifier = "identifier"
			cfg.SelectionStrategy = "manual"
			cfg.SelectionParams = tc.params
			cfg.CollectGitMetadata = new(false)
			cfg.FailOnNoTests = tc.failOnNoTests
			// Running the suite would fail: bktec must not invoke the test runner.
			cfg.TestCommand = "false"

			getStderr := captureStderr(t)
			err := Run(context.Background(), cfg, "")
			stderr := getStderr()
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			assert.NotContains(t, stderr, "Falling back to non-intelligent splitting")
			assert.Contains(t, stderr, "Selection matched none of the 4 candidate test selectors, so there are no tests to run.")
		})
	}
}

func TestFetchOrCreateTestPlan_InternalServerError(t *testing.T) {
	files := []string{"red", "orange", "yellow", "green", "blue", "indigo", "violet"}
	testRunner := runner.NewRspec(runner.RunnerConfig{})

	// mock server to return a 500 Internal Server Error
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}))
	defer svr.Close()

	getStderr := captureStderr(t)

	// set the fetch timeout to 1 second so we don't wait too long
	ctx := context.Background()
	fetchCtx, cancel := context.WithTimeout(ctx, 1*time.Millisecond)
	defer cancel()

	cfg := config.Config{
		NodeIndex:     0,
		Parallelism:   3,
		Identifier:    "identifier",
		Branch:        "tat-123/my-cool-feature",
		ServerBaseURL: svr.URL,
	}
	apiClient := api.NewClient(api.ClientConfig{
		ServerBaseURL: cfg.ServerBaseURL,
	})

	// we want the function to return a fallback plan
	want := plan.CreateFallbackPlan(files, cfg.Parallelism)

	got, raw, err := fetchOrCreateTestPlan(fetchCtx, apiClient, &cfg, files, testRunner)
	if err != nil {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) error = %v", cfg, files, err)
	}
	assert.Nil(t, raw)
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) diff (-got +want):\n%s", cfg, files, diff)
	}

	stderr := getStderr()
	assert.Contains(t, stderr, "Test Engine API timed out")
}

func TestFetchOrCreateTestPlan_SelectorOptInFallbackUsesPathTasks(t *testing.T) {
	packages := []string{
		"github.com/buildkite/test-engine-client/internal/api",
		"github.com/buildkite/test-engine-client/internal/runner",
	}
	testRunner := runner.NewGoTest(runner.RunnerConfig{})

	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}))
	defer svr.Close()

	ctx := context.Background()
	fetchCtx, cancel := context.WithTimeout(ctx, 1*time.Millisecond)
	defer cancel()

	cfg := config.Config{
		NodeIndex:     0,
		Parallelism:   2,
		Identifier:    "identifier",
		Branch:        "main",
		ServerBaseURL: svr.URL,
		SuiteSlug:     "my-suite",
		TestRunner:    "gotest",
	}
	apiClient := api.NewClient(api.ClientConfig{
		ServerBaseURL: cfg.ServerBaseURL,
	})

	got, _, err := fetchOrCreateTestPlan(fetchCtx, apiClient, &cfg, packages, testRunner)
	if err != nil {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) error = %v", cfg, packages, err)
	}

	want := plan.CreateFallbackPlan(packages, cfg.Parallelism)
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) diff (-got +want):\n%s", cfg, packages, diff)
	}

	for _, task := range got.Tasks {
		for _, test := range task.Tests {
			if test.Format == plan.TestCaseFormatSelector || test.Value != "" {
				t.Errorf("fallback test case = %+v, want path-based non-selector task", test)
			}
		}
	}
}

func TestFetchOrCreateTestPlan_BadRequest(t *testing.T) {
	files := []string{"apple", "banana"}
	testRunner := runner.NewRspec(runner.RunnerConfig{})

	// mock server to return 400 Bad Request with JSON body
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"message": "Invalid parameters: runner is required"}`)
	}))
	defer svr.Close()

	ctx := context.Background()

	cfg := config.Config{
		NodeIndex:     0,
		Parallelism:   2,
		Identifier:    "identifier",
		Branch:        "",
		ServerBaseURL: svr.URL,
	}
	apiClient := api.NewClient(api.ClientConfig{
		ServerBaseURL: cfg.ServerBaseURL,
	})

	// we want the function to return an empty test plan and an error
	want := plan.TestPlan{}

	got, _, err := fetchOrCreateTestPlan(ctx, apiClient, &cfg, files, testRunner)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "❌ Invalid Request:")
	assert.Contains(t, err.Error(), "Invalid parameters: runner is required")

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) diff (-got +want):\n%s", cfg, files, diff)
	}
}

func TestFetchOrCreateTestPlan_BillingError(t *testing.T) {
	files := []string{"apple", "banana"}
	testRunner := runner.NewRspec(runner.RunnerConfig{})

	// mock server to return 403 with a billing error
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message": "Billing Error: please update your plan"}`, http.StatusForbidden)
	}))
	defer svr.Close()

	getStderr := captureStderr(t)

	ctx := context.Background()

	cfg := config.Config{
		NodeIndex:     0,
		Parallelism:   2,
		Identifier:    "identifier",
		Branch:        "",
		ServerBaseURL: svr.URL,
	}
	apiClient := api.NewClient(api.ClientConfig{
		ServerBaseURL: cfg.ServerBaseURL,
	})

	// we want the function to return a fallback plan
	want := plan.CreateFallbackPlan(files, cfg.Parallelism)

	got, _, err := fetchOrCreateTestPlan(ctx, apiClient, &cfg, files, testRunner)
	if err != nil {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) error = %v", cfg, files, err)
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) diff (-got +want):\n%s", cfg, files, diff)
	}

	stderr := getStderr()
	assert.Contains(t, stderr, "Billing Error: please update your plan")
	assert.Contains(t, stderr, "Falling back to non-intelligent splitting")
}

func TestFetchOrCreateTestPlan_AuthError(t *testing.T) {
	files := []string{"apple", "banana"}
	testRunner := runner.NewRspec(runner.RunnerConfig{})

	// mock server to return 401 Unauthorized
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"message": "Authentication required. Please supply a valid API Access Token: https://buildkite.com/docs/apis/rest-api#authentication"}`)
	}))
	defer svr.Close()

	ctx := context.Background()

	cfg := config.Config{
		NodeIndex:     0,
		Parallelism:   2,
		Identifier:    "identifier",
		Branch:        "",
		ServerBaseURL: svr.URL,
	}
	apiClient := api.NewClient(api.ClientConfig{
		ServerBaseURL: cfg.ServerBaseURL,
	})

	want := plan.TestPlan{}

	got, _, err := fetchOrCreateTestPlan(ctx, apiClient, &cfg, files, testRunner)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "❌ Authentication Failed:")
	assert.Contains(t, err.Error(), "Authentication required. Please supply a valid API Access Token")

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) diff (-got +want):\n%s", cfg, files, diff)
	}
}

func TestFetchOrCreateTestPlan_ForbiddenError(t *testing.T) {
	files := []string{"apple", "banana"}
	testRunner := runner.NewRspec(runner.RunnerConfig{})

	// mock server to return 403 with a non-billing forbidden error
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message": "Your access token doesn't have the write_suites scope"}`)
	}))
	defer svr.Close()

	ctx := context.Background()

	cfg := config.Config{
		NodeIndex:     0,
		Parallelism:   2,
		Identifier:    "identifier",
		Branch:        "",
		ServerBaseURL: svr.URL,
	}
	apiClient := api.NewClient(api.ClientConfig{
		ServerBaseURL: cfg.ServerBaseURL,
	})

	want := plan.TestPlan{}

	got, _, err := fetchOrCreateTestPlan(ctx, apiClient, &cfg, files, testRunner)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "❌ Access Denied:")
	assert.Contains(t, err.Error(), "Your access token doesn't have the write_suites scope")

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("fetchOrCreateTestPlan(ctx, %v, %v) diff (-got +want):\n%s", cfg, files, diff)
	}
}

func TestSendMetadata(t *testing.T) {
	originalVersion := version.Version
	version.Version = "0.1.0"
	defer func() {
		version.Version = originalVersion
	}()

	timeline := []api.Timeline{
		{Event: "test_start", Timestamp: "2024-06-20T04:46:13.60977Z"},
		{Event: "test_end", Timestamp: "2024-06-20T04:49:09.609793Z"},
	}

	cfg := config.Config{
		BuildID:          "xyz",
		JobID:            "abc",
		StepID:           "pqr",
		OrganizationSlug: "buildkite",
		Parallelism:      10,
		NodeIndex:        5,
		MaxRetries:       2,
		RetryCommand:     "bundle exec rspec --only-failures",
		SuiteSlug:        "rspec",
		TestCommand:      "bundle exec rspec",
		TestRunner:       "rspec",
		JobRetryCount:    0,
		Identifier:       "fruitsabc",
		DebugEnabled:     true,
	}

	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}

		var got api.TestPlanMetadataParams

		err = json.Unmarshal(b, &got)
		if err != nil {
			t.Fatal(err)
		}

		want := api.TestPlanMetadataParams{
			Version:  "0.1.0",
			Timeline: timeline,
			Env:      cfg.EnvPayload(),
			Statistics: runner.RunStatistics{
				Total: 3,
			},
		}

		if diff := cmp.Diff(got, want); diff != "" {
			t.Errorf("sendMetadata() request params diff (-got +want):\n%s", diff)
			w.WriteHeader(http.StatusBadRequest)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer svr.Close()

	client := api.NewClient(api.ClientConfig{
		ServerBaseURL: svr.URL,
	})

	statistics := runner.RunStatistics{
		Total: 3,
	}

	sendMetadata(context.Background(), client, &cfg, timeline, statistics)
}

func TestSendMetadata_Unauthorized(t *testing.T) {
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message": "Unauthorized"}`, http.StatusUnauthorized)
	}))
	defer svr.Close()

	cfg := config.Config{
		OrganizationSlug: "my-org",
		SuiteSlug:        "my-suite",
		Identifier:       "identifier",
		ServerBaseURL:    svr.URL,
	}
	client := api.NewClient(api.ClientConfig{
		ServerBaseURL: cfg.ServerBaseURL,
	})

	timeline := []api.Timeline{}

	statistics := runner.RunStatistics{
		Total: 3,
	}

	sendMetadata(context.Background(), client, &cfg, timeline, statistics)
}

func TestRunTestsWithRetry_NoTestCases_Success(t *testing.T) {
	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand: "rspec --format json --out {{resultPath}}",
		ResultPath:  "tmp/rspec.json",
	})
	maxRetries := 3
	testCases := []plan.TestCase{}
	timeline := []api.Timeline{}
	failOnNoTests := false

	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, maxRetries, []plan.TestCase{}, &timeline, true, failOnNoTests)
	if err != nil {
		t.Errorf("runTestsWithRetry(...) error = %v, want nil", err)
	}

	if testResult.Status() != runner.RunStatusUnknown {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusUnknown)
	}

	if len(timeline) != 0 {
		t.Errorf("timeline length = %v, want 0", len(timeline))
	}
}

func TestTrimTaskLocationPrefix_SkipsSelectorTasks(t *testing.T) {
	task := &plan.Task{
		NodeNumber: 0,
		Tests: []plan.TestCase{
			{Path: "my/project/spec/apple_spec.rb", Format: plan.TestCaseFormatFile},
			{Value: "github.com/buildkite/test-engine-client/internal/api", Format: plan.TestCaseFormatSelector},
			{Path: "my/project/spec/banana_spec.rb[1:1]", Format: plan.TestCaseFormatExample},
		},
	}

	if err := trimTaskLocationPrefix(task, "my/project"); err != nil {
		t.Fatalf("trimTaskLocationPrefix() error = %v", err)
	}

	want := &plan.Task{
		NodeNumber: 0,
		Tests: []plan.TestCase{
			{Path: "spec/apple_spec.rb", Format: plan.TestCaseFormatFile},
			{Value: "github.com/buildkite/test-engine-client/internal/api", Format: plan.TestCaseFormatSelector},
			{Path: "spec/banana_spec.rb[1:1]", Format: plan.TestCaseFormatExample},
		},
	}

	if diff := cmp.Diff(task, want); diff != "" {
		t.Errorf("trimTaskLocationPrefix() diff (-got +want):\n%s", diff)
	}
}

func TestRunTestsWithRetry_NoTestCases_Error(t *testing.T) {
	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand: "rspec --format json --out {{resultPath}}",
		ResultPath:  "tmp/rspec.json",
	})
	maxRetries := 3
	testCases := []plan.TestCase{}
	timeline := []api.Timeline{}
	failOnNoTests := true

	testResult, err := runTestsWithRetry(context.Background(), nil, &config.Config{}, testRunner, &testCases, maxRetries, []plan.TestCase{}, &timeline, true, failOnNoTests)

	if err == nil {
		t.Errorf("runTestsWithRetry(...) error = nil, want error")
	}

	if err.Error() != "no tests assigned to this node" {
		t.Errorf("runTestsWithRetry(...) error = %v, want 'no tests assigned to this node'", err.Error())
	}

	if testResult.Status() != runner.RunStatusUnknown {
		t.Errorf("runTestsWithRetry(...) testResult.Status = %v, want %v", testResult.Status(), runner.RunStatusUnknown)
	}

	if len(timeline) != 0 {
		t.Errorf("timeline length = %v, want 0", len(timeline))
	}
}

func TestRunTestsWithRetry_UploadsResults(t *testing.T) {
	var uploadRequests int
	var gotFormat, gotLocationPrefix string

	uploadSvr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/uploads" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		uploadRequests++
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatalf("parsing multipart form: %v", err)
		}
		gotFormat = r.FormValue("format")
		gotLocationPrefix = r.FormValue("run_env[location_prefix]")
		w.WriteHeader(http.StatusAccepted)
	}))
	defer uploadSvr.Close()

	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand: "rspec --format json --out {{resultPath}}",
		ResultPath:  "tmp/rspec-upload-test.json",
	})
	testCases := []plan.TestCase{
		{Path: "./testdata/rspec/spec/fruits/apple_spec.rb"},
	}
	timeline := []api.Timeline{}
	cfg := &config.Config{
		UploadResults: true,
		UploadToken:   "test-token",
		UploadBaseURL: uploadSvr.URL,
	}
	apiClient := api.NewClient(api.ClientConfig{UploadBaseURL: uploadSvr.URL})

	t.Cleanup(func() { os.Remove(testRunner.ResultFilePath()) })

	_, err := runTestsWithRetry(context.Background(), apiClient, cfg, testRunner, &testCases, 0, []plan.TestCase{}, &timeline, true, false)
	assert.NoError(t, err)
	assert.Equal(t, 1, uploadRequests, "expected one upload request")
	assert.Equal(t, "rspec-json", gotFormat)
	assert.Equal(t, "./", gotLocationPrefix)
}

func TestRunTestsWithRetry_SkipsUploadWhenNoToken(t *testing.T) {
	var uploadRequests int
	uploadSvr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploadRequests++
		w.WriteHeader(http.StatusAccepted)
	}))
	defer uploadSvr.Close()

	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand: "rspec --format json --out {{resultPath}}",
		ResultPath:  "tmp/rspec-no-token-test.json",
	})
	testCases := []plan.TestCase{
		{Path: "./testdata/rspec/spec/fruits/apple_spec.rb"},
	}
	timeline := []api.Timeline{}
	cfg := &config.Config{
		UploadResults: true,
		UploadToken:   "",
	}

	t.Cleanup(func() { os.Remove(testRunner.ResultFilePath()) })

	_, err := runTestsWithRetry(context.Background(), nil, cfg, testRunner, &testCases, 0, []plan.TestCase{}, &timeline, true, false)
	assert.NoError(t, err)
	assert.Equal(t, 0, uploadRequests, "expected no upload requests when token is missing")
}

func TestRunTestsWithRetry_SkipsUploadWhenUploadResultsFalse(t *testing.T) {
	var uploadRequests int
	uploadSvr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploadRequests++
		w.WriteHeader(http.StatusAccepted)
	}))
	defer uploadSvr.Close()

	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand: "rspec --format json --out {{resultPath}}",
		ResultPath:  "tmp/rspec-no-upload-test.json",
	})
	testCases := []plan.TestCase{
		{Path: "./testdata/rspec/spec/fruits/apple_spec.rb"},
	}
	timeline := []api.Timeline{}
	cfg := &config.Config{
		UploadResults: false,
		UploadToken:   "test-token",
	}

	t.Cleanup(func() { os.Remove(testRunner.ResultFilePath()) })

	_, err := runTestsWithRetry(context.Background(), nil, cfg, testRunner, &testCases, 0, []plan.TestCase{}, &timeline, true, false)
	assert.NoError(t, err)
	assert.Equal(t, 0, uploadRequests, "expected no upload requests when UploadResults is false")
}

func TestRunTestsWithRetry_UploadErrorDoesNotFailBuild(t *testing.T) {
	uploadSvr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("server error"))
	}))
	defer uploadSvr.Close()

	testRunner := runner.NewRspec(runner.RunnerConfig{
		TestCommand: "rspec --format json --out {{resultPath}}",
		ResultPath:  "tmp/rspec-upload-error-test.json",
	})
	testCases := []plan.TestCase{
		{Path: "./testdata/rspec/spec/fruits/apple_spec.rb"},
	}
	timeline := []api.Timeline{}
	cfg := &config.Config{
		UploadResults: true,
		UploadToken:   "test-token",
		UploadBaseURL: uploadSvr.URL,
	}
	apiClient := api.NewClient(api.ClientConfig{UploadBaseURL: uploadSvr.URL})

	t.Cleanup(func() { os.Remove(testRunner.ResultFilePath()) })

	result, err := runTestsWithRetry(context.Background(), apiClient, cfg, testRunner, &testCases, 0, []plan.TestCase{}, &timeline, true, false)
	assert.NoError(t, err)
	assert.Equal(t, runner.RunStatusPassed, result.Status(), "build should pass even when upload fails")
}
