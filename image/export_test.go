package image

import "testing"

// Debian returns the debian family literal for the image_test package.
func Debian() Family { return debian }

// RHEL returns the rhel family literal for the image_test package.
func RHEL() Family { return rhel }

// SecretsProfile is the profile.d snippet the provisioning layer installs.
var SecretsProfile = secretsProfile

// EnvProfile is the profile.d snippet that sources /etc/hvm/env.
var EnvProfile = envProfile

// SetRemoveAll makes Build remove its secrets directory with fn until t
// ends.
func SetRemoveAll(t testing.TB, fn func(string) error) {
	prev := removeAll
	removeAll = fn
	t.Cleanup(func() { removeAll = prev })
}

// HvmLine is hvmLine for the image_test package.
var HvmLine = hvmLine
