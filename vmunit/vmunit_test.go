package vmunit

import (
	"context"
	"errors"
	"testing"

	"github.com/kenaucly/hvm/internal/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func TestLaunchArgv(t *testing.T) {
	f := &run.Fake{}
	err := Launch(ctx, f, Spec{Unit: "hvm-vm-1a2b3c4d5e6f", Description: "HVM workspace demo (1a2b3c4d5e6f)",
		ConsoleLog: "/var/lib/hvm/vms/1a2b3c4d5e6f/console.log",
		Argv:       []string{"/opt/hvm/bin/jailer", "--id", "1a2b3c4d5e6f", "--", "--api-sock", "/run/firecracker.socket", "--log-path", "/firecracker.log", "--level", "Warning"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"systemd-run --unit=hvm-vm-1a2b3c4d5e6f --quiet --property=StandardInput=null " +
		"--property=StandardOutput=append:/var/lib/hvm/vms/1a2b3c4d5e6f/console.log --property=StandardError=inherit " +
		"--property=UMask=0077 --property=Description=HVM workspace demo (1a2b3c4d5e6f) " +
		"/opt/hvm/bin/jailer --id 1a2b3c4d5e6f -- --api-sock /run/firecracker.socket --log-path /firecracker.log --level Warning"}, f.Calls)
}

func TestLaunchPropagatesFailure(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"systemd-run": errors.New("Unit hvm-vm-x.service already exists")}}
	assert.ErrorContains(t, Launch(ctx, f, Spec{Unit: "hvm-vm-x"}), "already exists")
}

func TestGetStatus(t *testing.T) {
	cases := map[string]struct {
		out  string
		want Status
	}{
		"active": {"LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=4242\nExecMainStatus=0\nResult=success\n",
			Status{Loaded: true, Active: true, ActiveState: "active", SubState: "running", Result: "success", MainPID: 4242}},
		"activating": {"LoadState=loaded\nActiveState=activating\nSubState=start\nMainPID=1\nExecMainStatus=0\nResult=success\n",
			Status{Loaded: true, Active: true, ActiveState: "activating", SubState: "start", Result: "success", MainPID: 1}},
		"failed": {"LoadState=loaded\nActiveState=failed\nSubState=failed\nMainPID=0\nExecMainStatus=9\nResult=signal\n",
			Status{Loaded: true, ActiveState: "failed", SubState: "failed", Result: "signal", ExitStatus: 9}},
		"unknown": {"LoadState=not-found\nActiveState=inactive\nSubState=dead\nMainPID=0\nExecMainStatus=0\nResult=success\n",
			Status{ActiveState: "inactive", SubState: "dead", Result: "success"}},
		"empty": {"", Status{ActiveState: "inactive"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := &run.Fake{Outputs: map[string]string{"systemctl show": c.out}}
			got, err := GetStatus(ctx, f, "hvm-vm-x")
			require.NoError(t, err)
			assert.Equal(t, c.want, got)
			assert.Equal(t, []string{"systemctl show -p LoadState -p ActiveState -p SubState -p MainPID -p ExecMainStatus -p Result hvm-vm-x.service"}, f.Calls)
		})
	}
}

func TestGetStatusPropagatesFailure(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"systemctl show": errors.New("no bus")}}
	_, err := GetStatus(ctx, f, "hvm-vm-x")
	assert.ErrorContains(t, err, "no bus")
}

func TestKillAndResetFailed(t *testing.T) {
	f := &run.Fake{}
	require.NoError(t, Kill(ctx, f, "hvm-vm-x"))
	require.NoError(t, ResetFailed(ctx, f, "hvm-vm-x"))
	assert.Equal(t, []string{"systemctl kill --signal=KILL hvm-vm-x.service", "systemctl reset-failed hvm-vm-x.service"}, f.Calls)
	assert.Equal(t, "hvm-vm-1a2b3c4d5e6f", UnitName("1a2b3c4d5e6f"))
}

func TestGetStatusRejectsBadNumber(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{"systemctl show": "LoadState=loaded\nMainPID=abc\n"}}
	_, err := GetStatus(ctx, f, "hvm-vm-x")
	assert.ErrorContains(t, err, "vmunit: parse MainPID=abc")
}
