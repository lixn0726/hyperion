package cli

import (
	"testing"

	"hyperion/sdk"
)

func TestExtraWritableDirAndDenyReadDirFlagsFlowIntoSDKOptions(t *testing.T) {
	opts, err := parseOptions([]string{
		"-extra-writable-dir", "~/.betterwright/browser",
		"-extra-writable-dir", "~/.betterwright/daemon.sock",
		"-deny-read-dir", "~/.betterwright/vault",
	})
	if err != nil {
		t.Fatalf("parseOptions: %v", err)
	}
	if len(opts.extraWritableDirs) != 2 || len(opts.denyReadDirs) != 1 {
		t.Fatalf("parsed dirs: extra=%v deny=%v", opts.extraWritableDirs, opts.denyReadDirs)
	}

	var resolved sdk.Options
	for _, opt := range opts.sdkOptions(nil, false) {
		opt(&resolved)
	}
	if resolved.OSSandbox.IsZero() {
		t.Fatal("sdkOptions must call sdk.WithOSSandbox when extra/deny flags are present")
	}
	cfg := resolved.OSSandbox
	if len(cfg.ExtraWritableDirs) != 2 || cfg.ExtraWritableDirs[1] != "~/.betterwright/daemon.sock" {
		t.Fatalf("OSSandbox.ExtraWritableDirs = %v", cfg.ExtraWritableDirs)
	}
	if len(cfg.DenyReadDirs) != 1 || cfg.DenyReadDirs[0] != "~/.betterwright/vault" {
		t.Fatalf("OSSandbox.DenyReadDirs = %v", cfg.DenyReadDirs)
	}

	// Without the flags, no OSSandbox option is emitted (defaults apply).
	var bare sdk.Options
	for _, opt := range optsNoSandboxFlags(t).sdkOptions(nil, false) {
		opt(&bare)
	}
	if !bare.OSSandbox.IsZero() {
		t.Fatalf("sdkOptions must not set OSSandbox without sandbox dir flags: %+v", bare.OSSandbox)
	}
}

func optsNoSandboxFlags(t *testing.T) options {
	t.Helper()
	opts, err := parseOptions(nil)
	if err != nil {
		t.Fatalf("parseOptions(nil): %v", err)
	}
	return opts
}
