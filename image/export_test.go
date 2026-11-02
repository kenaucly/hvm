package image

// Debian returns the debian family literal for the image_test package.
func Debian() Family { return debian }

// RHEL returns the rhel family literal for the image_test package.
func RHEL() Family { return rhel }

// SecretsProfile is the profile.d snippet the provisioning layer installs.
var SecretsProfile = secretsProfile
