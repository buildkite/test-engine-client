package runner

import (
	"bytes"
	"crypto/sha1" // #nosec G505 -- Git's SHA-1 object format.
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unicode/utf8"

	"drjosh.dev/zzglob"
	"github.com/buildkite/test-engine-client/v3/internal/debug"
)

var globalEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// FingerprintDependencies evaluates repository-relative keys for a new build.
// Missing answers must count as changed, never as matching an absent file.
func FingerprintDependencies(root, command string, keys []string) map[string]string {
	s := newSnapshot(root, command)
	defer s.close()
	return s.values(keys)
}

func (s *snapshot) values(keys []string) map[string]string {
	values := make(map[string]string, len(keys))
	if s.repo == nil {
		return values
	}
	for _, key := range keys {
		if value := s.lookup(key); value != "" {
			values[key] = value
		}
	}
	return values
}

// Cache each key, including failed lookups, across records in one build.
type snapshot struct {
	root      string
	repo      *os.Root
	command   string
	cache     map[string]string
	globalEnv []string
	globFS    *globFilesystem
	globPaths func() ([]string, error)
	repoMocks map[string][]string
}

func newSnapshot(root, command string) *snapshot {
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	repo, _ := os.OpenRoot(root) // An unavailable checkout yields no answers.
	globalEnv := strings.FieldsFunc(os.Getenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_ENV"), func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	})
	return &snapshot{
		root: root, repo: repo, command: command, cache: make(map[string]string), globalEnv: globalEnv,
	}
}

func (s *snapshot) close() {
	if s.repo != nil {
		_ = s.repo.Close()
	}
}

func (s *snapshot) lookup(key string) string {
	if value, ok := s.cache[key]; ok {
		return value
	}
	value := s.fingerprint(key)
	s.cache[key] = value
	return value
}

func (s *snapshot) fingerprint(key string) string {
	switch key {
	case "runtime:node":
		version, err := exec.Command("node", "-p", "process.versions.node").Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(version))
	case "run:cwd":
		// Packages in one suite can have test files with the same relative path.
		cwd, err := os.Getwd()
		if err != nil {
			return ""
		}
		if cwd, err = filepath.EvalSymlinks(cwd); err != nil {
			return ""
		}
		dir, err := filepath.Rel(s.root, cwd)
		if err != nil {
			return ""
		}
		return textID(filepath.ToSlash(dir))
	case "run:command":
		return textID(s.command)
	}
	kind, name, ok := strings.Cut(key, ":")
	if kind == "env" && ok {
		// Planning keys come from the server; only hash names the job opted into.
		if !slices.Contains(s.globalEnv, name) || !globalEnvName.MatchString(name) {
			return ""
		}
		value, set := os.LookupEnv(name)
		if !set {
			return "absent"
		}
		digest := sha256.Sum256([]byte(value))
		// Keep the width of other fingerprints for the server's insert-size estimate.
		return fmt.Sprintf("%x", digest[:sha1.Size])
	}
	if !ok || !fs.ValidPath(name) || strings.ContainsRune(name, 0) {
		return ""
	}
	switch kind {
	case "file":
		info, err := fs.Stat(s.repo.FS(), name)
		if errors.Is(err, fs.ErrNotExist) {
			return "absent"
		}
		if err != nil {
			return ""
		}
		if info.IsDir() {
			return "directory"
		}
		if !info.Mode().IsRegular() {
			return ""
		}
		file, err := s.repo.Open(name)
		if err != nil {
			return ""
		}
		defer file.Close()
		return gitBlobID(file, info.Size())
	case "dir":
		entries, err := fs.ReadDir(s.repo.FS(), name)
		if errors.Is(err, fs.ErrNotExist) {
			return "absent"
		}
		if err != nil {
			return ""
		}
		// ReadDir sorts immediate entries by name.
		var listing bytes.Buffer
		for _, entry := range entries {
			listing.WriteString(entry.Name())
			listing.WriteByte('\n')
		}
		return gitBlobID(&listing, int64(listing.Len()))
	case "glob":
		id, _ := s.glob(name)
		return id
	case "glob-content":
		id, matches := s.glob(name)
		if id == "" {
			return ""
		}
		var listing strings.Builder
		for _, match := range matches {
			id := s.lookup("file:" + match)
			if id == "" {
				return ""
			}
			fmt.Fprintf(&listing, "%s\x00%s\n", match, id)
		}
		return gitBlobID(strings.NewReader(listing.String()), int64(listing.Len()))
	default:
		return ""
	}
}

func textID(text string) string {
	return gitBlobID(strings.NewReader(text), int64(len(text)))
}

// Match git hash-object --stdin even for generated files and checkouts without Git.
func gitBlobID(input io.Reader, size int64) string {
	h := sha1.New() // #nosec G401 -- Git blob identity, not authentication.
	if _, err := fmt.Fprintf(h, "blob %d\x00", size); err != nil {
		return ""
	}
	if n, err := io.Copy(h, input); err != nil || n != size {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Keep pattern-specific walk roots and errors without rereading directories.
type globFilesystem struct {
	fs.FS
	dirs map[string]globDirectory
}

type globDirectory struct {
	entries []fs.DirEntry
	err     error
}

func (g *globFilesystem) Stat(name string) (fs.FileInfo, error) {
	return fs.Stat(g.FS, name)
}

func (g *globFilesystem) ReadDir(name string) ([]fs.DirEntry, error) {
	dir, ok := g.dirs[name]
	if !ok {
		dir.entries, dir.err = fs.ReadDir(g.FS, name)
		g.dirs[name] = dir
	}
	return dir.entries, dir.err
}

const globSpecial = `*?[]{}\,`

func repoMockName(pattern string) string {
	name, prefixed := strings.CutPrefix(pattern, "**/__mocks__/")
	name, suffixed := strings.CutSuffix(name, "{.*,/index.*}")
	if !prefixed || !suffixed {
		return ""
	}
	var literal strings.Builder
	literal.Grow(len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '\\':
			i++
			if i == len(name) || !strings.ContainsRune(`\*?[]{}~`, rune(name[i])) {
				return ""
			}
			c = name[i]
		case c >= utf8.RuneSelf || strings.ContainsRune(globSpecial, rune(c)):
			return ""
		}
		literal.WriteByte(c)
	}
	return literal.String()
}

func (s *snapshot) mockPaths(name string, paths []string) []string {
	if s.repoMocks == nil {
		s.repoMocks = make(map[string][]string)
		const marker = "/__mocks__/"
		for _, path := range paths {
			// A path under nested mock directories can satisfy more than one name.
			for rest := "/" + path; ; {
				i := strings.Index(rest, marker)
				if i < 0 {
					break
				}
				rest = rest[i+len(marker)-1:]
				tail := rest[1:]
				base := strings.LastIndexByte(tail, '/') + 1
				for i, c := range []byte(tail[base:]) {
					if c == '.' {
						key := tail[:base+i]
						s.repoMocks[key] = append(s.repoMocks[key], path)
					}
				}
				if base > 0 && strings.HasPrefix(tail[base:], "index.") {
					key := tail[:base-1]
					s.repoMocks[key] = append(s.repoMocks[key], path)
				}
			}
		}
	}
	return s.repoMocks[name]
}

// Return the matches too so global config files can be hashed without a second walk.
func (s *snapshot) glob(pattern string) (string, []string) {
	// The recorder uses forward slashes and backslash escapes on every OS.
	p, err := zzglob.Parse(pattern, zzglob.ExpandTilde(false), zzglob.WithSwapSlashes(false), zzglob.AllowEscaping(true))
	if err != nil {
		return "", nil
	}
	if s.globFS == nil {
		s.globFS = &globFilesystem{s.repo.FS(), make(map[string]globDirectory)}
		s.globPaths = sync.OnceValues(func() ([]string, error) {
			paths, err := s.walkGlob(zzglob.MustParse("**"), true)
			slices.Sort(paths)
			return paths, err
		})
	}
	folder, rest, recursive := strings.Cut(pattern, "/**/")
	if suffix, ok := strings.CutPrefix(pattern, "**/"); ok {
		folder, rest, recursive = "", suffix, true
	}
	var matches []string
	if recursive && !strings.ContainsAny(folder, globSpecial) {
		var paths []string
		paths, err = s.globPaths()
		prefix := ""
		if folder != "" {
			prefix = folder + "/"
			start, _ := slices.BinarySearch(paths, prefix)
			paths = paths[start:]
		}
		if prefix != "" && (err != nil || len(paths) == 0 || !strings.HasPrefix(paths[0], prefix)) {
			// A scoped walk ignores unrelated errors and can resolve differently spelled roots.
			matches, err = s.walkGlob(p, true)
		} else {
			if err == nil && prefix == "" {
				if name := repoMockName(pattern); name != "" {
					paths = s.mockPaths(name, paths)
				}
			}
			// Skip paths without the initial ASCII literal before running the matcher.
			literal := rest
			if i := strings.IndexFunc(rest, func(r rune) bool { return r >= utf8.RuneSelf || strings.ContainsRune(globSpecial, r) }); i >= 0 {
				literal = rest[:i]
			}
			for _, path := range paths {
				if !strings.HasPrefix(path, prefix) {
					break
				}
				if strings.Contains(path[len(prefix):], literal) && p.Match(path) {
					matches = append(matches, path)
				}
			}
		}
	} else {
		matches, err = s.walkGlob(p, recursive)
	}
	if err != nil {
		return "", nil
	}
	slices.Sort(matches)
	matches = slices.Compact(matches)
	var listing bytes.Buffer
	for _, path := range matches {
		listing.WriteString(path)
		listing.WriteByte('\n')
	}
	return gitBlobID(&listing, int64(listing.Len())), matches
}

func (s *snapshot) walkGlob(p *zzglob.Pattern, skipUnreadable bool) ([]string, error) {
	var matches []string
	var root string
	err := p.Glob(func(path string, entry fs.DirEntry, err error) error {
		if root == "" {
			root = path
		}
		if errors.Is(err, fs.ErrNotExist) {
			// A missing search root has no matches.
			return nil
		}
		// Module lookups can resolve through unreadable entries, and symlink loops can multiply the walk.
		if err != nil && (!skipUnreadable || path == root || entry == nil || errors.Is(err, syscall.ELOOP)) {
			debug.Printf("Stopping dependency glob walk at %q: %v", path, err)
			return err
		}
		// A literal pattern prefix can start the walk inside an excluded tree.
		for part := range strings.SplitSeq(path, "/") {
			if part == ".git" || part == "node_modules" {
				if entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if err != nil {
			debug.Printf("Skipping unreadable dependency glob entry %q: %v", path, err)
			if p.Match(path) {
				matches = append(matches, path)
			}
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			if info, err := s.repo.Stat(path); err == nil && info.IsDir() {
				return nil // zzglob descends into the target separately.
			}
		}
		if !entry.IsDir() && p.Match(path) {
			matches = append(matches, path)
		}
		return nil
	}, zzglob.WithFilesystem(s.globFS), zzglob.TranslateSlashes(false), zzglob.WalkIntermediateDirs(true))
	if err != nil {
		return nil, err
	}
	return matches, nil
}
