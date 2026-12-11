// loop.go orchestrates the dual-loop turn runtime:
//   - Outer loop: runs TurnLifecycleHook, appends userPrompt, runs the inner loop, then drains queued followUp prompts.
//   - Inner loop: projects outbound context via Extensions, streams model steps, guards against truncated tool
//     calls, executes tool batches with forward-completed 1:1 tool_results, and consumes mid-turn steering.
package hyperion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"hyperion/internal/scrub"
	"hyperion/model"
)

const (
	defaultMaxSteps            = 20
	maxStepsSynthesisStop      = "max_steps_synthesized"
	maxStepsSynthesisEmptyStop = "max_steps_synthesized_empty"
	maxStepsSynthesisPrompt    = "[Step budget reached: do not call any more tools. Synthesize your complete, detailed final response now based on all evidence gathered so far.]"
	// maxStepsSynthesisFallback is the deterministic reply used when the synthesis step yields no
	// usable text, so an empty assistant text block never reaches conversation history or trace.
	maxStepsSynthesisFallback = "[step budget exhausted before a final answer was produced]"
	// defaultMaxTextOnlyContinuations is the per-turn TOTAL safety cap on
	// internal text-only continuations when Config.MaxTextOnlyContinuations
	// is left unset (0). It bounds a pathological loop across a whole turn;
	// the tighter consecutive cap below governs no-tool streaks.
	defaultMaxTextOnlyContinuations = 12
	// defaultMaxConsecutiveTextOnlyContinuations caps back-to-back text-only
	// continuations with no intervening tool_use. Executing a tool resets the
	// consecutive counter, so a long task may interleave many
	// tool -> promise -> continuation -> tool cycles (bounded only by the
	// total cap above) without tripping this fuse.
	defaultMaxConsecutiveTextOnlyContinuations = 2
	// maxTextOnlyPromiseRunes bounds a reply that still looks like a bare
	// progress/commitment sentence rather than a complete answer.
	maxTextOnlyPromiseRunes    = 300
	textOnlyContinuationPrompt = "[System note: a text-only reply ends this turn immediately. Your previous reply was only a short progress/commitment statement after tool execution, with no tool call attached, so it cannot continue the work by itself. Call the tool(s) you announced right now, or output your complete final conclusion in this reply. Do not end with another status-only promise (e.g. '正在…', '接下来…', '再核实…') without a tool call.]"
)

// Text-only continuation fuse reasons carried by EventNotice (Event.Code) when
// the guard stops a turn instead of nudging the model again.
const (
	TextOnlyNoticeConsecutiveCap = "text_only_consecutive_cap"
	TextOnlyNoticeTotalCap       = "text_only_total_cap"
)

// textOnlyCapNotice builds the lightweight user-facing notice emitted when a
// dangling promise would have continued but a fuse budget is exhausted. The
// consecutive streak is reported first when both budgets are spent, since it
// is the immediate no-tool streak that stopped the turn; the total cap is
// reported when interleaved tool calls kept resetting the streak.
func textOnlyCapNotice(consecutive, total, maxConsecutive, maxTotal int) (code, text string) {
	if maxConsecutive > 0 && consecutive >= maxConsecutive {
		return TextOnlyNoticeConsecutiveCap, fmt.Sprintf("模型连续 %d 次仅输出进度说明而未调用工具，已自动停止，可继续输入指令。", maxConsecutive)
	}
	return TextOnlyNoticeTotalCap, fmt.Sprintf("本轮自动续跑已达上限（%d 次），已停止，可继续输入指令。", maxTotal)
}

// pendingIntentSubstrings are progress/commitment markers (CN + EN). A short
// text-only reply containing any of them after tool execution is treated as a
// dangling promise, not a final answer.
var pendingIntentSubstrings = []string{
	"正在", "接下来", "现精读", "再核实", "继续核实", "继续", "即将", "准备", "马上",
	"稍后", "下一步", "现在我来", "继续精读",
	// Trace 20261209T081916Z_d791d516f8b7 final stops (turn 1 L49 / turn 3 L61 /
	// turn 4 L69): "现开始重构：…后再改代码。", "继续，直接开改。…",
	// "签名确认完了，直接动手：先改 ring.go…，再改设置页…".
	// Trace 20261209T084535Z_603176594e4a seq=63: "…没有做点击穿透…
	// 现在开始逐文件重构：" — "现在开始" was absent and "开始"/"重构"
	// are separated by "逐文件", so both are added here / via regex below.
	"直接动手", "直接开改", "开始重构", "现开始", "动手改代码", "现在开始", "下面开始",
	"now i will", "next i'll", "next i will", "let me now", "i will now",
	"i'll now", "i will next", "let me continue", "now i'll", "next, i",
}

var pendingIntentRegexps = []*regexp.Regexp{
	regexp.MustCompile("先.{0,20}再"),
	// Sequential-edit plan spanning >20 runes between the verbs
	// (trace turn 4 final: "先改 ring.go（…槽位），再改设置页…").
	regexp.MustCompile("先(?:改|写|做|创建|修改).{0,80}再(?:改|写|做|创建|修改)"),
	// "…逻辑后再改代码" (trace turn 1 final stop).
	regexp.MustCompile("后再(?:改|做|写|实现)"),
	regexp.MustCompile("等待.{0,30}然后"),
	// "开始" + up to 10 runes of modifier + action verb: catches
	// "开始逐文件重构" / "开始逐步修改" / "开始全面改造" where a literal
	// "开始重构" substring cannot match (trace 20261209T084535Z seq=63).
	regexp.MustCompile(`(?i)(?:现在|下面|马上|直接)?开始.{0,10}(?:重构|修改|改|写|实现|落地|处理|排查|测试|验证|编辑)`),
	regexp.MustCompile("\bnext\b.{0,12}\bi\b"),
	regexp.MustCompile("\bnow\b.{0,12}\bi (will|'ll)\b"),
}

// terminalIntentSubstrings / terminalIntentRegexps are explicit conclusion,
// failure, finding-report, or user-blocker semantics. They gate only the
// marker-less imperative path below: a terse final answer such as
// "已完成，修改了 foo.go。" or "无法访问，返回 403。" must never be misread
// as a dangling promise merely because it starts with an action verb.
// The legacy marker path above is intentionally unaffected.
var terminalIntentSubstrings = []string{
	"已完成", "已经完成", "完成了", "已修改", "修改了", "已修复", "已通过", "测试通过", "全部通过",
	"查过了", "检查过了", "看过了", "试过了", "验证过了", "失败了", "已失败", "执行失败", "运行失败", "请求失败", "访问失败", "调用失败",
	"没有发现", "未发现", "没有报错", "无报错", "没有问题", "未见异常", "无法",
	"需要你", "需要您", "请你提供", "请您提供", "请提供", "麻烦你提供", "请确认", "请您确认",
	"最终结论", "结论如下", "结论是", "结果如下", "结果是", "答案如下", "原因是", "这说明",
	"发现", "显示", "表明",
}

var terminalIntentRegexps = []*regexp.Regexp{
	regexp.MustCompile(`(?:没有|未|无).{0,4}(?:发现|报错|问题|异常|错误)`),
	regexp.MustCompile(`(?:已|已经).{0,6}(?:完成|修改|修复|通过|检查|核实|验证)`),
	regexp.MustCompile(`(?:结果|结论|答案)\s*[:：]`),
	// Any "…如下：" presentation intro (e.g. "答案如下：", "具体如下：")
	// is terminal, so the colon-ending branch below never misreads it
	// as a dangling promise. Note "没有做点击穿透" does NOT match the
	// 没有/未/无…发现|报错… regexp above (no such keyword within 4
	// runes of 没有), verified against trace 20261209T084535Z seq=63.
	regexp.MustCompile(`如下\s*[:：]`),
	regexp.MustCompile(`(?:返回|状态码|http status:?|status:?)\s*:?\s*(?:401|403|404|500|502|503)\b`),
	regexp.MustCompile(`\b(?:done|completed|finished|passed|failed|blocked|unable|cannot|can't|can not|not found|no errors?|no issues?)\b`),
	regexp.MustCompile(`\b(?:need|require) you to\b`),
	regexp.MustCompile(`\bplease (?:provide|send|supply)\b`),
}

// cnActionVerbPrefixes are imperative action verbs. A short reply leading
// with one of these, with no terminal semantics, is a marker-less action
// promise such as "打开目标页并抓取网络请求，重点看 vendor 的实际传值。".
var cnActionVerbPrefixes = []string{
	"打开", "抓取", "读取", "阅读", "查看", "检查", "核实", "验证", "测试", "运行", "执行", "调用", "请求", "访问",
	"搜索", "查找", "定位", "分析", "解析", "对比", "比较", "调试", "复现", "重现", "加载", "导航", "前往", "进入",
	"扫描", "检测", "确认", "跟踪", "追踪", "修改", "编辑", "创建", "删除", "写入", "下载", "上传", "启动", "重启",
	"重点看", "重点查", "看看", "查查", "试试", "跑跑",
	"看", "查", "试", "跑", "抓", "翻", "扫", "盯", "测",
}

// cnImperativeLeadIns may precede the action verb and are stripped before
// the leading-verb check ("先打开…", "重点看…", "我来检查…", "重新运行…").
var cnImperativeLeadIns = []string{
	"我这就", "我马上", "接下来", "然后", "接着", "随后", "重新", "再次", "现在", "这就", "马上", "立刻",
	"我来", "我去", "我先", "重点", "同时", "先", "并", "且", "来", "去",
}

// cnImperativeChainRegexp catches a "并<verb>" / "，重点<verb>" clause after
// a non-verb subject, requiring the verb not be in completive form
// ("并抓取网络请求" yes; narration with the completive particle after the
// verb is not a promise).
var cnImperativeChainRegexp = regexp.MustCompile(`(?:^|[，,；;：:]\s*)(?:并|且|同时|重点|先)?\s*(?:打开|抓取|读取|查看|检查|核实|验证|测试|运行|执行|调用|请求|访问|搜索|查找|定位|分析|对比|比较|加载|扫描|检测|确认|跟踪|追踪|修改|重点看|重点查)(?:一下|一遍)?\s*[^了过\s]`)

// enActionVerbs / enGerundActionVerbs match the first token exactly, so
// past-tense conclusions ("Checked…", "Found…", "Ran…") do not match.
var enActionVerbs = map[string]struct{}{
	"open": {}, "fetch": {}, "load": {}, "read": {}, "check": {}, "inspect": {}, "verify": {}, "run": {},
	"execute": {}, "call": {}, "request": {}, "search": {}, "find": {}, "test": {}, "try": {}, "look": {},
	"examine": {}, "analyze": {}, "analyse": {}, "compare": {}, "navigate": {}, "visit": {}, "capture": {},
	"investigate": {}, "scan": {}, "trace": {}, "reproduce": {}, "debug": {}, "download": {}, "upload": {},
	"start": {}, "get": {}, "grab": {}, "crawl": {}, "render": {}, "click": {},
}

var enGerundActionVerbs = map[string]struct{}{
	"opening": {}, "fetching": {}, "loading": {}, "reading": {}, "checking": {}, "inspecting": {}, "verifying": {},
	"running": {}, "testing": {}, "searching": {}, "looking": {}, "examining": {}, "analyzing": {}, "analysing": {},
	"capturing": {}, "investigating": {}, "scanning": {}, "comparing": {}, "tracing": {},
}

// maxTextOnlyContinuations resolves Config.MaxTextOnlyContinuations to the
// per-turn TOTAL continuation cap: 0 => default (12), negative => disabled
// (0), positive => explicit total cap.
func (s *Session) maxTextOnlyContinuations() int {
	_, total := s.textOnlyContinuationCaps()
	return total
}

// textOnlyContinuationCaps resolves the two text-only continuation budgets:
// the consecutive no-tool streak cap (default 2, reset by any tool_use) and
// the per-turn total safety cap (default 12). A negative
// Config.MaxTextOnlyContinuations disables the guard entirely (both 0); a
// positive value sets the total cap and narrows the consecutive cap to
// min(that value, the default consecutive cap).
func (s *Session) textOnlyContinuationCaps() (consecutive, total int) {
	if s == nil {
		return 0, 0
	}
	switch v := s.cfg.MaxTextOnlyContinuations; {
	case v < 0:
		return 0, 0
	case v == 0:
		return defaultMaxConsecutiveTextOnlyContinuations, defaultMaxTextOnlyContinuations
	default:
		consecutive = defaultMaxConsecutiveTextOnlyContinuations
		if v < consecutive {
			consecutive = v
		}
		return consecutive, v
	}
}

// isTextOnlyPendingPromise reports whether text is a short, single-paragraph
// pending-intent/commitment sentence rather than a complete conclusion.
func isTextOnlyPendingPromise(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if utf8.RuneCountInString(trimmed) > maxTextOnlyPromiseRunes {
		return false
	}
	// A multi-paragraph reply is a structured conclusion, not a bare promise.
	if paragraphs := strings.Split(trimmed, "\n\n"); len(paragraphs) > 1 {
		for _, p := range paragraphs {
			if strings.TrimSpace(p) != "" {
				return false
			}
		}
	}
	lower := strings.ToLower(trimmed)
	for _, sub := range pendingIntentSubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	for _, re := range pendingIntentRegexps {
		if re.MatchString(lower) {
			return true
		}
	}
	// Marker-less imperative promises have no pendingIntent marker (the
	// reported case: "打开目标页并抓取网络请求，重点看 vendor 的实际传值。").
	// Only treat them as dangling when they lead with an action verb AND
	// carry no conclusion/failure/user-blocker semantics; a short final
	// answer must not be re-asked. Observability: when this (or the marker
	// path) triggers, the promise itself is already in trace via
	// appendAssistantMessage and the synthetic continuation prompt lands in
	// trace via appendInternalSteeringItems/appendUserBlocks, so no new event kind
	// (which would ripple through rpc/tui translators) is needed.
	if hasTerminalIntent(lower, trimmed) {
		return false
	}
	// Colon-ending single-paragraph short text is a classic dangling
	// lead-in to an imminent tool call / pasted code ("现在开始逐文件
	// 重构：", "好的，下面改代码：", "Let me apply the edits:").
	// Already gated by hasTerminalIntent above, so "结论如下：",
	// "结果如下：", "需要你确认：", "请提供：" never reach here.
	if strings.HasSuffix(trimmed, ":") || strings.HasSuffix(trimmed, "：") {
		return true
	}
	return isImperativeActionPromise(lower)
}

func hasTerminalIntent(lower, trimmed string) bool {
	if strings.HasSuffix(trimmed, "?") || strings.HasSuffix(trimmed, "？") {
		return true
	}
	for _, sub := range terminalIntentSubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	for _, re := range terminalIntentRegexps {
		if re.MatchString(lower) {
			return true
		}
	}
	return false
}

func isImperativeActionPromise(lower string) bool {
	s := strings.TrimLeft(lower, " \t-•·>\"'「『（(")
	for {
		stripped := false
		for _, lead := range cnImperativeLeadIns {
			if strings.HasPrefix(s, lead) {
				s = s[len(lead):]
				s = strings.TrimLeft(s, " \t")
				stripped = true
				break
			}
		}
		if !stripped {
			break
		}
	}
	for _, verb := range cnActionVerbPrefixes {
		if strings.HasPrefix(s, verb) {
			rest := s[len(verb):]
			if strings.HasPrefix(rest, "了") || strings.HasPrefix(rest, "过") {
				continue
			}
			return true
		}
	}
	if cnImperativeChainRegexp.MatchString(s) {
		return true
	}
	tokens := strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == 9 || r == 10 || r == ',' || r == ':' || r == '：'
	})
	clean := func(tok string) string { return strings.Trim(tok, "\"'`.;()[]") }
	idx := 0
	for idx < len(tokens) {
		tok := clean(tokens[idx])
		if tok == "now" || tok == "then" || tok == "next" || tok == "first" || tok == "also" {
			idx++
			continue
		}
		break
	}
	if idx >= len(tokens) {
		return false
	}
	first := clean(tokens[idx])
	if _, ok := enActionVerbs[first]; ok {
		return true
	}
	if _, ok := enGerundActionVerbs[first]; ok {
		return true
	}
	rest := tokens[idx:]
	verbIdx := -1
	switch {
	case len(rest) >= 3 && clean(rest[0]) == "let" && clean(rest[1]) == "me":
		verbIdx = 2
	case len(rest) >= 2 && clean(rest[0]) == "i'll":
		verbIdx = 1
	case len(rest) >= 3 && clean(rest[0]) == "i" && clean(rest[1]) == "will":
		verbIdx = 2
	case len(rest) >= 4 && clean(rest[0]) == "i" && clean(rest[1]) == "am" && clean(rest[2]) == "going" && clean(rest[3]) == "to":
		verbIdx = 4
	case len(rest) >= 4 && clean(rest[0]) == "i'm" && clean(rest[1]) == "going" && clean(rest[2]) == "to":
		verbIdx = 3
	}
	if verbIdx >= 0 && verbIdx < len(rest) {
		_, ok := enActionVerbs[clean(rest[verbIdx])]
		return ok
	}
	return false
}

// ErrMaxStepsReached indicates a turn hit Config.MaxSteps before the model produced a final reply.
var ErrMaxStepsReached = errors.New("hyperion: max steps reached")

// TurnOutcome classifies the terminal settlement status of a RunTurn invocation.
type TurnOutcome string

const (
	TurnCompleted TurnOutcome = "completed"
	TurnFailed    TurnOutcome = "failed"
	TurnCanceled  TurnOutcome = "canceled"
)

// EventKind classifies live progress events emitted during Session.RunTurn.
type EventKind string

const (
	EventTextDelta     EventKind = "text_delta"
	EventThinkingDelta EventKind = "thinking_delta"
	EventStepStart     EventKind = "step_start"
	EventStepChunk     EventKind = "step_chunk"
	EventStepEnd       EventKind = "step_end"
	EventHostCall      EventKind = "host_call"
	EventSteering      EventKind = "steering"
	EventFollowUp      EventKind = "follow_up"
	EventCompaction    EventKind = "compaction"
	EventUsage         EventKind = "usage"
	EventTurnStart     EventKind = "turn_start"
	EventTurnEnd       EventKind = "turn_end"
	EventToolStart     EventKind = "tool_start"
	EventToolEnd       EventKind = "tool_end"
	EventModelRetry    EventKind = "model_retry"
	// EventNotice is a lightweight, non-error status line (fuse stops,
	// future notices). Consumers should render it as a muted notice row,
	// never as a user or assistant bubble. Text carries the message and
	// Code a machine-readable reason.
	EventNotice EventKind = "notice"
)

// Event delivers real-time streaming updates from Session.RunTurn to callers and registered EventSinks.
type Event struct {
	Kind       EventKind
	Turn       int
	TurnID     string
	Step       int
	Prompt     string
	Text       string
	Intent     string
	Code       string
	ScriptPath string
	Stream     string
	Result     *ExecResult
	HostCall   *HostCallRecord
	Compaction *CompactionResult
	Meter      *TurnMeter
	CallUsage  model.Usage
	TurnUsage  model.Usage
	TotalUsage model.Usage
	// PromptTokens is the bounded prompt size of the call this event reports.
	PromptTokens int64
	ToolCallID   string
	ToolName     string
	ToolInput    json.RawMessage
	ToolOutput   string
	ToolError    bool
	ModelRetry   *model.StreamRetryInfo
	DurationMS   int64
	Outcome      TurnOutcome
	StopReason   string
	Reply        string
	Error        string
}

// TurnResult summarizes one completed (or step-capped) RunTurn invocation.
type TurnResult struct {
	Turn       int
	TurnID     string
	Steps      int
	Reply      string
	StopReason string
	Outcome    TurnOutcome
	Usage      model.Usage
}

// TurnMeter is the per-turn cost and context summary emitted with EventTurnEnd.
// It exists so a caller can render how much context a turn consumed, how much of
// it came from the prompt cache, and how long it took without parsing trace.jsonl.
type TurnMeter struct {
	// ContextTokens is the prompt size of the most recent model call in this turn;
	// it is the closest single number to "how full the context is".
	ContextTokens int64       `json:"context_tokens"`
	TurnUsage     model.Usage `json:"turn_usage"`
	TotalUsage    model.Usage `json:"total_usage"`
	CacheHitRatio float64     `json:"cache_hit_ratio"`
	ElapsedMS     int64       `json:"elapsed_ms"`
	Steps         int         `json:"steps"`
	LLMCalls      int         `json:"llm_calls"`
}

// turnMeter snapshots the counters that describe a finished turn. startedAt and
// llmCallsAtStart must be captured before the turn body runs.
//
// These fields are turn-goroutine-local: the turn body writes them and this is
// called from its deferred cleanup, so no lock is needed (Stats() deliberately
// does not expose them).
func (s *Session) turnMeter(startedAt time.Time, llmCallsAtStart int, res TurnResult) *TurnMeter {
	return &TurnMeter{
		ContextTokens: s.LastPromptTokens(),
		TurnUsage:     res.Usage,
		TotalUsage:    s.TotalUsage(),
		CacheHitRatio: res.Usage.CacheHitRatio(),
		ElapsedMS:     max(int64(0), s.now().Sub(startedAt).Milliseconds()),
		Steps:         res.Steps,
		LLMCalls:      max(0, s.llmCalls-llmCallsAtStart),
	}
}

type eventSinkEntry struct {
	id uint64
	fn func(Event)
}

// AddEventSink subscribes sink to live Session events alongside per-turn onEvent callbacks.
// The returned unsubscribe function is idempotent and safe to call from any goroutine, including inside sink.
func (s *Session) AddEventSink(sink func(Event)) func() {
	if s == nil || sink == nil {
		return func() {}
	}
	s.sinkMu.Lock()
	s.nextSinkID++
	sinkID := s.nextSinkID
	s.eventSinks = append(s.eventSinks, eventSinkEntry{id: sinkID, fn: sink})
	s.sinkMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.sinkMu.Lock()
			s.eventSinks = slices.DeleteFunc(s.eventSinks, func(entry eventSinkEntry) bool {
				return entry.id == sinkID
			})
			s.sinkMu.Unlock()
		})
	}
}

func (s *Session) emitEvent(onEvent func(Event), ev Event) {
	if ev.TurnID == "" && ev.Turn > 0 {
		ev.TurnID = formatTurnID(ev.Turn)
	}
	if onEvent != nil {
		onEvent(ev)
	}
	if s == nil {
		return
	}
	s.sinkMu.RLock()
	sinks := slices.Clone(s.eventSinks)
	s.sinkMu.RUnlock()
	for _, entry := range sinks {
		entry.fn(ev)
	}
}

func formatTurnID(turn int) string {
	if turn <= 0 {
		return ""
	}
	return fmt.Sprintf("t%d", turn)
}

func classifyTurnOutcome(ctx context.Context, err error) TurnOutcome {
	if err == nil {
		return TurnCompleted
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return TurnCanceled
	}
	return TurnFailed
}

// RunTurn appends userPrompt and runs the dual-loop runtime until no tool calls,
// steering messages, or queued follow-up prompts remain.
func (s *Session) RunTurn(ctx context.Context, userPrompt string, onEvent func(Event)) (TurnResult, error) {
	return s.RunTurnWithBlocks(ctx, userPrompt, nil, onEvent)
}

// RunTurnWithBlocks appends userPrompt and extraBlocks (such as BlockImage) and runs
// the dual-loop runtime until no tool calls, steering messages, or follow-up prompts remain.
func (s *Session) RunTurnWithBlocks(ctx context.Context, userPrompt string, extraBlocks []model.Block, onEvent func(Event)) (res TurnResult, turnErr error) {
	release, err := s.beginOperation()
	if err != nil {
		return TurnResult{}, err
	}
	defer release()
	opCtx, endCancel := s.beginCancelable(ctx)
	defer endCancel()

	cleanedExtra := sanitizeExtraUserBlocks(extraBlocks)
	hasImage := hasValidImageBlock(cleanedExtra)
	if strings.TrimSpace(userPrompt) == "" && !hasImage {
		return TurnResult{}, errors.New("hyperion: user prompt is empty")
	}

	candidateTurn := s.TurnCount() + 1
	effectivePrompt := userPrompt
	if err := s.extensions.BeforeTurn(opCtx, candidateTurn, &effectivePrompt); err != nil {
		return TurnResult{}, err
	}
	if strings.TrimSpace(effectivePrompt) == "" {
		if !hasImage {
			return TurnResult{}, errors.New("hyperion: user prompt is empty")
		}
		effectivePrompt = ""
	}

	turn := s.incrementTurn()
	turnID := formatTurnID(turn)
	s.setActiveTurnID(turnID)
	// Captured before the turn body runs so the closing meter can report this
	// turn's own wall time and model-call count rather than session totals.
	turnStartedAt := s.now()
	s.metaMu.RLock()
	llmCallsAtStart := s.llmCalls
	s.metaMu.RUnlock()

	defer func() {
		if res.Turn == 0 {
			res.Turn = turn
		}
		res.TurnID = turnID
		res.Outcome = classifyTurnOutcome(opCtx, turnErr)
		s.extensions.AfterTurn(ctx, res, turnErr)
		var errText string
		if turnErr != nil {
			errText = scrub.ScrubText(turnErr.Error())
		}
		// Persist the turn summary once, after the outcome is settled, so trace, RPC and
		// TurnResult can never disagree (e.g. a preempted turn must not be logged as completed).
		_ = s.trace.RecordTurnSummary(turn, res.Steps, res.Usage, res.StopReason, string(res.Outcome), errText)
		s.emitEvent(onEvent, Event{
			Kind:       EventTurnEnd,
			Turn:       turn,
			TurnID:     turnID,
			Step:       res.Steps,
			Outcome:    res.Outcome,
			StopReason: res.StopReason,
			Reply:      res.Reply,
			Error:      errText,
			TurnUsage:  res.Usage,
			TotalUsage: s.TotalUsage(),
			Meter:      s.turnMeter(turnStartedAt, llmCallsAtStart, res),
		})
	}()

	s.emitEvent(onEvent, Event{
		Kind:   EventTurnStart,
		Turn:   turn,
		TurnID: turnID,
		Prompt: effectivePrompt,
	})

	wireContent := effectivePrompt
	// Inject workspace metadata only once before any conversation or compaction baseline exists
	// so retain-none compaction never re-injects <session_env> onto later turns.
	if s.shouldInjectSessionEnv() {
		if effectivePrompt != "" {
			wireContent = s.EffectiveSessionEnv() + "\n\n" + effectivePrompt
		} else {
			wireContent = s.EffectiveSessionEnv()
		}
	}

	rollbackCheckpoint := s.messageCheckpointSeq()
	s.appendUserBlocks(turn, effectivePrompt, wireContent, cleanedExtra)

	var turnUsage model.Usage
	turnSteps := 0

	for {
		reply, stopReason, innerErr := s.runInnerLoop(opCtx, turn, &turnSteps, &turnUsage, rollbackCheckpoint, onEvent)
		if innerErr != nil {
			outcome := classifyTurnOutcome(opCtx, innerErr)
			return TurnResult{
				Turn:       turn,
				TurnID:     turnID,
				Steps:      turnSteps,
				StopReason: stopReason,
				Outcome:    outcome,
				Usage:      turnUsage,
			}, innerErr
		}

		nextItem, ok := s.queue.dequeueFollowUpItem()
		if !ok {
			return TurnResult{
				Turn:       turn,
				TurnID:     turnID,
				Steps:      turnSteps,
				Reply:      reply,
				StopReason: stopReason,
				Outcome:    TurnCompleted,
				Usage:      turnUsage,
			}, nil
		}

		s.emitEvent(onEvent, Event{
			Kind:   EventFollowUp,
			Turn:   turn,
			TurnID: turnID,
			Text:   nextItem.text,
		})
		rollbackCheckpoint = s.messageCheckpointSeq()
		s.appendUserBlocks(turn, nextItem.text, nextItem.text, nextItem.blocks)
	}
}

func (s *Session) runInnerLoop(
	ctx context.Context,
	turn int,
	turnSteps *int,
	turnUsage *model.Usage,
	rollbackCheckpoint int,
	onEvent func(Event),
) (string, string, error) {
	consecutiveTextOnlyContinuations := 0
	totalTextOnlyContinuations := 0
	maxConsecutiveTextOnly, maxTotalTextOnly := s.textOnlyContinuationCaps()
	for i := 0; i < s.cfg.MaxSteps; i++ {
		resp, err := s.streamStep(ctx, turn, onEvent)
		if err != nil {
			// Roll back unanswered user/steering/followUp entries in memory so consecutive user prompts
			// never dangle on retry, while preserving trace.jsonl entries on disk for diagnostics.
			s.rollbackMessages(rollbackCheckpoint)
			return "", "", err
		}
		rollbackCheckpoint = -1

		turnUsage.Add(resp.Usage)
		cumulativeUsage := s.addTotalUsage(resp.Usage)
		s.emitEvent(onEvent, Event{
			Kind:         EventUsage,
			Turn:         turn,
			TurnID:       formatTurnID(turn),
			CallUsage:    resp.Usage,
			TurnUsage:    *turnUsage,
			TotalUsage:   cumulativeUsage,
			PromptTokens: s.LastPromptTokens(),
		})

		s.appendAssistantMessage(turn, resp.Message)

		calls := extractToolCalls(resp.Message)
		if len(calls) == 0 {
			if steering := s.queue.drainSteeringItems(); len(steering) > 0 {
				rollbackCheckpoint = s.messageCheckpointSeq()
				s.appendSteeringItems(turn, steering, onEvent)
				continue
			}
			// Text-only continuation guard: after tool execution, a short
			// progress/commitment sentence with no tool call would otherwise
			// end the turn with work merely announced. Nudge the model to
			// actually call its tool (or conclude) and continue the loop.
			// Two budgets apply: at most maxConsecutiveTextOnly back-to-back
			// nudges with no intervening tool_use (reset below on any tool
			// batch), and at most maxTotalTextOnly nudges in this inner-loop
			// invocation as a safety fuse. Pure conversation in a session that
			// has never executed a tool (turnSteps == 0 and no cumulative
			// steps) never triggers this, but a fresh turn of a long task
			// after a user interjection ("继续" / "你是不是又停下来了")
			// does: prior turns already executed tools, so a promise-only
			// first reply of the new turn is still a dangling announcement.
			// Genuine final answers never trigger this.
			if turnSteps != nil && (*turnSteps > 0 || s.StepCount() > 0) && maxTotalTextOnly > 0 && isTextOnlyPendingPromise(extractText(resp.Message)) {
				if consecutiveTextOnlyContinuations < maxConsecutiveTextOnly && totalTextOnlyContinuations < maxTotalTextOnly {
					consecutiveTextOnlyContinuations++
					totalTextOnlyContinuations++
					rollbackCheckpoint = s.messageCheckpointSeq()
					s.appendInternalSteeringItems(turn, []queuedInput{{text: textOnlyContinuationPrompt}})
					continue
				}
				// Fuse spent: the turn ends on this dangling promise. Emit a
				// lightweight notice (and persist it for history replay) so
				// the stop does not look like a silent stall.
				code, noticeText := textOnlyCapNotice(consecutiveTextOnlyContinuations, totalTextOnlyContinuations, maxConsecutiveTextOnly, maxTotalTextOnly)
				_ = s.trace.RecordNotice(NoticeRecord{Turn: turn, Code: code, Text: noticeText})
				s.emitEvent(onEvent, Event{
					Kind: EventNotice,
					Turn: turn,
					Text: noticeText,
					Code: code,
				})
			}
			return extractText(resp.Message), resp.StopReason, nil
		}

		var (
			results []model.Block
			execErr error
		)
		if isTruncatedStopReason(resp.StopReason) {
			// Never execute potentially truncated tool arguments when output hit max_tokens/length.
			results = truncatedToolCallResults(calls)
		} else {
			results, execErr = s.executeToolBatch(ctx, turn, calls, turnSteps, onEvent)
		}

		// Forward-complete 1:1 tool_results even on cancellation so assistant(N tool_calls) <-> user(N tool_results)
		// pairing stays valid for subsequent turns in the same session.
		s.appendToolResults(turn, results)
		// Any executed tool_use resets the consecutive text-only continuation
		// counter: the model made progress, so a later dangling promise gets a
		// fresh consecutive budget. The per-turn total counter is NOT reset;
		// it remains the safety fuse against an unbounded tool/promise loop.
		consecutiveTextOnlyContinuations = 0
		if execErr != nil {
			return "", "", execErr
		}

		if steering := s.queue.drainSteeringItems(); len(steering) > 0 {
			rollbackCheckpoint = s.messageCheckpointSeq()
			s.appendSteeringItems(turn, steering, onEvent)
		}
	}

	if !s.cfg.SynthesizeOnMaxSteps {
		return "", "max_steps", ErrMaxStepsReached
	}
	return s.runMaxStepsSynthesis(ctx, turn, turnUsage, onEvent)
}

func (s *Session) runMaxStepsSynthesis(
	ctx context.Context,
	turn int,
	turnUsage *model.Usage,
	onEvent func(Event),
) (string, string, error) {
	resp, err := s.streamSynthesisStep(ctx, turn, onEvent)
	if err != nil {
		return "", "", err
	}
	turnUsage.Add(resp.Usage)
	cumulativeUsage := s.addTotalUsage(resp.Usage)
	s.emitEvent(onEvent, Event{
		Kind:         EventUsage,
		Turn:         turn,
		TurnID:       formatTurnID(turn),
		CallUsage:    resp.Usage,
		TurnUsage:    *turnUsage,
		TotalUsage:   cumulativeUsage,
		PromptTokens: s.LastPromptTokens(),
	})
	synthMsg := sanitizeSynthesisMessage(resp.Message)
	stopReason := maxStepsSynthesisStop
	if strings.TrimSpace(extractText(synthMsg)) == "" {
		// The synthesis step produced only tool calls (or blank text); fall back to a deterministic
		// reply so history never carries an empty assistant text block that providers reject.
		synthMsg = withSynthesisFallback(synthMsg)
		stopReason = maxStepsSynthesisEmptyStop
	}
	s.appendAssistantMessage(turn, synthMsg)
	return extractText(synthMsg), stopReason, nil
}

// withSynthesisFallback drops blank text blocks and appends the deterministic fallback reply.
func withSynthesisFallback(msg model.Message) model.Message {
	kept := make([]model.Block, 0, len(msg.Blocks)+1)
	for _, blk := range msg.Blocks {
		if blk.Kind == model.BlockText && strings.TrimSpace(blk.Text) == "" {
			continue
		}
		kept = append(kept, blk)
	}
	kept = append(kept, model.Block{Kind: model.BlockText, Text: maxStepsSynthesisFallback})
	return model.Message{Role: model.RoleAssistant, Blocks: kept}
}

func sanitizeSynthesisMessage(msg model.Message) model.Message {
	kept := make([]model.Block, 0, len(msg.Blocks))
	for _, blk := range msg.Blocks {
		if blk.Kind != model.BlockToolCall {
			kept = append(kept, blk)
		}
	}
	if len(kept) == 0 {
		kept = []model.Block{{Kind: model.BlockText, Text: ""}}
	}
	return model.Message{Role: model.RoleAssistant, Blocks: kept}
}

func (s *Session) streamStep(ctx context.Context, turn int, onEvent func(Event)) (model.Response, error) {
	return s.streamStepWith(ctx, turn, s.activeTools(), "", onEvent)
}

func (s *Session) streamSynthesisStep(ctx context.Context, turn int, onEvent func(Event)) (model.Response, error) {
	// Keep the same tools[] as a normal step to avoid busting the cache prefix.
	// The synthesis prompt already instructs the model not to call any tools;
	// sanitizeSynthesisMessage strips any stray tool_call blocks from the reply.
	return s.streamStepWith(ctx, turn, s.activeTools(), maxStepsSynthesisPrompt, onEvent)
}

func (s *Session) streamStepWith(
	ctx context.Context,
	turn int,
	tools []model.ToolDef,
	transientPrompt string,
	onEvent func(Event),
) (model.Response, error) {
	client, modelName, reasoningEffort := s.activeModelConfig()
	msgs := s.snapshotMessages()
	if transientPrompt != "" {
		msgs = append(msgs, SequencedMessage{
			Seq: s.peekNextSeq(msgs),
			Msg: model.Message{
				Role:   model.RoleUser,
				Blocks: []model.Block{{Kind: model.BlockText, Text: transientPrompt}},
			},
		})
	}
	call := OutboundCall{
		Turn:            turn,
		Model:           modelName,
		System:          s.systemPrompt,
		Tools:           tools,
		Messages:        msgs,
		LastInputTokens: s.LastPromptTokens(),
		LastResponseAt:  s.lastResponseAt,
		OnCompacted: func(res CompactionResult) {
			s.setLastPromptTokens(0)
			resCopy := res
			s.emitEvent(onEvent, Event{
				Kind:       EventCompaction,
				Turn:       turn,
				Compaction: &resCopy,
			})
		},
	}
	if err := s.extensions.BeforeModelCall(ctx, &call); err != nil {
		return model.Response{}, err
	}
	if s.contextMgr != nil {
		s.recordBaselineState(s.contextMgr.HasBaseline())
	}

	s.llmCalls++
	callSeq := s.llmCalls
	req := model.Request{
		SessionID:       s.cfg.SessionID,
		Model:           call.Model,
		System:          call.System,
		Messages:        call.WireMessages(),
		Tools:           tools,
		MaxTokens:       s.cfg.MaxTokens,
		ReasoningEffort: reasoningEffort,
	}
	startedAt := s.now()
	resp, err := client.Stream(ctx, req, func(ev model.StreamEvent) {
		switch ev.Kind {
		case model.StreamTextDelta:
			if ev.Text != "" {
				s.emitEvent(onEvent, Event{
					Kind: EventTextDelta,
					Turn: turn,
					Text: ev.Text,
				})
			}
		case model.StreamThinkingDelta:
			if ev.Text != "" {
				s.emitEvent(onEvent, Event{
					Kind: EventThinkingDelta,
					Turn: turn,
					Text: ev.Text,
				})
			}
		case model.StreamRetry:
			if ev.Retry != nil {
				retry := *ev.Retry
				s.emitEvent(onEvent, Event{
					Kind:       EventModelRetry,
					Turn:       turn,
					TurnID:     formatTurnID(turn),
					ModelRetry: &retry,
				})
			}
		}
	})
	completedAt := s.now()
	snap := LLMCallSnapshot{
		CallSeq:         callSeq,
		Turn:            turn,
		Step:            s.StepCount(),
		DurationMS:      completedAt.Sub(startedAt).Milliseconds(),
		Model:           req.Model,
		ReasoningEffort: req.ReasoningEffort,
		Request:         req,
		StopReason:      resp.StopReason,
		Usage:           resp.Usage,
		CacheHitRatio:   resp.Usage.CacheHitRatio(),
	}
	if err != nil {
		snap.Error = err.Error()
	}
	_ = s.trace.RecordLLMCall(snap)
	if err == nil {
		s.lastResponseAt = completedAt
		_ = s.extensions.AfterModelCall(ctx, resp, completedAt)
		// The context manager bounds provider reports against the request we sent,
		// so read occupancy back from it when it is present.
		promptTokens := resp.Usage.PromptTokens()
		if s.contextMgr != nil {
			promptTokens = s.contextMgr.LastPromptTokens()
		}
		s.setLastPromptTokens(promptTokens)
	}
	return resp, err
}

func (s *Session) shouldInjectSessionEnv() bool {
	s.metaMu.RLock()
	emptyHistory := len(s.messages) == 0 && !s.hasBaseline
	s.metaMu.RUnlock()
	if !emptyHistory {
		return false
	}
	return s.contextMgr == nil || !s.contextMgr.HasBaseline()
}

// messageCheckpointSeq returns the seq watermark of the last transcript entry
// (0 when the transcript is empty). Rollback discards entries with Seq > watermark,
// decoupling rollback from slice length so it stays correct across compaction
// (which no longer physically trims the append-only transcript).
func (s *Session) messageCheckpointSeq() int {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	if len(s.messages) == 0 {
		return 0
	}
	return s.messages[len(s.messages)-1].Seq
}

func (s *Session) snapshotMessages() []SequencedMessage {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	return CloneSequencedMessages(s.messages)
}

func (s *Session) peekNextSeq(msgs []SequencedMessage) int {
	s.metaMu.RLock()
	seq := s.lastMsgSeq
	s.metaMu.RUnlock()
	if n := len(msgs); n > 0 {
		seq = max(seq, msgs[n-1].Seq)
	}
	return seq + 1
}

// snapshotArchivedMessages returns the already-folded prefix of the append-only
// transcript (Seq <= coveredThroughSeq). With the transcript retained in
// s.messages there is no separate FIFO archive to maintain: the folded history
// is derived directly from s.messages.
func (s *Session) snapshotArchivedMessages() []SequencedMessage {
	var covered int
	if s.contextMgr != nil {
		covered = s.contextMgr.CoveredThroughSeq()
	}
	if covered <= 0 {
		return nil
	}
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	var out []SequencedMessage
	for _, e := range s.messages {
		if e.Seq > 0 && e.Seq <= covered {
			out = append(out, SequencedMessage{Seq: e.Seq, Msg: cloneMessage(e.Msg)})
		}
	}
	return out
}

func (s *Session) rollbackMessages(checkpointSeq int) {
	if checkpointSeq < 0 {
		return
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	cut := len(s.messages)
	for i, e := range s.messages {
		if e.Seq > checkpointSeq {
			cut = i
			break
		}
	}
	if cut < len(s.messages) {
		clear(s.messages[cut:])
		s.messages = s.messages[:cut]
	}
}

func (s *Session) appendUserBlocks(turn int, rawText, wireText string, extraBlocks []model.Block) {
	cleanedExtra := sanitizeExtraUserBlocks(extraBlocks)
	_ = s.trace.RecordUserMessageWithBlocks(turn, rawText, wireText, cleanedExtra)
	traceSeq := s.trace.LastSeq()
	blocks := buildUserMessageBlocks(wireText, cleanedExtra)
	s.metaMu.Lock()
	seq := s.nextSeqLocked(traceSeq)
	s.messages = append(s.messages, SequencedMessage{
		Seq: seq,
		Msg: model.Message{
			Role:   model.RoleUser,
			Blocks: blocks,
		},
	})
	s.metaMu.Unlock()
}

func buildUserMessageBlocks(wireText string, extraBlocks []model.Block) []model.Block {
	blocks := make([]model.Block, 0, 1+len(extraBlocks))
	if wireText != "" || len(extraBlocks) == 0 {
		blocks = append(blocks, model.Block{Kind: model.BlockText, Text: wireText})
	}
	for _, blk := range extraBlocks {
		blocks = append(blocks, cloneBlock(blk))
	}
	return blocks
}

func isValidImageBlock(b model.Block) bool {
	return b.Kind == model.BlockImage && strings.TrimSpace(b.MediaType) != "" && strings.TrimSpace(b.Data) != ""
}

func hasValidImageBlock(blocks []model.Block) bool {
	return slices.ContainsFunc(blocks, isValidImageBlock)
}

func sanitizeExtraUserBlocks(blocks []model.Block) []model.Block {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]model.Block, 0, len(blocks))
	for _, blk := range blocks {
		if blk.Kind == model.BlockImage {
			if !isValidImageBlock(blk) {
				continue
			}
			blk.MediaType = strings.TrimSpace(blk.MediaType)
			blk.Data = strings.TrimSpace(blk.Data)
			out = append(out, cloneBlock(blk))
			continue
		}
		if (blk.Kind == model.BlockText || blk.Kind == "") && blk.Text == "" {
			continue
		}
		out = append(out, cloneBlock(blk))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *Session) appendAssistantMessage(turn int, msg model.Message) {
	_ = s.trace.RecordAssistantMessage(turn, msg)
	traceSeq := s.trace.LastSeq()
	cloned := cloneMessage(msg)
	s.metaMu.Lock()
	seq := s.nextSeqLocked(traceSeq)
	s.messages = append(s.messages, SequencedMessage{
		Seq: seq,
		Msg: cloned,
	})
	s.metaMu.Unlock()
}

func (s *Session) appendToolResults(turn int, results []model.Block) {
	_ = s.trace.RecordToolResults(turn, results)
	traceSeq := s.trace.LastSeq()
	cloned := cloneMessage(model.Message{Role: model.RoleUser, Blocks: results})
	s.metaMu.Lock()
	seq := s.nextSeqLocked(traceSeq)
	s.messages = append(s.messages, SequencedMessage{
		Seq: seq,
		Msg: cloned,
	})
	s.metaMu.Unlock()
}

func (s *Session) appendSteeringItems(turn int, items []queuedInput, onEvent func(Event)) {
	for _, item := range items {
		s.emitEvent(onEvent, Event{
			Kind: EventSteering,
			Turn: turn,
			Text: item.text,
		})
		s.appendUserBlocks(turn, item.text, item.text, item.blocks)
	}
}

// appendInternalSteeringItems injects harness-internal steering items (the
// text-only continuation prompt) into the model context and trace ONLY.
// Unlike appendSteeringItems it deliberately emits NO user-facing
// EventSteering on onEvent: rpc/sdk consumers translate that event into a
// user bubble (Ion renders it blue), and a synthetic system nudge must never
// masquerade as something the user said. Persistence is unchanged:
// appendUserBlocks still records the trace user_message and appends the
// in-memory message, and callers set rollbackCheckpoint before calling (via
// messageCheckpointSeq) so an error rollback truncates exactly these entries
// from memory while the trace record stays for diagnostics.
func (s *Session) appendInternalSteeringItems(turn int, items []queuedInput) {
	for _, item := range items {
		s.appendUserBlocks(turn, item.text, item.text, item.blocks)
	}
}

func extractText(msg model.Message) string {
	var b strings.Builder
	for _, blk := range msg.Blocks {
		if blk.Kind == model.BlockText {
			b.WriteString(blk.Text)
		}
	}
	return b.String()
}
