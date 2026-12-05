package termui

import (
	"os"
	"testing"
)

func TestOSTerminalNonTTYFallbackAndIdempotentRestore(t *testing.T) {
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inR.Close()
	defer inW.Close()

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer outR.Close()
	defer outW.Close()

	term, err := NewOSTerminal(inR, outW)
	if err != nil {
		t.Fatalf("NewOSTerminal() error = %v", err)
	}

	if term.IsTTY() {
		t.Fatalf("pipes should report IsTTY() == false")
	}

	cols, rows := term.Size()
	if cols != 80 || rows != 24 {
		t.Fatalf("non-TTY Size() = (%d, %d), want (80, 24)", cols, rows)
	}

	if term.ResizeCh() == nil {
		t.Fatalf("ResizeCh() returned nil")
	}

	if err := term.EnterRaw(); err == nil {
		t.Fatalf("EnterRaw() on non-TTY pipe expected error, got nil")
	}

	// Restore must be idempotent even when EnterRaw never succeeded.
	if err := term.Restore(); err != nil {
		t.Fatalf("Restore() first call error = %v", err)
	}
	if err := term.Restore(); err != nil {
		t.Fatalf("Restore() second call error = %v", err)
	}

	// Verify Read/Write passthrough.
	if _, err := inW.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8)
	n, err := term.Read(buf)
	if err != nil || string(buf[:n]) != "ping" {
		t.Fatalf("Read() = (%q, %v), want (%q, nil)", string(buf[:n]), err, "ping")
	}

	if _, err := term.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	n, err = outR.Read(buf)
	if err != nil || string(buf[:n]) != "pong" {
		t.Fatalf("Write() -> pipe read = (%q, %v), want (%q, nil)", string(buf[:n]), err, "pong")
	}
}
