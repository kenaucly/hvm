package image

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"slices"
	"strings"
)

// Mounts is what SecretMounts finds in a Dockerfile: the ids of the secrets
// its RUN instructions mount, the names of the stages that mount one, and
// whether a stage without a name mounts one.
type Mounts struct {
	IDs, Stages []string
	Unnamed     bool
}

// SecretMounts scans a Dockerfile for RUN --mount=type=secret flags. It
// reads RUN instructions only, case-insensitive, after joining backslash
// continuations and dropping blank and comment lines. A secret mount gives
// its id=, else the base name of its target= or dst=, and one with neither
// is skipped. FROM ... AS name names the stage the instructions after it
// belong to. The slices are sorted and unique, nil when empty.
func SecretMounts(dockerfile []byte) Mounts {
	var m Mounts
	stage := ""
	instruction := func(line string) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			return
		}
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			stage = ""
			for i := 1; i+1 < len(fields); i++ {
				if strings.EqualFold(fields[i], "AS") {
					stage = fields[i+1]
					break
				}
			}
		case "RUN":
			for _, f := range fields[1:] {
				if !strings.HasPrefix(f, "--") {
					break
				}
				v, ok := strings.CutPrefix(f, "--mount=")
				if !ok {
					continue
				}
				id := secretID(v)
				if id == "" {
					continue
				}
				m.IDs = append(m.IDs, id)
				if stage == "" {
					m.Unnamed = true
				} else {
					m.Stages = append(m.Stages, stage)
				}
			}
		}
	}

	var joined strings.Builder
	for _, line := range strings.Split(string(dockerfile), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		if rest, ok := strings.CutSuffix(line, `\`); ok {
			joined.WriteString(rest)
			joined.WriteByte(' ')
			continue
		}
		joined.WriteString(line)
		instruction(joined.String())
		joined.Reset()
	}
	if joined.Len() > 0 {
		instruction(joined.String())
	}

	m.IDs = sortedUnique(m.IDs)
	m.Stages = sortedUnique(m.Stages)
	return m
}

// secretID returns the id a --mount= value names when its type is secret:
// its id=, else the base name of its target= or dst=, else "".
func secretID(value string) string {
	var typ, id, target string
	for _, pair := range strings.Split(value, ",") {
		k, v, _ := strings.Cut(pair, "=")
		switch strings.ToLower(k) {
		case "type":
			typ = strings.ToLower(v)
		case "id":
			id = v
		case "target", "dst":
			target = v
		}
	}
	if typ != "secret" {
		return ""
	}
	if id != "" {
		return id
	}
	if target != "" {
		return path.Base(target)
	}
	return ""
}

// sortedUnique sorts s and drops repeats, returning nil when s is empty.
func sortedUnique(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	slices.Sort(s)
	return slices.Compact(s)
}

// SecretsDigest hashes the values of the mounted secrets: sha256: and 64
// lower-case hex digits over <name>\x00<value>\n for each name in mounted
// that has a value, in the order given. It returns "" when no mounted name
// has a value.
func SecretsDigest(mounted []string, values map[string][]byte) string {
	h := sha256.New()
	wrote := false
	for _, name := range mounted {
		v, ok := values[name]
		if !ok {
			continue
		}
		h.Write([]byte(name))
		h.Write([]byte{0})
		h.Write(v)
		h.Write([]byte{'\n'})
		wrote = true
	}
	if !wrote {
		return ""
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
