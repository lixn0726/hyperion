// trace_workspace.go captures lightweight Git provenance for write-mode traces:
//   - detectGitHead: zero-subprocess pure-Go HEAD resolution (supports linked worktrees and packed-refs)
//     recorded once in session_start (SessionMeta.GitHead) as a reproducible baseline anchor.
//   - captureWorkspaceSnapshot / diffWorkspaceSnapshots: optional per-step dirty-path fingerprint diffing
//     for read-write git workspaces (using GIT_OPTIONAL_LOCKS=0 and bounded 2s timeout), recording
//     codeStepEvent.ChangedFiles while automatically ignoring gitignored build artifacts.
package hyperion

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	gitStatusTimeout       = 2 * time.Second
	maxTrackedChangedFiles = 128
)

type workspaceFileState struct {
	status      string
	exists      bool
	modTimeNano int64
	size        int64
}

type workspaceSnapshot map[string]workspaceFileState

// detectGitHead resolves the current Git HEAD commit hash for workDir without spawning git.
// Returns "" if workDir is not inside a Git repository or HEAD cannot be resolved.
func detectGitHead(workDir string) string {
	_, gitDir := findGitRepo(workDir)
	if gitDir == "" {
		return ""
	}
	rawHead, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	headLine := strings.TrimSpace(string(rawHead))
	if isHexCommitHash(headLine) {
		return headLine
	}
	ref, ok := strings.CutPrefix(headLine, "ref:")
	if !ok {
		return ""
	}
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.Contains(ref, "..") {
		return ""
	}
	commonDir := resolveGitCommonDir(gitDir)
	for _, base := range []string{gitDir, commonDir} {
		if base == "" {
			continue
		}
		if raw, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(ref))); err == nil {
			if hash := strings.TrimSpace(string(raw)); isHexCommitHash(hash) {
				return hash
			}
		}
	}
	return lookupPackedRef(commonDir, ref)
}

func findGitRepo(workDir string) (repoRoot, gitDir string) {
	trimmed := strings.TrimSpace(workDir)
	if trimmed == "" {
		return "", ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", ""
	}
	cur := abs
	for {
		dotGit := filepath.Join(cur, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			if info.IsDir() {
				return cur, dotGit
			}
			if info.Mode().IsRegular() {
				if resolved := parseGitDirPointer(cur, dotGit); resolved != "" {
					return cur, resolved
				}
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", ""
		}
		cur = parent
	}
}

func parseGitDirPointer(repoRoot, dotGitFile string) string {
	raw, err := os.ReadFile(dotGitFile)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	target, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return ""
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(repoRoot, target)
	}
	clean := filepath.Clean(target)
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return ""
	}
	return clean
}

func resolveGitCommonDir(gitDir string) string {
	raw, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return gitDir
	}
	rel := strings.TrimSpace(string(raw))
	if rel == "" {
		return gitDir
	}
	if filepath.IsAbs(rel) {
		return filepath.Clean(rel)
	}
	return filepath.Clean(filepath.Join(gitDir, rel))
}

func lookupPackedRef(commonDir, ref string) string {
	if commonDir == "" {
		return ""
	}
	f, err := os.Open(filepath.Join(commonDir, "packed-refs"))
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		hash, name, ok := strings.Cut(line, " ")
		if ok && strings.TrimSpace(name) == ref && isHexCommitHash(hash) {
			return hash
		}
	}
	return ""
}

func isHexCommitHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// captureWorkspaceSnapshot records dirty tracked/untracked paths and their file metadata
// for a Git workspace. Returns nil when workDir is not a Git repository or git fails.
func captureWorkspaceSnapshot(ctx context.Context, workDir string) workspaceSnapshot {
	repoRoot, gitDir := findGitRepo(workDir)
	if repoRoot == "" || gitDir == "" {
		return nil
	}
	statusCtx, cancel := context.WithTimeout(ctx, gitStatusTimeout)
	defer cancel()

	cmd := exec.CommandContext(statusCtx, "git", "-C", repoRoot, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	// Avoid acquiring .git/index.lock so concurrent git commands inside the workspace never contend.
	cmd.Env = append(os.Environ(), "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	raw, err := cmd.Output()
	if err != nil {
		return nil
	}

	snap := make(workspaceSnapshot)
	entries := parsePorcelainZStatus(raw)
	for _, entry := range entries {
		state := workspaceFileState{status: entry.status}
		if info, statErr := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(entry.path))); statErr == nil {
			state.exists = true
			state.modTimeNano = info.ModTime().UnixNano()
			state.size = info.Size()
		}
		snap[entry.path] = state
	}
	return snap
}

type porcelainEntry struct {
	status string
	path   string
}

func parsePorcelainZStatus(raw []byte) []porcelainEntry {
	if len(raw) == 0 {
		return nil
	}
	tokens := bytes.Split(raw, []byte{0})
	entries := make([]porcelainEntry, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 4 || tok[2] != ' ' {
			continue
		}
		status := string(tok[:2])
		path := filepath.ToSlash(string(tok[3:]))
		if path != "" {
			entries = append(entries, porcelainEntry{status: status, path: path})
		}
		// In porcelain v1 -z, renames/copies carry an extra NUL-terminated source path immediately after.
		if (tok[0] == 'R' || tok[0] == 'C' || tok[1] == 'R' || tok[1] == 'C') && i+1 < len(tokens) {
			i++
			orig := filepath.ToSlash(string(tokens[i]))
			if orig != "" {
				entries = append(entries, porcelainEntry{status: status + ":from", path: orig})
			}
		}
	}
	return entries
}

// diffWorkspaceSnapshots returns a sorted, bounded list of relative paths whose status or
// file metadata changed between before and after.
func diffWorkspaceSnapshots(before, after workspaceSnapshot) []string {
	if before == nil || after == nil {
		return nil
	}
	changed := make([]string, 0)
	for path, afterState := range after {
		if beforeState, ok := before[path]; !ok || beforeState != afterState {
			changed = append(changed, path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			changed = append(changed, path)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	slices.Sort(changed)
	changed = slices.Compact(changed)
	if len(changed) > maxTrackedChangedFiles {
		changed = changed[:maxTrackedChangedFiles]
	}
	return changed
}
