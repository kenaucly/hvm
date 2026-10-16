package image

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Family is one distribution family the provisioning layer knows how to
// build on. It is data: ProvisionDockerfile splices it into the one
// template.
type Family struct {
	Name    string   // "debian", "rhel"; in errors, docs and the roadmap
	IDs     []string // os-release ID or ID_LIKE tokens that select it
	Install string   // one shell command: install the packages, clean caches
	SSHUnit string   // "ssh" or "sshd": <unit>.socket is disabled, <unit> enabled
	Extras  string   // one shell command run after the common steps; "" for none
}

// families is every family, in the order Detect tries them and the error
// lists them.
var families = []Family{debian, rhel}

// ErrUnsupported is wrapped by the error Detect returns for an os-release
// no family claims.
var ErrUnsupported = errors.New("unsupported base image")

// Detect returns the family for an os-release file: the one whose IDs hold
// ID, else the first whose IDs hold a token of ID_LIKE, in token order.
// Values may be quoted as os-release allows. No match is
// "unsupported base image: <id>; supported families: debian, rhel", with
// <id> the ID or "unknown" when the file has none, wrapping ErrUnsupported.
func Detect(osRelease []byte) (Family, error) {
	fields := parseOSRelease(osRelease)
	id := fields["ID"]
	if f, ok := claiming(id); ok {
		return f, nil
	}
	for _, tok := range strings.Fields(fields["ID_LIKE"]) {
		if f, ok := claiming(tok); ok {
			return f, nil
		}
	}
	if id == "" {
		id = "unknown"
	}
	names := make([]string, len(families))
	for i, f := range families {
		names[i] = f.Name
	}
	return Family{}, fmt.Errorf("%w: %s; supported families: %s", ErrUnsupported, id, strings.Join(names, ", "))
}

// claiming returns the first family whose IDs hold tok, with its own copy
// of IDs.
func claiming(tok string) (Family, bool) {
	if tok == "" {
		return Family{}, false
	}
	for _, f := range families {
		if slices.Contains(f.IDs, tok) {
			f.IDs = slices.Clone(f.IDs) // the caller's copy must not alias the table
			return f, true
		}
	}
	return Family{}, false
}

// parseOSRelease reads the KEY=value lines of an os-release file. It drops
// a trailing \r, skips blank lines and # comments, cuts each line at its
// first = and strips one pair of matching double or single quotes from the
// value. Lines with no = are ignored.
func parseOSRelease(b []byte) map[string]string {
	fields := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		fields[key] = value
	}
	return fields
}
