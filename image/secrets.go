package image

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Mounts is what SecretMounts finds in a Dockerfile: the ids of the secrets
// its RUN instructions mount, the names of the stages that mount one, and
// whether a stage without a name mounts one. hvmd skips the cache for the
// whole build when Unnamed is set or Stages is non-empty.
type Mounts struct {
	IDs, Stages []string
	Unnamed     bool
}

// SecretMounts scans a Dockerfile for RUN --mount=type=secret flags. It
// reads RUN instructions only, case-insensitive, after joining backslash
// continuations and dropping blank and comment lines. The bodies of the
// here-documents a RUN, COPY or ADD opens are skipped. As BuildKit does, it
// strips one pair of matching quotes around a --mount= value, around each
// of its key=value pairs and around each value. A secret mount gives its
// id=, else its src= or source=, else the base name of its target=, dst= or
// destination=. A secret mount whose id cannot be read adds no id but still
// marks its stage, so it still costs the cache. FROM ... AS name names the
// stage the instructions after it belong to. The slices are sorted and
// unique, nil when empty.
func SecretMounts(dockerfile []byte) Mounts {
	var m Mounts
	stage := ""
	instruction := func(line string) {
		fields := shellFields(line)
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
				id, secret := secretID(unquote(v))
				if !secret {
					continue
				}
				if id != "" {
					m.IDs = append(m.IDs, id)
				}
				if stage == "" {
					m.Unnamed = true
				} else {
					m.Stages = append(m.Stages, stage)
				}
			}
		}
	}

	var joined strings.Builder
	var bodies []heredoc
	for _, line := range strings.Split(string(dockerfile), "\n") {
		if len(bodies) > 0 {
			line = strings.TrimSuffix(line, "\r")
			if bodies[0].chomp {
				line = strings.TrimLeft(line, "\t")
			}
			if line == bodies[0].word {
				bodies = bodies[1:]
			}
			continue
		}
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
		bodies = heredocs(joined.String())
		joined.Reset()
	}
	if joined.Len() > 0 {
		instruction(joined.String())
	}

	m.IDs = sortedUnique(m.IDs)
	m.Stages = sortedUnique(m.Stages)
	return m
}

// heredoc is one here-document an instruction opens: the word that ends
// its body and whether leading tabs are stripped before the comparison.
type heredoc struct {
	word  string
	chomp bool
}

// heredocMarker matches a <<WORD, <<-WORD, <<"WORD" or <<'WORD' field,
// with an optional file descriptor before it as in 2<<EOF.
var heredocMarker = regexp.MustCompile(`^[0-9]*<<(-?)([^<]+)$`)

// heredocs returns the here-documents a RUN, COPY or ADD instruction opens,
// in order. Their bodies follow the instruction's last line and are not
// Dockerfile instructions. A << inside quotes is not a marker.
func heredocs(line string) []heredoc {
	fields := shellFields(line)
	if len(fields) == 0 {
		return nil
	}
	switch strings.ToUpper(fields[0]) {
	case "RUN", "COPY", "ADD":
	default:
		return nil
	}
	var docs []heredoc
	for _, f := range fields[1:] {
		sub := heredocMarker.FindStringSubmatch(f)
		if sub == nil {
			continue
		}
		word := sub[2]
		if len(word) >= 2 && (word[0] == '"' || word[0] == '\'') && word[len(word)-1] == word[0] {
			word = word[1 : len(word)-1]
		}
		if word == "" {
			continue
		}
		docs = append(docs, heredoc{word: word, chomp: sub[1] == "-"})
	}
	return docs
}

// shellFields splits line at unquoted white space, as strings.Fields does,
// but keeps white space inside double or single quotes or escaped by a
// backslash within its field. Quotes and backslashes stay in the fields.
// A backslash escapes the next byte outside single quotes.
func shellFields(line string) []string {
	var fields []string
	var field strings.Builder
	in := false
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote == 0 && (c == ' ' || c == '\t' || c == '\n' || c == '\r'):
			if in {
				fields = append(fields, field.String())
				field.Reset()
				in = false
			}
			continue
		case c == '\\' && quote != '\'' && i+1 < len(line):
			field.WriteByte(c)
			i++
			c = line[i]
		case quote == 0 && (c == '"' || c == '\''):
			quote = c
		case c == quote:
			quote = 0
		}
		field.WriteByte(c)
		in = true
	}
	if in {
		fields = append(fields, field.String())
	}
	return fields
}

// unquote strips one pair of matching double or single quotes around s.
func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

// secretID reads a --mount= value. It reports whether the mount's type is
// secret, and returns the id it names: its id=, else its src= or source=,
// else the base name of its target=, dst= or destination=, else "".
func secretID(value string) (string, bool) {
	var typ, id, src, target string
	for _, pair := range strings.Split(value, ",") {
		k, v, _ := strings.Cut(unquote(pair), "=")
		v = unquote(v)
		switch strings.ToLower(k) {
		case "type":
			typ = strings.ToLower(v)
		case "id":
			id = v
		case "src", "source":
			src = v
		case "target", "dst", "destination":
			target = v
		}
	}
	if typ != "secret" {
		return "", false
	}
	switch {
	case id != "":
		return id, true
	case src != "":
		return src, true
	case target != "":
		return path.Base(target), true
	}
	return "", true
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
