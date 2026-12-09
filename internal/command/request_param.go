package command

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/debug"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/runner"
	"github.com/buildkite/test-engine-client/v3/internal/version"
)

type requestTarget struct {
	value string
	file  api.TestPlanFile
}

// printPlanningBanner opens the planning log group shared by plan, run and
// the pool commands.
func printPlanningBanner(w io.Writer) {
	fmt.Fprintln(w, "+++ Buildkite Test Engine Client: Planning")
	fmt.Fprintln(w, "bktec "+version.Version)
}

// printPlanningRequest describes this invocation, not the provenance of a
// returned (possibly cached) plan. Share normalization with the API request.
func printPlanningRequest(w io.Writer, cfg *config.Config) {
	printPlanningBanner(w)
	printRequested(w, cfg)
	if cfg.MaxParallelism == 0 {
		fmt.Fprintf(w, "  Parallelism: %d (fixed)\n", cfg.Parallelism)
	}
}

// printRequested starts the Requested section with the selection and dynamic
// sizing this invocation sends, using the same normalization as the API request.
func printRequested(w io.Writer, cfg *config.Config) {
	fmt.Fprintln(w, "\nRequested")
	selection := buildSelectionParams(cfg.SelectionStrategy, cfg.SelectionParams)
	if selection == nil {
		fmt.Fprint(w, "  Selection: none requested")
		if cfg.SelectionStrategy != "" {
			fmt.Fprintf(w, " (strategy %s disables selection; omitted from API request)", boundedRequestValue(cfg.SelectionStrategy))
		}
		fmt.Fprintln(w)
	} else {
		fmt.Fprintf(w, "  Selection strategy: %s\n", boundedRequestValue(selection.Strategy))
	}
	keys := make([]string, 0, len(cfg.SelectionParams))
	for key := range cfg.SelectionParams {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		value := cfg.SelectionParams[key]
		var rendered string
		switch key {
		case "sample_rate", "threshold", "score_cutoff", "count_cutoff", "proportion_cutoff", "duration_proportion_cutoff", "include_scores", "percent", "top":
			rendered = boundedRequestValue(value)
		case "selectors", "files":
			// Manual selection accepts newline-delimited selectors (files is the
			// legacy key). Count the entries without exposing the list in CI logs.
			rendered = fmt.Sprintf("<%d nonblank entries; %d bytes>", countManualSelectionEntries(value), len(value))
		default:
			// Unknown payloads may contain model inputs, predictions or secrets.
			rendered = fmt.Sprintf("<value omitted; %d bytes>", len(value))
		}
		ignored := ""
		if selection == nil {
			ignored = " (not sent)"
		}
		fmt.Fprintf(w, "    %s = %s%s\n", boundedRequestValue(key), rendered, ignored)
	}
	if cfg.MaxParallelism > 0 {
		target := "automatic"
		if cfg.TargetTime > 0 {
			target = cfg.TargetTime.String()
		}
		fmt.Fprintf(w, "  Target time: %s\n  Maximum nodes: %d\n", target, cfg.MaxParallelism)
	}
}

func boundedRequestValue(value string) string {
	if len(value) > 160 {
		return fmt.Sprintf("<value omitted; %d bytes>", len(value))
	}
	return plan.SummaryValue(value)
}

// createRequestParam generates the parameters needed for a test plan request.
//
// For the Rspec, Cucumber, Pytest, Playwright, and Vitest runners, it fetches test files through the Test Engine API
// that are slow or contain skipped tests. These files are then split into examples
// The remaining files are sent as is.
//
// If location prefix is configured, the file paths are prefixed when making the request to the Test Engine API,
// so that it can correctly identify the files.
//
// If tag filtering is enabled, all files are split into examples to support filtering.
// Currently only the Pytest runner supports tag filtering.
func createRequestParam(ctx context.Context, cfg *config.Config, testTargets []string, client api.Client, runner runner.TestRunner) (api.TestPlanParams, error) {
	testParams, err := requestTestParams(ctx, cfg, client, newRequestTargets(testTargets, runner.LocationPrefix()), runner)
	if err != nil {
		return api.TestPlanParams{}, err
	}

	params := api.TestPlanParams{
		Identifier:     cfg.Identifier,
		Parallelism:    cfg.Parallelism,
		MaxParallelism: cfg.MaxParallelism,
		TargetTime:     cfg.TargetTime.Seconds(),
		Branch:         cfg.Branch,
		Selection:      buildSelectionParams(cfg.SelectionStrategy, cfg.SelectionParams),
		Metadata:       cfg.Metadata,
		Runner:         cfg.TestRunner,
		Tests:          testParams,
		LocationPrefix: cfg.LocationPrefix,
	}

	return params, nil
}

func newRequestTargets(values []string, prefix string) []requestTarget {
	targets := make([]requestTarget, 0, len(values))
	for _, value := range values {
		targets = append(targets, requestTarget{
			value: value,
			file:  api.TestPlanFile{Path: prefixPath(value, prefix)},
		})
	}
	return targets
}

func requestTestParams(ctx context.Context, cfg *config.Config, client api.Client, targets []requestTarget, runner runner.TestRunner) (api.TestPlanParamsTest, error) {
	features := runner.SupportedFeatures()
	if !features.SplitByExample {
		return encodeRequestTargets(targets), nil
	}

	// If tag filtering is enabled, we must split all files to allow to enable filtering.
	// Tag filtering is currently only supported for pytest.
	if cfg.TagFilters != "" && runner.Name() == "pytest" {
		return expandAllTargets(targets, runner)
	}

	if !shouldFilterAndSplitSelectorFiles(cfg, runner) {
		return encodeRequestTargets(targets), nil
	}

	return filterAndExpandTargets(ctx, cfg, client, targets, runner)
}

func shouldUseSelectorSplitting(runner runner.TestRunner) bool {
	return runner.SupportedFeatures().SplitBySelector
}

func shouldFilterAndSplitSelectorFiles(cfg *config.Config, runner runner.TestRunner) bool {
	features := runner.SupportedFeatures()
	needsFilteredFiles := cfg.SplitByExample || features.Skip
	return features.SplitByExample && needsFilteredFiles
}

func selectorParamsFromValues(values []string) []api.TestPlanParamsSelector {
	selectors := make([]api.TestPlanParamsSelector, 0, len(values))
	for _, value := range values {
		selectors = append(selectors, api.TestPlanParamsSelector{Value: value})
	}
	return selectors
}

func exampleParamsFromTestCases(testCases []plan.TestCase) []api.TestPlanExample {
	examples := make([]api.TestPlanExample, 0, len(testCases))
	for _, testCase := range testCases {
		examples = append(examples, api.TestPlanExample{
			Format:     testCase.Format,
			Identifier: testCase.Identifier,
			Name:       testCase.Name,
			Path:       testCase.Path,
			Scope:      testCase.Scope,
		})
	}
	return examples
}

func encodeRequestTargets(targets []requestTarget) api.TestPlanParamsTest {
	values := make([]string, 0, len(targets))
	for _, target := range targets {
		values = append(values, target.value)
	}
	return api.TestPlanParamsTest{Selectors: selectorParamsFromValues(values)}
}

// countManualSelectionEntries counts the nonblank entries in a manual
// selection's newline-delimited selectors (or legacy files) parameter.
func countManualSelectionEntries(list string) int {
	count := 0
	for line := range strings.SplitSeq(list, "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count
}

// buildSelectionParams returns the selection payload sent to the Test Engine
// API, or nil when no strategy was requested.
//
// Beyond the empty string, a handful of human-intuitive sentinel values
// ("none", "off", "false", "disabled", "no", plus whitespace and case
// variants) are also coerced to nil. This is defence-in-depth against a
// recurring foot-gun: pipelines that set BUILDKITE_TEST_ENGINE_SELECTION_STRATEGY
// to a human-readable "turn it off" value get a confusing 400 from the
// server, which only accepts the strict allowlist (random, manual,
// rspec_changed_files, xgboost). See TE-5641 / TE-5638 for context. Every
// other value, including typos, is still forwarded verbatim so the backend
// remains authoritative for strategy validation.
func buildSelectionParams(strategy string, params map[string]string) *api.SelectionParams {
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "", "none", "off", "false", "disabled", "no":
		return nil
	}

	return &api.SelectionParams{
		Strategy: strategy,
		Params:   params,
	}
}

// getExamplesWithPrefix returns the examples within filePaths, and the
// filePaths the runner declined to split, which must stay whole files.
func getExamplesWithPrefix(filePaths []string, testRunner runner.TestRunner) ([]plan.TestCase, []string, error) {
	prefix := testRunner.LocationPrefix()
	trimmedPaths := make([]string, len(filePaths))
	prefixedPaths := make(map[string]string, len(filePaths))

	// runner.GetExamples will call the test runner with the file paths.
	// Because the test runner expects the file paths without the prefix (it doesn't know about the prefix),
	// we need to trim the prefix before passing the file paths to the runner.
	for i, filePath := range filePaths {
		path, err := trimFilePathPrefix(filePath, prefix)
		if err != nil {
			return nil, nil, fmt.Errorf("trim file path prefix: %w", err)
		}
		trimmedPaths[i] = path
		prefixedPaths[path] = filePath
	}

	var examples []plan.TestCase
	var unsplitFiles []string
	var err error
	switch discoverer := testRunner.(type) {
	case runner.PartialExampleDiscoverer:
		var unsplitTrimmed []string
		examples, unsplitTrimmed, err = discoverer.GetExamplesAndUnsplitFiles(trimmedPaths)
		for _, path := range unsplitTrimmed {
			unsplitFiles = append(unsplitFiles, prefixedPaths[path])
		}
	case runner.ExampleDiscoverer:
		examples, err = discoverer.GetExamples(trimmedPaths)
	default:
		return nil, nil, fmt.Errorf("runner %q advertises split by example but does not implement example discovery", testRunner.Name())
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get examples: %w", err)
	}

	// After getting the examples from the runner, we need to re-apply the prefix to the example paths
	// before sending them to the Test Engine API.
	if prefix != "" {
		for i := range examples {
			// The 'Identifier' field in an example may not always be a file path.
			// Since the Test Engine API only uses the 'Path' field, we only apply the prefix to 'Path'.
			examples[i].Path = prefixPath(examples[i].Path, prefix)
		}
	}

	return examples, unsplitFiles, nil
}

// expandAllTargets splits every target into examples to support tag filtering.
func expandAllTargets(targets []requestTarget, runner runner.TestRunner) (api.TestPlanParamsTest, error) {
	debug.Printf("Splitting all %d files", len(targets))
	filePaths := make([]string, 0, len(targets))
	for _, target := range targets {
		filePaths = append(filePaths, target.file.Path)
	}

	examples, unsplitFiles, err := getExamplesWithPrefix(filePaths, runner)
	if err != nil {
		return api.TestPlanParamsTest{}, err
	}

	debug.Printf("Got %d examples from all files", len(examples))

	params := api.TestPlanParamsTest{
		Examples: exampleParamsFromTestCases(examples),
	}
	for _, target := range targets {
		if slices.Contains(unsplitFiles, target.file.Path) {
			params.Selectors = append(params.Selectors, api.TestPlanParamsSelector{Value: target.value})
		}
	}
	return params, nil
}

// filterAndExpandTargets filters targets through the Test Engine API, expands filtered targets
// into examples, and encodes the remaining targets as selectors.
func filterAndExpandTargets(ctx context.Context, cfg *config.Config, client api.Client, targets []requestTarget, runner runner.TestRunner) (api.TestPlanParamsTest, error) {
	files := make([]api.TestPlanFile, 0, len(targets))
	for _, target := range targets {
		files = append(files, target.file)
	}

	examples, filteredFilesMap, err := filterAndExpandFiles(ctx, cfg, client, files, runner, "selector-backed files")
	if err != nil {
		return api.TestPlanParamsTest{}, err
	}

	if len(filteredFilesMap) == 0 {
		return encodeRequestTargets(targets), nil
	}

	remainingTargets := make([]requestTarget, 0, len(targets)-len(filteredFilesMap))
	for _, target := range targets {
		if _, ok := filteredFilesMap[target.file.Path]; !ok {
			remainingTargets = append(remainingTargets, target)
		}
	}

	params := encodeRequestTargets(remainingTargets)
	params.Examples = examples
	return params, nil
}

func filterAndExpandFiles(ctx context.Context, cfg *config.Config, client api.Client, files []api.TestPlanFile, runner runner.TestRunner, label string) ([]api.TestPlanExample, map[string]bool, error) {
	debug.Printf("Filtering %d %s", len(files), label)
	filteredFiles, err := client.FilterTests(ctx, cfg.SuiteSlug, api.FilterTestsParams{
		Files:          files,
		Env:            cfg.EnvPayload(),
		MaxParallelism: cfg.MaxParallelism,
		TargetTime:     cfg.TargetTime.Seconds(),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("filter tests: %w", err)
	}

	filteredFilesMap := make(map[string]bool, len(filteredFiles))
	if len(filteredFiles) == 0 {
		debug.Printf("No filtered %s found", label)
		return nil, filteredFilesMap, nil
	}

	debug.Printf("Filtered %d %s", len(filteredFiles), label)
	debug.Printf("Getting examples for %d filtered %s", len(filteredFiles), label)

	filteredFilesPath := make([]string, 0, len(filteredFiles))
	for _, file := range filteredFiles {
		filteredFilesMap[file.Path] = true
		filteredFilesPath = append(filteredFilesPath, file.Path)
	}

	// The filtered files returned by the API include the location prefix in their paths,
	// so we should trim the prefix before passing the file paths to the runner to get the examples,
	// then re-apply the prefix to the example paths collected by the runner.
	examples, unsplitFiles, err := getExamplesWithPrefix(filteredFilesPath, runner)
	if err != nil {
		return nil, nil, err
	}

	// A filtered file that the runner declined to split stays in the request as a whole file.
	for _, file := range unsplitFiles {
		delete(filteredFilesMap, file)
	}

	debug.Printf("Got %d examples within the filtered %s", len(examples), label)
	return exampleParamsFromTestCases(examples), filteredFilesMap, nil
}
