package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/user"
	"slices"
	"strings"

	"github.com/kenaucly/hvm/storage"
)

// defaultEnvDir is the directory holding the environment files Setup
// writes and every exec reads back: env, the merged entries, and workdir,
// the default working directory.
const defaultEnvDir = "/etc/hvm"

// The environment files under the root OSEnvironment writes to.
const (
	envFileRel     = "etc/hvm/env"
	workdirFileRel = "etc/hvm/workdir"
)

// Environment writes a workspace's environment to the guest.
type Environment interface {
	// Write writes the merge of imageEnv and env, the YAML's entries
	// expanded for user, to /etc/hvm/env and workdir to /etc/hvm/workdir,
	// removing a file whose content would be empty. Errors read
	// "env file: <error>" or "workdir file: <error>".
	Write(user string, imageEnv, env []string, workdir string) error
}

// OSEnvironment is the real Environment over an os.Root on /: its zero
// value is real; the unexported fields replace parts of it in tests.
type OSEnvironment struct {
	// Identity names the workspace for HVM_WORKSPACE in the base the YAML's
	// entries expand against; nil means no name, so it expands to "".
	Identity Identifier
	// root is the tree holding etc, "" meaning /.
	root string
	// lookup resolves the user the YAML's entries expand for.
	lookup func(name string) (*user.User, error)
	// log takes the warnings for skipped image entries; nil means
	// slog.Default().
	log *slog.Logger
}

// Write merges imageEnv, less the entries imageEntries skips, and env with
// MergeEnv against the base an exec of user starts from, PATH, HOME, USER,
// LANG and HVM_WORKSPACE, the last Identity's Hostname, which Serve has
// applied by then, then writes etc/hvm/env as one EnvLine per merged entry
// and etc/hvm/workdir as workdir and a newline, root-owned with mode 0644
// in a directory of mode 0755, through storage.WriteFile, which replaces
// whatever is there by a rename. An empty merge removes etc/hvm/env and an
// empty workdir etc/hvm/workdir. user, "" for root, is looked up only when
// env has an entry to expand, so an empty environment never fails on it.
// It holds setupMu, as Apply does.
func (o *OSEnvironment) Write(name string, imageEnv, env []string, workdir string) error {
	setupMu.Lock()
	defer setupMu.Unlock()
	var base []string
	if len(env) > 0 {
		lookup := o.lookup
		if lookup == nil {
			lookup = lookupUser
		}
		u, err := lookup(name)
		if err != nil {
			return err
		}
		var hostname string
		if o.Identity != nil {
			hostname = o.Identity.Hostname()
		}
		base = []string{"PATH=" + commandPath, "HOME=" + u.HomeDir, "USER=" + u.Username, "LANG=C.UTF-8", "HVM_WORKSPACE=" + hostname}
	}
	merged := MergeEnv(base, o.imageEntries(imageEnv), env)

	dir := o.root
	if dir == "" {
		dir = "/"
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("env file: %w", err)
	}
	defer root.Close()

	var content strings.Builder
	for _, e := range merged {
		k, v, _ := strings.Cut(e, "=")
		content.WriteString(EnvLine(k, []byte(v)))
	}
	if err := writeOrRemove(root, envFileRel, content.String()); err != nil {
		return fmt.Errorf("env file: %w", err)
	}
	if workdir != "" {
		workdir += "\n"
	}
	if err := writeOrRemove(root, workdirFileRel, workdir); err != nil {
		return fmt.Errorf("workdir file: %w", err)
	}
	return nil
}

// agentOwnedEnv are the variables the agent sets for every exec that an
// image entry must not set, as spec.EnvReservedNames are for the YAML's.
var agentOwnedEnv = []string{"HOME", "USER", "HVM_WORKSPACE", "HVM_HOOK", "SSH_AUTH_SOCK", "SSH_AUTH_SOCK_FORWARDED"}

// imageEntries returns the entries of imageEnv that an env file can carry:
// it skips, with one warning each, an entry without =, one whose name is
// not a shell variable name, which Docker's ENV accepts, and one naming a
// variable of agentOwnedEnv.
func (o *OSEnvironment) imageEntries(imageEnv []string) []string {
	log := o.log
	if log == nil {
		log = slog.Default()
	}
	var out []string
	for _, e := range imageEnv {
		k, _, ok := strings.Cut(e, "=")
		switch {
		case !ok:
			log.Warn("image env entry skipped", "name", k, "reason", "no =")
		case !validSecretName(k):
			log.Warn("image env entry skipped", "name", k, "reason", "not a variable name")
		case slices.Contains(agentOwnedEnv, k):
			log.Warn("image env entry skipped", "name", k, "reason", "set by the agent")
		default:
			out = append(out, e)
		}
	}
	return out
}

// writeOrRemove writes content to rel under root with mode 0644, or removes
// rel when content is empty; a file already gone is no error.
func writeOrRemove(root *os.Root, rel, content string) error {
	if content != "" {
		return storage.WriteFile(root, rel, content, 0o644)
	}
	if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// MergeEnv returns the image's entries in order, then each of env, the
// YAML's, replacing an entry of its name in place or appended. Before a
// YAML entry is merged, $NAME and ${NAME} in its value expand as os.Expand
// does against base, the image's entries and the YAML entries merged
// before it, a later one of a name hiding an earlier one; an unknown name
// expands to "" and a ~ is kept as it is. Image entries are never
// expanded. The result never holds base itself.
func MergeEnv(base, imageEnv, env []string) []string {
	var out []string
	for _, e := range imageEnv {
		out = setEnv(out, e)
	}
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		v = os.Expand(v, func(name string) string {
			if val, ok := getEnv(out, name); ok {
				return val
			}
			val, _ := getEnv(base, name)
			return val
		})
		out = setEnv(out, k+"="+v)
	}
	return out
}

// setEnv returns list with entry, NAME=value, replacing the entry of its
// name in place, else appended.
func setEnv(list []string, entry string) []string {
	name, _, _ := strings.Cut(entry, "=")
	for i, e := range list {
		if k, _, _ := strings.Cut(e, "="); k == name {
			list[i] = entry
			return list
		}
	}
	return append(list, entry)
}

// getEnv returns the value of the entry of list named name.
func getEnv(list []string, name string) (string, bool) {
	for _, e := range list {
		if k, v, _ := strings.Cut(e, "="); k == name {
			return v, true
		}
	}
	return "", false
}
