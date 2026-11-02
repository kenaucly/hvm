// Package sshkeytest makes fresh OpenSSH private keys for tests.
package sshkeytest

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"testing"

	"golang.org/x/crypto/ssh"
)

// Ed25519 returns a fresh unencrypted ed25519 key in the OpenSSH format and
// its public key.
func Ed25519(t testing.TB) (pem []byte, pub ssh.PublicKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	pub, err = ssh.NewPublicKey(public)
	if err != nil {
		t.Fatalf("encode public key: %v", err)
	}
	return marshal(t, private), pub
}

// RSA returns a fresh unencrypted 2048-bit RSA key in the OpenSSH format.
func RSA(t testing.TB) []byte {
	t.Helper()
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	return marshal(t, private)
}

// Encrypted returns a fresh ed25519 key in the OpenSSH format under the
// passphrase pass.
func Encrypted(t testing.TB) []byte {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(private, "test", []byte("pass"))
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	return pem.EncodeToMemory(block)
}

// marshal encodes private as an unencrypted OpenSSH PEM block.
func marshal(t testing.TB, private crypto.PrivateKey) []byte {
	t.Helper()
	block, err := ssh.MarshalPrivateKey(private, "test")
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	return pem.EncodeToMemory(block)
}
