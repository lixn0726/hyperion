package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"hyperion/tui/internal/termui"
)

const (
	spinnerInterval     = 80 * time.Millisecond
	renderThrottleDelay = 16 * time.Millisecond
	ctrlCExitWindow     = 500 * time.Millisecond
	ctrlCHintDuration   = 550 * time.Millisecond
)

// eventQueue is a mutex-backed unbounded FIFO queue so Backend.Subscribe never blocks or drops events.
type eventQueue struct {
	mu     sync.Mutex
	items  []Event
	notify chan struct{}
}

func newEventQueue() *eventQueue {
	return &eventQueue{
		notify: make(chan struct{}, 1),
	}
}

func (q *eventQueue) Push(ev Event) {
	q.mu.Lock()
	q.items = append(q.items, ev)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *eventQueue) Drain() []Event {
	q.mu.Lock()
	if len(q.items) == 0 {
		q.mu.Unlock()
		return nil
	}
	out := q.items
	q.items = nil
	q.mu.Unlock()
	return out
}

// app owns all mutable UI state on a single goroutine to guarantee zero data races.
type app struct {
	loopCtx  context.Context
	backend  Backend
	term     termui.Terminal
	renderer *termui.MainScreenRenderer
	theme    termui.Theme
	version  string

	commands    []CommandSpec
	state       SessionState
	diagnostics []Diagnostic
	transcript  *Transcript
	editor      *Editor
	selector    *InlineSelector
	approval    *ApprovalPrompt
	approvalQ   []PendingApproval

	showThinking bool
	expandTools  bool

	compacting    bool
	compactCancel context.CancelFunc
	spinnerIdx    int

	lastCtrlC time.Time
	ctrlCHint string
	hintTimer *time.Timer

	lastRender  time.Time
	renderDirty bool
	renderTimer *time.Timer

	actionCh      chan func()
	quitRequested bool
	now           func() time.Time
}

// Run launches the interactive Pi-style TUI until the user exits or ctx is canceled.
func Run(ctx context.Context, backend Backend, opts Options) error {
	if backend == nil {
		return errors.New("tui: backend is nil")
	}

	term := opts.Terminal
	ownsSignals := false
	if term == nil {
		in := opts.In
		if in == nil {
			in = os.Stdin
		}
		out := opts.Out
		if out == nil {
			out = os.Stdout
		}
		var err error
		term, err = termui.NewOSTerminal(in, out)
		if err != nil {
			return fmt.Errorf("tui: initialize terminal: %w", err)
		}
		ownsSignals = true
	}

	if err := term.EnterRaw(); err != nil {
		return fmt.Errorf("tui: enter raw mode: %w", err)
	}

	renderer := termui.NewMainScreenRenderer(term)
	cmds := builtinCommands()
	version := opts.Version
	if version == "" {
		version = "0.1"
	}

	baseCtx := ctx
	var stopSignals context.CancelFunc
	if ownsSignals {
		baseCtx, stopSignals = signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGHUP)
		defer stopSignals()
	}
	loopCtx, cancelLoop := context.WithCancel(baseCtx)
	defer cancelLoop()

	a := &app{
		loopCtx:      loopCtx,
		backend:      backend,
		term:         term,
		renderer:     renderer,
		theme:        termui.DetectTheme(),
		version:      version,
		commands:     cmds,
		transcript:   NewTranscript(),
		editor:       NewEditor(cmds),
		showThinking: true,
		expandTools:  false,
		actionCh:     make(chan func(), 32),
		now:          time.Now,
	}

	// Always restore terminal and release any waiting approvals, even on panic.
	defer func() {
		if a.compactCancel != nil {
			a.compactCancel()
		}
		a.denyAllApprovals("tui exited")
		_ = renderer.Finish()
		_ = term.Restore()
	}()

	// Initial hydration before starting subscriptions/render.
	a.state = backend.State()
	a.diagnostics = backend.Diagnostics()
	a.transcript.Hydrate(backend.History())

	evQueue := newEventQueue()
	unsub := backend.Subscribe(evQueue.Push)
	if unsub != nil {
		defer unsub()
	}

	keyCh, inputErrCh := termui.StartInputReader(loopCtx, term)
	resizeCh := term.ResizeCh()
	approvalCh := backend.ApprovalRequests()

	spinnerTicker := time.NewTicker(spinnerInterval)
	defer spinnerTicker.Stop()

	a.renderTimer = time.NewTimer(time.Hour)
	stopTimer(a.renderTimer)
	defer stopTimer(a.renderTimer)

	a.hintTimer = time.NewTimer(time.Hour)
	stopTimer(a.hintTimer)
	defer stopTimer(a.hintTimer)

	a.renderNow()

	for !a.quitRequested {
		var spinC <-chan time.Time
		if a.isSpinnerActive() {
			spinC = spinnerTicker.C
		}

		select {
		case <-loopCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil

		case ev, ok := <-keyCh:
			if !ok {
				return nil
			}
			a.handleKey(ev)
			if !a.quitRequested {
				a.renderNow()
			}

		case err, ok := <-inputErrCh:
			if !ok || err == nil || errors.Is(err, io.EOF) || loopCtx.Err() != nil {
				return nil
			}
			return err

		case <-evQueue.notify:
			events := evQueue.Drain()
			immediate := false
			for _, ev := range events {
				if a.handleBackendEvent(ev) {
					immediate = true
				}
			}
			if immediate {
				a.renderNow()
			} else {
				a.scheduleRender()
			}

		case pending, ok := <-approvalCh:
			if !ok {
				approvalCh = nil
				continue
			}
			a.enqueueApproval(pending)
			a.renderNow()

		case _, ok := <-resizeCh:
			if !ok {
				resizeCh = nil
				continue
			}
			a.renderer.ForceFullRedraw()
			a.renderNow()

		case fn := <-a.actionCh:
			if fn != nil {
				fn()
			}
			if !a.quitRequested {
				a.renderNow()
			}

		case <-spinC:
			a.spinnerIdx = (a.spinnerIdx + 1) % len(spinnerFrames)
			a.renderNow()

		case <-a.renderTimer.C:
			if a.renderDirty {
				a.renderNow()
			}

		case <-a.hintTimer.C:
			if a.ctrlCHint != "" {
				a.ctrlCHint = ""
				a.renderNow()
			}
		}
	}

	return nil
}

func (a *app) postAction(fn func()) {
	select {
	case a.actionCh <- fn:
	case <-a.loopCtx.Done():
	}
}

func (a *app) isBusy() bool {
	return a.state.Busy
}

func (a *app) isSpinnerActive() bool {
	return (a.state.Busy || a.compacting) && a.approval == nil && a.selector == nil
}

func (a *app) refreshState() {
	prev := a.state
	fresh := a.backend.State()
	if fresh.SessionID == prev.SessionID {
		if fresh.TotalUsage.InputTokens < prev.TotalUsage.InputTokens {
			fresh.TotalUsage.InputTokens = prev.TotalUsage.InputTokens
		}
		if fresh.TotalUsage.OutputTokens < prev.TotalUsage.OutputTokens {
			fresh.TotalUsage.OutputTokens = prev.TotalUsage.OutputTokens
		}
		if fresh.TotalUsage.CacheReadTokens < prev.TotalUsage.CacheReadTokens {
			fresh.TotalUsage.CacheReadTokens = prev.TotalUsage.CacheReadTokens
		}
		if fresh.TotalUsage.PromptTokens == 0 && prev.TotalUsage.PromptTokens > 0 {
			fresh.TotalUsage.PromptTokens = prev.TotalUsage.PromptTokens
		}
	}
	a.state = fresh
}

func (a *app) reloadSessionView() {
	a.selector = nil
	a.state = a.backend.State()
	a.transcript.Hydrate(a.backend.History())
	_ = a.renderer.ClearAndReset()
}

func (a *app) enqueueApproval(p PendingApproval) {
	if a.approval == nil {
		a.approval = NewApprovalPrompt(p)
		return
	}
	a.approvalQ = append(a.approvalQ, p)
}

func (a *app) advanceApproval() {
	a.approval = nil
	if len(a.approvalQ) > 0 {
		next := a.approvalQ[0]
		a.approvalQ = a.approvalQ[1:]
		a.approval = NewApprovalPrompt(next)
	}
}

func (a *app) denyAllApprovals(reason string) {
	if a.approval != nil {
		a.approval.Deny(reason)
		a.approval = nil
	}
	for _, p := range a.approvalQ {
		if p.Respond != nil {
			p.Respond(ApprovalDecision{Allowed: false, Reason: reason})
		}
	}
	a.approvalQ = nil
}

// handleBackendEvent applies one backend event and returns true if an immediate frame render is preferred.
func (a *app) handleBackendEvent(ev Event) bool {
	switch ev.Kind {
	case EventSessionChange:
		fresh := a.backend.State()
		// Skip redundant reload/clear when cmdNew/cmdResume already reloaded this session ID.
		if fresh.SessionID != "" && fresh.SessionID == a.state.SessionID {
			a.state = fresh
			return true
		}
		a.reloadSessionView()
		return true

	case EventUsage:
		fresh := a.backend.State()
		a.applyUsageUpdate(fresh, ev)
		return false

	case EventTurnStart:
		a.refreshState()
		a.state.Busy = true
		a.transcript.ApplyEvent(ev)
		return true

	case EventTurnEnd:
		a.transcript.ApplyEvent(ev)
		a.refreshState()
		if ev.TotalUsage != nil || ev.Usage != nil {
			a.applyUsageUpdate(a.state, ev)
		}
		a.state.Busy = false
		return true

	case EventSteering, EventFollowUp:
		a.transcript.ApplyEvent(ev)
		a.refreshState()
		return true

	case EventToolStart, EventToolEnd, EventStepStart, EventStepEnd, EventCompaction, EventNotice:
		a.transcript.ApplyEvent(ev)
		return true

	default:
		// EventTextDelta, EventThinkingDelta, EventStepChunk, EventHostCall
		a.transcript.ApplyEvent(ev)
		return false
	}
}

func (a *app) applyUsageUpdate(fresh SessionState, ev Event) {
	prev := a.state.TotalUsage
	a.state = fresh
	if ev.TotalUsage != nil {
		u := *ev.TotalUsage
		if u.PromptTokens == 0 && fresh.TotalUsage.PromptTokens > 0 {
			u.PromptTokens = fresh.TotalUsage.PromptTokens
		}
		a.state.TotalUsage = u
		return
	}
	if ev.Usage != nil {
		// Prefer backend's own updated TotalUsage if it advanced; otherwise accumulate delta.
		if fresh.TotalUsage.InputTokens > prev.InputTokens ||
			fresh.TotalUsage.OutputTokens > prev.OutputTokens ||
			(fresh.TotalUsage.PromptTokens > 0 && fresh.TotalUsage.PromptTokens != prev.PromptTokens) {
			a.state.TotalUsage = fresh.TotalUsage
			return
		}
		a.state.TotalUsage = Usage{
			InputTokens:     prev.InputTokens + ev.Usage.InputTokens,
			OutputTokens:    prev.OutputTokens + ev.Usage.OutputTokens,
			CacheReadTokens: prev.CacheReadTokens + ev.Usage.CacheReadTokens,
			PromptTokens:    prev.PromptTokens,
		}
		if ev.Usage.PromptTokens > 0 {
			a.state.TotalUsage.PromptTokens = ev.Usage.PromptTokens
		}
	}
}

func (a *app) handleKey(ev termui.KeyEvent) {
	// 1. Approval prompt takes top priority when active.
	if a.approval != nil {
		if a.approval.HandleKey(ev) {
			a.advanceApproval()
		}
		return
	}

	// Global view toggles work even while selector is open (except Ctrl+O/Ctrl+T don't conflict with typing).
	if ev.Kind == termui.KeyRune && ev.Mod.Ctrl && !ev.Mod.Alt {
		switch unicode.ToLower(ev.Rune) {
		case 'o':
			a.expandTools = !a.expandTools
			return
		case 't':
			a.showThinking = !a.showThinking
			return
		}
	}

	// 2. Inline selector takes next priority.
	if a.selector != nil {
		a.selector.HandleKey(ev)
		return
	}

	// Reset double-Ctrl+C state on any key other than Ctrl+C.
	isCtrlC := ev.Kind == termui.KeyRune && ev.Mod.Ctrl && !ev.Mod.Alt && unicode.ToLower(ev.Rune) == 'c'
	if !isCtrlC {
		a.clearCtrlCState()
	}

	cols, _ := a.termSize()

	switch ev.Kind {
	case termui.KeyEscape:
		a.handleEscape()

	case termui.KeyEnter:
		a.handleEnter(ev.Mod)

	case termui.KeyTab:
		if ev.Mod.Shift {
			a.cycleThinking()
		} else if a.editor.AutocompleteOpen() {
			a.editor.AcceptAutocomplete(false)
		} else {
			a.editor.InsertText("    ")
		}

	case termui.KeyUp:
		if ev.Mod.Alt {
			a.dequeueToEditor()
		} else {
			a.editor.MoveUp(cols)
		}

	case termui.KeyDown:
		a.editor.MoveDown(cols)

	case termui.KeyLeft:
		if ev.Mod.Alt {
			a.editor.MoveWordLeft()
		} else {
			a.editor.MoveLeft()
		}

	case termui.KeyRight:
		if ev.Mod.Alt {
			a.editor.MoveWordRight()
		} else {
			a.editor.MoveRight()
		}

	case termui.KeyHome:
		a.editor.MoveLineStart()

	case termui.KeyEnd:
		a.editor.MoveLineEnd()

	case termui.KeyBackspace:
		if ev.Mod.Alt {
			a.editor.KillWordBack()
		} else {
			a.editor.Backspace()
		}

	case termui.KeyDelete:
		a.editor.DeleteForward()

	case termui.KeyPaste:
		a.editor.InsertText(ev.Text)

	case termui.KeyRune:
		a.handleRuneKey(ev)
	}
}

func (a *app) handleRuneKey(ev termui.KeyEvent) {
	if ev.Mod.Ctrl {
		r := unicode.ToLower(ev.Rune)
		switch r {
		case 'c':
			a.handleCtrlC()
		case 'd':
			if a.editor.Empty() {
				a.quitRequested = true
			} else {
				a.editor.DeleteForward()
			}
		case 'j':
			// Ctrl+J is the universal newline fallback on all macOS terminals.
			a.editor.InsertNewline()
		case 'a':
			a.editor.MoveLineStart()
		case 'e':
			a.editor.MoveLineEnd()
		case 'w':
			a.editor.KillWordBack()
		case 'u':
			a.editor.KillToLineStart()
		case 'k':
			a.editor.KillToLineEnd()
		case 'l':
			a.cmdModel("")
		case 'p':
			if ev.Mod.Shift || unicode.IsUpper(ev.Rune) {
				a.cycleModel(-1)
			} else {
				a.cycleModel(1)
			}
		}
		return
	}
	if ev.Mod.Alt {
		// Support Alt+B / Alt+F fallback if parser emits runes directly.
		switch unicode.ToLower(ev.Rune) {
		case 'b':
			a.editor.MoveWordLeft()
		case 'f':
			a.editor.MoveWordRight()
		}
		return
	}
	a.editor.InsertRune(ev.Rune)
}

func (a *app) handleEscape() {
	if a.editor.DismissAutocomplete() {
		return
	}
	if a.compacting && a.compactCancel != nil {
		a.compactCancel()
		return
	}
	if a.isBusy() {
		a.backend.Abort()
		steering, followUp := a.backend.ClearQueue()
		a.editor.RestoreQueued(steering, followUp)
		a.refreshState()
	}
}

func (a *app) handleCtrlC() {
	if a.editor.DismissAutocomplete() {
		return
	}
	now := a.now()
	if !a.editor.Empty() {
		a.editor.Clear()
		a.lastCtrlC = now
		a.setCtrlCHint("Press Ctrl+C again to exit")
		return
	}
	if !a.lastCtrlC.IsZero() && now.Sub(a.lastCtrlC) <= ctrlCExitWindow {
		a.quitRequested = true
		return
	}
	a.lastCtrlC = now
	a.setCtrlCHint("Press Ctrl+C again to exit")
}

func (a *app) setCtrlCHint(msg string) {
	a.ctrlCHint = msg
	resetTimer(a.hintTimer, ctrlCHintDuration)
}

func (a *app) clearCtrlCState() {
	a.lastCtrlC = time.Time{}
	if a.ctrlCHint != "" {
		a.ctrlCHint = ""
		stopTimer(a.hintTimer)
	}
}

func (a *app) handleEnter(mod termui.Modifiers) {
	if mod.Shift {
		a.editor.InsertNewline()
		return
	}

	// If slash-command autocomplete is showing a partial prefix, accept it first.
	if !mod.Alt && a.editor.AutocompleteOpen() {
		if a.editor.AcceptAutocomplete(true) {
			return
		}
	}

	raw := a.editor.Text()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return
	}

	// Handle slash commands locally.
	if cmd, args, ok := parseSlashCommand(trimmed); ok {
		a.editor.PushHistory(trimmed)
		a.editor.Clear()
		a.executeSlashCommand(cmd, args)
		return
	}

	mode := SubmitSteer
	if mod.Alt {
		mode = SubmitFollowUp
	}

	a.editor.PushHistory(trimmed)
	a.editor.Clear()
	a.submitPrompt(trimmed, trimmed, mode)
}

func (a *app) submitPrompt(promptText, displayText string, mode SubmitMode) {
	res, err := a.backend.Submit(a.loopCtx, promptText, mode)
	if err != nil {
		a.transcript.AppendNotice("error", fmt.Sprintf("Submit failed: %v", err))
		return
	}
	a.refreshState()
	if !res.Queued {
		a.transcript.AppendUser(displayText)
		a.state.Busy = true
	}
}

func (a *app) dequeueToEditor() {
	steering, followUp := a.backend.ClearQueue()
	a.editor.RestoreQueued(steering, followUp)
	a.refreshState()
}

func (a *app) cycleModel(delta int) {
	if a.isBusy() || a.compacting {
		return
	}
	models := a.backend.ListModels()
	if len(models) < 2 {
		return
	}
	curIdx := -1
	for i, m := range models {
		if m.Current || (a.state.Model != "" && m.ID == a.state.Model) {
			curIdx = i
			break
		}
	}
	if curIdx < 0 {
		curIdx = 0
	}
	nextIdx := (curIdx + delta + len(models)) % len(models)
	a.switchModel(models[nextIdx].ID)
}

func (a *app) cycleThinking() {
	if a.isBusy() || a.compacting {
		return
	}
	levels := a.thinkingLevels()
	if len(levels) == 0 {
		return
	}
	cur := strings.ToLower(strings.TrimSpace(a.state.ReasoningEffort))
	curIdx := -1
	for i, lv := range levels {
		if strings.ToLower(lv) == cur {
			curIdx = i
			break
		}
	}
	nextIdx := (curIdx + 1) % len(levels)
	a.setThinkingLevel(levels[nextIdx])
}

func (a *app) scheduleRender() {
	now := a.now()
	if a.lastRender.IsZero() || now.Sub(a.lastRender) >= renderThrottleDelay {
		a.renderNow()
		return
	}
	if !a.renderDirty {
		a.renderDirty = true
		wait := renderThrottleDelay - now.Sub(a.lastRender)
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		resetTimer(a.renderTimer, wait)
	}
}

func (a *app) renderNow() {
	a.renderDirty = false
	stopTimer(a.renderTimer)
	a.lastRender = a.now()

	cols, rows := a.termSize()
	lines, cursor := a.buildFrame(cols, rows)
	_ = a.renderer.Render(lines, cols, rows, cursor)
}

func (a *app) termSize() (cols, rows int) {
	cols, rows = a.term.Size()
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	return cols, rows
}

func (a *app) buildFrame(cols, rows int) ([]string, termui.CursorPos) {
	lines := make([]string, 0, 64)

	// 1. Compact header (+ startup warning/error diagnostics).
	lines = append(lines, renderHeader(a.version, a.diagnostics, cols, a.theme)...)

	// 2. Transcript.
	if tLines := a.transcript.Render(cols, a.showThinking, a.expandTools, a.theme); len(tLines) > 0 {
		lines = append(lines, "")
		lines = append(lines, tLines...)
	}

	// 3. Pending queue (steering / follow-up).
	if qLines := renderPendingQueue(a.state.PendingSteering, a.state.PendingFollowUp, cols, a.theme); len(qLines) > 0 {
		lines = append(lines, "")
		lines = append(lines, qLines...)
	}

	// 4. Active Editor Slot (ApprovalPrompt > InlineSelector > Editor).
	lines = append(lines, "")
	slotStartRow := len(lines)
	cursor := termui.CursorPos{Row: slotStartRow, Col: 0, Visible: false}

	switch {
	case a.approval != nil:
		appLines := a.approval.Render(cols, a.theme)
		lines = append(lines, appLines...)
		cursor = termui.CursorPos{Row: len(lines) - 1, Col: 0, Visible: false}

	case a.selector != nil:
		selLines, relRow, relCol, selVis := a.selector.Render(cols, a.theme)
		lines = append(lines, selLines...)
		cursor = termui.CursorPos{
			Row:     slotStartRow + relRow,
			Col:     relCol,
			Visible: selVis,
		}

	default:
		statusText := ""
		if a.compacting {
			statusText = "Compacting... (esc to cancel)"
		} else if a.state.Busy {
			statusText = "Working"
		}
		edRes := a.editor.Render(EditorRenderParams{
			Width:         cols,
			TermHeight:    rows,
			ThinkingLevel: a.state.ReasoningEffort,
			Busy:          a.isSpinnerActive(),
			StatusText:    statusText,
			SpinnerIdx:    a.spinnerIdx,
			Hint:          a.ctrlCHint,
			Theme:         a.theme,
		})
		lines = append(lines, edRes.Lines...)
		cursor = termui.CursorPos{
			Row:     slotStartRow + edRes.CursorRow,
			Col:     edRes.CursorCol,
			Visible: true,
		}
	}

	// 5. 2-line dim footer.
	lines = append(lines, renderFooter(a.state, cols, a.theme)...)

	return lines, cursor
}

func stopTimer(t *time.Timer) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func resetTimer(t *time.Timer, d time.Duration) {
	if t == nil {
		return
	}
	stopTimer(t)
	t.Reset(d)
}
