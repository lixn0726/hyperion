package hyperion

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"hyperion/model"
)

func textOnlyToolCallResponse(id, code string) func(model.Request) (model.Response, []model.StreamEvent, error) {
	return func(model.Request) (model.Response, []model.StreamEvent, error) {
		args, _ := json.Marshal(runCodeArgs{Intent: "probe", Code: code})
		return model.Response{
			Message: model.Message{
				Role:   model.RoleAssistant,
				Blocks: []model.Block{{Kind: model.BlockToolCall, ID: id, Name: "run_code", Input: args}},
			},
			StopReason: "tool_use",
		}, nil, nil
	}
}

func textOnlyTextResponse(text string) func(model.Request) (model.Response, []model.StreamEvent, error) {
	return func(model.Request) (model.Response, []model.StreamEvent, error) {
		return model.Response{
			Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: text}}},
			StopReason: "end_turn",
		}, nil, nil
	}
}

func newTextOnlySession(t *testing.T, cm *fakeModel, maxContinuations int) *Session {
	t.Helper()
	sess, err := NewSession(cm, noopExecSandbox{}, Config{
		Model:                    "claude-test",
		WorkDir:                  t.TempDir(),
		TraceDir:                 t.TempDir(),
		MaxTextOnlyContinuations: maxContinuations,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close(context.Background()) })
	return sess
}

const textOnlyPromise = "正在精读相关文件，接下来我再核实结果。"

// Verbatim final stops from trace 20261209T081916Z_d791d516f8b7 (piego):
// turn 1 line 49 stopped after the 3rd continuation+tool because this
// sentence matched no marker; turn 3 line 61 is a fresh-turn (user said
// "继续") promise-only reply; turn 4 line 69 is the trace's final stop.
const traceTurn1FinalPromise = "现开始重构：补齐圆环面板行为与拖拽逻辑后再改代码。"
const traceTurn3FinalPromise = "继续，直接开改。先确认 `DynamicOn`/`Rectangle` 等确切签名，并验证沙箱能否写文件，然后落地：空间方向键导航、设置页左侧可拖拽圆环预览（拖放交换槽位）、圆环面板输入区只覆盖圆盘本身。"
const traceTurn4FinalPromise = "签名确认完了，直接动手：先改 `ring.go`（空间方向选择 + 拖放交换 + 落位最近槽位），再改设置页与圆环面板，统一做静态控件不按压、不抢焦点。"

// Verbatim missed case from trace 20261209T084535Z_603176594e4a seq=63:
// "现在开始" was absent from the substring list and "开始"/"重构" are
// separated by "逐文件"; the text also ends with a colon lead-in. The
// first clause contains "没有" ("没有做点击穿透") which must not be
// misread as a terminal "没有发现/没有报错" conclusion.
const traceNoRaycastPromise = "示例没有做点击穿透（Raycast 式全窗口拦截），所以命中区穿透要靠 `SetInputRegion` 自己落地。现在开始逐文件重构："

// (a) tool_use -> short promise -> tool_use -> final answer completes in one RunTurn.
func TestTextOnlyContinuationAfterToolThenToolThenFinal(t *testing.T) {
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyToolCallResponse("tc-1", `console.log("first")`),
		textOnlyTextResponse(textOnlyPromise),
		textOnlyToolCallResponse("tc-2", `console.log("second")`),
		textOnlyTextResponse("最终结论：两处改动均已验证，测试全部通过，工作完成。"),
	}}
	sess := newTextOnlySession(t, cm, 0)

	res, err := sess.RunTurn(context.Background(), "check things", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(res.Reply, "最终结论") {
		t.Fatalf("Reply = %q, want final conclusion", res.Reply)
	}
	if len(cm.requests) != 4 {
		t.Fatalf("model calls = %d, want 4 (tool, promise, tool, final)", len(cm.requests))
	}
	// The synthetic steering nudge must be visible to the model on the next call.
	found := false
	for _, msg := range cm.requests[2].Messages {
		if strings.Contains(extractText(msg), "text-only reply ends this turn") {
			found = true
		}
	}
	if !found {
		t.Fatalf("synthetic steering prompt not present in request after dangling promise")
	}
}

// Marker-less imperative promise (the reported stuck case) after tool
// execution must also continue: tool -> "打开目标页并抓取网络请求…" -> tool -> final.
func TestTextOnlyContinuationMarkerlessImperativeAfterTool(t *testing.T) {
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyToolCallResponse("tc-1", `console.log("first")`),
		textOnlyTextResponse("打开目标页并抓取网络请求，重点看 `vendor` 的实际传值。"),
		textOnlyToolCallResponse("tc-2", `console.log("second")`),
		textOnlyTextResponse("最终结论：vendor 已实际传值，工作完成。"),
	}}
	sess := newTextOnlySession(t, cm, 0)
	res, err := sess.RunTurn(context.Background(), "check vendor", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(res.Reply, "最终结论") {
		t.Fatalf("Reply = %q, want final conclusion", res.Reply)
	}
	if len(cm.requests) != 4 {
		t.Fatalf("model calls = %d, want 4 (tool, markerless promise, tool, final)", len(cm.requests))
	}
}

// (b) Pure conversation (steps == 0) returning a short promise-like text does not continue.
func TestTextOnlyNoContinuationPureConversation(t *testing.T) {
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyTextResponse("接下来我会为你解释这个问题。"),
	}}
	sess := newTextOnlySession(t, cm, 0)

	res, err := sess.RunTurn(context.Background(), "explain", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != "接下来我会为你解释这个问题。" {
		t.Fatalf("Reply = %q", res.Reply)
	}
	if len(cm.requests) != 1 {
		t.Fatalf("model calls = %d, want 1 (no continuation without tool execution)", len(cm.requests))
	}
}

// (c) A normal final answer after tool execution does not trigger continuation.
func TestTextOnlyNoContinuationOnNormalFinalAfterTool(t *testing.T) {
	final := "最终结论：已完成全部检查。甲方案可行，乙方案不采用，原因是接口不兼容且改造成本过高。"
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyToolCallResponse("tc-1", `console.log("probe")`),
		textOnlyTextResponse(final),
	}}
	sess := newTextOnlySession(t, cm, 0)

	res, err := sess.RunTurn(context.Background(), "check", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != final {
		t.Fatalf("Reply = %q, want %q", res.Reply, final)
	}
	if len(cm.requests) != 2 {
		t.Fatalf("model calls = %d, want 2", len(cm.requests))
	}
}

// (d) Exceeding MaxTextOnlyContinuations stops the loop instead of spinning.
func TestTextOnlyContinuationCapStopsLoop(t *testing.T) {
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyToolCallResponse("tc-1", `console.log("probe")`),
		textOnlyTextResponse(textOnlyPromise),
		textOnlyTextResponse("接下来继续核实。"),
		textOnlyTextResponse("最终结论：不应到达这里。"),
	}}
	sess := newTextOnlySession(t, cm, 1)

	res, err := sess.RunTurn(context.Background(), "check", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != "接下来继续核实。" {
		t.Fatalf("Reply = %q, want the promise at the cap", res.Reply)
	}
	if len(cm.requests) != 3 {
		t.Fatalf("model calls = %d, want 3 (tool + 1 continuation + capped promise)", len(cm.requests))
	}
}

// Negative MaxTextOnlyContinuations disables the guard entirely.
func TestTextOnlyContinuationDisabledByNegative(t *testing.T) {
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyToolCallResponse("tc-1", `console.log("probe")`),
		textOnlyTextResponse(textOnlyPromise),
	}}
	sess := newTextOnlySession(t, cm, -1)

	res, err := sess.RunTurn(context.Background(), "check", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != textOnlyPromise || len(cm.requests) != 2 {
		t.Fatalf("Reply=%q calls=%d, want promise returned with 2 calls", res.Reply, len(cm.requests))
	}
}

func TestIsTextOnlyPendingPromise(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"正在精读，接下来再核实。", true},
		{"现精读相关章节，然后再核实结论。", true},
		{"Now I will check the next file.", true},
		{"Next I'll verify the result.", true},
		{"先读取文件，再核实结论。", true},
		{"等待工具返回，然后继续汇总。", true},
		{"最终结论：全部完成，测试通过。", false},
		{"", false},
		{"结论如下。\n\n第一段完整说明。\n\n第二段补充说明，正在收尾。", false},
		{strings.Repeat("正在处理。", 80), false}, // >300 runes
		{"Done — all checks passed.", false},
		// Marker-less imperative action promises (no pendingIntent marker):
		// the reported stuck case verbatim, plus common CN/EN variants.
		{"打开目标页并抓取网络请求，重点看 `vendor` 的实际传值。", true},
		{"检查一下 vendor 的实际传值。", true},
		{"确认一下 vendor 的传值。", true},
		{"抓取目标页的网络请求并查看响应头。", true},
		{"运行登录测试并查看报错日志。", true},
		{"先打开目标页看 vendor 传值。", true},
		{"重点看一下 `vendor` 的实际传值。", true},
		{"我来打开目标页抓取请求。", true},
		{"重新运行测试并对比两次响应。", true},
		{"读取 foo.go 并核实接口定义。", true},
		{"Fetch the target page and capture the network requests, focusing on the vendor parameter.", true},
		{"Open the page and inspect the vendor value.", true},
		{"Navigate to the target page and inspect the network request.", true},
		{"Let me check the vendor parameter in the request.", true},
		{"I'll verify the response headers.", true},
		{"I will open the target page and capture the request.", true},
		{"Checking the next file and its vendor handling.", true},
		// Terse final answers / failures / user-blockers must not trigger:
		{"已完成，修改了 foo.go。", false},
		{"查过了，没有发现报错。", false},
		{"Done.", false},
		{"无法访问，返回 403。", false},
		{"需要你提供 token。", false},
		{"需要你提供 token 后我才能操作。", false},
		{"检查发现 vendor 没有传值。", false},
		{"测试通过，登录没有问题。", false},
		{"运行失败，返回 500。", false},
		{"查看日志后发现登录接口返回 403。", false},
		{"Checked the logs and found no errors.", false},
		{"Found the bug in foo.go; the fix is ready.", false},
		{"请确认是否按此方案执行？", false},
		{"需要我补充信息吗？", false},
		{"这是结论：vendor 已传值。", false},
		{"打开目标页并抓取网络请求。\x0a\x0a重点看 vendor 的实际传值。", false}, // multi-paragraph: never a bare promise
		// Verbatim piego trace 20261209T081916Z_d791d516f8b7 stops (turn1 L49,
		// turn3 L61, turn4 L69): previously missed patterns.
		{traceTurn1FinalPromise, true},
		{traceTurn3FinalPromise, true},
		{traceTurn4FinalPromise, true},
		// Trace 20261209T084535Z_603176594e4a seq=63 verbatim (real miss):
		// "现在开始" substring + "开始…重构" regex + colon lead-in.
		{traceNoRaycastPromise, true},
		{"现在开始逐文件重构：", true},
		{"下面开始逐步修改。", true},
		{"开始逐步修改。", true},
		{"开始逐文件重构。", true},
		{"开始全面改造。", true},
		{"直接开始实现：", true},
		// Colon-ending lead-ins (no pending marker; caught only by the
		// colon branch in the non-terminal path):
		{"好的，下面改代码：", true},
		{"Let me apply the edits:", true},
		{"Let me apply the changes:", true},
		// "没有" alone is not terminal (no 发现/报错/... within 4 runes),
		// so a colon lead-in after "没有做点击穿透" still continues:
		{"示例没有做点击穿透，下面逐文件改代码：", true},
		// Colon-ending terminal / user-blocker texts must not trigger:
		// hasTerminalIntent gates the colon branch (结论如下/结果如下/
		// 需要你确认/请提供… are all in the terminal set).
		{"结论如下：", false},
		{"结果如下：", false},
		{"答案如下：", false},
		{"需要你确认：", false},
		{"请提供：", false},
		{"请提供以下信息：", false},
		{"请确认：", false},
	}
	for _, tc := range cases {
		if got := isTextOnlyPendingPromise(tc.text); got != tc.want {
			t.Errorf("isTextOnlyPendingPromise(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

// Internal continuation nudges must reach the model context and trace but
// must NOT be emitted as a user-facing EventSteering on onEvent (that event
// is translated by rpc/sdk consumers into a user bubble in Ion's UI).
func TestTextOnlyContinuationDoesNotEmitSteeringEvent(t *testing.T) {
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyToolCallResponse("tc-1", `console.log("first")`),
		textOnlyTextResponse(textOnlyPromise),
		textOnlyToolCallResponse("tc-2", `console.log("second")`),
		textOnlyTextResponse("最终结论：两处改动均已验证，测试全部通过，工作完成。"),
	}}
	sess := newTextOnlySession(t, cm, 0)

	var steeringEvents []string
	res, err := sess.RunTurn(context.Background(), "check things", func(ev Event) {
		if ev.Kind == EventSteering {
			steeringEvents = append(steeringEvents, ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(res.Reply, "最终结论") {
		t.Fatalf("Reply = %q, want final conclusion", res.Reply)
	}
	if len(steeringEvents) != 0 {
		t.Fatalf("internal continuation leaked as EventSteering events: %q", steeringEvents)
	}
	// The nudge must still be present in the model context on the next call.
	found := false
	for _, msg := range cm.requests[2].Messages {
		if strings.Contains(extractText(msg), "text-only reply ends this turn") {
			found = true
		}
	}
	if !found {
		t.Fatalf("synthetic continuation prompt not present in model request")
	}
}

// Three interleaved tool -> promise -> continuation -> tool cycles in one
// turn (three continuations total, exceeding the old flat cap of 2) must
// complete: each tool_use resets the consecutive counter, while the raised
// per-turn total cap (12) is not reached. Promises are the verbatim piego
// trace stops.
func TestTextOnlyContinuationInterleavedToolsExceedOldCap(t *testing.T) {
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyToolCallResponse("tc-1", `console.log("one")`),
		textOnlyTextResponse(traceTurn1FinalPromise),
		textOnlyToolCallResponse("tc-2", `console.log("two")`),
		textOnlyTextResponse(traceTurn4FinalPromise),
		textOnlyToolCallResponse("tc-3", `console.log("three")`),
		textOnlyTextResponse(textOnlyPromise),
		textOnlyToolCallResponse("tc-4", `console.log("four")`),
		textOnlyTextResponse("最终结论：四轮工具与续跑后全部完成，测试通过。"),
	}}
	sess := newTextOnlySession(t, cm, 0)

	res, err := sess.RunTurn(context.Background(), "long task", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(res.Reply, "最终结论") {
		t.Fatalf("Reply = %q, want final conclusion", res.Reply)
	}
	if len(cm.requests) != 8 {
		t.Fatalf("model calls = %d, want 8 (4 tools, 3 promises, final)", len(cm.requests))
	}
}

// Three back-to-back promise-only replies with no intervening tool_use must
// fuse after the 2nd continuation (default consecutive cap): the turn ends
// with the third promise instead of nudging a third time.
func TestTextOnlyContinuationConsecutiveCapStopsAfterTwo(t *testing.T) {
	promise2 := "接下来继续核实结果。"
	promise3 := "正在核实最后的结果。"
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyToolCallResponse("tc-1", `console.log("probe")`),
		textOnlyTextResponse(textOnlyPromise),
		textOnlyTextResponse(promise2),
		textOnlyTextResponse(promise3),
		textOnlyTextResponse("最终结论：不应到达这里。"),
	}}
	sess := newTextOnlySession(t, cm, 0)

	res, err := sess.RunTurn(context.Background(), "check", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != promise3 {
		t.Fatalf("Reply = %q, want the third promise at the consecutive cap", res.Reply)
	}
	if len(cm.requests) != 4 {
		t.Fatalf("model calls = %d, want 4 (tool + 2 continuations + capped promise)", len(cm.requests))
	}
}

// Cross-turn case from the piego trace: after a user interjection opens a
// fresh turn ("继续"), a promise-only first reply must still continue when
// earlier turns of this session already executed tools (turn 3, line 61).
func TestTextOnlyContinuationCrossTurnAfterUserInterjection(t *testing.T) {
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyToolCallResponse("tc-1", `console.log("first")`),
		textOnlyTextResponse("最终结论：第一阶段完成。"),
		textOnlyTextResponse(traceTurn3FinalPromise),
		textOnlyToolCallResponse("tc-2", `console.log("second")`),
		textOnlyTextResponse("最终结论：第二阶段完成，工作结束。"),
	}}
	sess := newTextOnlySession(t, cm, 0)

	res1, err := sess.RunTurn(context.Background(), "第一阶段", nil)
	if err != nil {
		t.Fatalf("RunTurn turn1: %v", err)
	}
	if res1.Reply != "最终结论：第一阶段完成。" {
		t.Fatalf("turn1 Reply = %q", res1.Reply)
	}

	res2, err := sess.RunTurn(context.Background(), "继续", nil)
	if err != nil {
		t.Fatalf("RunTurn turn2: %v", err)
	}
	if res2.Reply != "最终结论：第二阶段完成，工作结束。" {
		t.Fatalf("turn2 Reply = %q, want final conclusion after cross-turn continuation", res2.Reply)
	}
	if len(cm.requests) != 5 {
		t.Fatalf("model calls = %d, want 5 (turn1 tool+final, turn2 promise+tool+final)", len(cm.requests))
	}
}

func TestTextOnlyContinuationCapsDefaults(t *testing.T) {
	sess := newTextOnlySession(t, &fakeModel{provider: "anthropic"}, 0)
	if consecutive, total := sess.textOnlyContinuationCaps(); consecutive != 2 || total != 12 {
		t.Fatalf("default caps = (consecutive %d, total %d), want (2, 12)", consecutive, total)
	}
	if got := sess.maxTextOnlyContinuations(); got != 12 {
		t.Fatalf("maxTextOnlyContinuations() = %d, want total cap 12", got)
	}

	sessOne := newTextOnlySession(t, &fakeModel{provider: "anthropic"}, 1)
	if consecutive, total := sessOne.textOnlyContinuationCaps(); consecutive != 1 || total != 1 {
		t.Fatalf("explicit caps = (consecutive %d, total %d), want (1, 1)", consecutive, total)
	}
}

func noticesOf(events []Event) []Event {
	var out []Event
	for _, ev := range events {
		if ev.Kind == EventNotice {
			out = append(out, ev)
		}
	}
	return out
}

// Consecutive fuse (default: 2 back-to-back promises): the turn ends on the
// third promise and must emit exactly one lightweight EventNotice carrying
// the consecutive-cap reason, instead of stopping silently.
func TestTextOnlyContinuationConsecutiveCapEmitsNotice(t *testing.T) {
	promise2 := "接下来继续核实结果。"
	promise3 := "正在核实最后的结果。"
	cm := &fakeModel{provider: "anthropic", responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		textOnlyToolCallResponse("tc-1", `console.log("probe")`),
		textOnlyTextResponse(textOnlyPromise),
		textOnlyTextResponse(promise2),
		textOnlyTextResponse(promise3),
		textOnlyTextResponse("最终结论：不应到达这里。"),
	}}
	sess := newTextOnlySession(t, cm, 0)

	var events []Event
	res, err := sess.RunTurn(context.Background(), "check", func(ev Event) { events = append(events, ev) })
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != promise3 {
		t.Fatalf("Reply = %q, want the third promise at the consecutive cap", res.Reply)
	}
	notices := noticesOf(events)
	if len(notices) != 1 {
		t.Fatalf("notices = %+v, want exactly one EventNotice", notices)
	}
	if notices[0].Code != TextOnlyNoticeConsecutiveCap {
		t.Fatalf("notice code = %q, want %q", notices[0].Code, TextOnlyNoticeConsecutiveCap)
	}
	if !strings.Contains(notices[0].Text, "连续 2 次") || !strings.Contains(notices[0].Text, "已自动停止") || !strings.Contains(notices[0].Text, "可继续输入指令") {
		t.Fatalf("notice text = %q, want consecutive-cap wording", notices[0].Text)
	}
	// The notice must also persist to trace.jsonl so history replay renders it.
	raw, err := os.ReadFile(sess.trace.FilePath())
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	if !strings.Contains(string(raw), `"type":"notice"`) || !strings.Contains(string(raw), TextOnlyNoticeConsecutiveCap) {
		t.Fatalf("trace missing notice record:\n%s", raw)
	}
}

// Total fuse: interleaved tool calls keep resetting the consecutive streak,
// so the per-turn total cap (explicit 3 here) trips first and the notice
// must carry the total-cap reason.
func TestTextOnlyContinuationTotalCapEmitsNotice(t *testing.T) {
	var responses []func(model.Request) (model.Response, []model.StreamEvent, error)
	for i := 1; i <= 4; i++ {
		responses = append(responses, textOnlyToolCallResponse(fmt.Sprintf("tc-%d", i), `console.log("probe")`))
		responses = append(responses, textOnlyTextResponse(textOnlyPromise))
	}
	responses = append(responses, textOnlyTextResponse("最终结论：不应到达这里。"))
	cm := &fakeModel{provider: "anthropic", responses: responses}
	sess := newTextOnlySession(t, cm, 3)

	var events []Event
	res, err := sess.RunTurn(context.Background(), "check", func(ev Event) { events = append(events, ev) })
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != textOnlyPromise {
		t.Fatalf("Reply = %q, want the promise at the total cap", res.Reply)
	}
	if len(cm.requests) != 8 {
		t.Fatalf("model calls = %d, want 8 (4 tools + 3 continuations + capped promise)", len(cm.requests))
	}
	notices := noticesOf(events)
	if len(notices) != 1 {
		t.Fatalf("notices = %+v, want exactly one EventNotice", notices)
	}
	if notices[0].Code != TextOnlyNoticeTotalCap {
		t.Fatalf("notice code = %q, want %q", notices[0].Code, TextOnlyNoticeTotalCap)
	}
	if !strings.Contains(notices[0].Text, "已达上限（3 次）") || !strings.Contains(notices[0].Text, "已停止") {
		t.Fatalf("notice text = %q, want total-cap wording", notices[0].Text)
	}
}

// No notice on a normal final answer, a pure-conversation reply, or a
// successful continuation (the fuse never trips in those paths).
func TestTextOnlyContinuationNoNoticeWhenNotCapped(t *testing.T) {
	cases := []struct {
		name      string
		responses []func(model.Request) (model.Response, []model.StreamEvent, error)
	}{
		{"successful continuation", []func(model.Request) (model.Response, []model.StreamEvent, error){
			textOnlyToolCallResponse("tc-1", `console.log("first")`),
			textOnlyTextResponse(textOnlyPromise),
			textOnlyToolCallResponse("tc-2", `console.log("second")`),
			textOnlyTextResponse("最终结论：两处改动均已验证，测试全部通过，工作完成。"),
		}},
		{"normal final after tool", []func(model.Request) (model.Response, []model.StreamEvent, error){
			textOnlyToolCallResponse("tc-1", `console.log("probe")`),
			textOnlyTextResponse("最终结论：已完成全部检查。"),
		}},
		{"pure conversation promise", []func(model.Request) (model.Response, []model.StreamEvent, error){
			textOnlyTextResponse("接下来我会为你解释这个问题。"),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cm := &fakeModel{provider: "anthropic", responses: tc.responses}
			sess := newTextOnlySession(t, cm, 0)
			var events []Event
			if _, err := sess.RunTurn(context.Background(), "check", func(ev Event) { events = append(events, ev) }); err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			if notices := noticesOf(events); len(notices) != 0 {
				t.Fatalf("notices = %+v, want none when fuse does not trip", notices)
			}
		})
	}
}

func TestSystemPromptForbidsTextOnlyPromiseEnding(t *testing.T) {
	sess := newTextOnlySession(t, &fakeModel{provider: "anthropic"}, 0)
	prompt := sess.SystemPrompt()
	if !strings.Contains(prompt, "text-only reply ends") || !strings.Contains(prompt, "tool call") {
		t.Fatalf("system prompt missing text-only ending rule:\n%s", prompt)
	}
}
