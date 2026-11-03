// Package sshkey generates and stores the ed25519 keypairs hvm uses for ssh.
package sshkey

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
)

// ErrPassphrase is ParsePrivate's error for a key under a passphrase.
var ErrPassphrase = errors.New("key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p")

// ErrNotKey is ParsePrivate's error for anything that is not a private key.
var ErrNotKey = errors.New("not an openssh private key")

// ParsePrivate parses value as an unencrypted private key, OpenSSH or PEM,
// returning the key ssh.ParseRawPrivateKey returns; the error names the
// OpenSSH form, since that is what ssh-keygen writes. A key under a
// passphrase fails with ErrPassphrase and anything else that does not parse
// with ErrNotKey.
func ParsePrivate(value []byte) (any, error) {
	key, err := ssh.ParseRawPrivateKey(value)
	var missing *ssh.PassphraseMissingError
	switch {
	case errors.As(err, &missing):
		return nil, ErrPassphrase
	case err != nil:
		return nil, ErrNotKey
	}
	return key, nil
}

// ErrWrongPassphrase is Decrypt's error for a passphrase that does not
// decrypt the key.
var ErrWrongPassphrase = errors.New("wrong passphrase")

// Decrypt returns key unencrypted: key itself when it is already, else key
// decrypted with passphrase and encoded as an OpenSSH block carrying
// comment. A passphrase that does not decrypt it fails with
// ErrWrongPassphrase and anything else with ErrNotKey. The passphrase is
// only read.
//
// The output is the same for the same key, passphrase and comment on every
// call: ssh.MarshalPrivateKey starts the private block with a random check
// value, which deterministic replaces with one derived from the public key,
// so an unchanged key is an unchanged secret to hvmd and to the build
// secrets digest.
func Decrypt(key, passphrase []byte, comment string) ([]byte, error) {
	if _, err := ssh.ParseRawPrivateKey(key); err == nil {
		return key, nil
	}
	raw, err := ssh.ParseRawPrivateKeyWithPassphrase(key, passphrase)
	switch {
	case errors.Is(err, x509.IncorrectPasswordError):
		return nil, ErrWrongPassphrase
	case err != nil:
		return nil, ErrNotKey
	}
	block, err := ssh.MarshalPrivateKey(raw, comment)
	if err == nil {
		err = deterministic(block)
	}
	if err != nil {
		return nil, ErrNotKey
	}
	return pem.EncodeToMemory(block), nil
}

// opensshMagic starts the body of an OpenSSH private key block.
const opensshMagic = "openssh-key-v1\x00"

// opensshKey is the openssh-key-v1 layout after opensshMagic.
type opensshKey struct {
	CipherName   string
	KdfName      string
	KdfOpts      string
	NumKeys      uint32
	PubKey       []byte
	PrivKeyBlock []byte
	Rest         []byte `ssh:"rest"`
}

// deterministic replaces the two equal check values that start the
// unencrypted private block of the OpenSSH block b with the first four
// bytes of the sha256 of its public key, twice.
func deterministic(b *pem.Block) error {
	body, ok := bytes.CutPrefix(b.Bytes, []byte(opensshMagic))
	if !ok {
		return ErrNotKey
	}
	var k opensshKey
	if err := ssh.Unmarshal(body, &k); err != nil {
		return err
	}
	if k.CipherName != "none" || len(k.PrivKeyBlock) < 8 {
		return ErrNotKey
	}
	sum := sha256.Sum256(k.PubKey)
	copy(k.PrivKeyBlock[0:4], sum[:4])
	copy(k.PrivKeyBlock[4:8], sum[:4])
	b.Bytes = append([]byte(opensshMagic), ssh.Marshal(&k)...)
	return nil
}

// Generate returns a new ed25519 keypair: the private key as OpenSSH PEM
// carrying comment, the public key as one authorized-keys line
// "ssh-ed25519 AAAA... comment\n".
func Generate(comment string) (private, public []byte, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate ed25519 key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal private key: %w", err)
	}
	public, err = authorizedLine(pub, comment)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(block), public, nil
}

// Ensure returns the keypair at path, generating it when path does not
// exist: path's directory is created 0700, path written 0600 with O_EXCL
// and path+".pub" 0644. An existing path is parsed and its public line
// derived from it with comment, so a missing or stale .pub is harmless and
// two concurrent calls agree on one key.
//
// The new key is written to an O_EXCL temporary file and hard-linked to
// path, so path never holds a partial key and a losing caller reads the
// winner's complete key.
func Ensure(path, comment string) (private, public []byte, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	private, public, err = load(path, comment)
	if !errors.Is(err, fs.ErrNotExist) {
		return private, public, err
	}
	private, public, err = Generate(comment)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	err = create(path, private)
	if errors.Is(err, fs.ErrExist) {
		return load(path, comment)
	}
	if err == nil {
		err = os.WriteFile(path+".pub", public, 0o644)
	}
	if err == nil {
		err = os.Chmod(path+".pub", 0o644)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return private, public, nil
}

// create writes private to an O_EXCL temporary file 0600 beside path,
// syncs it and links it to path, failing with fs.ErrExist when path already
// exists.
func create(path string, private []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(private)
	if err == nil {
		err = f.Sync() // a crash after the link must not leave path empty
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o600)
	}
	if err == nil {
		err = os.Link(f.Name(), path)
	}
	return err
}

// load reads the private key at path and derives its authorized-keys line
// with comment.
func load(path, comment string) (private, public []byte, err error) {
	private, err = os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	raw, err := ssh.ParseRawPrivateKey(private)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	var key ed25519.PrivateKey
	switch k := raw.(type) {
	case *ed25519.PrivateKey:
		key = *k
	case ed25519.PrivateKey:
		key = k
	default:
		return nil, nil, fmt.Errorf("%s: want an ed25519 key, got %T", path, raw)
	}
	public, err = authorizedLine(key.Public().(ed25519.PublicKey), comment)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return private, public, nil
}

// authorizedLine renders pub as one authorized-keys line ending in comment
// and a newline.
func authorizedLine(pub ed25519.PublicKey, comment string) ([]byte, error) {
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("encode public key: %w", err)
	}
	line := bytes.TrimSuffix(ssh.MarshalAuthorizedKey(key), []byte("\n"))
	if comment != "" {
		line = append(line, ' ')
		line = append(line, comment...)
	}
	return append(line, '\n'), nil
}
