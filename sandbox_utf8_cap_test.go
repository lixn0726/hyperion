package hyperion

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSandboxStreamRetain512KiBAndTailPreservation(t *testing.T) {
	if maxStreamRetain != 512*1024 {
		t.Fatalf("maxStreamRetain = %d, want %d (512 KiB)", maxStreamRetain, 512*1024)
	}

	var mu sync.Mutex

	// 200 KiB output (above legacy 64 KiB cap, below 512 KiB) must retain tail SQL/code intact.
	tailMarker := "\nSELECT HAIER_CUSTOMER_ID FROM t_voc_customer WHERE id = 12503;\n"
	under512 := strings.Repeat("a", 200*1024) + tailMarker
	gotUnder, truncUnder := readStream(strings.NewReader(under512), "stdout", nil, &mu)
	if truncUnder {
		t.Fatal("expected 200 KiB output not to truncate at 512 KiB cap")
	}
	if gotUnder != under512 {
		t.Fatalf("200 KiB output mismatch: len=%d want=%d", len(gotUnder), len(under512))
	}
	if !strings.HasSuffix(gotUnder, tailMarker) {
		t.Fatal("expected tail SQL marker preserved verbatim under 512 KiB")
	}

	// Exact 512 KiB output must not truncate.
	exact512 := strings.Repeat("b", maxStreamRetain)
	gotExact, truncExact := readStream(strings.NewReader(exact512), "stdout", nil, &mu)
	if truncExact || gotExact != exact512 {
		t.Fatalf("exact 512 KiB: truncated=%v len=%d, want false and %d", truncExact, len(gotExact), maxStreamRetain)
	}

	// 512 KiB + 1 byte must truncate and append the retained cap notice.
	over512 := exact512 + "z"
	gotOver, truncOver := readStream(strings.NewReader(over512), "stdout", nil, &mu)
	if !truncOver {
		t.Fatal("expected 512 KiB + 1 byte output to set truncated=true")
	}
	if !strings.HasSuffix(gotOver, retainedCapNotice) {
		t.Fatalf("expected retainedCapNotice suffix %q", retainedCapNotice)
	}
	if len(gotOver) != maxStreamRetain+len(retainedCapNotice) {
		t.Fatalf("unexpected retained length %d, want %d", len(gotOver), maxStreamRetain+len(retainedCapNotice))
	}
}

func TestUTF8RuneBoundarySafetyAt512KiBCap(t *testing.T) {
	runesToTest := []struct {
		label  string
		sample string
	}{
		{label: "2byte_latin", sample: "é"},
		{label: "3byte_cjk_dong", sample: "动"},
		{label: "3byte_cjk_period", sample: "。"},
		{label: "4byte_emoji_rocket", sample: "🚀"},
	}

	var mu sync.Mutex
	for _, tc := range runesToTest {
		runeLen := len(tc.sample)
		for padOffset := 0; padOffset < runeLen; padOffset++ {
			prefixLen := maxStreamRetain - padOffset
			streamInput := strings.Repeat("x", prefixLen) + strings.Repeat(tc.sample, 32)
			got, truncated := readStream(strings.NewReader(streamInput), "stdout", nil, &mu)
			if !truncated {
				t.Fatalf("%s offset %d: expected truncated=true", tc.label, padOffset)
			}
			assertValidUTF8WithoutReplacement(t, got, tc.label)
			if !strings.HasSuffix(got, retainedCapNotice) {
				t.Fatalf("%s offset %d: missing retainedCapNotice suffix", tc.label, padOffset)
			}

			retainedBody := strings.TrimSuffix(got, retainedCapNotice)
			wantBodyLen := maxStreamRetain - padOffset
			if padOffset == 0 {
				wantBodyLen = maxStreamRetain
			}
			if len(retainedBody) != wantBodyLen {
				t.Fatalf("%s offset %d: retained body len = %d, want %d", tc.label, padOffset, len(retainedBody), wantBodyLen)
			}
		}
	}

	// Invalid raw byte sequences before and across the cap must also be sanitized cleanly.
	var invalidStream bytes.Buffer
	invalidStream.WriteString("valid-head-")
	invalidStream.Write([]byte{0xff, 0xfe, 0x80})
	invalidStream.WriteString(strings.Repeat("动", (maxStreamRetain/3)+20))
	gotInvalid, truncInvalid := readStream(&invalidStream, "stderr", nil, &mu)
	if !truncInvalid {
		t.Fatal("expected invalid+CJK stream above 512 KiB to truncate")
	}
	assertValidUTF8WithoutReplacement(t, gotInvalid, "invalid_bytes_sanitized")
	if !strings.HasPrefix(gotInvalid, "valid-head-动") {
		t.Fatalf("unexpected sanitized prefix: %q", gotInvalid[:min(32, len(gotInvalid))])
	}
}

func TestBunSandboxUTF8StdoutAndStderrCapIntegration(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	defer sb.Close(ctx)

	// Prefix lengths deliberately force 3-byte '动'/'。' (split at 2 of 3 bytes)
	// and 4-byte '🚀' (split at 3 of 4 bytes) right across byte 524,288 (512 KiB).
	script := `
const stdoutPayload = "a".repeat(524286) + "动。".repeat(200);
const stderrPayload = "b".repeat(524285) + "🚀".repeat(200);
await Bun.write(Bun.stdout, stdoutPayload);
await Bun.write(Bun.stderr, stderrPayload);
`
	var streamedChunks int
	res, err := sb.Exec(ctx, ExecRequest{
		Code:    script,
		WorkDir: t.TempDir(),
	}, func(ch StreamChunk) {
		if ch.Text != "" {
			streamedChunks++
		}
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
	}
	if !res.Truncated {
		t.Fatal("expected res.Truncated = true when exceeding 512 KiB")
	}
	if streamedChunks == 0 {
		t.Fatal("expected live StreamChunk callbacks")
	}

	assertValidUTF8WithoutReplacement(t, res.Stdout, "bun_stdout_3byte_cjk_cut")
	assertValidUTF8WithoutReplacement(t, res.Stderr, "bun_stderr_4byte_emoji_cut")

	if !strings.HasSuffix(res.Stdout, retainedCapNotice) {
		t.Fatalf("stdout missing retainedCapNotice suffix")
	}
	if !strings.HasSuffix(res.Stderr, retainedCapNotice) {
		t.Fatalf("stderr missing retainedCapNotice suffix")
	}
	if gotLen := len(strings.TrimSuffix(res.Stdout, retainedCapNotice)); gotLen != 524286 {
		t.Fatalf("stdout trimmed body len = %d, want 524286 (2-byte CJK fragment dropped)", gotLen)
	}
	if gotLen := len(strings.TrimSuffix(res.Stderr, retainedCapNotice)); gotLen != 524285 {
		t.Fatalf("stderr trimmed body len = %d, want 524285 (3-byte emoji fragment dropped)", gotLen)
	}
}

func assertValidUTF8WithoutReplacement(t *testing.T, s, label string) {
	t.Helper()
	if !utf8.ValidString(s) {
		t.Fatalf("%s: produced invalid UTF-8 string (len=%d)", label, len(s))
	}
	if strings.ContainsRune(s, utf8.RuneError) {
		t.Fatalf("%s: string contains replacement rune U+FFFD", label)
	}
}
