package sdk

import (
	"testing"

	"hyperion"
)

func TestResolveOSSandboxConfigOnlyExtraWritableDirsKeepsDefaults(t *testing.T) {
	o := Options{}
	WithOSSandbox(hyperion.OSSandboxConfig{
		ExtraWritableDirs: []string{"~/.betterwright/browser"},
	})(&o)

	cfg, err := resolveOSSandboxConfig(o, Settings{})
	if err != nil {
		t.Fatalf("resolveOSSandboxConfig: %v", err)
	}
	if cfg.NetworkAccess != hyperion.NetworkAccessFull {
		t.Fatalf("NetworkAccess = %q, want %q (empty must not override the full default)", cfg.NetworkAccess, hyperion.NetworkAccessFull)
	}
	if len(cfg.ExtraWritableDirs) != 1 || cfg.ExtraWritableDirs[0] != "~/.betterwright/browser" {
		t.Fatalf("ExtraWritableDirs = %v", cfg.ExtraWritableDirs)
	}
	for _, want := range []string{"~/.ssh", "~/.aws", "~/.gnupg"} {
		found := false
		for _, d := range cfg.DenyReadDirs {
			if d == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("DenyReadDirs = %v, missing default %q", cfg.DenyReadDirs, want)
		}
	}
}

func TestResolveOSSandboxConfigExplicitBridgeOnlyPreserved(t *testing.T) {
	o := Options{}
	WithOSSandbox(hyperion.OSSandboxConfig{
		NetworkAccess:     hyperion.NetworkAccessBridgeOnly,
		DenyReadDirs:      []string{"~/.betterwright/vault"},
		ExtraWritableDirs: []string{"~/.betterwright/daemon.sock"},
	})(&o)

	cfg, err := resolveOSSandboxConfig(o, Settings{})
	if err != nil {
		t.Fatalf("resolveOSSandboxConfig: %v", err)
	}
	if cfg.NetworkAccess != hyperion.NetworkAccessBridgeOnly {
		t.Fatalf("NetworkAccess = %q, want bridge-only", cfg.NetworkAccess)
	}
	if len(cfg.DenyReadDirs) != 1 || cfg.DenyReadDirs[0] != "~/.betterwright/vault" {
		t.Fatalf("DenyReadDirs = %v, explicit list must be respected verbatim", cfg.DenyReadDirs)
	}
}
