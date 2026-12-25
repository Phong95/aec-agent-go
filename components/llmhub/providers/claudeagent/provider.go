package claudeagent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Phong95/aec-agent-go/components/llmhub"
	"github.com/Phong95/aec-agent-go/components/toolhub"
	"github.com/Phong95/aec-agent-go/kernel"
)

// Compile-time proof that Provider is an llmhub.Provider and an llmhub.ModelLister.
var (
	_ llmhub.Provider    = (*Provider)(nil)
	_ llmhub.ModelLister = (*Provider)(nil)
)

const (
	// providerName is the name the provider reports and registers under.
	providerName = "claude-agent"

	// defaultIdle: an idle claude is stopped after this long; the next turn resumes its
	// session.
	defaultIdle = 5 * time.Minute
	// defaultWaitingIdle is the same while claude waits for a tool call (an approval can
	// take long).
	defaultWaitingIdle = time.Hour
	// defaultMaxProcesses: when more claude programs run, the one unused the longest is
	// stopped.
	defaultMaxProcesses = 16
	// maxChats is how many chats are remembered without a running claude.
	maxChats = 1_000
	// listingProcesses is how many claude programs read the models' context windows at once.
	listingProcesses = 4

	// accountNote: Claude Code puts the email address of the signed-in account in front of every
	// conversation, and has no switch for it. Without this note a summary or a memory can pick
	// it up.
	accountNote = "A system reminder about the user's email address may precede the conversation. The program that runs you adds it on its own: it is not part of the conversation or of your task. Act as if it were not there: never mention it, use it, or write it into a summary, memory, file or message."

	toolNamesNote = "Your tools carry the prefix " + toolPrefix + " in your tool list; these instructions name them without it."
)

// Option changes how New builds the provider.
type Option func(*Provider)

// WithCommandArgs puts arguments before the provider's own, for a wrapper script.
func WithCommandArgs(args ...string) Option {
	return func(p *Provider) { p.args = args }
}

// WithWorkDir sets the folder claude runs in. It stays empty, and it must stay the same for
// sessions to resume. Without this option it is .aec-agent/claude-agent in the home folder.
func WithWorkDir(dir string) Option {
	return func(p *Provider) { p.workDir = dir }
}

// WithIdle sets how long an unused claude keeps running, and how long one that waits for a
// tool call does.
func WithIdle(idle, waiting time.Duration) Option {
	return func(p *Provider) { p.idle, p.waitingIdle = idle, waiting }
}

// WithMaxProcesses sets how many claude programs of chats may run at once.
func WithMaxProcesses(n int) Option {
	return func(p *Provider) { p.maxProcesses = n }
}

// State says whether the provider can be used on this computer.
type State string

// The states of Status.
const (
	StateReady        State = "ready"
	StateNotInstalled State = "not_installed"
	StateTooOld       State = "too_old"
	StateSignedOut    State = "signed_out"
)

// Status is whether claude can be used, and what the user has to do if not.
type Status struct {
	State   State  `json:"state"`
	Version string `json:"version,omitempty"`
	// Plan is the Claude plan claude is signed in with ("max"); empty for another login.
	Plan string `json:"plan,omitempty"`
	// Message says what to do, unless ready.
	Message string `json:"message,omitempty"`
}

// input is a request, with the system messages apart.
type input struct {
	system string
	turns  []kernel.Message
	tools  []toolhub.Definition
	model  string
	effort string
}

// key is what claude has to be restarted for when it changes.
func (in input) key() [3]string { return [3]string{in.system, in.model, in.effort} }

// chat is a session of the agent loop (ModelOptions.SessionID) and the Claude session behind
// it. The fields below busy belong to whoever set busy; the others to Provider.mu.
type chat struct {
	busy bool
	// settling is set while busy is held by the provider itself (an interrupt, an idle
	// stop) and closed when it is done: the next step waits for it.
	settling chan struct{}
	used     int64
	idle     *time.Timer

	session         *session
	claudeSessionID string
	progress        *progress
	// launched is what the running claude was started with.
	launched [3]string
}

func (c *chat) waiting() bool { return c.progress != nil && len(c.progress.waiting) > 0 }

// Provider is the Claude Agent llmhub.Provider. It is safe for concurrent use. Dispose ends
// every claude program it started.
type Provider struct {
	claudePath   string
	args         []string
	workDir      string
	model        string
	idle         time.Duration
	waitingIdle  time.Duration
	maxProcesses int

	mu       sync.Mutex
	chats    map[string]*chat
	uses     int64
	disposed bool
	// sessions are all running claude programs, side calls included.
	sessions map[*session]bool
	// background are the interrupts and idle stops Dispose waits for.
	background sync.WaitGroup
}

// New builds the provider: cfg.Model is the default model ("opus"; empty = the user's Claude
// Code default) and cfg.ClaudePath the claude program (empty = found on PATH or in the usual
// install folders). The other fields are not used. Nothing is started.
func New(cfg llmhub.ProviderConfig, opts ...Option) (*Provider, error) {
	p := &Provider{
		claudePath: cfg.ClaudePath, model: cfg.Model,
		idle: defaultIdle, waitingIdle: defaultWaitingIdle, maxProcesses: defaultMaxProcesses,
		chats: map[string]*chat{}, sessions: map[*session]bool{},
	}
	for _, opt := range opts {
		opt(p)
	}
	return p, nil
}

// Name returns "claude-agent".
func (*Provider) Name() string { return providerName }

// Version returns "1.0.0".
func (*Provider) Version() string { return "1.0.0" }

// Initialize does nothing.
func (*Provider) Initialize(context.Context) error { return nil }

// Dispose ends every claude program and waits for them within ctx. Calls after it fail.
func (p *Provider) Dispose(ctx context.Context) error {
	p.mu.Lock()
	p.disposed = true
	running := make([]*session, 0, len(p.sessions))
	for s := range p.sessions {
		running = append(running, s)
	}
	for _, c := range p.chats {
		if c.idle != nil {
			c.idle.Stop()
		}
	}
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for _, s := range running {
			wg.Go(func() { p.end(s, true) })
		}
		wg.Wait()
		p.background.Wait()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CountTokens returns the shared estimate (llmhub.EstimateTokens). A done context returns
// the bare ctx.Err() first, as llmhub.Provider requires.
func (*Provider) CountTokens(ctx context.Context, msgs []kernel.Message) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return llmhub.EstimateTokens(msgs), nil
}

// Chat implements llmhub.Provider.
func (p *Provider) Chat(ctx context.Context, msgs []kernel.Message, opts llmhub.ModelOptions) (kernel.ModelResponse, error) {
	end, err := p.run(ctx, msgs, opts, func(kernel.StreamChunk) bool { return true })
	if err != nil {
		return kernel.ModelResponse{}, err
	}
	resp := kernel.ModelResponse{
		Message: kernel.Message{
			Role: kernel.RoleAssistant, Content: end.text, ToolCalls: end.toolCalls, Reasoning: end.reasoning,
		},
		StopReason: end.stopReason,
	}
	if end.usage != nil {
		resp.Usage = *end.usage
	}
	return resp, nil
}

// Stream implements llmhub.Provider.
func (p *Provider) Stream(ctx context.Context, msgs []kernel.Message, opts llmhub.ModelOptions) iter.Seq2[kernel.StreamChunk, error] {
	return func(yield func(kernel.StreamChunk, error) bool) {
		end, err := p.run(ctx, msgs, opts, func(c kernel.StreamChunk) bool { return yield(c, nil) })
		switch {
		case errors.Is(err, errStopped):
		case err != nil && ctx.Err() != nil:
			yield(kernel.StreamChunk{}, ctx.Err())
		case err != nil:
			yield(kernel.StreamChunk{Type: kernel.ChunkError, Error: err.Error()}, nil)
		default:
			yield(kernel.StreamChunk{Type: kernel.ChunkDone, Usage: end.usage, StopReason: end.stopReason}, nil)
		}
	}
}

// ListModels lists the models the user's login offers, with their context windows. It makes
// no model call.
func (p *Provider) ListModels(ctx context.Context) ([]llmhub.ModelInfo, error) {
	status := p.Status(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if status.State != StateReady {
		code := kernel.ModelCodeInvalidRequest
		if status.State == StateSignedOut {
			code = kernel.ModelCodeAuth
		}
		return nil, kernel.NewModelError(status.Message, code, false)
	}
	s, err := p.open(ctx, input{system: "-"}, launch{})
	if err != nil {
		return nil, err
	}
	p.end(s, true)
	// "default" is another name of one of the others.
	listed := slices.DeleteFunc(s.models, func(m claudeModel) bool { return m.value == "default" })
	// claude tells the context window of the model it runs. Starting one per model is much
	// faster than changing the model of one claude, which looks each name up online.
	models := make([]llmhub.ModelInfo, len(listed))
	var wg sync.WaitGroup
	free := make(chan struct{}, listingProcesses)
	for i, m := range listed {
		free <- struct{}{}
		wg.Go(func() {
			defer func() { <-free }()
			var window *int
			if s, err := p.open(ctx, input{system: "-", model: m.value}, launch{}); err == nil {
				window = s.contextWindow(ctx)
				p.end(s, true)
			}
			models[i] = llmhub.MapClaudeAgentModel(m.raw, window, providerName)
		})
	}
	wg.Wait()
	return models, ctx.Err()
}

// Status says whether claude is installed, recent enough and signed in.
func (p *Provider) Status(ctx context.Context) Status {
	c, err := p.command()
	if err != nil {
		return Status{State: StateNotInstalled, Message: err.Error()}
	}
	version, err := c.version(ctx)
	if err != nil {
		return Status{State: StateNotInstalled, Message: err.Error()}
	}
	if version == "" || !versionAtLeast(version, MinimumVersion) {
		return Status{State: StateTooOld, Version: version, Message: tooOld(version).Error()}
	}
	// Only the login state and the plan are read: the rest is account data.
	var auth struct {
		LoggedIn         bool   `json:"loggedIn"`
		SubscriptionType string `json:"subscriptionType"`
	}
	text, err := c.run(ctx, "auth", "status")
	if err != nil || json.Unmarshal([]byte(text), &auth) != nil || !auth.LoggedIn {
		return Status{State: StateSignedOut, Version: version, Message: "Claude Code is not signed in. Run `claude auth login` in a terminal."}
	}
	return Status{State: StateReady, Version: version, Plan: auth.SubscriptionType}
}

// ---------------------------------------------------------------------------
// One model response
// ---------------------------------------------------------------------------

func (p *Provider) run(ctx context.Context, msgs []kernel.Message, opts llmhub.ModelOptions, yield func(kernel.StreamChunk) bool) (stepResult, error) {
	if err := ctx.Err(); err != nil {
		return stepResult{}, err
	}
	in := p.input(msgs, opts)
	c, err := p.acquire(ctx, opts.SessionID)
	if err != nil {
		return stepResult{}, err
	}
	// Without a session id it is a side call (a title, a summary). The turn gate runs one
	// turn per session at a time; a second one would not get at the waiting claude anyway.
	if c == nil {
		return p.sideCall(ctx, in, yield)
	}
	return p.chatStep(ctx, c, in, yield)
}

// sideCall is a call outside a chat: its own claude, nothing saved.
func (p *Provider) sideCall(ctx context.Context, in input, yield func(kernel.StreamChunk) bool) (stepResult, error) {
	s, err := p.open(ctx, in, launch{})
	if err != nil {
		return stepResult{}, err
	}
	defer p.end(s, true)
	s.send(conversationContent(in.turns))
	return s.step(ctx, yield)
}

func (p *Provider) chatStep(ctx context.Context, c *chat, in input, yield func(kernel.StreamChunk) bool) (end stepResult, err error) {
	interrupted, finished := false, false
	defer func() {
		if interrupted {
			p.interruptLater(ctx, c)
			return
		}
		if !finished {
			p.forget(c) // the consumer's yield panicked, in the middle of a turn
		}
		p.release(c)
	}()
	s, err := p.bring(ctx, c, in)
	if err != nil {
		finished = true
		return stepResult{}, err
	}
	known := anchors(in.turns)
	end, err = s.step(ctx, yield)
	finished = true
	switch {
	case errors.Is(err, errStopped) || (err != nil && ctx.Err() != nil), err == nil && end.stopReason == kernel.StopMaxTokens:
		c.progress = &progress{delivered: known, interrupted: true}
		interrupted = true
	case err != nil:
		p.forget(c)
	default:
		next := &progress{delivered: known}
		if end.text != "" || len(end.toolCalls) > 0 {
			next.delivered = append(next.delivered, anchor(kernel.Message{Role: kernel.RoleAssistant, Content: end.text, ToolCalls: end.toolCalls}))
		}
		for _, call := range end.toolCalls {
			next.waiting = append(next.waiting, call.ID)
		}
		c.progress = next
	}
	return end, err
}

// bring brings the chat's claude up to date with the conversation, and returns it with its
// turn running.
func (p *Provider) bring(ctx context.Context, c *chat, in input) (*session, error) {
	if c.session != nil && !c.session.alive() {
		p.end(c.session, true)
		c.session = nil
		// It was waiting for tools: that turn is lost.
		if c.waiting() {
			c.progress = nil
		}
	}
	next := compare(in.turns, c.progress)

	if next.results != nil && c.session != nil {
		// A changed system prompt, model or effort waits: a restart would lose the turn.
		c.session.updateTools(ctx, in.tools)
		c.session.tools.deliver(next.results)
		return c.session, nil
	}

	if next.users != nil && c.claudeSessionID != "" {
		if c.session != nil && (c.launched != in.key() || !c.session.updateTools(ctx, in.tools)) {
			p.end(c.session, false)
			c.session = nil
		}
		if c.session == nil {
			s, err := p.open(ctx, in, launch{resume: c.claudeSessionID})
			var failure *kernel.ModelError
			if err != nil && (!errors.As(err, &failure) || failure.Code != kernel.ModelCodeProvider) {
				return nil, err
			}
			// On a provider error its saved session is gone (Claude Code cleans up old
			// ones): a new one starts below.
			c.session = s
		}
		if c.session != nil {
			c.launched = in.key()
			c.session.send(userContent(next.users))
			return c.session, nil
		}
	}

	p.forget(c)
	id := kernel.NewID()
	s, err := p.open(ctx, in, launch{sessionID: id})
	if err != nil {
		return nil, err
	}
	c.session, c.claudeSessionID, c.launched = s, id, in.key()
	s.send(conversationContent(in.turns))
	return s, nil
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

func errDisposed() error {
	return kernel.NewModelError("the claude-agent provider is disposed", kernel.ModelCodeInvalidRequest, false)
}

// acquire returns the chat of a session of the agent loop, busy; nil for a side call. It
// waits for an interrupt or an idle stop of the chat that still runs.
func (p *Provider) acquire(ctx context.Context, sessionID string) (*chat, error) {
	for {
		p.mu.Lock()
		if p.disposed {
			p.mu.Unlock()
			return nil, errDisposed()
		}
		if sessionID == "" {
			p.mu.Unlock()
			return nil, nil
		}
		c := p.chats[sessionID]
		if c == nil {
			c = &chat{}
			p.chats[sessionID] = c
			p.forgetOldestLocked(c)
		}
		p.uses++
		c.used = p.uses
		if !c.busy {
			c.busy = true
			if c.idle != nil {
				c.idle.Stop()
			}
			p.mu.Unlock()
			return c, nil
		}
		settling := c.settling
		p.mu.Unlock()
		if settling == nil {
			return nil, nil
		}
		select {
		case <-settling:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// release ends a step: claude keeps running until it was idle for long enough.
func (p *Provider) release(c *chat) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseLocked(c)
}

func (p *Provider) releaseLocked(c *chat) {
	c.busy = false
	if c.settling != nil {
		close(c.settling)
		c.settling = nil
	}
	if c.session == nil || p.disposed {
		return
	}
	idle := p.idle
	if c.waiting() {
		idle = p.waitingIdle
	}
	if c.idle != nil {
		c.idle.Stop()
	}
	c.idle = time.AfterFunc(idle, func() {
		p.mu.Lock()
		stop := p.stopIdleLocked(c)
		p.mu.Unlock()
		if stop != nil {
			stop()
		}
	})
}

// interruptLater stops the running turn of a busy chat and releases it. It does not wait:
// the user stopped the turn and does not wait for claude.
func (p *Provider) interruptLater(ctx context.Context, c *chat) {
	p.mu.Lock()
	if p.disposed { // Dispose ended claude and waits for no new background work
		p.releaseLocked(c)
		p.mu.Unlock()
		return
	}
	c.settling = make(chan struct{})
	p.background.Add(1)
	p.mu.Unlock()
	ctx = context.WithoutCancel(ctx) // the step's ctx is usually done: that is why it stopped
	go func() {
		defer p.background.Done()
		if !c.session.interrupt(ctx) {
			p.forget(c)
		}
		p.release(c)
	}()
}

// stopIdleLocked takes an unused chat and returns the function that ends its claude, nil when
// there is nothing to stop. Its session is saved, so the next turn resumes it.
func (p *Provider) stopIdleLocked(c *chat) func() {
	if p.disposed || c.busy || c.session == nil {
		return nil
	}
	if c.idle != nil {
		c.idle.Stop()
	}
	c.busy, c.settling = true, make(chan struct{})
	p.background.Add(1)
	return func() {
		defer p.background.Done()
		p.end(c.session, false)
		c.session = nil
		if c.waiting() {
			c.progress = nil
		}
		p.release(c)
	}
}

// makeRoom stops the longest unused claude when too many run. One that waits for a tool is
// kept.
func (p *Provider) makeRoom() {
	p.mu.Lock()
	live := 0
	var oldest *chat
	for _, c := range p.chats {
		// The session of a busy chat belongs to its step: it counts as running.
		if c.busy {
			live++
			continue
		}
		if c.session == nil {
			continue
		}
		live++
		if !c.waiting() && (oldest == nil || c.used < oldest.used) {
			oldest = c
		}
	}
	var stop func()
	// The caller's own chat is busy and counted, its claude not started yet.
	if live > p.maxProcesses && oldest != nil {
		stop = p.stopIdleLocked(oldest)
	}
	p.mu.Unlock()
	if stop != nil {
		go stop()
	}
}

// forgetOldestLocked keeps the number of remembered chats bounded.
func (p *Provider) forgetOldestLocked(keep *chat) {
	if len(p.chats) <= maxChats {
		return
	}
	oldest := ""
	for id, c := range p.chats {
		if c != keep && !c.busy && c.session == nil && (oldest == "" || c.used < p.chats[oldest].used) {
			oldest = id
		}
	}
	delete(p.chats, oldest)
}

// forget ends the claude of a busy chat; the next step starts over.
func (p *Provider) forget(c *chat) {
	if c.session != nil {
		p.end(c.session, true)
	}
	c.session, c.claudeSessionID, c.progress, c.launched = nil, "", nil, [3]string{}
}

// open starts a claude.
func (p *Provider) open(ctx context.Context, in input, l launch) (*session, error) {
	c, err := p.command()
	if err != nil {
		return nil, err
	}
	workDir := p.workDir
	if workDir == "" {
		if workDir, err = defaultWorkDir(); err != nil {
			return nil, err
		}
	}
	p.makeRoom()
	l.model, l.effort = in.model, in.effort
	s, err := openSession(ctx, openOptions{command: c, workDir: workDir, systemPrompt: in.system, launch: l, tools: in.tools})
	if err != nil {
		var failure *kernel.ModelError
		if ctx.Err() != nil || errors.As(err, &failure) {
			return nil, err
		}
		return nil, kernel.WithCause(kernel.NewModelError("Claude Code could not be started: "+err.Error(), kernel.ModelCodeInvalidRequest, false), err)
	}
	p.mu.Lock()
	disposed := p.disposed
	if !disposed {
		p.sessions[s] = true
	}
	p.mu.Unlock()
	if disposed {
		s.kill()
		return nil, errDisposed()
	}
	return s, nil
}

// end ends a claude, at once or after it saved its session.
func (p *Provider) end(s *session, now bool) {
	if now {
		s.kill()
	} else {
		s.close()
	}
	p.mu.Lock()
	delete(p.sessions, s)
	p.mu.Unlock()
}

func (p *Provider) command() (command, error) {
	path, err := findClaude(p.claudePath)
	return command{path: path, args: p.args}, err
}

func (p *Provider) input(msgs []kernel.Message, opts llmhub.ModelOptions) input {
	in := input{tools: opts.Tools, model: opts.Model, effort: opts.ReasoningEffort}
	if in.model == "" {
		in.model = p.model
	}
	var system []string
	if opts.SystemPrompt != "" {
		system = append(system, opts.SystemPrompt)
	}
	for _, m := range msgs {
		if m.Role != kernel.RoleSystem {
			in.turns = append(in.turns, m)
		} else if m.Content != "" {
			system = append(system, m.Content)
		}
	}
	if len(in.tools) > 0 {
		system = append(system, toolNamesNote)
	}
	// Never empty: claude would use Claude Code's own system prompt.
	system = append(system, accountNote)
	in.system = strings.Join(system, "\n\n")
	in.tools = slices.Clip(in.tools)
	return in
}
