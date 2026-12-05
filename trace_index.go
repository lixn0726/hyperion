package hyperion

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"hyperion/internal/scrub"
	"hyperion/model"
)

const (
	summaryFileName        = "summary.json"
	maxSummaryTouchedFiles = 32
	maxSummaryStepIntents  = 16
	maxBucketStemBytes     = 160
	truncatedBucketPrefix  = 140
	maxCachedTraceSeeds    = 16
)

// SessionSummary captures metadata and cumulative usage for a persisted trace session.
type SessionSummary struct {
	SessionID       string      `json:"session_id"`
	ParentSessionID string      `json:"parent_session_id,omitempty"`
	Provider        string      `json:"provider"`
	Model           string      `json:"model"`
	WorkDir         string      `json:"work_dir"`
	Turns           int         `json:"turns"`
	Steps           int         `json:"steps"`
	FirstPrompt     string      `json:"first_prompt"`
	GitHead         string      `json:"git_head,omitempty"`
	LastPrompt      string      `json:"last_prompt,omitempty"`
	TouchedFiles    []string    `json:"touched_files,omitempty"`
	StepIntents     []string    `json:"step_intents,omitempty"`
	TotalUsage      model.Usage `json:"total_usage"`
	UpdatedAt       time.Time   `json:"updated_at"`
}

// ListTraces scans session subdirectories under rootDir and returns summaries
// sorted most-recent first (tie-broken descending by SessionID).
func ListTraces(rootDir string) ([]SessionSummary, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, errors.New("trace root directory is required")
	}
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read trace root dir: %w", err)
	}

	summaries := make([]SessionSummary, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			if summary, ok := loadSessionSummary(rootDir, entry.Name()); ok {
				summaries = append(summaries, summary)
			}
		}
	}

	slices.SortFunc(summaries, func(a, b SessionSummary) int {
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return b.UpdatedAt.Compare(a.UpdatedAt)
		}
		return cmp.Compare(b.SessionID, a.SessionID)
	})
	return summaries, nil
}

// TracedSessionLocation identifies a persisted session together with the trace root containing it.
type TracedSessionLocation struct {
	SessionSummary
	TraceRoot string `json:"trace_root"`
}

type persistedSessionSummary struct {
	SessionSummary
	TraceSize int64 `json:"trace_size"`
}

type traceWriterSeed struct {
	lastSeq      int
	meta         SessionMeta
	firstPrompt  string
	lastPrompt   string
	touchedFiles []string
	stepIntents  []string
	turns        int
	steps        int
	totalUsage   model.Usage
	updatedAt    time.Time
}

type traceSeedCacheEntry struct {
	cleanPath  string
	fileSize   int64
	modTimeNs  int64
	edgeDigest [32]byte
	seed       traceWriterSeed
}

var (
	traceSeedCacheMu sync.Mutex
	traceSeedCache   []traceSeedCacheEntry
)

func seedFromLoadedTrace(loaded *LoadedTrace, firstPrompt string) traceWriterSeed {
	return traceWriterSeed{
		lastSeq: loaded.LastSeq, meta: loaded.Meta, firstPrompt: firstPrompt,
		lastPrompt: loaded.LastPrompt, touchedFiles: slices.Clone(loaded.TouchedFiles), stepIntents: slices.Clone(loaded.StepIntents),
		turns: loaded.Turns, steps: loaded.Steps, totalUsage: loaded.TotalUsage, updatedAt: loaded.UpdatedAt,
	}
}

func storeTraceWriterSeed(filePath string, fileSize, modTimeNs int64, edgeDigest [32]byte, seed traceWriterSeed) {
	cleanPath := filepath.Clean(filePath)
	entry := traceSeedCacheEntry{
		cleanPath: cleanPath, fileSize: fileSize, modTimeNs: modTimeNs, edgeDigest: edgeDigest, seed: seed,
	}
	traceSeedCacheMu.Lock()
	defer traceSeedCacheMu.Unlock()
	for i := range traceSeedCache {
		if traceSeedCache[i].cleanPath == cleanPath {
			traceSeedCache[i] = entry
			return
		}
	}
	if len(traceSeedCache) >= maxCachedTraceSeeds {
		traceSeedCache = slices.Delete(traceSeedCache, 0, 1)
	}
	traceSeedCache = append(traceSeedCache, entry)
}

func lookupTraceWriterSeed(filePath string) (traceWriterSeed, bool) {
	f, err := os.Open(filePath)
	if err != nil {
		return traceWriterSeed{}, false
	}
	defer f.Close()

	fileStat, err := f.Stat()
	if err != nil || fileStat.Size() <= 0 {
		return traceWriterSeed{}, false
	}
	edgeDigest, ok := computeTraceEdgeDigest(f, fileStat.Size())
	if !ok {
		return traceWriterSeed{}, false
	}
	cleanPath, size, modTimeNs := filepath.Clean(filePath), fileStat.Size(), fileStat.ModTime().UnixNano()

	traceSeedCacheMu.Lock()
	defer traceSeedCacheMu.Unlock()
	for _, entry := range traceSeedCache {
		if entry.cleanPath == cleanPath && entry.fileSize == size && entry.modTimeNs == modTimeNs && entry.edgeDigest == edgeDigest {
			return entry.seed, true
		}
	}
	return traceWriterSeed{}, false
}

func computeTraceEdgeDigest(f *os.File, size int64) ([32]byte, bool) {
	hasher := sha256.New()
	headLen := min(size, int64(traceHeadCheckBytes))
	if headLen > 0 {
		headBuf := make([]byte, headLen)
		if _, err := io.ReadFull(io.NewSectionReader(f, 0, headLen), headBuf); err != nil {
			return [32]byte{}, false
		}
		_, _ = hasher.Write(headBuf)
	}
	if size > headLen {
		tailStart := max(headLen, size-int64(traceTailWindowBytes))
		tailBuf := make([]byte, size-tailStart)
		if _, err := io.ReadFull(io.NewSectionReader(f, tailStart, int64(len(tailBuf))), tailBuf); err != nil {
			return [32]byte{}, false
		}
		_, _ = hasher.Write(tailBuf)
	}
	var sum [32]byte
	copy(sum[:], hasher.Sum(nil))
	return sum, true
}

// CanonicalWorkDir returns an absolute, symlink-resolved, cleaned workspace path, or "" if empty.
func CanonicalWorkDir(workDir string) string {
	trimmed := strings.TrimSpace(workDir)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

// SameWorkDir reports whether two workspace paths refer to the same canonical directory.
func SameWorkDir(a, b string) bool {
	ca, cb := CanonicalWorkDir(a), CanonicalWorkDir(b)
	return ca != "" && ca == cb
}

// EncodeWorkDirBucket converts a workspace path into a pi-style directory bucket ("--<path>--").
func EncodeWorkDirBucket(workDir string) string {
	canon := CanonicalWorkDir(workDir)
	if canon == "" {
		return ""
	}
	stem := strings.NewReplacer("/", "-", "\\", "-", ":", "-").Replace(strings.TrimLeft(canon, `/\`))
	if stem == "" {
		stem = "root"
	}
	if len(stem) > maxBucketStemBytes {
		sum := sha256.Sum256([]byte(canon))
		prefix, _ := truncateUTF8(stem, truncatedBucketPrefix)
		stem = prefix + "-" + hex.EncodeToString(sum[:6])
	}
	return "--" + stem + "--"
}

// WorkspaceTraceDir returns the workspace-bucketed trace directory under baseRoot.
func WorkspaceTraceDir(baseRoot, workDir string) string {
	if strings.TrimSpace(baseRoot) == "" || strings.TrimSpace(workDir) == "" {
		return baseRoot
	}
	bucket := EncodeWorkDirBucket(workDir)
	if bucket == "" {
		return baseRoot
	}
	return filepath.Join(baseRoot, bucket)
}

func isWorkspaceBucketName(name string) bool {
	return len(name) > 4 && strings.HasPrefix(name, "--") && strings.HasSuffix(name, "--")
}

func writeAtomicPrivateFile(dir, pattern, finalPath string, payload []byte) error {
	stagingFile, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	stagingPath := stagingFile.Name()
	_, writeErr := stagingFile.Write(payload)
	closeErr := stagingFile.Close()
	if writeErr != nil {
		_ = os.Remove(stagingPath)
		return writeErr
	}
	if closeErr != nil {
		_ = os.Remove(stagingPath)
		return closeErr
	}
	if err := os.Rename(stagingPath, finalPath); err != nil {
		_ = os.Remove(stagingPath)
		return err
	}
	return nil
}

func (w *TraceWriter) writeSessionSummaryLocked() error {
	if !w.flushed || w.file == nil {
		return nil
	}
	fileStat, err := w.file.Stat()
	if err != nil {
		return fmt.Errorf("stat trace file for summary: %w", err)
	}
	updatedAt := w.updatedAt
	if updatedAt.IsZero() {
		updatedAt = fileStat.ModTime().UTC()
	}
	rec := persistedSessionSummary{
		SessionSummary: SessionSummary{
			SessionID: w.meta.SessionID, ParentSessionID: w.meta.ParentSessionID,
			Provider: w.meta.Provider, Model: w.meta.Model,
			WorkDir: w.meta.WorkDir, Turns: w.turns, Steps: w.steps,
			FirstPrompt: w.firstPrompt, TotalUsage: w.totalUsage, UpdatedAt: updatedAt,
			GitHead: scrub.ScrubText(w.meta.GitHead), LastPrompt: scrub.ScrubText(w.lastPrompt),
			TouchedFiles: scrubbedMetadataList(w.touchedFiles, maxSummaryTouchedFiles), StepIntents: scrubbedMetadataList(w.stepIntents, maxSummaryStepIntents),
		},
		TraceSize: fileStat.Size(),
	}
	encoded, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session summary: %w", err)
	}
	finalPath := filepath.Join(w.dir, summaryFileName)
	if err := writeAtomicPrivateFile(w.dir, ".summary-*.tmp", finalPath, append(encoded, '\n')); err != nil {
		return fmt.Errorf("write session summary: %w", err)
	}
	return nil
}

func readSessionSummary(rootDir, sessionID string) (SessionSummary, bool) {
	dir, _, _, err := validateTraceSession(rootDir, sessionID)
	if err != nil {
		return SessionSummary{}, false
	}
	tracePath, err := resolveConfinedRegularFile(dir, "trace.jsonl")
	if err != nil {
		return SessionSummary{}, false
	}
	summaryPath, err := resolveConfinedRegularFile(dir, summaryFileName)
	if err != nil {
		return SessionSummary{}, false
	}
	raw, err := os.ReadFile(summaryPath)
	if err != nil {
		return SessionSummary{}, false
	}
	var parsed persistedSessionSummary
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return SessionSummary{}, false
	}
	traceStat, err := os.Stat(tracePath)
	if err != nil || !traceStat.Mode().IsRegular() || traceStat.Size() <= 0 || parsed.TraceSize != traceStat.Size() {
		return SessionSummary{}, false
	}
	if parsed.SessionID != "" && parsed.SessionID != sessionID {
		return SessionSummary{}, false
	}
	parsed.SessionID = sessionID
	return parsed.SessionSummary, true
}

func loadSessionSummary(rootDir, sessionID string) (SessionSummary, bool) {
	dir, _, _, err := validateTraceSession(rootDir, sessionID)
	if err != nil {
		return SessionSummary{}, false
	}
	tracePath, err := resolveConfinedRegularFile(dir, "trace.jsonl")
	if err != nil {
		return SessionSummary{}, false
	}
	traceStat, err := os.Stat(tracePath)
	if err != nil || !traceStat.Mode().IsRegular() || traceStat.Size() <= 0 {
		return SessionSummary{}, false
	}
	if summary, ok := readSessionSummary(rootDir, sessionID); ok {
		return summary, true
	}
	loaded, firstPrompt, err := loadTrace(rootDir, sessionID)
	if err != nil {
		return SessionSummary{}, false
	}
	return SessionSummary{
		SessionID: loaded.Meta.SessionID, ParentSessionID: loaded.Meta.ParentSessionID,
		Provider: loaded.Meta.Provider, Model: loaded.Meta.Model,
		WorkDir: loaded.Meta.WorkDir, Turns: loaded.Turns, Steps: loaded.Steps,
		FirstPrompt: scrub.ScrubText(firstPrompt), TotalUsage: loaded.TotalUsage, UpdatedAt: loaded.UpdatedAt,
		GitHead: scrub.ScrubText(loaded.Meta.GitHead), LastPrompt: scrub.ScrubText(loaded.LastPrompt),
		TouchedFiles: scrubbedMetadataList(loaded.TouchedFiles, maxSummaryTouchedFiles), StepIntents: scrubbedMetadataList(loaded.StepIntents, maxSummaryStepIntents),
	}, true
}

func resolveConfinedRegularFile(dirRoot, fileName string) (string, error) {
	realRoot, err := filepath.EvalSymlinks(dirRoot)
	if err != nil {
		return "", err
	}
	path := filepath.Join(realRoot, fileName)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		if err == nil {
			err = errors.New("not a regular file")
		}
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !isStrictlyWithinDir(realRoot, resolved) {
		if err == nil {
			err = errors.New("file escapes session directory")
		}
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func scrubbedMetadataList(values []string, limit int) []string {
	if len(values) == 0 {
		return nil
	}
	clean := make([]string, 0, min(len(values), limit))
	for _, value := range values {
		value = scrub.ScrubText(strings.TrimSpace(value))
		if value == "" || slices.Contains(clean, value) {
			continue
		}
		clean = append(clean, value)
		if len(clean) == limit {
			break
		}
	}
	return clean
}

func appendUniqueMetadata(values []string, value string, limit int) []string {
	value = scrub.ScrubText(strings.TrimSpace(value))
	if value == "" || slices.Contains(values, value) || len(values) >= limit {
		return values
	}
	return append(values, value)
}

// DiscoverTraces scans baseRoot for both workspace-bucketed ("--<cwd>--") and
// legacy flat session directories, optionally filtering to filterWorkDir.
func DiscoverTraces(baseRoot, filterWorkDir string, includeAllWorkspaces bool) ([]TracedSessionLocation, error) {
	if strings.TrimSpace(baseRoot) == "" {
		return nil, errors.New("trace root directory is required")
	}
	entries, err := os.ReadDir(baseRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read trace root dir: %w", err)
	}

	filterDir := strings.TrimSpace(filterWorkDir)
	applyFilter := !includeAllWorkspaces && filterDir != ""
	wantBucket := ""
	if applyFilter {
		wantBucket = EncodeWorkDirBucket(filterDir)
	}

	var locs []TracedSessionLocation
	seen := make(map[string]struct{})
	appendIfMatch := func(root string, summary SessionSummary) {
		if applyFilter && !SameWorkDir(summary.WorkDir, filterDir) {
			return
		}
		key := filepath.Clean(root) + "\x00" + summary.SessionID
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		locs = append(locs, TracedSessionLocation{SessionSummary: summary, TraceRoot: root})
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if hasTraceFile(filepath.Join(baseRoot, name)) {
			if summary, ok := loadSessionSummary(baseRoot, name); ok {
				appendIfMatch(baseRoot, summary)
			}
			continue
		}
		if !isWorkspaceBucketName(name) || (wantBucket != "" && name != wantBucket) {
			continue
		}
		scanBucketSessions(filepath.Join(baseRoot, name), appendIfMatch)
	}

	slices.SortFunc(locs, func(a, b TracedSessionLocation) int {
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return b.UpdatedAt.Compare(a.UpdatedAt)
		}
		if c := cmp.Compare(b.SessionID, a.SessionID); c != 0 {
			return c
		}
		return cmp.Compare(a.TraceRoot, b.TraceRoot)
	})
	return locs, nil
}

func scanBucketSessions(bucketRoot string, appendFn func(string, SessionSummary)) {
	bucketEntries, err := os.ReadDir(bucketRoot)
	if err != nil {
		return
	}
	for _, entry := range bucketEntries {
		if entry.IsDir() {
			if summary, ok := loadSessionSummary(bucketRoot, entry.Name()); ok {
				appendFn(bucketRoot, summary)
			}
		}
	}
}

// FindTraceLocation resolves query ("", "latest", exact session ID, or unique prefix)
// across workspace buckets and legacy flat trace directories under baseRoot.
func FindTraceLocation(baseRoot, preferredWorkDir, query string) (TracedSessionLocation, error) {
	if strings.TrimSpace(baseRoot) == "" {
		return TracedSessionLocation{}, errors.New("trace root directory is required")
	}
	q := strings.TrimSpace(query)
	if q == "" || strings.EqualFold(q, "latest") {
		return findLatestTraceLocation(baseRoot, preferredWorkDir)
	}
	if strings.TrimSpace(preferredWorkDir) != "" {
		prefLocs, err := DiscoverTraces(baseRoot, preferredWorkDir, false)
		if err != nil {
			return TracedSessionLocation{}, err
		}
		for _, loc := range prefLocs {
			if loc.SessionID == q {
				return loc, nil
			}
		}
	}
	allLocs, err := DiscoverTraces(baseRoot, "", true)
	if err != nil {
		return TracedSessionLocation{}, err
	}
	return matchQueryLocation(allLocs, baseRoot, preferredWorkDir, q)
}

func findLatestTraceLocation(baseRoot, preferredWorkDir string) (TracedSessionLocation, error) {
	locs, err := DiscoverTraces(baseRoot, preferredWorkDir, false)
	if err != nil {
		return TracedSessionLocation{}, err
	}
	if len(locs) > 0 {
		return locs[0], nil
	}
	if strings.TrimSpace(preferredWorkDir) != "" {
		return TracedSessionLocation{}, fmt.Errorf("no saved sessions found for workspace %s in %s (use -all to list all workspaces)", CanonicalWorkDir(preferredWorkDir), baseRoot)
	}
	return TracedSessionLocation{}, fmt.Errorf("no saved sessions found in %s", baseRoot)
}

func matchQueryLocation(allLocs []TracedSessionLocation, baseRoot, preferredWorkDir, q string) (TracedSessionLocation, error) {
	var exactMatches, prefixMatches []TracedSessionLocation
	for _, loc := range allLocs {
		if loc.SessionID == q {
			exactMatches = append(exactMatches, loc)
		} else if strings.HasPrefix(loc.SessionID, q) {
			prefixMatches = append(prefixMatches, loc)
		}
	}
	if len(exactMatches) > 0 {
		for _, loc := range exactMatches {
			if SameWorkDir(loc.WorkDir, preferredWorkDir) {
				return loc, nil
			}
		}
		return exactMatches[0], nil
	}
	switch len(prefixMatches) {
	case 0:
		return TracedSessionLocation{}, fmt.Errorf("no saved session matching %q in %s (run -list-sessions to inspect)", q, baseRoot)
	case 1:
		return prefixMatches[0], nil
	default:
		ids := make([]string, len(prefixMatches))
		for i, m := range prefixMatches {
			ids[i] = m.SessionID
		}
		return TracedSessionLocation{}, fmt.Errorf("session %q is ambiguous (matches: %s); pass a longer ID or run -list-sessions", q, strings.Join(ids, ", "))
	}
}

func hasTraceFile(sessionDir string) bool {
	fileStat, err := os.Stat(filepath.Join(sessionDir, "trace.jsonl"))
	return err == nil && fileStat.Mode().IsRegular() && fileStat.Size() > 0
}

func parseTraceTimestamp(ts string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}
	}
	return t
}
