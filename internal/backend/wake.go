package backend

import (
	"context"
	"errors"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// Background work (a background subagent's report, a wait result, a managed process
// exit) is steered into the agent. While a turn runs the agent folds it in at the
// next tool round; once no turn is running it reaches OnOrphanedSteer or
// Waits().OnWake instead. The TUI answers those by submitting a turn. The backend
// does the same through the canonical run executor, so the desktop sees the new
// turn as ordinary run events (run.accepted, user message, assistant output).
//
// Wake runs never preempt user work: they start only when the session has no
// running turn and nothing queued, and are retried when the blocking run ends.
// A running background subagent does not block them: its own report arrives the
// same way, so a user run may start and finish while it works. Notices are held in memory only; they describe in-process work that
// does not survive a backend restart either.

const (
	// maxWakeBacklog bounds the notices held for one session; older ones are dropped.
	maxWakeBacklog = 32
	// maxWakeStreak bounds consecutive wake runs with no run started by anyone else,
	// so background work that keeps re-arming itself cannot drive the session forever.
	maxWakeStreak = 8
)

type wakeRunKey struct{}

// wakeTemplate carries the request settings of the last run the user (or a goal or
// cron task) started, so a wake run uses the same options, hooks and attendance.
type wakeTemplate struct {
	options     *protocol.RunOptions
	hookPolicy  string
	hookScopeID string
	unattended  bool
	// readConversation keeps the deny or ask the accepted run set for
	// ReadConversation when options dropped it with the references. A wake run
	// in a family session (decided when it starts) still has the tool.
	readConversation *protocol.ToolSelection
}

type wakeState struct {
	mu          sync.Mutex
	texts       []string
	dispatching bool
	// held stops automatic delivery until the next run not started by a wake: set
	// when the streak limit is reached, the user stops a wake run, or the session is
	// closed. Held notices are delivered after that next run ends.
	held bool
	// streak counts wake runs accepted since the last other run.
	streak int
	// current reports whether the current or last accepted run was a wake run.
	current  bool
	template wakeTemplate
}

func isWakeRun(ctx context.Context) bool {
	wake, _ := ctx.Value(wakeRunKey{}).(bool)
	return wake
}

// wireWakes routes notices that arrive while no turn is running into wake runs.
func (s *Server) wireWakes(rt *runtimeSession, ag *agent.Agent) {
	deliver := func(text string) { s.queueWake(rt, text) }
	ag.OnOrphanedSteer = deliver
	ag.Waits().OnWake = deliver
}

// steerRuntime delivers a notice to the session's current agent: into the running
// turn, or through wireWakes when none is running.
func (s *Server) steerRuntime(rt *runtimeSession, text string) {
	rt.mu.Lock()
	ag := rt.agent
	gone := rt.deleted || rt.closing
	rt.mu.Unlock()
	if ag != nil && !gone {
		ag.Notify(text)
	}
}

func (s *Server) queueWake(rt *runtimeSession, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	rt.wake.mu.Lock()
	rt.wake.texts = append(rt.wake.texts, text)
	if extra := len(rt.wake.texts) - maxWakeBacklog; extra > 0 {
		rt.wake.texts = append([]string(nil), rt.wake.texts[extra:]...)
	}
	rt.wake.mu.Unlock()
	// Notices also arrive from the agent's own turn teardown, which still holds the
	// turn; dispatch therefore never runs on the caller's goroutine.
	s.background.Go(func() { s.kickWakes(rt) })
}

func (s *Server) kickWakes(rt *runtimeSession) {
	rt.mu.Lock()
	s.dispatchWakesLocked(rt)
	rt.mu.Unlock()
}

// dispatchWakesLocked starts a wake run carrying every pending notice when the
// session is idle. It runs under rt.mu.
func (s *Server) dispatchWakesLocked(rt *runtimeSession) {
	w := &rt.wake
	w.mu.Lock()
	defer w.mu.Unlock()
	if rt.deleted || rt.closing || s.shuttingDown.Load() {
		w.texts = nil
		return
	}
	if w.dispatching || w.held || len(w.texts) == 0 || rt.runtimeErr != nil || rt.agent == nil {
		return
	}
	if rt.activeLocked() || (rt.queue != nil && len(rt.queue.Items)+len(rt.queue.Edits) > 0) {
		return
	}
	if w.streak >= maxWakeStreak {
		w.held = true
		return
	}
	texts, template := w.texts, w.template
	w.texts, w.dispatching = nil, true
	w.streak++
	rt.leases.Add(1)
	s.background.Go(func() { s.startWakeRun(rt, texts, template) })
}

func (s *Server) startWakeRun(rt *runtimeSession, texts []string, template wakeTemplate) {
	defer s.releaseRuntime(rt)
	ctx := context.WithValue(context.Background(), wakeRunKey{}, true)
	if template.unattended {
		ctx = withUnattendedRun(ctx)
	}
	in := protocol.PromptRequest{
		ConversationID:  rt.id,
		ClientRequestID: "wake-" + newRunID(),
		Prompt:          strings.Join(texts, "\n\n"),
		Options:         s.wakeRunOptions(rt.id, template),
		HookPolicy:      template.hookPolicy,
		HookScopeID:     template.hookScopeID,
	}
	status, err := s.startWakeCanonicalRun(ctx, rt, in)
	if err == nil {
		// Acceptance already cleared dispatching (noteRunAcceptedLocked), so the
		// run's own completion can dispatch notices that arrive meanwhile.
		return
	}
	rt.wake.mu.Lock()
	defer rt.wake.mu.Unlock()
	if status == http.StatusBadRequest {
		log.Printf("backend: wake run in %s refused, notices dropped: %v", rt.id, err)
	}
	rt.wake.dispatching = false
	rt.wake.streak--
	// A conflict means a user run or queued work got there first; the notices wait
	// for that run to end. Anything else (closing, deleted, quarantined) drops them.
	if status == http.StatusConflict {
		rt.wake.texts = append(texts, rt.wake.texts...)
		// The blocking run may have ended before the requeue, while dispatching
		// was still set, and found nothing to deliver; try again once.
		s.background.Go(func() { s.kickWakes(rt) })
	}
}

// noteRunAcceptedLocked records a newly accepted run. A run started by anyone but a
// wake resets the wake streak and becomes the template for later wake runs.
func (rt *runtimeSession) noteRunAcceptedLocked(ctx context.Context, in protocol.PromptRequest) {
	w := &rt.wake
	w.mu.Lock()
	defer w.mu.Unlock()
	w.current = isWakeRun(ctx)
	if w.current {
		w.dispatching = false
		return
	}
	// A child report run is the backend's too: it neither resets the wake
	// streak nor replaces the user's template.
	if isChildReportRun(ctx) {
		return
	}
	w.streak, w.held = 0, false
	template := wakeTemplate{hookPolicy: in.HookPolicy, hookScopeID: in.HookScopeID, unattended: isUnattendedRun(ctx)}
	if in.Options != nil {
		options := *in.Options
		// The user authorized referenced conversations for this message only;
		// a wake run is not that message. Goal rounds keep them (continueGoal).
		options.ReferencedConversations, options.Tools = nil, withoutReadConversationPolicy(in.Options)
		// Named roles belong to the message too (Meta.NamedRoles keeps the rest).
		options.ReferencedRoles = nil
		if options.Tools != in.Options.Tools {
			template.readConversation = readConversationRestriction(in.Options.Tools)
		}
		template.options = &options
	}
	w.template = template
}

// startWakeCanonicalRun starts a wake run. Options remembered from an earlier
// run can name a tool that is gone (the family ended, a plugin was removed):
// only that tool's entries are dropped and the run is tried again. Any other
// refusal stands; a wake run never falls back to wider options.
func (s *Server) startWakeCanonicalRun(ctx context.Context, rt *runtimeSession, in protocol.PromptRequest) (int, error) {
	_, status, err := s.startCanonicalRun(ctx, rt, in)
	for err != nil && status == http.StatusBadRequest && in.Options != nil {
		var missing *unavailableToolError
		if !errors.As(err, &missing) {
			break
		}
		selection, removed := withoutTool(in.Options.Tools, missing.name)
		if !removed {
			break
		}
		options := *in.Options
		options.Tools = selection
		in.Options = &options
		_, status, err = s.startCanonicalRun(ctx, rt, in)
	}
	return status, err
}

// wakeRunOptions are the options of a wake run in sessionID. The run has
// ReadConversation exactly when the session is a family session now (it may
// have gained or lost a child since the template was taken), so the
// template's entries for it are dropped and its deny or ask is added back
// only then. A client tool of that name keeps its entries.
func (s *Server) wakeRunOptions(sessionID string, template wakeTemplate) *protocol.RunOptions {
	if template.options == nil {
		return nil
	}
	options := *template.options
	name := tools.ReadConversationToolName
	if slices.ContainsFunc(options.ClientTools, func(tool protocol.ClientTool) bool { return tool.Name == name }) {
		return &options
	}
	restriction := template.readConversation
	if restriction == nil {
		restriction = readConversationRestriction(options.Tools)
	}
	options.Tools, _ = withoutTool(options.Tools, name)
	if restriction != nil && s.hasConversationFamily(sessionID) {
		options.Tools = withReadConversationRestriction(options.Tools, restriction)
	}
	return &options
}

// withoutTool returns a copy of selection without entries for name, and
// whether there were any. selection itself is not modified.
func withoutTool(selection *protocol.ToolSelection, name string) (*protocol.ToolSelection, bool) {
	if selection == nil {
		return nil, false
	}
	_, inPolicies := selection.Policies[name]
	if !inPolicies && !slices.Contains(selection.Enabled, name) && !slices.Contains(selection.Disabled, name) {
		return selection, false
	}
	isName := func(n string) bool { return n == name }
	out := &protocol.ToolSelection{
		Policies: maps.Clone(selection.Policies),
		Enabled:  slices.DeleteFunc(slices.Clone(selection.Enabled), isName),
		Disabled: slices.DeleteFunc(slices.Clone(selection.Disabled), isName),
	}
	delete(out.Policies, name)
	return out, true
}

// readConversationRestriction is the part of selection that limits
// ReadConversation (a deny or ask policy, or a Disabled entry), or nil.
func readConversationRestriction(selection *protocol.ToolSelection) *protocol.ToolSelection {
	if selection == nil {
		return nil
	}
	name := tools.ReadConversationToolName
	out := &protocol.ToolSelection{Policies: map[string]string{}}
	switch policy := selection.Policies[name]; policy {
	case "deny", "ask":
		out.Policies[name] = policy
	}
	if slices.Contains(selection.Disabled, name) {
		out.Policies[name] = "deny"
	}
	if len(out.Policies) == 0 {
		return nil
	}
	return out
}

// withReadConversationRestriction returns a copy of selection with the
// ReadConversation restriction added; the stricter policy wins.
func withReadConversationRestriction(selection, restriction *protocol.ToolSelection) *protocol.ToolSelection {
	name := tools.ReadConversationToolName
	out := &protocol.ToolSelection{Policies: map[string]string{}}
	if selection != nil {
		out.Policies = maps.Clone(selection.Policies)
		if out.Policies == nil {
			out.Policies = map[string]string{}
		}
		out.Enabled = slices.DeleteFunc(slices.Clone(selection.Enabled), func(n string) bool { return n == name })
		out.Disabled = slices.DeleteFunc(slices.Clone(selection.Disabled), func(n string) bool { return n == name })
	}
	if out.Policies[name] != "deny" {
		out.Policies[name] = restriction.Policies[name]
	}
	return out
}

// withoutReadConversationPolicy returns options.Tools for a run that no longer
// carries the referenced conversations: without them ReadConversation does not
// exist outside a family session, and a policy naming it would fail
// normalization. The running run's selection is not modified. Without
// references the selection is kept; wakeRunOptions decides on it when the
// wake run starts.
func withoutReadConversationPolicy(options *protocol.RunOptions) *protocol.ToolSelection {
	if len(options.ReferencedConversations) == 0 {
		return options.Tools
	}
	selection, _ := withoutTool(options.Tools, tools.ReadConversationToolName)
	return selection
}

// holdWakesLocked stops automatic wake runs until the next run started by someone
// else; drop also discards the pending notices.
func (rt *runtimeSession) holdWakesLocked(onlyIfWakeRun, drop bool) {
	w := &rt.wake
	w.mu.Lock()
	defer w.mu.Unlock()
	if onlyIfWakeRun && !w.current {
		return
	}
	w.held = true
	if drop {
		w.texts = nil
	}
}

func (rt *runtimeSession) wakesPendingLocked() bool {
	rt.wake.mu.Lock()
	defer rt.wake.mu.Unlock()
	return len(rt.wake.texts) > 0 || rt.wake.dispatching
}
