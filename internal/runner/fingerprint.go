package runner

import (
	"bytes"
	"crypto/sha1" // #nosec G505 -- Git's SHA-1 object format.
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"

	"drjosh.dev/zzglob"
)

// FingerprintDependencies evaluates repository-relative keys for a new build.
// Missing answers must count as changed, never as matching an absent file.
func FingerprintDependencies(root string, keys []string) map[string]string {
	s := newSnapshot(root)
	defer s.close()
	return s.values(keys)
}

func (s snapshot) values(keys []string) map[string]string {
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

// Cache each key, including failed lookups, across receipts in one build.
type snapshot struct {
	repo  *os.Root
	cache map[string]string
}

func newSnapshot(root string) snapshot {
	repo, _ := os.OpenRoot(root) // An unavailable checkout yields no answers.
	return snapshot{repo, make(map[string]string)}
}

func (s snapshot) close() {
	if s.repo != nil {
		_ = s.repo.Close()
	}
}

func (s snapshot) lookup(key string) string {
	if value, ok := s.cache[key]; ok {
		return value
	}
	value := s.fingerprint(key)
	s.cache[key] = value
	return value
}

func (s snapshot) fingerprint(key string) string {
	if key == "runtime:node" {
		version, err := exec.Command("node", "-p", "process.versions.node").Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(version))
	}
	kind, name, ok := strings.Cut(key, ":")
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
	default:
		return ""
	}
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

// Return the matches too so global config files can be hashed without a second walk.
func (s snapshot) glob(pattern string) (string, []string) {
	// The recorder uses forward slashes and backslash escapes on every OS.
	p, err := zzglob.Parse(pattern, zzglob.ExpandTilde(false), zzglob.WithSwapSlashes(false), zzglob.AllowEscaping(true))
	if err != nil {
		return "", nil
	}
	var matches []string
	err = p.Glob(func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			// A missing search root has no matches.
			return nil
		}
		if err != nil {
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
		if entry.Type()&fs.ModeSymlink != 0 {
			if info, err := s.repo.Stat(path); err == nil && info.IsDir() {
				return nil // zzglob descends into the target separately.
			}
		}
		if !entry.IsDir() && p.Match(path) {
			matches = append(matches, path)
		}
		return nil
	}, zzglob.WithFilesystem(s.repo.FS()), zzglob.TranslateSlashes(false), zzglob.WalkIntermediateDirs(true))
	if err != nil {
		return "", nil
	}
	slices.Sort(matches)
	var listing bytes.Buffer
	for _, path := range matches {
		listing.WriteString(path)
		listing.WriteByte('\n')
	}
	return gitBlobID(&listing, int64(listing.Len())), matches
}
