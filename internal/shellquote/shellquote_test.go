package shellquote_test

import (
	"os/exec"
	"testing"

	"github.com/kenaucly/hvm/internal/shellquote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuote(t *testing.T) {
	assert.Equal(t, `'/run/hvm/hvmd.sock'`, shellquote.Quote("/run/hvm/hvmd.sock"))
	assert.Equal(t, `'it'\''s'`, shellquote.Quote("it's"))
}

func TestJoinQuotesOnlyWhenNeeded(t *testing.T) {
	assert.Equal(t, `/usr/local/bin/hvm --context box dial-guest demo`, shellquote.Join([]string{"/usr/local/bin/hvm", "--context", "box", "dial-guest", "demo"}))
	assert.Equal(t, `hvm --socket '/tmp/my sock/hvmd.sock' dial-guest demo`, shellquote.Join([]string{"hvm", "--socket", "/tmp/my sock/hvmd.sock", "dial-guest", "demo"}))
	assert.Equal(t, `''`, shellquote.Join([]string{""}))
}

func TestQuoteBackslash(t *testing.T) {
	assert.Equal(t, `'a'\\'b'`, shellquote.Quote(`a\b`))
}

// TestQuoteRoundTrip has sh, and fish when installed, print each quoted
// string back.
func TestQuoteRoundTrip(t *testing.T) {
	inputs := []string{`a\b`, `a\`, `it's`, `a\'b`}
	for _, shell := range []string{"sh", "fish"} {
		t.Run(shell, func(t *testing.T) {
			path, err := exec.LookPath(shell)
			if err != nil {
				t.Skipf("%s is not installed", shell)
			}
			for _, s := range inputs {
				out, err := exec.Command(path, "-c", "printf %s "+shellquote.Quote(s)).Output()
				require.NoError(t, err, s)
				assert.Equal(t, s, string(out))
			}
		})
	}
}
