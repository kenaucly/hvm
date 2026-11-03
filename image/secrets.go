package image

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Mounts is what SecretMounts finds in a Dockerfile: the ids of the secrets
// and of the ssh keys its RUN instructions mount, the names of the stages
// whose cache a changed value must skip, and whether that cannot be told
// by stage name. hvmd passes --no-cache for the whole user build when
// Unnamed is set, else --no-cache-filter for each stage in Stages.
type Mounts struct {
	IDs, SSH, Stages []string
	Unnamed          bool
}

// Mounted returns IDs and SSH together, sorted and unique, nil when both
// are empty: the names whose values the build-secrets digest covers.
func (m Mounts) Mounted() []string {
	return sortedUnique(slices.Concat(m.IDs, m.SSH))
}

// stage is one FROM block of a Dockerfile as SecretMounts reads it: its
// name, empty when it has none, whether it mounts a secret or an ssh key,
// whether a secret mount's id could not be read, and the references it
// makes to other stages or images.
type stage struct {
	name       string
	mounts     bool
	unreadable bool
	refs       []string
}

// SecretMounts scans a Dockerfile for RUN --mount=type=secret and
// --mount=type=ssh flags. It reads FROM, COPY and RUN instructions only,
// case-insensitive, after joining backslash continuations and dropping
// blank and comment lines. The bodies of the here-documents a RUN, COPY or
// ADD opens are skipped. Fields split at every Unicode space outside
// quotes. As BuildKit does, it removes every unescaped double and single
// quote from a flag, keeping the byte after a backslash. A secret mount
// gives its id=, else its src= or source=, else the base name of its
// target=, dst= or destination=; one whose id cannot be read adds no id.
// An ssh mount gives its id=, else default.
//
// Stages is the closure of the stages that mount a secret or an ssh key:
// those stages and every stage that depends on one of them, transitively,
// through its FROM, a COPY --from= or a from= on a --mount= of a RUN. A
// reference names a stage, compared without case, or gives its zero-based
// index; one that matches no stage is an image and is ignored. Unnamed is
// set when the closure holds a stage without a name or a secret mount
// whose id cannot be read, or when a stage outside a non-empty closure
// makes a reference containing $, which the scan cannot resolve. FROM ...
// AS name names the stage the instructions after it belong to. The slices
// are sorted and unique, nil when empty.
func SecretMounts(dockerfile []byte) Mounts {
	var m Mounts
	var stages []stage
	current := func() *stage {
		if len(stages) == 0 {
			stages = append(stages, stage{})
		}
		return &stages[len(stages)-1]
	}
	instruction := func(line string) {
		fields := shellFields(line)
		if len(fields) == 0 {
			return
		}
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			args := fields[1:]
			for len(args) > 0 && strings.HasPrefix(args[0], "--") {
				args = args[1:]
			}
			var st stage
			if len(args) > 0 {
				st.refs = append(st.refs, unquote(args[0]))
			}
			if len(args) > 2 && strings.EqualFold(args[1], "AS") {
				st.name = args[2]
			}
			stages = append(stages, st)
		case "COPY":
			st := current()
			for _, f := range fields[1:] {
				if !strings.HasPrefix(f, "--") {
					break
				}
				if v, ok := strings.CutPrefix(unquote(f), "--from="); ok {
					st.refs = append(st.refs, v)
				}
			}
		case "RUN":
			st := current()
			for _, f := range fields[1:] {
				if !strings.HasPrefix(f, "--") {
					break
				}
				v, ok := strings.CutPrefix(unquote(f), "--mount=")
				if !ok {
					continue
				}
				mt := readMount(v)
				if mt.from != "" {
					st.refs = append(st.refs, mt.from)
				}
				switch mt.typ {
				case "secret":
					st.mounts = true
					if mt.id == "" {
						st.unreadable = true
					} else {
						m.IDs = append(m.IDs, mt.id)
					}
				case "ssh":
					st.mounts = true
					m.SSH = append(m.SSH, mt.id)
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

	in, dynamic := closure(stages)
	empty := !slices.Contains(in, true)
	for i, st := range stages {
		switch {
		case !in[i]:
			if dynamic[i] && !empty {
				m.Unnamed = true
			}
			continue
		case st.name == "" || st.unreadable:
			m.Unnamed = true
		}
		if st.name != "" {
			m.Stages = append(m.Stages, st.name)
		}
	}

	m.IDs = sortedUnique(m.IDs)
	m.SSH = sortedUnique(m.SSH)
	m.Stages = sortedUnique(m.Stages)
	return m
}

// closure reports which stages are in the closure of the mounting stages,
// computed to a fixed point over the references that resolve to a stage,
// and which stages make a reference containing $.
func closure(stages []stage) (in, dynamic []bool) {
	in = make([]bool, len(stages))
	dynamic = make([]bool, len(stages))
	deps := make([][]int, len(stages))
	for i, st := range stages {
		in[i] = st.mounts
		for _, ref := range st.refs {
			if strings.Contains(ref, "$") {
				dynamic[i] = true
				continue
			}
			if n, err := strconv.Atoi(ref); err == nil && n >= 0 && n < len(stages) && n != i {
				deps[i] = append(deps[i], n)
			}
			for j, other := range stages {
				if j != i && other.name != "" && strings.EqualFold(other.name, ref) {
					deps[i] = append(deps[i], j)
				}
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for i := range stages {
			if in[i] {
				continue
			}
			for _, j := range deps[i] {
				if in[j] {
					in[i] = true
					changed = true
					break
				}
			}
		}
	}
	return in, dynamic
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

// shellFields splits line at unquoted white space, any rune for which
// unicode.IsSpace holds, but keeps white space inside double or single
// quotes or escaped by a backslash within its field. Quotes and
// backslashes stay in the fields. A backslash escapes the next rune
// outside single quotes.
func shellFields(line string) []string {
	var fields []string
	var field strings.Builder
	in := false
	var quote rune
	for i := 0; i < len(line); {
		r, size := utf8.DecodeRuneInString(line[i:])
		switch {
		case quote == 0 && unicode.IsSpace(r):
			if in {
				fields = append(fields, field.String())
				field.Reset()
				in = false
			}
			i += size
			continue
		case r == '\\' && quote != '\'' && i+size < len(line):
			field.WriteString(line[i : i+size])
			i += size
			r, size = utf8.DecodeRuneInString(line[i:])
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		case r == quote:
			quote = 0
		}
		field.WriteString(line[i : i+size])
		in = true
		i += size
	}
	if in {
		fields = append(fields, field.String())
	}
	return fields
}

// unquote removes every unescaped double and single quote from s and
// keeps the byte after a backslash in place of the pair, as BuildKit's
// flag extraction does. A trailing backslash is dropped.
func unquote(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			if i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			}
		case '"', '\'':
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// mount is what readMount takes from a --mount= value: its type in lower
// case, the id it names and the stage or image its from= names.
type mount struct {
	typ, id, from string
}

// readMount reads an unquoted --mount= value. A secret mount's id is its
// id=, else its src= or source=, else the base name of its target=, dst= or
// destination=, else "". An ssh mount's id is its id=, else default.
func readMount(value string) mount {
	var mt mount
	var id, src, target string
	for _, pair := range strings.Split(value, ",") {
		k, v, _ := strings.Cut(pair, "=")
		switch strings.ToLower(k) {
		case "type":
			mt.typ = strings.ToLower(v)
		case "id":
			id = v
		case "src", "source":
			src = v
		case "target", "dst", "destination":
			target = v
		case "from":
			mt.from = v
		}
	}
	switch mt.typ {
	case "secret":
		switch {
		case id != "":
			mt.id = id
		case src != "":
			mt.id = src
		case target != "":
			mt.id = path.Base(target)
		}
	case "ssh":
		mt.id = id
		if mt.id == "" {
			mt.id = "default"
		}
	}
	return mt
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
