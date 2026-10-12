package buildctx

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ReadIgnore reads the patterns in <contextDir>/.dockerignore. A missing file
// yields nil, nil. Blank lines and lines starting with "#" are dropped, each
// pattern is trimmed and cleaned, and a leading "/" is stripped (patterns
// are always rooted at the context).
func ReadIgnore(contextDir string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(contextDir, ".dockerignore"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var patterns []string
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		neg := ""
		if strings.HasPrefix(line, "!") {
			neg, line = "!", strings.TrimSpace(line[1:])
		}
		line = strings.TrimPrefix(path.Clean(line), "/")
		patterns = append(patterns, neg+line)
	}
	return patterns, sc.Err()
}

// Ignored reports whether rel, a slash-separated path relative to the
// context, is excluded by patterns. Patterns follow Docker's rooted matching:
// they are compared with rel segment by segment, "**" matches zero or more
// segments, and other segments use path.Match. A pattern that matches a
// parent directory of rel matches rel. The last matching pattern wins, and a
// pattern starting with "!" re-includes what it matches.
func Ignored(patterns []string, rel string) bool {
	segs := strings.Split(rel, "/")
	ignored := false
	for _, p := range patterns {
		neg := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(strings.TrimPrefix(p, "!"), "/")
		if matchPrefix(strings.Split(p, "/"), segs) {
			ignored = !neg
		}
	}
	return ignored
}

// matchPrefix reports whether pattern segments pat match segs, or a leading
// run of segs (that is, a parent directory of the path).
func matchPrefix(pat, segs []string) bool {
	if len(pat) == 0 {
		return true
	}
	if pat[0] == "**" {
		return matchPrefix(pat[1:], segs) || (len(segs) > 0 && matchPrefix(pat, segs[1:]))
	}
	if len(segs) == 0 {
		return false
	}
	if ok, err := path.Match(pat[0], segs[0]); err != nil || !ok {
		return false
	}
	return matchPrefix(pat[1:], segs[1:])
}
