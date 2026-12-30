package command

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/git"
	"github.com/buildkite/test-engine-client/v3/internal/runner"
	"github.com/buildkite/test-engine-client/v3/internal/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchDependencyFingerprints(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("BUILDKITE_BUILD_CHECKOUT_PATH", root)
	web := filepath.Join(root, "packages", "web")
	require.NoError(t, os.MkdirAll(web, 0755))
	t.Chdir(web)
	require.NoError(t, os.WriteFile("a.js", []byte("original"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "yarn.lock"), nil, 0600))
	result := runner.RunResult{Dependencies: map[string]*runner.DependencyRecord{
		"a.js": {
			Selector: "a.js", Files: []string{filepath.Join(web, "a.js")},
			Dirs: []string{web}, Globs: []string{filepath.ToSlash(web) + "/*.js"},
		},
	}}
	recorded := result.FingerprintJestDependencies(root, "")["a.js"].Fingerprints
	for _, key := range []string{"file:packages/web/a.js", "dir:packages/web", "glob:packages/web/*.js", "runtime:node", "file:yarn.lock"} {
		require.Contains(t, recorded, key)
	}
	require.Equal(t, "absent", recorded["file:package.json"])
	// A regular file cannot be read as a directory. Omit that key, not the whole map.
	keys := append(slices.Sorted(maps.Keys(recorded)), "dir:packages/web/a.js")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/v2/analytics/organizations/org/suites/suite/dependency_map/keys", r.URL.Path)
		assert.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		assert.Equal(t, "packages/web/", r.URL.Query().Get("location_prefix"))
		json.NewEncoder(w).Encode(map[string][]string{"keys": keys})
	}))
	defer server.Close()
	client := api.NewClient(api.ClientConfig{ServerBaseURL: server.URL, OrganizationSlug: "org", AccessToken: "token"})
	got, err := fetchDependencyFingerprints(t.Context(), client, "suite", "packages/web/", "")
	require.NoError(t, err)
	require.Equal(t, recorded, got)

	require.NoError(t, os.WriteFile("a.js", []byte("changed"), 0600))
	got, err = fetchDependencyFingerprints(t.Context(), client, "suite", "packages/web/", "")
	require.NoError(t, err)
	assert.Equal(t, result.FingerprintJestDependencies(root, "")["a.js"].Fingerprints, got)
	assert.NotEqual(t, recorded["file:packages/web/a.js"], got["file:packages/web/a.js"])
}

func TestFetchDependencyFingerprintsEmpty(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("BUILDKITE_BUILD_CHECKOUT_PATH", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.URL.RawQuery)
		fmt.Fprint(w, `{"keys":[]}`)
	}))
	defer server.Close()
	client := api.NewClient(api.ClientConfig{ServerBaseURL: server.URL, OrganizationSlug: "org"})
	got, err := fetchDependencyFingerprints(t.Context(), client, "suite", "", "")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{}, got)
}

func TestResultHistoryForbiddenPlan(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("files", []byte("a\n"), 0600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/dependency_map/keys") {
			fmt.Fprint(w, `{"keys":[]}`)
			return
		}
		http.Error(w, "Forbidden", http.StatusForbidden)
	}))
	defer server.Close()
	cfg := getConfig()
	cfg.ServerBaseURL = server.URL
	cfg.SelectionStrategy = "result_history"
	cfg.CollectGitMetadata = new(false)
	cfg.TestRunner, cfg.TestCommand = "custom", `touch ran`
	var output bytes.Buffer
	setPlanWriter(t, &output)
	assert.Error(t, Plan(t.Context(), cfg, "files", PlanOutputJSON, ""))
	assert.Empty(t, output.String())
	assert.Error(t, Run(t.Context(), cfg, "files"))
	assert.NoFileExists(t, "ran")
}

func TestResultHistorySelection(t *testing.T) {
	const keys = `{"keys":["file:empty.js","file:missing.js","unknown:key"]}`
	const full = `{"parallelism":1,"tasks":{"0":{"tests":[{"path":"app/a"},{"path":"app/b"},{"path":"app/c"}]}}}`
	const selected = `{"parallelism":1,"tasks":{"0":{"tests":[{"format":"selector","value":"b"},{"format":"selector","value":"c"}]}},
		"selection":{"strategy":"result_history","applied":true,"selected_count":2,"candidate_count":3,
			"reason_counts":{"dependency_changed":1,"future_reason":1}}}`
	const zero = `{"parallelism":0,"tasks":{},"selection":{"strategy":"result_history","applied":true,"selected_count":0}}`
	for _, tc := range []struct {
		name, lookup, response, wantRun string
	}{
		{"run", keys, selected, "b c"},
		{"plan then cached run", keys, selected, "b c"},
		{"pass_only", keys, selected, "b c"},
		{"metadata opt-out", keys, selected, "b c"},
		{"nothing selected", keys, zero, ""},
		{"error plan", keys, `{"tasks":{}}`, "a b c"},
		{"empty shard", keys, `{"tasks":{"0":{"tests":[]}},"selection":{"applied":false,"selected_count":0}}`, "a b c"},
		{"invalid plan JSON", keys, `not JSON`, "a b c"},
		{"malformed selection", keys, `{"tasks":{},"selection":{"applied":"true"}}`, "a b c"},
		{"rejected strategy", keys, full, "a b c"},
		{"unavailable", "404", full, "a b c"},
		{"invalid keys", `{}`, full, "a b c"},
		{"no records", `{"keys":[]}`, full, "a b c"},
		{"unusable keys", `{"keys":["unknown:key"]}`, full, "a b c"},
		{"recording alone", "", full, "a b c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			root, err := os.Getwd()
			require.NoError(t, err)
			t.Setenv("BUILDKITE_BUILD_CHECKOUT_PATH", root)
			require.NoError(t, os.WriteFile("empty.js", nil, 0600))
			require.NoError(t, os.WriteFile("files", []byte("a\nb\nc\n"), 0600))
			collect := tc.name != "recording alone" && tc.name != "metadata opt-out"
			if collect {
				t.Setenv("BUILDKITE_BUILD_ID", "build-1")
				withGitRunner(t, &git.FakeGitRunner{Responses: map[string]string{
					"rev-parse --git-dir":                           ".git",
					"symbolic-ref --short refs/remotes/origin/HEAD": "origin/main",
					"log -1 --format=" + git.MetadataFormat:         "abc123" + strings.Repeat("\x1f", 8) + "message\x1e",
					"merge-base origin/main HEAD":                   "base",
					"diff --no-ext-diff base HEAD":                  "source changes",
					"diff --no-ext-diff --name-only base HEAD":      "empty.js",
				}})
			} else {
				withGitRunner(t, &failingGitRunner{t: t})
			}
			var cached string
			var lookups, posts int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/dependency_map/keys"):
					lookups++
					assert.Equal(t, "GET", r.Method)
					assert.Equal(t, "app/", r.URL.Query().Get("location_prefix"))
					if tc.lookup == "404" {
						http.Error(w, `{"message":"not found"}`, 404)
						return
					}
					fmt.Fprint(w, tc.lookup)
				case !strings.HasSuffix(r.URL.Path, "/test_plan"):
					fmt.Fprint(w, `{}`)
				case r.Method == "GET":
					if cached == "" {
						http.Error(w, `{"message":"not found"}`, 404)
						return
					}
					fmt.Fprint(w, cached)
				default:
					posts++
					var body map[string]json.RawMessage
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					if collect {
						var metadata map[string]string
						assert.NoError(t, json.Unmarshal(body["metadata"], &metadata))
						assert.Equal(t, "abc123", metadata["commit_sha"])
						assert.Equal(t, "origin/main", metadata["base_branch"])
						assert.Equal(t, "build-1", metadata["build_uuid"])
						assert.NotContains(t, metadata, "git_diff")
						assert.NotContains(t, metadata, "files_changed")
					} else {
						assert.NotContains(t, body, "metadata")
					}
					assert.JSONEq(t, `{"selectors":[{"value":"a"},{"value":"b"},{"value":"c"}]}`, string(body["tests"]))
					if tc.lookup == keys && posts == 1 {
						want := `{"strategy":"result_history"}`
						if tc.name == "pass_only" {
							want = `{"strategy":"result_history","params":{"skip":"` + tc.name + `"}}`
						}
						assert.JSONEq(t, want, string(body["selection"]))
						assert.JSONEq(t, `{"fingerprints":{"file:empty.js":"e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","file:missing.js":"absent"}}`, string(body["dependency_map"]))
						if tc.name == "rejected strategy" {
							http.Error(w, `{"message":"unsupported selection"}`, 400)
							return
						}
					} else {
						assert.NotContains(t, body, "selection")
						assert.NotContains(t, body, "dependency_map")
					}
					cached = tc.response
					fmt.Fprint(w, cached)
				}
			}))
			defer server.Close()
			cfg := getConfig()
			cfg.Remote = "origin"
			if tc.name == "metadata opt-out" {
				cfg.CollectGitMetadata = new(false)
			}
			cfg.ServerBaseURL, cfg.LocationPrefix, cfg.Parallelism = server.URL, "app/", 1
			cfg.TestRunner, cfg.TestCommand = "custom", `sh -c 'echo "$@" > ran' sh {{testExamples}}`
			if tc.name == "recording alone" {
				t.Setenv("BUILDKITE_TEST_ENGINE_UPLOAD_DEPENDENCIES", "1")
			} else {
				cfg.SelectionStrategy = "result_history"
				if tc.name == "pass_only" {
					cfg.SelectionParams = map[string]string{"skip": tc.name}
				}
			}
			if tc.name == "plan then cached run" {
				cfg.PlanOut = "plan.json"
				require.NoError(t, Plan(t.Context(), cfg, "files", PlanOutputPlanOut, ""))
				data, err := os.ReadFile(cfg.PlanOut)
				require.NoError(t, err)
				assert.JSONEq(t, selected, string(data))
				cfg.PlanOut = ""
			}
			require.NoError(t, Run(t.Context(), cfg, "files"))
			if tc.lookup == "" {
				assert.Zero(t, lookups)
			} else {
				assert.Equal(t, 1, lookups)
			}
			assert.Equal(t, tc.response, cached)
			if tc.name == "rejected strategy" {
				assert.Equal(t, 2, posts)
			} else {
				assert.Equal(t, 1, posts)
			}
			if tc.wantRun == "" {
				assert.NoFileExists(t, "ran")
			} else {
				data, err := os.ReadFile("ran")
				require.NoError(t, err)
				assert.Equal(t, tc.wantRun, strings.TrimSpace(string(data)))
			}
		})
	}
}

func TestMatrixJobsGetSeparatePlans(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("BUILDKITE_BUILD_CHECKOUT_PATH", root)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"keys":["file:generated.js"]}`)
	}))
	defer server.Close()
	client := api.NewClient(api.ClientConfig{ServerBaseURL: server.URL})
	identifier := func(database string, change func(*config.Config)) string {
		require.NoError(t, os.WriteFile("generated.js", []byte(database), 0o600))
		cfg := getConfig()
		cfg.BuildID, cfg.StepID, cfg.Identifier = "build", "step", "build/step"
		cfg.SelectionStrategy, cfg.Parallelism = "result_history", 1
		change(cfg)
		dependencyPlanInputs(t.Context(), client, cfg)
		return cfg.Identifier
	}
	same := func(*config.Config) {}
	assert.Equal(t, identifier("mysql", same), identifier("mysql", same))
	assert.NotEqual(t, identifier("mysql", same), identifier("postgres", same))
	for name, shared := range map[string]func(*config.Config){
		"parallel jobs":       func(cfg *config.Config) { cfg.Parallelism = 2 },
		"dynamic parallelism": func(cfg *config.Config) { cfg.MaxParallelism = 2 },
		"no selection":        func(cfg *config.Config) { cfg.SelectionStrategy = "" },
		"custom identifier":   func(cfg *config.Config) { cfg.Identifier = "custom" },
	} {
		assert.Equal(t, identifier("mysql", shared), identifier("postgres", shared), name)
	}
}

func TestRunJestDependencyUpload(t *testing.T) {
	agent := filepath.Join(t.TempDir(), "buildkite-agent")
	require.NoError(t, os.WriteFile(agent, []byte(`#!/bin/sh
if [ "$1" = annotate ]; then shift; printf '%s\n' "$@" > "$ANNOTATION"; exit; fi
echo mocktoken
`), 0o755))
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.Mkdir(".git", 0o755))
	t.Setenv("BUILDKITE_BUILD_CHECKOUT_PATH", root)
	t.Setenv("BUILDKITE", "true")
	t.Setenv("BUILDKITE_JOB_ID", "job")
	t.Setenv("BUILDKITE_TEST_ENGINE_OIDC", "true")
	t.Setenv("BUILDKITE_SOURCE", "webhook")
	t.Setenv("BUILDKITE_PULL_REQUEST", "false")
	t.Setenv("BUILDKITE_TAG", "")
	t.Setenv("BUILDKITE_TEST_ENGINE_UPLOAD_DEPENDENCIES", "1")
	require.NoError(t, os.WriteFile("tests.txt", []byte("a.js\nb.js\n"), 0600))
	require.NoError(t, os.WriteFile("a.js", nil, 0600))
	require.NoError(t, os.WriteFile("run.js", []byte(`
const fs = require('fs'), path = require('path')
const dir = process.env.BUILDKITE_TEST_ENGINE_DEPENDENCY_RECORD_DIR
const retry = process.argv[2] === 'retry'
const status = retry ? 'passed' : 'failed'
const name = path.resolve('a.js')
if (process.env.BUILDKITE_TEST_ENGINE_UPLOAD_DEPENDENCIES === '1') {
  fs.mkdirSync(dir, {recursive: true})
  fs.writeFileSync(path.join(dir, 'a.json'), JSON.stringify({
    version: 1, test_runner: 'jest', test_runner_version: '30', recorder_version: '2',
    runtime_version: process.versions.node, test_file: name, partial_run: retry,
    files: [name, path.resolve(retry ? 'second' : 'first')], dirs: [], globs: [],
    incomplete_reason: retry ? 'child_process' : 'worker_thread'
  }))
}
const testResults = [{name, status, assertionResults: [{title:'example', status}]}]
if (!retry) testResults.push({name:path.resolve('b.js'), status:'pending', assertionResults:[{title:'skip',status:'pending'}]})
if (process.env.JEST_REPORT_MODE === 'skipped') testResults[0] = {...testResults[1], name}
if (process.env.JEST_REPORT_MODE === 'missing') testResults.length = 0
fs.writeFileSync(process.argv[3], JSON.stringify({testResults}))
process.exitCode = retry || process.env.JEST_REPORT_MODE === 'skipped' ? 0 : 1
`), 0600))
	for _, tc := range []struct {
		name              string
		retries, response int
		env, value        string
	}{
		{"passes on retry", 1, 202, "BUILDKITE_SOURCE", "schedule"},
		{"rejection preserves failure", 0, 403, "", ""},
		{"PR rejection preserves success", 1, 403, "BUILDKITE_PULL_REQUEST", "12"},
		{"all skipped", 0, 0, "JEST_REPORT_MODE", "skipped"},
		{"all unknown", 0, 0, "JEST_REPORT_MODE", "missing"},
		{"recording disabled", 0, 0, "BUILDKITE_TEST_ENGINE_UPLOAD_DEPENDENCIES", ""},
		{"local run", 0, 0, "BUILDKITE", ""},
		{"no OIDC", 0, 0, "BUILDKITE_TEST_ENGINE_OIDC", "false"},
		{"missing job ID", 0, 0, "BUILDKITE_JOB_ID", ""},
		{"host checkout path in a container", 0, 202, "BUILDKITE_BUILD_CHECKOUT_PATH", "/var/lib/buildkite-agent/builds/agent/org/pipeline"},
		{"PR", 0, 202, "BUILDKITE_PULL_REQUEST", "12"},
		{"tag", 0, 0, "BUILDKITE_TAG", "v1"},
		{"manual", 0, 0, "BUILDKITE_SOURCE", "ui"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv(tc.env, tc.value)
			}
			if os.Getenv("BUILDKITE") == "" {
				t.Setenv("BUILDKITE_JOB_ID", "")
				t.Setenv("BUILDKITE_SOURCE", "")
				t.Setenv("BUILDKITE_TEST_ENGINE_OIDC", "false")
			}
			records := t.TempDir()
			t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_RECORD_DIR", records)
			annotation := filepath.Join(t.TempDir(), "annotation")
			t.Setenv("ANNOTATION", annotation)
			log := captureJobLog(t, "bktest/run")
			var uploads [][]byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/dependencies" {
					fmt.Fprint(w, `{"fallback":true,"tasks":{"0":{"tests":[{"path":"a.js"},{"path":"b.js"}]}}}`)
					return
				}
				assert.Equal(t, "POST", r.Method)
				assert.Equal(t, "Bearer mocktoken", r.Header.Get("Authorization"))
				assert.Equal(t, "gzip", r.Header.Get("Content-Encoding"))
				assert.Equal(t, "application/x-ndjson", r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				uploads = append(uploads, body)
				if tc.response != 0 {
					w.WriteHeader(tc.response)
				}
				if tc.response >= 400 {
					fmt.Fprint(w, `{"message":"Upload refused","code":"test_code"}`)
				}
			}))
			cfg := &config.Config{
				TestRunner: "jest", ResultPath: "result.json", MaxRetries: tc.retries,
				TestCommand: "node run.js first {{resultPath}} {{testExamples}}", RetryCommand: "node run.js retry {{resultPath}} {{testNamePattern}}",
				ServerBaseURL: server.URL, UploadBaseURL: server.URL, Identifier: "plan", Parallelism: 1,
				JobID: os.Getenv("BUILDKITE_JOB_ID"), OrganizationSlug: "org", SuiteSlug: "suite", LocationPrefix: "app/",
				OIDC: os.Getenv("BUILDKITE_TEST_ENGINE_OIDC") == "true", BuildkiteAgentCommand: agent, AccessToken: "api", UploadToken: "static",
			}
			err := Run(t.Context(), cfg, "tests.txt")
			server.Close()
			attempts, readErr := os.ReadDir(records)
			require.NoError(t, readErr)
			if tc.response != 0 || tc.env == "JEST_REPORT_MODE" {
				assert.Len(t, attempts, tc.retries+1)
			} else {
				assert.Empty(t, attempts)
			}
			if tc.retries == 0 && tc.value != "skipped" {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit)
				assert.Equal(t, 1, exit.ExitCode())
			} else {
				require.NoError(t, err)
			}
			output, err := os.ReadFile(log)
			require.NoError(t, err)
			if tc.response == http.StatusAccepted {
				assert.Contains(t, string(output), "bktest: uploaded Jest dependencies for 2 test files\n")
			} else {
				assert.NotContains(t, string(output), "uploaded Jest dependencies")
			}
			if skipped := strings.Contains(string(output), "bktest: not uploading Jest dependencies"); tc.response != 0 || tc.env == "JEST_REPORT_MODE" || tc.env == "BUILDKITE_TEST_ENGINE_UPLOAD_DEPENDENCIES" {
				assert.False(t, skipped)
			} else {
				assert.True(t, skipped)
			}
			if tc.response >= 400 {
				want := fmt.Sprintf("dependency upload returned %d %s: Upload refused (test_code)", tc.response, http.StatusText(tc.response))
				assert.Contains(t, string(output), "Warning: could not upload test dependencies: "+want+"\n")
				args, err := os.ReadFile(annotation)
				require.NoError(t, err)
				assert.True(t, strings.HasPrefix(string(args), "--style\nwarning\n--context\nbktest-dependency-upload\n**"), "annotate args: %q", args)
				assert.Contains(t, string(args), "`"+want+"`")
			} else {
				assert.NotContains(t, string(output), "could not upload test dependencies")
				assert.NoFileExists(t, annotation)
			}
			if tc.response == 0 {
				require.Empty(t, uploads)
				return
			}
			require.Len(t, uploads, 1)
			compressed := bytes.NewReader(uploads[0])
			z, err := gzip.NewReader(compressed)
			require.NoError(t, err)
			z.Multistream(false)
			data, err := io.ReadAll(z)
			require.NoError(t, err)
			require.NoError(t, z.Close())
			assert.Zero(t, compressed.Len())
			lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
			require.Len(t, lines, 4)
			assert.JSONEq(t, fmt.Sprintf(`{"_type":"metadata","schema_version":"buildkite.tests.dependencies.upload.v1","producer":"bktest","producer_version":%q,"test_runner":"jest","recorder_version":"2","location_prefix":"app/"}`, version.Version), string(lines[0]))
			var shared struct {
				Type         string            `json:"_type"`
				Fingerprints map[string]string `json:"fingerprints"`
			}
			require.NoError(t, json.Unmarshal(lines[1], &shared))
			assert.Equal(t, "fingerprints", shared.Type)
			assert.Equal(t, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391", shared.Fingerprints["file:a.js"])
			var a, b map[string]any
			require.NoError(t, json.Unmarshal(lines[2], &a))
			require.NoError(t, json.Unmarshal(lines[3], &b))
			for _, record := range []map[string]any{a, b} {
				assert.Equal(t, "record", record["_type"])
				keys, ok := record["dependency_keys"].([]any)
				require.True(t, ok)
				assert.Contains(t, keys, "runtime:node")
				for _, key := range keys {
					assert.Contains(t, shared.Fingerprints, key)
				}
			}
			assert.Equal(t, "a.js", a["selector"])
			assert.Equal(t, "b.js", b["selector"])
			assert.Equal(t, true, a["failed_on_any_attempt"])
			assert.Contains(t, a["dependency_keys"], "file:first")
			assert.NotContains(t, b["dependency_keys"], "file:first")
			assert.NotContains(t, b, "result")
			assert.Equal(t, "no_record", b["incomplete_reason"])
			if tc.retries > 0 {
				assert.Equal(t, "passed", a["result"])
				assert.Contains(t, a["dependency_keys"], "file:second")
				assert.Equal(t, "child_process,worker_thread", a["incomplete_reason"])
			} else {
				assert.Equal(t, "failed", a["result"])
			}
		})
	}
}

func TestDependencyUploadsFitServerLimits(t *testing.T) {
	records := make(map[string]runner.FingerprintedRecord)
	want := make(map[string][]string)
	for i := range 23 {
		selector := fmt.Sprintf("test%02d.js", i)
		fingerprints := map[string]string{"file:shared.js": "shared"}
		for j := range i + 1 {
			fingerprints[fmt.Sprintf("glob:%s/{a,b}%d", selector, j)] = fmt.Sprintf("hash %d", j)
		}
		records[selector] = runner.FingerprintedRecord{Fingerprints: fingerprints}
		want[selector] = slices.Sorted(maps.Keys(fingerprints))
	}
	last := records["test22.js"]
	last.RecorderVersion = "7"
	records["test22.js"] = last

	for name, limit := range map[string]uploadSize{
		"delimiters": {bytes: 1 << 20, delimiters: 300},
		"bytes":      {bytes: 4000, delimiters: 1 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			bodies, _, err := dependencyUploads(records, "app/", limit)
			require.NoError(t, err)
			require.Greater(t, len(bodies), 1)
			got := make(map[string][]string)
			for _, body := range bodies {
				z, err := gzip.NewReader(bytes.NewReader(body))
				require.NoError(t, err)
				data, err := io.ReadAll(z)
				require.NoError(t, err)
				assert.LessOrEqual(t, len(data), limit.bytes)
				delimiters := 0
				for _, c := range []string{",", "[", "{", "\n"} {
					delimiters += bytes.Count(data, []byte(c))
				}
				assert.LessOrEqual(t, delimiters, limit.delimiters)

				lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
				assert.Contains(t, string(lines[0]), `"recorder_version":"7"`)
				var shared struct{ Fingerprints map[string]string }
				require.NoError(t, json.Unmarshal(lines[1], &shared))
				for _, line := range lines[2:] {
					var record struct {
						Selector string
						Keys     []string `json:"dependency_keys"`
					}
					require.NoError(t, json.Unmarshal(line, &record))
					require.NotContains(t, got, record.Selector)
					got[record.Selector] = record.Keys
					for _, key := range record.Keys {
						assert.Equal(t, records[record.Selector].Fingerprints[key], shared.Fingerprints[key])
					}
				}
			}
			assert.Equal(t, want, got)
		})
	}

	bodies, count, err := dependencyUploads(records, "app/", uploadSize{bytes: 1000, delimiters: 1000})
	require.NoError(t, err)
	uploaded := 0
	for _, body := range bodies {
		z, err := gzip.NewReader(bytes.NewReader(body))
		require.NoError(t, err)
		data, err := io.ReadAll(z)
		require.NoError(t, err)
		assert.NotContains(t, string(data), `"test22.js"`, "an oversized file must not block the others")
		uploaded += bytes.Count(data, []byte(`"_type":"record"`))
	}
	assert.Positive(t, uploaded)
	assert.Less(t, uploaded, 23)
	assert.Equal(t, uploaded, count)
}

func TestUploadDependenciesSendsEveryPart(t *testing.T) {
	agent := filepath.Join(t.TempDir(), "buildkite-agent")
	require.NoError(t, os.WriteFile(agent, []byte("#!/bin/sh\necho mocktoken\n"), 0o755))
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.Mkdir(".git", 0o755))
	t.Setenv("BUILDKITE_BUILD_CHECKOUT_PATH", root)

	records := map[string]*runner.DependencyRecord{}
	result := runner.NewRunResult(nil)
	for i := range 6 {
		selector := fmt.Sprintf("test%d.js", i)
		records[selector] = &runner.DependencyRecord{Selector: selector, Result: runner.TestStatusPassed}
	}
	result.Dependencies = records

	original := maxUploadSize
	maxUploadSize = uploadSize{bytes: 2000, delimiters: 1 << 20}
	t.Cleanup(func() { maxUploadSize = original })

	var posts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts++
		if posts == 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	client := api.NewClient(api.ClientConfig{UploadBaseURL: server.URL})
	cfg := &config.Config{JobID: "job", OIDC: true, BuildkiteAgentCommand: agent}
	err := uploadDependencies(t.Context(), client, cfg, result, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "part 1 of")
	assert.Greater(t, posts, 1, "a failed part must not stop the remaining parts")
}

func TestCheckoutRootFindsRepositoryAboveWorkspace(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	workspace := filepath.Join(root, "packages", "web")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	t.Chdir(workspace)
	t.Setenv("BUILDKITE_BUILD_CHECKOUT_PATH", "/var/lib/buildkite-agent/builds/agent/org/pipeline")

	_, err = checkoutRoot()
	require.Error(t, err, "a workspace isn't the repository root")

	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	got, err := checkoutRoot()
	require.NoError(t, err)
	assert.Equal(t, root, got)
}
