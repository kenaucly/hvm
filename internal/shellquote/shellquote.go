// Package shellquote quotes arguments for a command line that a POSIX shell
// or fish splits again.
package shellquote

import "strings"

// quoteEscapes ends the quoting around each single quote and backslash and
// escapes it outside: fish reads \' and \\ inside single quotes as escapes,
// so neither may stay inside them.
var quoteEscapes = strings.NewReplacer(`'`, `'\''`, `\`, `'\\'`)

// Quote returns s single-quoted for a POSIX shell or fish: each embedded
// single quote or backslash ends the quoting, is escaped as \' or \\ and
// restarts it.
func Quote(s string) string {
	return "'" + quoteEscapes.Replace(s) + "'"
}

// Join returns args separated by spaces, each quoted with Quote unless it
// consists only of [A-Za-z0-9_./:@%+=,-].
func Join(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsFunc(a, needsQuote) {
			quoted[i] = Quote(a)
		} else {
			quoted[i] = a
		}
	}
	return strings.Join(quoted, " ")
}

// needsQuote reports whether r is outside [A-Za-z0-9_./:@%+=,-].
func needsQuote(r rune) bool {
	switch {
	case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9':
		return false
	}
	return !strings.ContainsRune("_./:@%+=,-", r)
}
