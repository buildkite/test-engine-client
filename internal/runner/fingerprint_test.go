package runner

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const emptyBlob = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391" // git hash-object --stdin </dev/null

func TestFingerprintDependencies(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.MkdirAll("src/a", 0755))
	require.NoError(t, os.WriteFile("src/a.js", []byte("abc"), 0644))
	require.NoError(t, os.WriteFile("src/a/b.js", nil, 0644))
	const glob = "glob:src/**/*.js"
	const recursive = "glob:**/*.js"
	keys := []string{glob, recursive, "file:src/a/b.js", "file:src/new.js", "dir:src", "dir:missing", "glob:missing/**"}
	before := FingerprintDependencies(root, "", keys)
	// a.js sorts before a/b.js, opposite to directory walk order.
	require.Equal(t, map[string]string{
		glob:              "f82f940d8e6872e929db9906a14a033d9a08ce9b",
		recursive:         "f82f940d8e6872e929db9906a14a033d9a08ce9b",
		"dir:src":         "012d10b3ce8830fb45c752b95e44170dcda390cb",
		"file:src/a/b.js": emptyBlob,
		"file:src/new.js": "absent",
		"dir:missing":     "absent",
		"glob:missing/**": emptyBlob,
	}, before)
	for _, dir := range []string{"src/a/node_modules", "src/a/.git"} {
		require.NoError(t, os.Mkdir(dir, 0755))
		require.NoError(t, os.WriteFile(dir+"/ignored.js", nil, 0644))
	}
	assert.Equal(t, before, FingerprintDependencies(root, "", keys))
	require.NoError(t, os.WriteFile("src/a/b.js", []byte("changed"), 0644))
	after := FingerprintDependencies(root, "", keys)
	assert.NotEqual(t, before["file:src/a/b.js"], after["file:src/a/b.js"])
	assert.Equal(t, before[glob], after[glob])
	assert.Equal(t, after[glob], after[recursive])
	assert.Equal(t, before["dir:src"], after["dir:src"])
	require.NoError(t, os.Rename("src/a.js", "src/new.js"))
	renamed := FingerprintDependencies(root, "", keys)
	assert.NotEqual(t, after[glob], renamed[glob])
	assert.Equal(t, renamed[glob], renamed[recursive])
	assert.NotEqual(t, after["dir:src"], renamed["dir:src"])
	assert.Equal(t, "f2ba8f84ab5c1bce84a7b441cb1959cfc7093b7f", renamed["file:src/new.js"])
}

func TestFingerprintRecursiveMockGlobs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		files []string
		want  string
	}{
		{
			name:  "checkout",
			key:   "glob:**/__mocks__/pkg{.*,/index.*}",
			files: []string{"a/__mocks__/pkg.js", "b/__mocks__/pkg/index.js", "b/__mocks__/pkg-extra.js"},
			want:  "6021722eea734f521a928535f975c7d8c0c49959",
		},
		{
			name:  "subfolder",
			key:   "glob:web/**/__mocks__/pkg{.*,/index.*}",
			files: []string{"web/__mocks__/pkg.js", "web/b/__mocks__/pkg/index.js", "web-other/__mocks__/pkg.js"},
			want:  "ef85f71f1b106d2801795443b651d544d82d8551",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range tc.files {
				file := filepath.Join(root, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(file), 0755))
				require.NoError(t, os.WriteFile(file, nil, 0644))
			}
			assert.Equal(t, tc.want, FingerprintDependencies(root, "", []string{tc.key})[tc.key])
		})
	}
}

func TestFingerprintRepoMockIndex(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	const added = "a/__mocks__/pkg/index.ts"
	for _, name := range []string{
		"__mocks__/pkg.js", "__mocks__/pkg.test.js", "__mocks__/pkg/index.js",
		"__mocks__/pkg.ts/child.js", "__mocks__/pkg/index.ts/child.js",
		"a/__mocks__/__mocks__/pkg.test.ts", "a/__mocks__/[scope]/pkg.ts",
		"a/__mocks__/é.ts", "a/__mocks__/one,two.ts", "node_modules/__mocks__/pkg.ts",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0755))
		require.NoError(t, os.WriteFile(name, nil, 0644))
	}

	want := map[string]string{
		"pkg":           "__mocks__/pkg.js\n__mocks__/pkg.test.js\n__mocks__/pkg/index.js\na/__mocks__/__mocks__/pkg.test.ts\n",
		"pkg.test":      "__mocks__/pkg.test.js\na/__mocks__/__mocks__/pkg.test.ts\n",
		"__mocks__/pkg": "a/__mocks__/__mocks__/pkg.test.ts\n",
		`\[scope\]/pkg`: "a/__mocks__/[scope]/pkg.ts\n",
		"[scope]/pkg":   "",
		"p?g":           "__mocks__/pkg.js\n__mocks__/pkg.test.js\n__mocks__/pkg/index.js\na/__mocks__/__mocks__/pkg.test.ts\n",
		"é":             "a/__mocks__/é.ts\n",
		`one\,two`:      "a/__mocks__/one,two.ts\n",
		"missing":       "",
	}
	verify := func() {
		t.Helper()
		var keys []string
		for name := range want {
			keys = append(keys, "glob:**/__mocks__/"+name+"{.*,/index.*}")
			// The one-arm brace uses the general recursive glob path.
			keys = append(keys, "glob:**/{__mocks__}/"+name+"{.*,/index.*}")
		}
		got := FingerprintDependencies(root, "", keys)
		for name, listing := range want {
			id := got["glob:**/__mocks__/"+name+"{.*,/index.*}"]
			assert.Equal(t, textID(listing), id, name)
			assert.Equal(t, got["glob:**/{__mocks__}/"+name+"{.*,/index.*}"], id, name)
		}
	}
	verify()
	require.NoError(t, os.MkdirAll(filepath.Dir(added), 0755))
	require.NoError(t, os.WriteFile(added, nil, 0644))
	for _, name := range []string{"pkg", "p?g"} {
		want[name] += added + "\n"
	}
	verify()
	require.NoError(t, os.Remove(added))
	for _, name := range []string{"pkg", "p?g"} {
		want[name] = want[name][:len(want[name])-len(added)-1]
	}
	verify()
}

func TestFingerprintGlobsWithUnreadableEntries(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	outside := t.TempDir()
	for _, dir := range []string{"web/__mocks__", filepath.Join(outside, "__mocks__")} {
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "foo.ts"), nil, 0644))
	}
	const mocks = "glob:**/__mocks__/foo{.*,/index.*}"
	const scoped = "glob:web/**/__mocks__/foo{.*,/index.*}"
	const named = "glob:**/blocked*"
	keys := []string{mocks, scoped, named, "glob:**/.babelrc*"}
	clean := FingerprintDependencies(root, "", keys)
	require.Len(t, clean, len(keys))
	require.NotEqual(t, emptyBlob, clean[mocks])
	require.Equal(t, clean[mocks], clean[scoped])
	const name = "blocked.ts"
	require.NoError(t, os.WriteFile(name, nil, 0644))
	want := FingerprintDependencies(root, "", keys)
	require.NotEqual(t, clean[named], want[named])
	require.NoError(t, os.Remove(name))

	for _, target := range []string{outside, filepath.Join(outside, "missing"), filepath.Join(root, "web"), filepath.Join(root, "web/__mocks__/foo.ts"), "../.."} {
		t.Run(target, func(t *testing.T) {
			require.NoError(t, os.Symlink(target, name))
			t.Cleanup(func() { require.NoError(t, os.Remove(name)) })
			assert.Equal(t, want, FingerprintDependencies(root, "", keys))
			assert.Empty(t, FingerprintDependencies(root, "", []string{
				"file:" + name, "glob:" + name + "{,.*,/package.json,/index,/index.*}",
			}))
		})
	}
	assert.Equal(t, clean, FingerprintDependencies(root, "", keys))

	t.Run("symlink cycle", func(t *testing.T) {
		require.NoError(t, os.Symlink("loop", "loop"))
		t.Cleanup(func() { require.NoError(t, os.Remove("loop")) })
		assert.Equal(t, map[string]string{scoped: clean[scoped]}, FingerprintDependencies(root, "", keys))
	})

	t.Run("unreadable directory", func(t *testing.T) {
		require.NoError(t, os.MkdirAll(name+"/__mocks__", 0755))
		require.NoError(t, os.WriteFile(name+"/__mocks__/foo.ts", nil, 0644))
		s := newSnapshot(root, "")
		defer s.close()
		s.glob("unused")
		s.globFS.dirs[name] = globDirectory{err: fs.ErrPermission}
		assert.Equal(t, want, s.values(keys))
		assert.Empty(t, s.values([]string{"glob:blocked.ts/**/*.ts"}))

		after := FingerprintDependencies(root, "", keys)
		assert.NotEqual(t, want[mocks], after[mocks])
		assert.Equal(t, want[scoped], after[scoped])
	})
}

func TestFingerprintUnavailableInputs(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("PATH", "")
	require.NoError(t, os.WriteFile("labels", []byte("{\"save\":\"Save\"}\n"), 0644))
	require.NoError(t, os.Symlink("labels", "alias"))
	require.NoError(t, os.Symlink("missing", "broken"))
	require.NoError(t, os.Symlink("../outside", "escape"))
	got := FingerprintDependencies(root, "", []string{
		"file:alias", "file:broken", "file:escape", "glob:esc*", "file:../outside", "file:/absolute",
		"dir:labels", "file:.", "glob:[abc", "glob:**/no-match", "runtime:node", "runtime:unknown", "env:PATH",
	})
	assert.Equal(t, map[string]string{
		"file:alias":       "f04aaf82a00323718412dc713f231e108921aaeb",
		"file:broken":      "absent",
		"glob:**/no-match": emptyBlob,
		"file:.":           "directory",
	}, got)
}

func TestFingerprintRunInputs(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"a", "b"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, dir), 0o755))
	}
	keys := []string{"run:cwd", "run:command"}
	t.Chdir(filepath.Join(root, "a"))
	a := FingerprintDependencies(root, "jest", keys)
	require.Len(t, a, len(keys))
	assert.NotEqual(t, a["run:command"], FingerprintDependencies(root, "jest --config two.js", keys)["run:command"])
	t.Chdir(filepath.Join(root, "b"))
	assert.NotEqual(t, a["run:cwd"], FingerprintDependencies(root, "jest", keys)["run:cwd"])
}

func TestFingerprintSharedFile(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "shared.js")
	require.NoError(t, os.WriteFile(file, nil, 0644))
	s := newSnapshot(root, "")
	defer s.close()
	require.Equal(t, emptyBlob, s.lookup("file:shared.js"))
	require.NoError(t, os.WriteFile(file, []byte("changed"), 0644))
	assert.Equal(t, emptyBlob, s.lookup("file:shared.js"))
}

func TestFingerprintJestPaths(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "[repo]")
	require.NoError(t, os.Mkdir(root, 0755))
	file := filepath.Join(root, "[slug].js")
	require.NoError(t, os.WriteFile(file, nil, 0644))
	pattern := filepath.ToSlash(parent) + `/\[repo\]/\[slug\]{,.*}`
	r := RunResult{Dependencies: map[string]*DependencyRecord{
		file:      {Selector: "[slug].js", full: true, Files: []string{file}, Globs: []string{pattern}, Dirs: []string{root}},
		"outside": {Selector: "outside", full: true, Files: []string{root + "-other/test.js"}},
	}}
	got := r.FingerprintJestDependencies(root, "")
	inside := got["[slug].js"]
	assert.Empty(t, inside.IncompleteReasons())
	assert.Contains(t, inside.Fingerprints, "dir:.")
	assert.Contains(t, inside.Fingerprints, "file:[slug].js")
	match := inside.Fingerprints[`glob:\[slug\]{,.*}`]
	require.NotEmpty(t, match)
	assert.NotEqual(t, emptyBlob, match)
	outside := got["outside"]
	assert.Equal(t, []string{"unreadable_dependency"}, outside.IncompleteReasons())
	assert.NotContains(t, outside.Fingerprints, "file:../[repo]-other/test.js")
}

func TestFingerprintJestGlobals(t *testing.T) {
	const filesSetting = "BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_FILES"
	t.Setenv(filesSetting, "")
	t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_ENV", "TZ")
	t.Setenv("TZ", "UTC")
	root := t.TempDir()
	project := filepath.Join(root, "packages", "[app]")
	require.NoError(t, os.MkdirAll(project, 0755))
	t.Chdir(project)
	manifest := filepath.Join(project, "package.json")
	for _, file := range []string{manifest, filepath.Join(root, "yarn.lock"), "jest.config.ts", ".babelrc"} {
		require.NoError(t, os.WriteFile(file, nil, 0600))
	}
	r := RunResult{Dependencies: map[string]*DependencyRecord{
		"a": {Selector: "a", full: true, Files: []string{manifest}},
		"b": {Selector: "b", full: true},
	}}
	records := r.FingerprintJestDependencies(root, "")
	a, b := records["a"], records["b"]
	require.Empty(t, a.IncompleteReasons())
	require.Empty(t, b.IncompleteReasons())
	require.Equal(t, a.Fingerprints, b.Fingerprints)
	before := a.Fingerprints
	for _, key := range []string{"file:yarn.lock", "file:packages/[app]/package.json", "file:packages/[app]/.babelrc"} {
		assert.Equal(t, emptyBlob, before[key], key)
	}
	assert.Equal(t, "absent", before["file:pnpm-lock.yaml"])
	assert.Equal(t, emptyBlob, before["glob:babel.config.*"])
	const jestGlob = "glob-content:**/jest.config{,.*}.{js,ts,mjs,cjs,mts,cts,json}"
	require.NotEmpty(t, before[jestGlob])
	keys := slices.Collect(maps.Keys(before))
	assert.Equal(t, before, FingerprintDependencies(root, "", keys))

	t.Run("tracks Browserslist config from the working folder to the root", func(t *testing.T) {
		for _, dir := range []string{".", "packages", "packages/[app]"} {
			file := filepath.Join(dir, ".browserslistrc")
			key := "file:" + filepath.ToSlash(file)
			require.Equal(t, "absent", before[key])
			file = filepath.Join(root, file)
			require.NoError(t, os.WriteFile(file, []byte("defaults\n"), 0600))
			added := FingerprintDependencies(root, "", keys)
			require.NotEmpty(t, added[key])
			assert.NotEqual(t, before[key], added[key])
			assert.Equal(t, added, r.FingerprintJestDependencies(root, "")["b"].Fingerprints)
			require.NoError(t, os.WriteFile(file, []byte("last 1 Chrome version\n"), 0600))
			assert.NotEqual(t, added[key], FingerprintDependencies(root, "", keys)[key])
			require.NoError(t, os.Remove(file))
		}
	})

	t.Run("override replaces only shared file defaults", func(t *testing.T) {
		t.Setenv(filesSetting, " \n\t ")
		assert.Equal(t, before, r.FingerprintJestDependencies(root, "")["b"].Fingerprints)

		t.Setenv(filesSetting, ".env.test")
		overridden := r.FingerprintJestDependencies(root, "")
		b := overridden["b"]
		require.NotEmpty(t, before["runtime:node"])
		require.NotEmpty(t, before["env:TZ"])
		expected := map[string]string{
			"runtime:node": before["runtime:node"], "run:cwd": before["run:cwd"], "run:command": before["run:command"],
			"env:TZ": before["env:TZ"], "file:.env.test": "absent",
		}
		assert.Empty(t, b.IncompleteReasons())
		assert.Equal(t, expected, b.Fingerprints)
		expected["file:packages/[app]/package.json"] = emptyBlob
		assert.Equal(t, expected, overridden["a"].Fingerprints)

		t.Setenv(filesSetting, "different.txt")
		assert.Equal(t, expected, FingerprintDependencies(root, "", slices.Collect(maps.Keys(expected))))
		assert.Equal(t, before, FingerprintDependencies(root, "", keys))
	})

	require.NoError(t, os.Mkdir("src", 0755))
	require.NoError(t, os.WriteFile("src/jest.config.ts.html", []byte("coverage report"), 0600))
	assert.Equal(t, before, FingerprintDependencies(root, "", keys))
	for _, name := range []string{".babelrc", ".babelignore"} {
		file := "src/" + name
		require.NoError(t, os.WriteFile(file, nil, 0600))
		assert.NotEqual(t, before, FingerprintDependencies(root, "", keys), file)
		updated := r.FingerprintJestDependencies(root, "")["b"]
		require.Empty(t, updated.IncompleteReasons())
		key := "file:packages/[app]/" + file
		assert.Equal(t, emptyBlob, updated.Fingerprints[key])
		require.NoError(t, os.WriteFile(file, []byte("changed"), 0600))
		assert.NotEqual(t, updated.Fingerprints, FingerprintDependencies(root, "", slices.Collect(maps.Keys(updated.Fingerprints))))
		require.NoError(t, os.Remove(file))
	}
	for file, key := range map[string]string{
		"src/jest.config.base.js": jestGlob,
		"src/tsconfig.test.json":  "glob-content:**/tsconfig*.json",
	} {
		require.NoError(t, os.WriteFile(file, nil, 0600))
		added := FingerprintDependencies(root, "", keys)
		assert.NotEqual(t, before[key], added[key], file)
		assert.Equal(t, added, r.FingerprintJestDependencies(root, "")["b"].Fingerprints)
		require.NoError(t, os.WriteFile(file, []byte("changed"), 0600))
		assert.NotEqual(t, added[key], FingerprintDependencies(root, "", keys)[key], file)
		require.NoError(t, os.Remove(file))
		assert.Equal(t, before[key], FingerprintDependencies(root, "", keys)[key], file)
	}

	const ignore = "file:packages/[app]/.babelignore"
	require.Equal(t, "absent", before[ignore])
	require.NoError(t, os.WriteFile(".babelignore", nil, 0600))
	assert.Equal(t, emptyBlob, FingerprintDependencies(root, "", keys)[ignore])
	require.NoError(t, os.WriteFile(".babelignore", []byte("dist/\n"), 0600))
	assert.Equal(t, "849ddff3b7ec917b5f4563e9a6d3ea63ea512a70", FingerprintDependencies(root, "", keys)[ignore])
	require.NoError(t, os.Remove(".babelignore"))
	assert.Equal(t, "absent", FingerprintDependencies(root, "", keys)[ignore])

	require.NoError(t, os.WriteFile("jest.config.ts", []byte("export default {}"), 0600))
	require.NoError(t, os.Remove(filepath.Join(root, "yarn.lock")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "babel.config.cjs"), nil, 0600))
	after := FingerprintDependencies(root, "", keys)
	assert.NotEqual(t, before[jestGlob], after[jestGlob])
	assert.Equal(t, "absent", after["file:yarn.lock"])
	assert.NotEqual(t, emptyBlob, after["glob:babel.config.*"])
	assert.Equal(t, emptyBlob, r.FingerprintJestDependencies(root, "")["b"].Fingerprints["file:babel.config.cjs"])

	require.NoError(t, os.Symlink("../outside", filepath.Join(root, "yarn.lock")))
	for _, record := range r.FingerprintJestDependencies(root, "") {
		assert.NotContains(t, record.Fingerprints, "file:yarn.lock")
		assert.Equal(t, []string{"unreadable_dependency"}, record.IncompleteReasons())
	}
}

func TestFingerprintJestExtraGlobals(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_FILES", "./.env.test\nconfigs/**/*.{json,js}\nnode_modules/fixture/input.txt\n")
	t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_ENV", "TZ TEST_MODE")
	t.Setenv("TZ", "UTC")
	t.Setenv("TEST_MODE", "")
	require.NoError(t, os.Unsetenv("TEST_MODE"))
	t.Setenv("UNLISTED_TEST_INPUT", "control")
	require.NoError(t, os.WriteFile(".env.test", []byte("abc"), 0600))
	require.NoError(t, os.MkdirAll("configs/nested", 0755))
	require.NoError(t, os.WriteFile("configs/nested/relay.json", nil, 0600))
	require.NoError(t, os.MkdirAll("node_modules/fixture", 0755))
	require.NoError(t, os.WriteFile("node_modules/fixture/input.txt", nil, 0600))
	r := RunResult{Dependencies: map[string]*DependencyRecord{
		"a": {Selector: "a", full: true},
		"b": {Selector: "b", full: true},
	}}
	records := r.FingerprintJestDependencies(root, "")
	a := records["a"]
	before := a.Fingerprints
	require.Empty(t, a.IncompleteReasons())
	require.Equal(t, before, records["b"].Fingerprints)
	assert.Equal(t, "f2ba8f84ab5c1bce84a7b441cb1959cfc7093b7f", before["file:.env.test"])
	assert.Equal(t, emptyBlob, before["file:node_modules/fixture/input.txt"])
	assert.NotContains(t, before, "file:configs/nested/relay.json")
	assert.Regexp(t, `^[a-f0-9]{40}$`, before["env:TZ"])
	assert.Equal(t, "absent", before["env:TEST_MODE"])
	assert.NotContains(t, before, "env:UNLISTED_TEST_INPUT")
	keys := append(slices.Collect(maps.Keys(before)), "env:UNLISTED_TEST_INPUT")
	assert.Equal(t, before, FingerprintDependencies(root, "", keys))

	t.Setenv("TZ", "Australia/Brisbane")
	t.Setenv("TEST_MODE", "")
	require.NoError(t, os.Remove(".env.test"))
	require.NoError(t, os.WriteFile("node_modules/fixture/input.txt", []byte("changed"), 0600))
	require.NoError(t, os.WriteFile("configs/nested/relay.json", []byte("changed"), 0600))
	const glob = "glob-content:configs/**/*.{json,js}"
	edited := FingerprintDependencies(root, "", keys)
	assert.NotEqual(t, before[glob], edited[glob])
	require.NoError(t, os.WriteFile("configs/nested/another.js", nil, 0600))
	after := FingerprintDependencies(root, "", keys)
	assert.NotEqual(t, before["env:TZ"], after["env:TZ"])
	assert.Regexp(t, `^[a-f0-9]{40}$`, after["env:TEST_MODE"])
	assert.Equal(t, "absent", after["file:.env.test"])
	assert.NotEqual(t, before["file:node_modules/fixture/input.txt"], after["file:node_modules/fixture/input.txt"])
	assert.NotEqual(t, edited[glob], after[glob])

	t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_ENV", "TEST_MODE")
	assert.NotContains(t, FingerprintDependencies(root, "", keys), "env:TZ")
	t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_ENV", "TZ,TEST_MODE")
	a = r.FingerprintJestDependencies(root, "")["a"]
	assert.Empty(t, a.IncompleteReasons())
	assert.Equal(t, after, a.Fingerprints)
	assert.Equal(t, after, FingerprintDependencies(root, "", keys))

	t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_ENV", "TZ=UTC")
	a = r.FingerprintJestDependencies(root, "")["a"]
	assert.Equal(t, []string{"unreadable_dependency"}, a.IncompleteReasons())

	t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_ENV", "")
	t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_FILES", "configs")
	a = r.FingerprintJestDependencies(root, "")["a"]
	assert.Equal(t, []string{"unreadable_dependency"}, a.IncompleteReasons())
	assert.NotContains(t, a.Fingerprints, "file:configs")

	t.Run("new inputs from a workspace", func(t *testing.T) {
		root := t.TempDir()
		web := filepath.Join(root, "packages", "web")
		require.NoError(t, os.MkdirAll(web, 0755))
		t.Chdir(web)
		t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_FILES", "packages/web/.env.test\n**/fixture.json")
		a := r.FingerprintJestDependencies(root, "")["a"]
		require.Empty(t, a.IncompleteReasons())
		const file, glob = "file:packages/web/.env.test", "glob-content:**/fixture.json"
		keys := []string{file, glob}
		before := map[string]string{file: "absent", glob: emptyBlob}
		assert.Equal(t, before, map[string]string{file: a.Fingerprints[file], glob: a.Fingerprints[glob]})
		for _, name := range []string{".git", "node_modules"} {
			require.NoError(t, os.Mkdir(filepath.Join(root, name), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(root, name, "fixture.json"), nil, 0600))
		}
		assert.Equal(t, before, FingerprintDependencies(root, "", keys))
		require.NoError(t, os.WriteFile(".env.test", nil, 0600))
		require.NoError(t, os.WriteFile("fixture.json", nil, 0600))
		after := FingerprintDependencies(root, "", keys)
		assert.Equal(t, emptyBlob, after[file])
		assert.NotEqual(t, before[glob], after[glob])
	})
}
