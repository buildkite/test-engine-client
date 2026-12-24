package runner

import (
	"testing"

	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/google/go-cmp/cmp"
)

func TestRetryFileFilters(t *testing.T) {
	tests := []plan.TestCase{{Path: "cart test.js", Scope: "cart", Name: "renders"}}
	const override = "custom --match '{{testNamePattern}}' --out {{resultPath}}"
	custom := []string{"custom", "--match", "^(cart renders)$", "--out", "out.json"}
	jest := []string{"--testNamePattern", "^(cart renders)$", "--json", "--testLocationInResults", "--outputFile", "out.json"}
	vitest := []string{"--testNamePattern", "^(cart renders)$", "--reporter=default", "--reporter=json", "--outputFile", "out.json"}
	for _, tc := range []struct {
		name, runner string
		detect       func(*config.Config) (*PluginRunner, error)
		retry        string
		want         []string
	}{
		{"jest/run", "jest", DetectRunner, "", append([]string{"npx", "jest"}, jest...)},
		{"jest/pool", "jest", DetectPoolRunner, "", append([]string{"npx", "jest", "--runTestsByPath", "cart test.js"}, jest...)},
		{"jest/override", "jest", DetectPoolRunner, override, custom},
		{"vitest/run", "vitest", DetectRunner, "", append([]string{"npx", "vitest", "run"}, vitest...)},
		{"vitest/pool", "vitest", DetectPoolRunner, "", append([]string{"npx", "vitest", "run", "cart test.js"}, vitest...)},
		{"vitest/override", "vitest", DetectPoolRunner, override, custom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := tc.detect(&config.Config{TestRunner: tc.runner, RetryCommand: tc.retry, ResultPath: "out.json"})
			if err != nil {
				t.Fatal(err)
			}
			name, args, err := r.CommandNameAndArgs(tests, true)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want, append([]string{name}, args...)); diff != "" {
				t.Errorf("retry command (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPoolRetryCommand(t *testing.T) {
	for _, tc := range []struct{ runner, path string }{
		{"playwright", "cart test.spec.ts:12"},
		{"pytest", "test_cart.py::test_total[two items]"},
	} {
		for _, retry := range []string{"", "custom-retry {{testExamples}}"} {
			t.Run(tc.runner+"/"+retry, func(t *testing.T) {
				r, err := DetectPoolRunner(&config.Config{TestRunner: tc.runner, TestCommand: "custom-test {{testExamples}}", RetryCommand: retry, ResultPath: "results"})
				if err != nil {
					t.Fatal(err)
				}
				want := "custom-test"
				if retry != "" {
					want = "custom-retry"
				}
				name, args, err := r.CommandNameAndArgs([]plan.TestCase{{Format: plan.TestCaseFormatExample, Path: tc.path}}, true)
				if err != nil || name != want || len(args) != 1 || args[0] != tc.path {
					t.Fatalf("retry = %q %q, %v; want %q with one argument %q", name, args, err, want, tc.path)
				}
			})
		}
	}
}
