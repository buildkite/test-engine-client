package runner

import (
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
	keys := []string{glob, "file:src/a/b.js", "file:src/new.js", "dir:src", "dir:missing", "glob:missing/**"}
	before := FingerprintDependencies(root, keys)
	// a.js sorts before a/b.js, opposite to directory walk order.
	require.Equal(t, map[string]string{
		glob:              "f82f940d8e6872e929db9906a14a033d9a08ce9b",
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
	assert.Equal(t, before, FingerprintDependencies(root, keys))
	require.NoError(t, os.WriteFile("src/a/b.js", []byte("changed"), 0644))
	after := FingerprintDependencies(root, keys)
	assert.NotEqual(t, before["file:src/a/b.js"], after["file:src/a/b.js"])
	assert.Equal(t, before[glob], after[glob])
	assert.Equal(t, before["dir:src"], after["dir:src"])
	require.NoError(t, os.Rename("src/a.js", "src/new.js"))
	renamed := FingerprintDependencies(root, keys)
	assert.NotEqual(t, after[glob], renamed[glob])
	assert.NotEqual(t, after["dir:src"], renamed["dir:src"])
	assert.Equal(t, "f2ba8f84ab5c1bce84a7b441cb1959cfc7093b7f", renamed["file:src/new.js"])
}

func TestFingerprintUnavailableInputs(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("PATH", "")
	require.NoError(t, os.WriteFile("labels", []byte("{\"save\":\"Save\"}\n"), 0644))
	require.NoError(t, os.Symlink("labels", "alias"))
	require.NoError(t, os.Symlink("missing", "broken"))
	require.NoError(t, os.Symlink("../outside", "escape"))
	got := FingerprintDependencies(root, []string{
		"file:alias", "file:broken", "file:escape", "glob:esc*", "file:../outside", "file:/absolute",
		"dir:labels", "file:.", "glob:[abc", "runtime:node", "runtime:unknown", "env:PATH",
	})
	assert.Equal(t, map[string]string{
		"file:alias":  "f04aaf82a00323718412dc713f231e108921aaeb",
		"file:broken": "absent",
		"file:.":      "directory",
	}, got)
}

func TestFingerprintSharedFile(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "shared.js")
	require.NoError(t, os.WriteFile(file, nil, 0644))
	s := newSnapshot(root)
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
	r := RunResult{Dependencies: map[string]*DependencyReceipt{
		file:      {Selector: "[slug].js", full: true, Files: []string{file}, Globs: []string{pattern}, Dirs: []string{root}},
		"outside": {Selector: "outside", full: true, Files: []string{root + "-other/test.js"}},
	}}
	got := r.FingerprintJestDependencies(root)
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
	root := t.TempDir()
	project := filepath.Join(root, "packages", "[app]")
	require.NoError(t, os.MkdirAll(project, 0755))
	t.Chdir(project)
	manifest := filepath.Join(project, "package.json")
	for _, file := range []string{manifest, filepath.Join(root, "yarn.lock"), "jest.config.ts", ".babelrc"} {
		require.NoError(t, os.WriteFile(file, nil, 0600))
	}
	r := RunResult{Dependencies: map[string]*DependencyReceipt{
		"a": {Selector: "a", full: true, Files: []string{manifest}},
		"b": {Selector: "b", full: true},
	}}
	receipts := r.FingerprintJestDependencies(root)
	a, b := receipts["a"], receipts["b"]
	require.Empty(t, a.IncompleteReasons())
	require.Empty(t, b.IncompleteReasons())
	require.Equal(t, a.Fingerprints, b.Fingerprints)
	before := a.Fingerprints
	for _, key := range []string{"file:yarn.lock", "file:packages/[app]/package.json", "file:packages/[app]/jest.config.ts", "file:packages/[app]/.babelrc"} {
		assert.Equal(t, emptyBlob, before[key], key)
	}
	assert.Equal(t, "absent", before["file:pnpm-lock.yaml"])
	assert.Equal(t, emptyBlob, before["glob:babel.config.*"])
	const jestGlob = `glob:packages/\[app\]/jest.config.*`
	require.NotEmpty(t, before[jestGlob])
	keys := slices.Collect(maps.Keys(before))
	assert.Equal(t, before, FingerprintDependencies(root, keys))

	require.NoError(t, os.Mkdir("src", 0755))
	for _, name := range []string{".babelrc", ".babelignore"} {
		file := "src/" + name
		require.NoError(t, os.WriteFile(file, nil, 0600))
		assert.NotEqual(t, before, FingerprintDependencies(root, keys), file)
		updated := r.FingerprintJestDependencies(root)["b"]
		require.Empty(t, updated.IncompleteReasons())
		key := "file:packages/[app]/" + file
		assert.Equal(t, emptyBlob, updated.Fingerprints[key])
		require.NoError(t, os.WriteFile(file, []byte("changed"), 0600))
		assert.NotEqual(t, updated.Fingerprints, FingerprintDependencies(root, slices.Collect(maps.Keys(updated.Fingerprints))))
		require.NoError(t, os.Remove(file))
	}

	const ignore = "file:packages/[app]/.babelignore"
	require.Equal(t, "absent", before[ignore])
	require.NoError(t, os.WriteFile(".babelignore", nil, 0600))
	assert.Equal(t, emptyBlob, FingerprintDependencies(root, keys)[ignore])
	require.NoError(t, os.WriteFile(".babelignore", []byte("dist/\n"), 0600))
	assert.Equal(t, "849ddff3b7ec917b5f4563e9a6d3ea63ea512a70", FingerprintDependencies(root, keys)[ignore])
	require.NoError(t, os.Remove(".babelignore"))
	assert.Equal(t, "absent", FingerprintDependencies(root, keys)[ignore])

	require.NoError(t, os.WriteFile("jest.config.ts", []byte("export default {}"), 0600))
	require.NoError(t, os.Remove(filepath.Join(root, "yarn.lock")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "babel.config.cjs"), nil, 0600))
	after := FingerprintDependencies(root, keys)
	assert.Equal(t, before[jestGlob], after[jestGlob])
	assert.NotEqual(t, emptyBlob, after["file:packages/[app]/jest.config.ts"])
	assert.Equal(t, "absent", after["file:yarn.lock"])
	assert.NotEqual(t, emptyBlob, after["glob:babel.config.*"])
	assert.Equal(t, emptyBlob, r.FingerprintJestDependencies(root)["b"].Fingerprints["file:babel.config.cjs"])

	require.NoError(t, os.Symlink("../outside", filepath.Join(root, "yarn.lock")))
	for _, receipt := range r.FingerprintJestDependencies(root) {
		assert.NotContains(t, receipt.Fingerprints, "file:yarn.lock")
		assert.Equal(t, []string{"unreadable_dependency"}, receipt.IncompleteReasons())
	}
}
