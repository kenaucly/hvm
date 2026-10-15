package network

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlanFor(t *testing.T) {
	p, err := PlanFor(0)
	require.NoError(t, err)
	assert.Equal(t, "hvm0", p.Tap)
	assert.Equal(t, "172.16.0.1/30", p.HostAddr.String())
	assert.Equal(t, "172.16.0.2/30", p.GuestAddr.String())
	assert.Equal(t, "172.16.0.1", p.Gateway.String())
	assert.Equal(t, "06:00:AC:10:00:02", p.MAC)
	assert.Equal(t, "06:01:AC:10:00:01", p.HostMAC)
	p, _ = PlanFor(1)
	assert.Equal(t, "172.16.0.6/30", p.GuestAddr.String())
	assert.Equal(t, "06:01:AC:10:00:05", p.HostMAC)
	p, _ = PlanFor(16383)
	assert.Equal(t, "172.16.255.253/30", p.HostAddr.String())
	assert.Equal(t, "06:00:AC:10:FF:FE", p.MAC)
	assert.Equal(t, "06:01:AC:10:FF:FD", p.HostMAC)
	assert.Equal(t, "hvm16383", p.Tap)
	_, err = PlanFor(16384)
	assert.Error(t, err)
	_, err = PlanFor(-1)
	assert.Error(t, err)
}
