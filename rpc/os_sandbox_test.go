package rpc

import (
	"encoding/json"
	"strings"
	"testing"

	"hyperion"
)

func TestOSSandboxWireFieldRoundTrip(t *testing.T) {
	cfg := &hyperion.OSSandboxConfig{
		NetworkAccess:     hyperion.NetworkAccessFull,
		ExtraWritableDirs: []string{"~/.betterwright/browser", "~/.betterwright/daemon.sock"},
		DenyReadDirs:      []string{"~/.ssh", "~/.betterwright/vault"},
	}

	cases := map[string]any{
		"new_session":    NewSessionParams{OSSandbox: cfg},
		"set_mode":       SetModeParams{OSSandbox: cfg},
		"switch_session": SwitchSessionParams{SessionID: "sess-1", OSSandbox: cfg},
	}
	for name, params := range cases {
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("%s marshal: %v", name, err)
		}
		if !strings.Contains(string(raw), `"os_sandbox"`) || !strings.Contains(string(raw), `"extra_writable_dirs"`) || !strings.Contains(string(raw), `"deny_read_dirs"`) {
			t.Fatalf("%s wire JSON missing os_sandbox fields: %s", name, raw)
		}
	}

	// Decoding a frame that only sets extra_writable_dirs leaves
	// NetworkAccess empty and DenyReadDirs nil until Normalize runs
	// (sdk.resolveOSSandboxConfig), which is exactly the merge contract.
	var decoded NewSessionParams
	if err := json.Unmarshal([]byte(`{"work_dir":"/tmp/x","os_sandbox":{"extra_writable_dirs":["~/.betterwright/browser"]}}`), &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.OSSandbox == nil || len(decoded.OSSandbox.ExtraWritableDirs) != 1 {
		t.Fatalf("decoded OSSandbox = %+v", decoded.OSSandbox)
	}
	normalized, err := hyperion.NormalizeOSSandboxConfig(*decoded.OSSandbox)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if normalized.NetworkAccess != hyperion.NetworkAccessFull {
		t.Fatalf("normalized NetworkAccess = %q, want full", normalized.NetworkAccess)
	}
	if len(normalized.DenyReadDirs) == 0 {
		t.Fatal("normalized DenyReadDirs empty, want defaults")
	}

	// Omitted os_sandbox stays nil (no behavioral change for old clients).
	var plain NewSessionParams
	raw, _ := json.Marshal(plain)
	if strings.Contains(string(raw), "os_sandbox") {
		t.Fatalf("empty params must omit os_sandbox: %s", raw)
	}
}
