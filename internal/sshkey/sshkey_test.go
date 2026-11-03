package sshkey_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rsa"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/kenaucly/hvm/internal/sshkey"
	"github.com/kenaucly/hvm/internal/sshkey/sshkeytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestGenerateRoundTrips(t *testing.T) {
	priv, pub, err := sshkey.Generate("hvm owner 1000")
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(priv, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n")), string(priv))
	assert.True(t, bytes.HasPrefix(pub, []byte("ssh-ed25519 AAAA")), string(pub))
	assert.True(t, bytes.HasSuffix(pub, []byte(" hvm owner 1000\n")), string(pub))
	signer, err := ssh.ParsePrivateKey(priv)
	require.NoError(t, err)
	parsed, comment, _, _, err := ssh.ParseAuthorizedKey(pub)
	require.NoError(t, err)
	assert.Equal(t, "hvm owner 1000", comment)
	assert.Equal(t, signer.PublicKey().Marshal(), parsed.Marshal())
	_, pub2, _ := sshkey.Generate("x")
	assert.NotEqual(t, pub, pub2, "every call is a new key")
}

func TestEnsureCreatesOnceAndReuses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "1000", "id_ed25519")
	priv, pub, err := sshkey.Ensure(path, "hvm owner 1000")
	require.NoError(t, err)
	info, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	info, err = os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, err = os.Stat(path + ".pub")
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	onDisk, _ := os.ReadFile(path + ".pub")
	assert.Equal(t, string(pub), string(onDisk))
	priv2, pub2, err := sshkey.Ensure(path, "hvm owner 1000")
	require.NoError(t, err)
	assert.Equal(t, priv, priv2)
	assert.Equal(t, pub, pub2)
}

func TestEnsureDerivesPublicFromPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k")
	_, pub, err := sshkey.Ensure(path, "c")
	require.NoError(t, err)
	require.NoError(t, os.Remove(path+".pub"))
	_, pub2, err := sshkey.Ensure(path, "c")
	require.NoError(t, err)
	assert.Equal(t, pub, pub2)
	assert.NoFileExists(t, path+".pub", "an existing key is not rewritten")
}

func TestEnsureRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k")
	require.NoError(t, os.WriteFile(path, []byte("not a key"), 0o600))
	_, _, err := sshkey.Ensure(path, "c")
	assert.ErrorContains(t, err, path)
}

func TestEnsureConcurrentCallsAgree(t *testing.T) {
	for range 50 {
		path := filepath.Join(t.TempDir(), "k")
		var wg sync.WaitGroup
		pubs := make([][]byte, 8)
		errs := make([]error, 8)
		for i := range pubs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, pubs[i], errs[i] = sshkey.Ensure(path, "c")
			}()
		}
		wg.Wait()
		for i := range pubs {
			require.NoError(t, errs[i])
			assert.Equal(t, string(pubs[0]), string(pubs[i]))
		}
	}
}

func TestParsePrivate(t *testing.T) {
	private, pub := sshkeytest.Ed25519(t)
	t.Run("ed25519", func(t *testing.T) {
		key, err := sshkey.ParsePrivate(private)
		require.NoError(t, err)
		switch key.(type) {
		case *ed25519.PrivateKey, ed25519.PrivateKey:
		default:
			t.Fatalf("ed25519 key parsed as %T", key)
		}
	})
	t.Run("rsa", func(t *testing.T) {
		key, err := sshkey.ParsePrivate(sshkeytest.RSA(t))
		require.NoError(t, err)
		assert.IsType(t, &rsa.PrivateKey{}, key)
	})
	t.Run("no trailing newline", func(t *testing.T) {
		_, err := sshkey.ParsePrivate(bytes.TrimRight(private, "\n"))
		assert.NoError(t, err)
	})
	t.Run("crlf", func(t *testing.T) {
		_, err := sshkey.ParsePrivate(bytes.ReplaceAll(private, []byte("\n"), []byte("\r\n")))
		assert.NoError(t, err)
	})
	t.Run("passphrase", func(t *testing.T) {
		_, err := sshkey.ParsePrivate(sshkeytest.Encrypted(t))
		assert.True(t, errors.Is(err, sshkey.ErrPassphrase), "%v", err)
		assert.EqualError(t, err, "key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p")
	})
	t.Run("not a key", func(t *testing.T) {
		for name, value := range map[string][]byte{
			"token":       []byte("ghp_token"),
			"nil":         nil,
			"public line": ssh.MarshalAuthorizedKey(pub),
		} {
			_, err := sshkey.ParsePrivate(value)
			assert.True(t, errors.Is(err, sshkey.ErrNotKey), "%s: %v", name, err)
			assert.EqualError(t, err, "not an openssh private key", name)
		}
	})
}

func TestDecrypt(t *testing.T) {
	encrypted := sshkeytest.Encrypted(t)
	original, err := ssh.ParseRawPrivateKeyWithPassphrase(encrypted, []byte("pass"))
	require.NoError(t, err)
	want, err := ssh.NewSignerFromKey(original)
	require.NoError(t, err)

	out, err := sshkey.Decrypt(encrypted, []byte("pass"), "K")
	require.NoError(t, err)
	_, err = sshkey.ParsePrivate(out)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(out, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n")), string(out))
	key, err := ssh.ParseRawPrivateKey(out)
	require.NoError(t, err)
	got, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	assert.Equal(t, want.PublicKey().Marshal(), got.PublicKey().Marshal())

	// The same key and passphrase give the same bytes on every call, so
	// an unchanged key is an unchanged secret.
	again, err := sshkey.Decrypt(encrypted, []byte("pass"), "K")
	require.NoError(t, err)
	assert.Equal(t, out, again)
	other, err := sshkey.Decrypt(sshkeytest.Encrypted(t), []byte("pass"), "K")
	require.NoError(t, err)
	assert.NotEqual(t, out, other)

	_, err = sshkey.Decrypt(encrypted, []byte("wrong"), "K")
	assert.ErrorIs(t, err, sshkey.ErrWrongPassphrase)
	assert.EqualError(t, err, "wrong passphrase")

	plain, _ := sshkeytest.Ed25519(t)
	out, err = sshkey.Decrypt(plain, []byte("anything"), "K")
	require.NoError(t, err)
	assert.Equal(t, plain, out)

	_, err = sshkey.Decrypt([]byte("token"), []byte("pass"), "K")
	assert.ErrorIs(t, err, sshkey.ErrNotKey)
}
