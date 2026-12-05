package hyperion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxWorkspaceReadBytes = 128 << 10

// WorkspaceCapabilities returns the built-in workspace.read_file and workspace.write_file
// capabilities strictly confined to workDir.
func WorkspaceCapabilities(workDir string) []Capability {
	return []Capability{
		{
			Namespace:   "workspace",
			Name:        "read_file",
			Description: "Read a UTF-8 file inside the workspace (up to 128 KiB).",
			Risk:        RiskReadOnly,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
				},
				"required": []string{"path"},
			},
			Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
				var args struct {
					Path string `json:"path"`
				}
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, fmt.Errorf("invalid args: %w", err)
				}
				return readWorkspaceFile(workDir, args.Path)
			},
		},
		{
			Namespace:   "workspace",
			Name:        "write_file",
			Description: "Atomically write a file inside the workspace.",
			Risk:        RiskMutating,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string"},
					"content": map[string]any{"type": "string"},
				},
				"required": []string{"path", "content"},
			},
			Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
				var args struct {
					Path    string  `json:"path"`
					Content *string `json:"content"`
				}
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, fmt.Errorf("invalid args: %w", err)
				}
				if args.Content == nil {
					return nil, errors.New("content is required")
				}
				return writeWorkspaceFile(workDir, args.Path, *args.Content)
			},
		},
	}
}

func readWorkspaceFile(workDir, reqPath string) (any, error) {
	if strings.TrimSpace(reqPath) == "" {
		return nil, errors.New("path is required")
	}
	workRoot, err := resolveWorkRoot(workDir)
	if err != nil {
		return nil, err
	}

	target, relPath, err := resolveReadTarget(workRoot, reqPath)
	if err != nil {
		return nil, err
	}

	fileStat, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	if !fileStat.Mode().IsRegular() {
		return nil, errors.New("path is not a regular file")
	}

	f, err := os.Open(target)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	contentBytes, err := io.ReadAll(io.LimitReader(f, maxWorkspaceReadBytes+1))
	if err != nil {
		return nil, err
	}

	truncated := len(contentBytes) > maxWorkspaceReadBytes
	if truncated {
		contentBytes = contentBytes[:maxWorkspaceReadBytes]
	}

	return map[string]any{
		"path":      filepath.ToSlash(relPath),
		"content":   string(contentBytes),
		"truncated": truncated,
	}, nil
}

func writeWorkspaceFile(workDir, reqPath, content string) (any, error) {
	if strings.TrimSpace(reqPath) == "" {
		return nil, errors.New("path is required")
	}
	workRoot, err := resolveWorkRoot(workDir)
	if err != nil {
		return nil, err
	}

	target, relPath, err := resolveWriteTarget(workRoot, reqPath)
	if err != nil {
		return nil, err
	}

	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}

	if err := writeAtomically(target, []byte(content)); err != nil {
		return nil, err
	}

	return map[string]any{
		"path":  filepath.ToSlash(relPath),
		"bytes": len(content),
	}, nil
}

func writeAtomically(target string, content []byte) error {
	stagedFile, err := os.CreateTemp(filepath.Dir(target), ".hyperion-write-*")
	if err != nil {
		return err
	}
	stagedName := stagedFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(stagedName)
		}
	}()

	if _, err := stagedFile.Write(content); err != nil {
		_ = stagedFile.Close()
		return err
	}
	if err := stagedFile.Chmod(0o644); err != nil {
		_ = stagedFile.Close()
		return err
	}
	if err := stagedFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(stagedName, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func resolveWorkRoot(workDir string) (string, error) {
	if strings.TrimSpace(workDir) == "" {
		return "", errors.New("workspace directory is empty")
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func joinWorkspacePath(workRoot, reqPath string) string {
	if filepath.IsAbs(reqPath) {
		return filepath.Clean(reqPath)
	}
	return filepath.Join(workRoot, reqPath)
}

func resolveReadTarget(workRoot, reqPath string) (string, string, error) {
	joined := joinWorkspacePath(workRoot, reqPath)
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", "", err
	}
	rel, ok := relWithinRoot(workRoot, resolved)
	if !ok || rel == "." {
		return "", "", errors.New("path escapes workspace")
	}
	return resolved, rel, nil
}

func resolveWriteTarget(workRoot, reqPath string) (string, string, error) {
	joined := joinWorkspacePath(workRoot, reqPath)

	// Reject symlinks that dangle or point outside workRoot before walking ancestors.
	if linkStat, err := os.Lstat(joined); err == nil {
		if linkStat.IsDir() {
			return "", "", errors.New("cannot overwrite directory")
		}
		if linkStat.Mode()&os.ModeSymlink != 0 {
			resolved, evalErr := filepath.EvalSymlinks(joined)
			if evalErr != nil {
				return "", "", errors.New("path is a dangling symlink")
			}
			if _, ok := relWithinRoot(workRoot, resolved); !ok {
				return "", "", errors.New("symlink escapes workspace")
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}

	resolved, err := resolveWithMissingAncestors(workRoot, joined)
	if err != nil {
		return "", "", err
	}
	rel, ok := relWithinRoot(workRoot, resolved)
	if !ok || rel == "." {
		return "", "", errors.New("path escapes workspace")
	}
	return resolved, rel, nil
}

func resolveWithMissingAncestors(workRoot, joined string) (string, error) {
	cur := joined
	var missing []string

	for {
		if _, err := os.Lstat(cur); err == nil {
			ancestorReal, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				return "", evalErr
			}
			if _, ok := relWithinRoot(workRoot, ancestorReal); !ok {
				return "", errors.New("path escapes workspace")
			}
			parts := make([]string, 0, 1+len(missing))
			parts = append(parts, ancestorReal)
			for i := len(missing) - 1; i >= 0; i-- {
				parts = append(parts, missing[i])
			}
			return filepath.Join(parts...), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return "", errors.New("path escapes workspace")
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

func relWithinRoot(root, target string) (string, bool) {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}
