package command

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/runner"
	"github.com/buildkite/test-engine-client/v3/internal/version"
)

func fetchDependencyFingerprints(ctx context.Context, client *api.Client, suiteSlug, locationPrefix, command string) (map[string]string, error) {
	// Don't spend the full plan retry budget on an optional lookup.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	keys, err := client.FetchDependencyKeys(ctx, suiteSlug, locationPrefix)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return map[string]string{}, nil
	}
	root, err := checkoutRoot()
	if err != nil {
		return nil, err
	}
	return runner.FingerprintDependencies(root, command, keys), nil
}

func testCommands(cfg *config.Config) string {
	return cfg.TestCommand + "\x00" + cfg.RetryCommand
}

func dependencyPlanInputs(ctx context.Context, client *api.Client, cfg *config.Config) func() *api.DependencyMapParams {
	inputs := sync.OnceValue(func() *api.DependencyMapParams {
		fingerprints, err := fetchDependencyFingerprints(ctx, client, cfg.SuiteSlug, cfg.LocationPrefix, testCommands(cfg))
		if err != nil || len(fingerprints) == 0 {
			printWarning(os.Stderr, "No usable dependency fingerprints. Requesting the full suite.")
			return nil
		}
		return &api.DependencyMapParams{Fingerprints: fingerprints}
	})
	// Matrix jobs share the default identifier despite different inputs; parallel jobs must share one plan.
	if cfg.SelectionStrategy == resultHistoryStrategy && cfg.Parallelism <= 1 && cfg.MaxParallelism == 0 &&
		cfg.Identifier == cfg.BuildID+"/"+cfg.StepID && inputs() != nil {
		values, _ := json.Marshal(inputs())
		cfg.Identifier += fmt.Sprintf("/%x", sha256.Sum256(values))[:17]
	}
	return inputs
}

func limitJestRecordingToUploads(cfg *config.Config) {
	const flag = "BUILDKITE_TEST_ENGINE_UPLOAD_DEPENDENCIES"
	if cfg.TestRunner != "jest" || os.Getenv(flag) != "1" {
		return
	}
	source := os.Getenv("BUILDKITE_SOURCE")
	pr := os.Getenv("BUILDKITE_PULL_REQUEST")
	if cfg.OIDC && cfg.JobID != "" && (source == "webhook" || source == "schedule") &&
		os.Getenv("BUILDKITE_TAG") == "" && (pr == "" || pr == "false") {
		return
	}
	fmt.Fprintln(os.Stderr, "bktest: not uploading Jest dependencies: only push and scheduled builds with OIDC upload, not pull requests or tags")
	if cfg.TestProcessEnv == nil {
		cfg.TestProcessEnv = make(map[string]string)
	}
	cfg.TestProcessEnv[flag] = "0"
}

func hasDependencyResult(result *runner.RunResult) bool {
	for _, record := range result.Dependencies {
		if record.Result == runner.TestStatusPassed || record.Result == runner.TestStatusFailed {
			return true
		}
	}
	return false
}

func uploadDependencies(ctx context.Context, client *api.Client, cfg *config.Config, result *runner.RunResult, locationPrefix string) error {
	if !hasDependencyResult(result) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	root, err := checkoutRoot()
	if err != nil {
		return err
	}
	records := result.FingerprintJestDependencies(root, testCommands(cfg))
	if err := ctx.Err(); err != nil {
		return err
	}
	warnLongSelectors(records)
	bodies, uploaded, err := dependencyUploads(records, locationPrefix, maxUploadSize)
	if err != nil || len(bodies) == 0 {
		return err
	}
	// Collector and API tokens may be static. Only a job token proves provenance.
	token, err := cfg.RequestOIDCToken(ctx)
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("a Buildkite job OIDC token is required for dependency uploads")
	}
	var errs []error
	for i, body := range bodies {
		if err := client.UploadDependencies(ctx, token, body); err != nil {
			if len(bodies) > 1 {
				err = fmt.Errorf("part %d of %d: %w", i+1, len(bodies), err)
			}
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bktest: uploaded Jest dependencies for %d test files\n", uploaded)
	return nil
}

func warnLongSelectors(records map[string]runner.FingerprintedRecord) {
	const limit = 512
	var long []string
	for _, selector := range slices.Sorted(maps.Keys(records)) {
		if len(selector) > limit {
			long = append(long, selector)
		}
	}
	if len(long) > 0 {
		fmt.Fprintf(os.Stderr, "bktest: Test Engine doesn't store dependencies for test paths over %d bytes, so these test files always run: %s\n",
			limit, strings.Join(long, ", "))
	}
}

// The exit status ignores upload failures, so the annotation is what makes them visible.
func reportDependencyUploadFailure(ctx context.Context, cfg *config.Config, uploadErr error) {
	fmt.Fprintf(os.Stderr, "Buildkite Test Engine Client: Warning: could not upload test dependencies: %v\n", uploadErr)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	body := fmt.Sprintf("**A Jest dependency upload failed, so Test Engine didn't store its dependencies.** Test results aren't affected.\n\n"+
		"`%v`\n\nSee [Upload dependencies](https://github.com/buildkite/bktest/blob/main/docs/jest.md#upload-dependencies).", uploadErr)
	cmd := exec.CommandContext(ctx, cfg.BuildkiteAgentCommand, "annotate", "--style", "warning", "--context", "bktest-dependency-upload", body) //nolint:gosec
	if output, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "Buildkite Test Engine Client: Warning: could not annotate the build: %v: %s\n", err, bytes.TrimSpace(output))
	}
}

// Inside Docker, BUILDKITE_BUILD_CHECKOUT_PATH can be the host's path. Use the
// repository root instead, so lockfiles above a workspace stay fingerprinted.
func checkoutRoot() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if root := os.Getenv("BUILDKITE_BUILD_CHECKOUT_PATH"); root != "" {
		if rel, err := filepath.Rel(root, cwd); err == nil && filepath.IsLocal(rel) {
			return root, nil
		}
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		}
		if dir == filepath.Dir(dir) {
			return "", errors.New("couldn't find the repository root to fingerprint dependencies")
		}
	}
}

type uploadSize struct{ bytes, delimiters int }

// Test Engine refuses larger uploads. It counts delimiters to bound the cost of decoding.
var maxUploadSize = uploadSize{bytes: 80 << 20, delimiters: 2_000_000}

var errUploadTooLarge = errors.New("a test file has more dependencies than Test Engine accepts in one upload")

type limitedWriter struct {
	io.Writer
	left uploadSize
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	w.left.bytes -= len(p)
	for _, b := range p {
		switch b {
		case ',', '[', '{', '\n':
			w.left.delimiters--
		}
	}
	if w.left.bytes < 0 || w.left.delimiters < 0 {
		return 0, errUploadTooLarge
	}
	return w.Writer.Write(p)
}

// dependencyUploads halves the records until each upload fits the limit.
func dependencyUploads(records map[string]runner.FingerprintedRecord, locationPrefix string, limit uploadSize) ([][]byte, int, error) {
	selectors := slices.Sorted(maps.Keys(records))
	var recorderVersion string
	for _, selector := range selectors {
		if recorderVersion = records[selector].RecorderVersion; recorderVersion != "" {
			break
		}
	}
	metadata := map[string]string{
		"_type": "metadata", "schema_version": "buildkite.tests.dependencies.upload.v1",
		"producer": "bktest", "producer_version": version.Version, "test_runner": "jest",
		"recorder_version": recorderVersion, "location_prefix": locationPrefix,
	}
	var bodies [][]byte
	var tooLarge []string
	var add func([]string) error
	add = func(selectors []string) error {
		body, err := dependencyMap(records, selectors, metadata, limit)
		if errors.Is(err, errUploadTooLarge) {
			if len(selectors) == 1 {
				tooLarge = append(tooLarge, selectors[0])
				return nil
			}
			half := len(selectors) / 2
			if err := add(selectors[:half]); err != nil {
				return err
			}
			return add(selectors[half:])
		}
		if err != nil {
			return err
		}
		bodies = append(bodies, body)
		return nil
	}
	if err := add(selectors); err != nil {
		return nil, 0, err
	}
	if len(tooLarge) > 0 {
		fmt.Fprintf(os.Stderr, "bktest: these test files have more dependencies than Test Engine accepts, so their dependencies weren't uploaded: %s\n", strings.Join(tooLarge, ", "))
	}
	return bodies, len(selectors) - len(tooLarge), nil
}

func dependencyMap(records map[string]runner.FingerprintedRecord, selectors []string, metadata map[string]string, limit uploadSize) ([]byte, error) {
	fingerprints := make(map[string]string)
	for _, selector := range selectors {
		maps.Copy(fingerprints, records[selector].Fingerprints)
	}

	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	enc := json.NewEncoder(&limitedWriter{w, limit})
	if err := enc.Encode(metadata); err != nil {
		return nil, err
	}
	if err := enc.Encode(map[string]any{"_type": "fingerprints", "fingerprints": fingerprints}); err != nil {
		return nil, err
	}
	for _, selector := range selectors {
		r := records[selector]
		keys := slices.AppendSeq([]string{}, maps.Keys(r.Fingerprints))
		slices.Sort(keys)
		record := map[string]any{
			"_type": "record", "selector": selector, "failed_on_any_attempt": r.FailedOnAnyAttempt,
			"dependency_keys":   keys,
			"incomplete_reason": strings.Join(r.IncompleteReasons(), ","),
		}
		// v1 ignores missing results but rejects the entire upload for other statuses.
		if r.Result == runner.TestStatusPassed || r.Result == runner.TestStatusFailed {
			record["result"] = r.Result
		}
		if err := enc.Encode(record); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
