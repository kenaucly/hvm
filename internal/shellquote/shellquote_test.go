package shellquote_test

import (
	"testing"

	"github.com/kenaucly/hvm/internal/shellquote"
	"github.com/stretchr/testify/assert"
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
