package hyperion

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hyperion/model"
)

func intPtr(v int) *int { return &v }

func TestParseInnerExitCode(t *testing.T) {
	cases := []struct {
		name   string
		stdout string
		want   *int
	}{
		{"none", "hello", nil},
		{"line_start", "[cmd] exit_code=7 duration_ms=3\nboom", intPtr(7)},
		{"suffix_after_text", "noise\n[cmd] exit_code=0 duration_ms=1\n", intPtr(0)},
		{"negative", "[cmd] exit_code=-1 duration_ms=1", intPtr(-1)},
		{"embedded_not_line_start", "x[cmd] exit_code=9 duration_ms=1", nil},
		{"last_line_start_wins", "[cmd] exit_code=1 duration_ms=1\n[cmd] exit_code=2 duration_ms=1", intPtr(2)},
		// Hardening: the digits must be terminated by space/tab/CR/LF or end of text.
		// End-of-text is a legal terminator, so a head-truncated "137" that lost its
		// tail is still ambiguous at this level; the real guard is res.Truncated in
		// resolveInnerExitCode, which skips stdout parsing entirely.
		{"end_of_text_accepted", "[cmd] exit_code=13", intPtr(13)},
		{"truncated_digits_run_into_garbage", "[cmd] exit_code=13duration_ms=7", nil},
		{"truncated_before_digits", "[cmd] exit_code=", nil},
		{"terminator_space", "[cmd] exit_code=137 ", intPtr(137)},
		{"terminator_tab", "[cmd] exit_code=137\tduration_ms=1", intPtr(137)},
		{"terminator_cr", "[cmd] exit_code=137\r\nduration_ms=1", intPtr(137)},
		{"terminator_lf", "[cmd] exit_code=137\nduration_ms=1", intPtr(137)},
		// CR as line prefix (CRLF-joined streams) still counts as line start.
		{"cr_line_start", "prior\r[cmd] exit_code=5 duration_ms=1", intPtr(5)},
		{"crlf_around_marker", "prior\r\n[cmd] exit_code=42 duration_ms=1\r\n", intPtr(42)},
		// A marker echoed from an older .out.txt still looks like stdout text; the
		// parser cannot distinguish it, which is exactly why cmd_log results win.
		{"echoed_old_out_marker", "cat steps/001_x.out.txt\n[cmd] exit_code=99 duration_ms=7\n", intPtr(99)},
		{"garbage_after_marker", "[cmd] exit_code=7xyz", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseInnerExitCode(tc.stdout)
			if (got == nil) != (tc.want == nil) {
				t.Fatalf("parseInnerExitCode(%q) = %v, want %v", tc.stdout, got, tc.want)
			}
			if got != nil && *got != *tc.want {
				t.Fatalf("parseInnerExitCode(%q) = %d, want %d", tc.stdout, *got, *tc.want)
			}
		})
	}
}

func TestTraceRecordsInnerExitCodeOutcomeAndSessionEnd(t *testing.T) {
	root := t.TempDir()
	const sessionID = "sess-semantics"
	tw, err := NewTraceWriter(root, sessionID, SessionMeta{
		SessionID: sessionID,
		WorkDir:   t.TempDir(),
		Sandbox:   SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: "workspace-rw"},
	})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	_, outPath, relScript, err := tw.PrepareStepScript(1, 1, "check", `console.log("[cmd] exit_code=7 duration_ms=3")`)
	if err != nil {
		t.Fatalf("PrepareStepScript: %v", err)
	}
	if err := tw.RecordStepResult(1, 1, "check", relScript, outPath, ExecResult{
		ExitCode: 0,
		Stdout:   "[cmd] exit_code=7 duration_ms=3\nboom\n",
	}); err != nil {
		t.Fatalf("RecordStepResult: %v", err)
	}
	usage := model.Usage{InputTokens: 10, OutputTokens: 2}
	if err := tw.RecordTurnSummary(1, 1, usage, "end_turn", string(TurnCompleted), ""); err != nil {
		t.Fatalf("RecordTurnSummary: %v", err)
	}
	if err := tw.RecordSessionEnd(); err != nil {
		t.Fatalf("RecordSessionEnd: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(root, sessionID, "trace.jsonl"))
	if err != nil {
		t.Fatalf("read trace.jsonl: %v", err)
	}
	events := map[string][]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("unmarshal trace line %q: %v", line, err)
		}
		typ, _ := ev["type"].(string)
		events[typ] = append(events[typ], ev)
	}

	if got := len(events["code_step"]); got != 1 {
		t.Fatalf("code_step events = %d, want 1", got)
	}
	inner, ok := events["code_step"][0]["inner_exit_code"].(float64)
	if !ok || int(inner) != 7 {
		t.Fatalf("code_step.inner_exit_code = %v, want 7", events["code_step"][0]["inner_exit_code"])
	}
	if got := len(events["turn_summary"]); got != 1 {
		t.Fatalf("turn_summary events = %d, want 1", got)
	}
	if outcome := events["turn_summary"][0]["outcome"]; outcome != "completed" {
		t.Fatalf("turn_summary.outcome = %v, want completed", outcome)
	}
	if got := len(events["session_end"]); got != 1 {
		t.Fatalf("session_end events = %d, want 1", got)
	}
	if turns := events["session_end"][0]["turns"]; turns != float64(1) {
		t.Fatalf("session_end.turns = %v, want 1", turns)
	}
}

func TestRecordSessionEndDoesNotFlushUnusedTrace(t *testing.T) {
	root := t.TempDir()
	const sessionID = "sess-unused"
	tw, err := NewTraceWriter(root, sessionID, SessionMeta{SessionID: sessionID})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	if err := tw.RecordSessionEnd(); err != nil {
		t.Fatalf("RecordSessionEnd: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, sessionID)); !os.IsNotExist(err) {
		t.Fatalf("unused session should leave no trace dir, stat err=%v", err)
	}
}

func countTraceEventsByType(t *testing.T, tracePath, eventType string) int {
	t.Helper()
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read %s: %v", tracePath, err)
	}
	count := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("unmarshal trace line %q: %v", line, err)
		}
		if ev.Type == eventType {
			count++
		}
	}
	return count
}

func lastTraceEventOfType(t *testing.T, tracePath, eventType string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read %s: %v", tracePath, err)
	}
	var last map[string]any
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("unmarshal trace line %q: %v", line, err)
		}
		if ev["type"] == eventType {
			last = ev
		}
	}
	if last == nil {
		t.Fatalf("no %s event in %s", eventType, tracePath)
	}
	return last
}

func recordSingleCodeStep(t *testing.T, res ExecResult) map[string]any {
	t.Helper()
	root := t.TempDir()
	const sessionID = "sess-cmd-result"
	tw, err := NewTraceWriter(root, sessionID, SessionMeta{SessionID: sessionID})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	_, outPath, relScript, err := tw.PrepareStepScript(1, 1, "run", "// code")
	if err != nil {
		t.Fatalf("PrepareStepScript: %v", err)
	}
	if err := tw.RecordStepResult(1, 1, "run", relScript, outPath, res); err != nil {
		t.Fatalf("RecordStepResult: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return lastTraceEventOfType(t, filepath.Join(root, sessionID, "trace.jsonl"), "code_step")
}

func TestRecordStepResultPrefersCmdLogSideChannel(t *testing.T) {
	// A script that cats an older .out.txt would echo a stale "[cmd] exit_code=99"
	// marker; the structured side-channel must win over that stdout text.
	ev := recordSingleCodeStep(t, ExecResult{
		ExitCode: 0,
		Stdout:   "cat steps/001_old.out.txt\n[cmd] exit_code=99 duration_ms=7\n",
		CmdResults: []CmdResult{
			{ExitCode: 0, DurationMS: 12},
			{ExitCode: 7, TimedOut: true, DurationMS: 34},
		},
	})
	inner, ok := ev["inner_exit_code"].(float64)
	if !ok || int(inner) != 7 {
		t.Fatalf("inner_exit_code = %v, want 7", ev["inner_exit_code"])
	}
	if src := ev["inner_exit_code_source"]; src != "cmd_log" {
		t.Fatalf("inner_exit_code_source = %v, want cmd_log", src)
	}
	if n, ok := ev["cmd_count"].(float64); !ok || int(n) != 2 {
		t.Fatalf("cmd_count = %v, want 2", ev["cmd_count"])
	}
}

func TestRecordStepResultFallsBackToStdoutMarker(t *testing.T) {
	ev := recordSingleCodeStep(t, ExecResult{
		ExitCode: 0,
		Stdout:   "noise\n[cmd] exit_code=3 duration_ms=5\n",
	})
	inner, ok := ev["inner_exit_code"].(float64)
	if !ok || int(inner) != 3 {
		t.Fatalf("inner_exit_code = %v, want 3", ev["inner_exit_code"])
	}
	if src := ev["inner_exit_code_source"]; src != "stdout" {
		t.Fatalf("inner_exit_code_source = %v, want stdout", src)
	}
	if _, present := ev["cmd_count"]; present {
		t.Fatalf("cmd_count should be omitted on stdout fallback, got %v", ev["cmd_count"])
	}
}

func TestRecordStepResultTruncatedStdoutYieldsUnknown(t *testing.T) {
	// Head truncation can cut "... exit_code=137" into "13", so a truncated stdout
	// must never be parsed: the field is omitted, meaning unknown, not success.
	ev := recordSingleCodeStep(t, ExecResult{
		ExitCode:  0,
		Truncated: true,
		Stdout:    "noise\n[cmd] exit_code=13",
	})
	if inner, present := ev["inner_exit_code"]; present {
		t.Fatalf("inner_exit_code = %v, want omitted for truncated stdout", inner)
	}
	if _, present := ev["inner_exit_code_source"]; present {
		t.Fatalf("inner_exit_code_source should be omitted, got %v", ev["inner_exit_code_source"])
	}
}

func TestRecordStepResultNoRunCmdYieldsUnknown(t *testing.T) {
	ev := recordSingleCodeStep(t, ExecResult{ExitCode: 0, Stdout: "plain output\n"})
	if inner, present := ev["inner_exit_code"]; present {
		t.Fatalf("inner_exit_code = %v, want omitted when no runCmd ran", inner)
	}
}

func TestRecordStepResultTruncatedWithCmdLogStillHasInner(t *testing.T) {
	ev := recordSingleCodeStep(t, ExecResult{
		ExitCode:  0,
		Truncated: true,
		Stdout:    "big output\n[cmd] exit_code=13",
		CmdResults: []CmdResult{
			{ExitCode: 137},
		},
	})
	inner, ok := ev["inner_exit_code"].(float64)
	if !ok || int(inner) != 137 {
		t.Fatalf("inner_exit_code = %v, want 137 from cmd_log", ev["inner_exit_code"])
	}
	if src := ev["inner_exit_code_source"]; src != "cmd_log" {
		t.Fatalf("inner_exit_code_source = %v, want cmd_log", src)
	}
}

func TestRecordStepResultInnerTimedOutFromCmdLog(t *testing.T) {
	// The outer script exited 0, but one inner runCmd hit its own timeoutMs deadline:
	// trace.jsonl must record inner_timed_out while step-level timed_out stays false.
	ev := recordSingleCodeStep(t, ExecResult{
		ExitCode: 0,
		Stdout:   "partial output\n[cmd] exit_code=-1 duration_ms=250 timed_out=true\n",
		CmdResults: []CmdResult{
			{ExitCode: 0, DurationMS: 11},
			{ExitCode: -1, TimedOut: true, DurationMS: 250},
		},
	})
	if got := ev["inner_timed_out"]; got != true {
		t.Fatalf("inner_timed_out = %v, want true", got)
	}
	if got, _ := ev["timed_out"].(bool); got {
		t.Fatalf("step-level timed_out must stay false when the outer script exited normally, got %v", ev["timed_out"])
	}
	if inner, ok := ev["inner_exit_code"].(float64); !ok || int(inner) != -1 {
		t.Fatalf("inner_exit_code = %v, want -1", ev["inner_exit_code"])
	}
}

func TestRecordStepResultInnerTimedOutFromStdoutMarker(t *testing.T) {
	// Sandboxes without the HYPERION_CMD_LOG side-channel still surface runCmd's
	// own header line, so the fallback must not lose the inner timeout signal.
	ev := recordSingleCodeStep(t, ExecResult{
		ExitCode: 0,
		Stdout:   "noise\n[cmd] exit_code=-1 duration_ms=250 timed_out=true\n",
	})
	if got := ev["inner_timed_out"]; got != true {
		t.Fatalf("inner_timed_out = %v, want true from the stdout marker", got)
	}
}

func TestRecordStepResultInnerTimedOutOmittedWithoutInnerTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  ExecResult
	}{
		{"cmd_log_no_timeout", ExecResult{ExitCode: 0, Stdout: "[cmd] exit_code=0 duration_ms=5\n", CmdResults: []CmdResult{{ExitCode: 0, DurationMS: 5}}}},
		{"stdout_marker_without_timeout", ExecResult{ExitCode: 1, Stdout: "[cmd] exit_code=1 duration_ms=5\n"}},
		{"step_timeout_without_any_cmd", ExecResult{ExitCode: -1, TimedOut: true, Stderr: "killed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := recordSingleCodeStep(t, tc.res)
			if got, present := ev["inner_timed_out"]; present {
				t.Fatalf("inner_timed_out = %v, want omitted", got)
			}
		})
	}
}

func TestBunSandboxCapturesCmdResultsSideChannel(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	defer sb.Close(ctx)

	prelude := BuildRuntimePrelude(sb.Spec(), nil, "").Code
	res, err := sb.Exec(ctx, ExecRequest{
		Code: `const r = await runCmd("exit 7");
console.log(r.output);`,
		WorkDir:     t.TempDir(),
		PreludeCode: prelude,
	}, func(StreamChunk) {})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if len(res.CmdResults) != 1 {
		t.Fatalf("CmdResults = %+v, want exactly one entry", res.CmdResults)
	}
	if got := res.CmdResults[len(res.CmdResults)-1].ExitCode; got != 7 {
		t.Fatalf("last CmdResults exit code = %d, want 7", got)
	}
	if strings.Contains(res.Stdout, "exit_code=7") == false {
		t.Fatalf("stdout = %q, want the human-readable marker retained", res.Stdout)
	}
}

func TestRecordSessionEndSkipsResumedTraceWithoutNewTurns(t *testing.T) {
	root := t.TempDir()
	const sessionID = "sess-resume-idle"
	tw, err := NewTraceWriter(root, sessionID, SessionMeta{SessionID: sessionID})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	if err := tw.RecordUserMessage(1, "hello", ""); err != nil {
		t.Fatalf("RecordUserMessage: %v", err)
	}
	if err := tw.RecordAssistantMessage(1, model.Message{
		Role:   model.RoleAssistant,
		Blocks: []model.Block{{Kind: model.BlockText, Text: "hi"}},
	}); err != nil {
		t.Fatalf("RecordAssistantMessage: %v", err)
	}
	if err := tw.RecordTurnSummary(1, 0, model.Usage{InputTokens: 10, OutputTokens: 4}, "end_turn", string(TurnCompleted), ""); err != nil {
		t.Fatalf("RecordTurnSummary: %v", err)
	}
	if err := tw.RecordSessionEnd(); err != nil {
		t.Fatalf("RecordSessionEnd: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	tracePath := filepath.Join(root, sessionID, "trace.jsonl")
	if got := countTraceEventsByType(t, tracePath, "session_end"); got != 1 {
		t.Fatalf("original session_end events = %d, want 1", got)
	}

	reopened, err := OpenTraceWriter(root, sessionID)
	if err != nil {
		t.Fatalf("OpenTraceWriter: %v", err)
	}
	if err := reopened.RecordSessionEnd(); err != nil {
		t.Fatalf("resumed RecordSessionEnd: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("resumed Close: %v", err)
	}
	if got := countTraceEventsByType(t, tracePath, "session_end"); got != 1 {
		t.Fatalf("resumed session without new turns appended session_end: got %d, want 1", got)
	}
}

func TestRecordSessionEndAfterResumeUsesAccumulatedTotals(t *testing.T) {
	root := t.TempDir()
	const sessionID = "sess-resume-turn"
	tw, err := NewTraceWriter(root, sessionID, SessionMeta{SessionID: sessionID})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	_, outPath, relScript, err := tw.PrepareStepScript(1, 1, "check", `console.log("ok")`)
	if err != nil {
		t.Fatalf("PrepareStepScript: %v", err)
	}
	if err := tw.RecordStepResult(1, 1, "check", relScript, outPath, ExecResult{ExitCode: 0}); err != nil {
		t.Fatalf("RecordStepResult: %v", err)
	}
	if err := tw.RecordTurnSummary(1, 1, model.Usage{InputTokens: 10, OutputTokens: 4}, "end_turn", string(TurnCompleted), ""); err != nil {
		t.Fatalf("RecordTurnSummary: %v", err)
	}
	if err := tw.RecordSessionEnd(); err != nil {
		t.Fatalf("RecordSessionEnd: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenTraceWriter(root, sessionID)
	if err != nil {
		t.Fatalf("OpenTraceWriter: %v", err)
	}
	if err := reopened.RecordTurnSummary(2, 3, model.Usage{InputTokens: 20, OutputTokens: 6}, "end_turn", string(TurnCompleted), ""); err != nil {
		t.Fatalf("resumed RecordTurnSummary: %v", err)
	}
	if err := reopened.RecordSessionEnd(); err != nil {
		t.Fatalf("resumed RecordSessionEnd: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("resumed Close: %v", err)
	}

	tracePath := filepath.Join(root, sessionID, "trace.jsonl")
	if got := countTraceEventsByType(t, tracePath, "session_end"); got != 2 {
		t.Fatalf("session_end events = %d, want 2", got)
	}
	end := lastTraceEventOfType(t, tracePath, "session_end")
	if turns := end["turns"]; turns != float64(2) {
		t.Fatalf("session_end.turns = %v, want 2 (accumulated)", turns)
	}
	if steps := end["steps"]; steps != float64(1) {
		t.Fatalf("session_end.steps = %v, want 1 (accumulated)", steps)
	}
	total, ok := end["total_usage"].(map[string]any)
	if !ok {
		t.Fatalf("session_end.total_usage = %v, want object", end["total_usage"])
	}
	if got := total["input_tokens"]; got != float64(30) {
		t.Fatalf("session_end.total_usage.input_tokens = %v, want 30 (accumulated)", got)
	}
	if got := total["output_tokens"]; got != float64(10) {
		t.Fatalf("session_end.total_usage.output_tokens = %v, want 10 (accumulated)", got)
	}
}

func TestForkTraceDropsParentSessionEnd(t *testing.T) {
	root := t.TempDir()
	const parentID = "parent-fork-end"
	tw, err := NewTraceWriter(root, parentID, SessionMeta{
		SessionID: parentID,
		Model:     "claude-test",
		WorkDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	if err := tw.RecordUserMessage(1, "parent prompt", ""); err != nil {
		t.Fatalf("RecordUserMessage: %v", err)
	}
	if err := tw.RecordAssistantMessage(1, model.Message{
		Role:   model.RoleAssistant,
		Blocks: []model.Block{{Kind: model.BlockText, Text: "parent reply"}},
	}); err != nil {
		t.Fatalf("RecordAssistantMessage: %v", err)
	}
	if err := tw.RecordTurnSummary(1, 0, model.Usage{InputTokens: 8, OutputTokens: 3}, "end_turn", string(TurnCompleted), ""); err != nil {
		t.Fatalf("RecordTurnSummary: %v", err)
	}
	if err := tw.RecordSessionEnd(); err != nil {
		t.Fatalf("RecordSessionEnd: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	parentPath := filepath.Join(root, parentID, "trace.jsonl")
	if got := countTraceEventsByType(t, parentPath, "session_end"); got != 1 {
		t.Fatalf("parent session_end events = %d, want 1", got)
	}

	if _, err := ForkTrace(root, parentID, ForkTraceOptions{NewSessionID: "child-fork-idle"}); err != nil {
		t.Fatalf("ForkTrace idle: %v", err)
	}
	idlePath := filepath.Join(root, "child-fork-idle", "trace.jsonl")
	if got := countTraceEventsByType(t, idlePath, "session_end"); got != 0 {
		t.Fatalf("forked child inherited %d session_end event(s), want 0", got)
	}

	idle, err := OpenTraceWriter(root, "child-fork-idle")
	if err != nil {
		t.Fatalf("OpenTraceWriter child-fork-idle: %v", err)
	}
	if err := idle.RecordSessionEnd(); err != nil {
		t.Fatalf("child RecordSessionEnd: %v", err)
	}
	if err := idle.Close(); err != nil {
		t.Fatalf("child Close: %v", err)
	}
	if got := countTraceEventsByType(t, idlePath, "session_end"); got != 0 {
		t.Fatalf("forked child without new turns appended session_end: got %d, want 0", got)
	}

	if _, err := ForkTrace(root, parentID, ForkTraceOptions{NewSessionID: "child-fork-active"}); err != nil {
		t.Fatalf("ForkTrace active: %v", err)
	}
	active, err := OpenTraceWriter(root, "child-fork-active")
	if err != nil {
		t.Fatalf("OpenTraceWriter child-fork-active: %v", err)
	}
	if err := active.RecordTurnSummary(2, 0, model.Usage{InputTokens: 5, OutputTokens: 1}, "end_turn", string(TurnCompleted), ""); err != nil {
		t.Fatalf("child RecordTurnSummary: %v", err)
	}
	if err := active.RecordSessionEnd(); err != nil {
		t.Fatalf("child RecordSessionEnd: %v", err)
	}
	if err := active.Close(); err != nil {
		t.Fatalf("child Close: %v", err)
	}
	activePath := filepath.Join(root, "child-fork-active", "trace.jsonl")
	if got := countTraceEventsByType(t, activePath, "session_end"); got != 1 {
		t.Fatalf("forked child with a new turn session_end events = %d, want 1", got)
	}
	end := lastTraceEventOfType(t, activePath, "session_end")
	if turns := end["turns"]; turns != float64(2) {
		t.Fatalf("forked session_end.turns = %v, want 2", turns)
	}
	total, ok := end["total_usage"].(map[string]any)
	if !ok {
		t.Fatalf("forked session_end.total_usage = %v, want object", end["total_usage"])
	}
	if got := total["input_tokens"]; got != float64(13) {
		t.Fatalf("forked session_end.total_usage.input_tokens = %v, want 13 (parent seed + new turn)", got)
	}
	if got := total["output_tokens"]; got != float64(4) {
		t.Fatalf("forked session_end.total_usage.output_tokens = %v, want 4 (parent seed + new turn)", got)
	}
}
