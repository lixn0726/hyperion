package hyperion

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testProjectDocEnv builds the session env block for dir and returns it.
func testProjectDocEnv(t *testing.T, dir string) string {
	t.Helper()
	spec := SandboxSpec{
		Name:        "local-bun",
		Language:    "typescript",
		RuntimeInfo: "Bun 1.2.0 (TypeScript, top-level await)",
		Network:     "full",
		Filesystem:  "workspace-rw",
	}
	return BuildSessionEnvBlock(dir, spec)
}

func TestProjectDocPlainFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("agents rules\n"), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("claude rules\n"), 0o600); err != nil {
		t.Fatalf("write CLAUDE.md: %v", err)
	}

	env := testProjectDocEnv(t, dir)
	if got := extractDocSection(t, env, "AGENTS.md"); !strings.Contains(got, "agents rules") {
		t.Fatalf("AGENTS.md section missing content: %q", got)
	}
	if got := extractDocSection(t, env, "CLAUDE.md"); !strings.Contains(got, "claude rules") {
		t.Fatalf("CLAUDE.md section missing content: %q", got)
	}
}

func TestProjectDocSymlinkOutsideWorkspaceRejected(t *testing.T) {
	cwd := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("TOP-SECRET-VALUE\n"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	if err := os.Symlink(secret, filepath.Join(cwd, "AGENTS.md")); err != nil {
		t.Fatalf("symlink AGENTS.md: %v", err)
	}

	env := testProjectDocEnv(t, cwd)
	if strings.Contains(env, "TOP-SECRET-VALUE") {
		t.Fatalf("outside secret leaked into session env:\n%s", env)
	}
	if strings.Contains(env, `<project_doc name="AGENTS.md">`) {
		t.Fatalf("escaping AGENTS.md symlink was accepted:\n%s", env)
	}
}

func TestProjectDocInWorkspaceSymlinkAccepted(t *testing.T) {
	dir := t.TempDir()
	agents := filepath.Join(dir, "AGENTS.md")
	if err := os.WriteFile(agents, []byte("shared rules\n"), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	if err := os.Symlink(agents, filepath.Join(dir, "CLAUDE.md")); err != nil {
		t.Fatalf("symlink CLAUDE.md: %v", err)
	}

	env := testProjectDocEnv(t, dir)
	agentsSection := extractDocSection(t, env, "AGENTS.md")
	claudeSection := extractDocSection(t, env, "CLAUDE.md")
	if !strings.Contains(agentsSection, "shared rules") {
		t.Fatalf("AGENTS.md section missing content: %q", agentsSection)
	}
	if strings.TrimSpace(agentsSection) != strings.TrimSpace(claudeSection) {
		t.Fatalf("CLAUDE.md -> AGENTS.md mismatch:\nagents=%q\nclaude=%q", agentsSection, claudeSection)
	}
}

func TestProjectDocSymlinkWithinWorkspaceButEscapeNested(t *testing.T) {
	// A link inside cwd pointing to a path that itself escapes cwd must still be
	// rejected: EvalSymlinks resolves the whole chain.
	cwd := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.md"), []byte("NESTED-SECRET\n"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	inner := filepath.Join(cwd, "inner.md")
	if err := os.Symlink(filepath.Join(outside, "secret.md"), inner); err != nil {
		t.Fatalf("symlink inner.md: %v", err)
	}
	if err := os.Symlink(inner, filepath.Join(cwd, "CLAUDE.md")); err != nil {
		t.Fatalf("symlink CLAUDE.md: %v", err)
	}

	env := testProjectDocEnv(t, cwd)
	if strings.Contains(env, "NESTED-SECRET") {
		t.Fatalf("nested escaping symlink leaked content:\n%s", env)
	}
	if strings.Contains(env, `<project_doc name="CLAUDE.md">`) {
		t.Fatalf("nested escaping symlink was accepted:\n%s", env)
	}
}

func TestProjectDocSymlinkToOutsideDirRejected(t *testing.T) {
	cwd := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "CLAUDE.md"), []byte("OUTSIDE-DIR-SECRET\n"), 0o600); err != nil {
		t.Fatalf("write outside CLAUDE.md: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(cwd, "linked")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if err := os.Symlink(filepath.Join("linked", "CLAUDE.md"), filepath.Join(cwd, "CLAUDE.md")); err != nil {
		t.Fatalf("symlink CLAUDE.md: %v", err)
	}

	env := testProjectDocEnv(t, cwd)
	if strings.Contains(env, "OUTSIDE-DIR-SECRET") {
		t.Fatalf("outside-dir secret leaked:\n%s", env)
	}
	if strings.Contains(env, `<project_doc name="CLAUDE.md">`) {
		t.Fatalf("outside-dir symlink was accepted:\n%s", env)
	}
}

func TestProjectDocMissingFileIgnored(t *testing.T) {
	dir := t.TempDir()

	env := testProjectDocEnv(t, dir)
	if strings.Contains(env, "<project_doc") {
		t.Fatalf("missing project docs should produce no sections:\n%s", env)
	}
	if !strings.Contains(env, "</session_env>") {
		t.Fatalf("env block not terminated:\n%s", env)
	}
}

func TestResolveProjectDocPathNonRegularRejected(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "AGENTS.md"), 0o755); err != nil {
		t.Fatalf("mkdir AGENTS.md: %v", err)
	}
	if resolved, ok := resolveProjectDocPath(dir, filepath.Join(dir, "AGENTS.md")); ok {
		t.Fatalf("directory should be rejected, got %q", resolved)
	}
	if _, ok := resolveProjectDocPath(dir, filepath.Join(dir, "nope.md")); ok {
		t.Fatalf("missing file should be rejected")
	}
}

func TestResolveProjectDocPathSymlinkChainInsideWorkspace(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.md")
	if err := os.WriteFile(real, []byte("chain\n"), 0o600); err != nil {
		t.Fatalf("write real.md: %v", err)
	}
	mid := filepath.Join(dir, "mid.md")
	if err := os.Symlink(real, mid); err != nil {
		t.Fatalf("symlink mid.md: %v", err)
	}
	link := filepath.Join(dir, "link.md")
	if err := os.Symlink(mid, link); err != nil {
		t.Fatalf("symlink link.md: %v", err)
	}

	resolved, ok := resolveProjectDocPath(dir, link)
	if !ok {
		t.Fatalf("in-workspace symlink chain should be accepted")
	}
	// EvalSymlinks also canonicalises the temp-dir prefix (e.g. /var -> /private/var).
	wantReal, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatalf("EvalSymlinks(real): %v", err)
	}
	if resolved != wantReal {
		t.Fatalf("resolved = %q, want %q", resolved, wantReal)
	}
}
