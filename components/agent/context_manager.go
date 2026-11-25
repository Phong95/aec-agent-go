package agent

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/Phong95/aec-agent-go/components/agent/agentloop"
	"github.com/Phong95/aec-agent-go/components/agent/profile"
	"github.com/Phong95/aec-agent-go/internal/nilcheck"
	"github.com/Phong95/aec-agent-go/kernel"
)

// ContextManager is the agent's context manager, as the agentloop.Context port. It builds
// one always-loaded system message from the profile at construction (the system
// prompt, then the initial context parts userMd, memoryMd and soulMd that are not
// empty, joined by a blank line) and puts it in front of the conversation messages
// on every PrepareMessages call, then runs the context middlewares in priority
// order through their optional agentloop.BeforeModelMiddleware and
// agentloop.AfterModelMiddleware hooks.
//
// The system message is built once, so a later profile change does not reach it. It
// is a fresh value on every call, which matters for the duplicated system message
// after a second compaction (a quirk the loop keeps).
// Update: RefreshProfile rebuilds it, e.g. after a consolidation pass compacted
// USER.md / MEMORY.md.
//
// The agent's skill index (the <available_skills> block) is appended to the end of
// the system message on every call, so skills enabled or created mid-conversation
// show up on the next model call; the index source is set with WithSkillIndex (the
// Agent passes its SkillManager's BuildIndex when it has a skill hub), and without
// one there is no index.
//
// It is safe for concurrent use.
type ContextManager struct {
	system kernel.Message
	// profileSections (A-104) are the profile's parts of system, labelled: the system
	// prompt and the initial context files.
	profileSections []agentloop.ContextSection

	// skillIndex resolves the skill index on every PrepareMessages; the bool is false
	// (or the text empty) when the agent has none. Nil means no skills.
	skillIndex func(ctx context.Context) (string, bool)
	// subagentIndex (A-105) resolves the agents this one may delegate to
	// (<available_subagents>) on every PrepareMessages, for the turn's session - a child
	// run's session gets none. Nil means none.
	subagentIndex func(ctx context.Context, session kernel.Session) (string, bool)
	// secretIndex (A-101) resolves the agent's secrets (<available_secrets>: names, what
	// they are for, where they may be used - never values) on every PrepareMessages. Nil
	// means none.
	secretIndex func(ctx context.Context) (string, bool)
	// variableIndex (A-215) resolves the agent's variables (<available_variables>: names,
	// descriptions, values) on every PrepareMessages; it goes with the secret index (the
	// same section of the context breakdown). Nil means none.
	variableIndex func(ctx context.Context) (string, bool)
	// workspaceIndex (A-159) resolves the folders on the user's computer the turn's
	// session works in (<workspace_folders>) on every PrepareMessages. Nil means none.
	workspaceIndex func(ctx context.Context, session kernel.Session) (string, bool)
	// clientIndex (A-233) resolves the note on the client the turn comes from (<client>,
	// e.g. a terminal app has no preview panel) on every PrepareMessages. Nil means none.
	clientIndex func(ctx context.Context, session kernel.Session) (string, bool)
	// projectInstructions (A-227) resolves the AGENTS.md files of the folders the turn's
	// session works in (<project_instructions>) on every PrepareMessages, from the
	// conversation the model is about to see. Nil means none.
	projectInstructions func(ctx context.Context, session kernel.Session, msgs []kernel.Message) (string, bool)
	// mcpIndex (A-213) resolves the agent's MCP servers (<mcp_servers>: state,
	// instructions, deferred tool names) on every PrepareMessages, for the turn's session.
	// Nil means none.
	mcpIndex func(ctx context.Context, session kernel.Session) (string, bool)

	mu          sync.RWMutex
	middlewares []agentloop.Middleware
}

var (
	_ agentloop.Context          = (*ContextManager)(nil)
	_ agentloop.SectionedContext = (*ContextManager)(nil)
)

// ContextOption configures a ContextManager.
type ContextOption func(*ContextManager)

// WithSkillIndex sets the source of the skill index. It is called on every
// PrepareMessages with the ctx of the model call. A nil function is ignored.
func WithSkillIndex(f func(ctx context.Context) (string, bool)) ContextOption {
	return func(c *ContextManager) {
		if f != nil {
			c.skillIndex = f
		}
	}
}

// WithSubagentIndex sets the source of the subagent index (A-105): the agents this one
// may delegate to, appended after the skill index. It is called on every PrepareMessages
// with the ctx of the model call and the turn's session; the bool is false (or the text
// empty) when there is none. A nil function is ignored.
func WithSubagentIndex(f func(ctx context.Context, session kernel.Session) (string, bool)) ContextOption {
	return func(c *ContextManager) {
		if f != nil {
			c.subagentIndex = f
		}
	}
}

// WithSecretIndex sets the source of the secret index (A-101): the agent's secrets,
// appended after the subagent index. It is called on every PrepareMessages with the ctx of
// the model call; the bool is false (or the text empty) when there is none. A nil
// function is ignored.
func WithSecretIndex(f func(ctx context.Context) (string, bool)) ContextOption {
	return func(c *ContextManager) {
		if f != nil {
			c.secretIndex = f
		}
	}
}

// WithVariableIndex sets the source of the variable index (A-215): the agent's variables,
// appended after the secret index in the same section. It is called on every
// PrepareMessages with the ctx of the model call; the bool is false (or the text empty)
// when there is none. A nil function is ignored.
func WithVariableIndex(f func(ctx context.Context) (string, bool)) ContextOption {
	return func(c *ContextManager) {
		if f != nil {
			c.variableIndex = f
		}
	}
}

// WithWorkspaceIndex sets the source of the workspace index (A-159): the folders on the
// user's computer the turn's session works in, appended after the secret index and
// counted as part of the system prompt in the context breakdown. It is called on every
// PrepareMessages with the ctx of the model call and the turn's session; the bool is
// false (or the text empty) when the session has no runner. A nil function is ignored.
func WithWorkspaceIndex(f func(ctx context.Context, session kernel.Session) (string, bool)) ContextOption {
	return func(c *ContextManager) {
		if f != nil {
			c.workspaceIndex = f
		}
	}
}

// WithClientIndex sets the source of the client note (A-233): <client>, e.g. that a
// terminal app has no preview panel. It goes right after the workspace index, in the same
// section of the context breakdown (the system prompt). It is called on every
// PrepareMessages with the ctx of the model call and the turn's session; the bool is
// false (or the text empty) when no note is needed. A nil function is ignored.
func WithClientIndex(f func(ctx context.Context, session kernel.Session) (string, bool)) ContextOption {
	return func(c *ContextManager) {
		if f != nil {
			c.clientIndex = f
		}
	}
}

// WithProjectInstructions sets the source of the project instructions (A-227): the
// AGENTS.md files of the folders the turn's session works in, appended after the
// workspace index and counted as part of the system prompt in the context breakdown. It
// is called on every PrepareMessages with the ctx of the model call, the turn's session
// and the conversation messages; the bool is false (or the text empty) when there are
// none. A nil function is ignored.
func WithProjectInstructions(f func(ctx context.Context, session kernel.Session, msgs []kernel.Message) (string, bool)) ContextOption {
	return func(c *ContextManager) {
		if f != nil {
			c.projectInstructions = f
		}
	}
}

// WithMcpIndex sets the source of the MCP index (A-213): the agent's MCP servers, their
// instructions and the tools tool_search can load, appended after the workspace index and
// counted as part of the system prompt in the context breakdown. It is called on every
// PrepareMessages with the ctx of the model call and the turn's session; the bool is
// false (or the text empty) when the agent has no MCP servers. A nil function is ignored.
func WithMcpIndex(f func(ctx context.Context, session kernel.Session) (string, bool)) ContextOption {
	return func(c *ContextManager) {
		if f != nil {
			c.mcpIndex = f
		}
	}
}

// NewContextManager returns a ContextManager for p.
func NewContextManager(p profile.AgentProfile, opts ...ContextOption) *ContextManager {
	c := &ContextManager{
		system:          systemMessage(p),
		profileSections: profileSections(p),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// RefreshProfile rebuilds the always-loaded system message from p: call it after the
// system prompt or the initial context files (e.g. a compacted USER.md / MEMORY.md)
// changed, so the next model call sees them.
func (c *ContextManager) RefreshProfile(p profile.AgentProfile) {
	system, sections := systemMessage(p), profileSections(p)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.system, c.profileSections = system, sections
}

// profileParts returns a copy of the system message and of the profile's sections.
func (c *ContextManager) profileParts() (kernel.Message, []agentloop.ContextSection) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.system.Clone(), slices.Clone(c.profileSections)
}

// systemMessage is the always-loaded system message of p: the system prompt, then the
// initial context parts userMd, memoryMd and soulMd that are not empty, joined by a
// blank line.
func systemMessage(p profile.AgentProfile) kernel.Message {
	parts := []string{p.SystemPrompt}
	if ic := p.InitialContext; ic != nil {
		for _, extra := range []string{ic.UserMd, ic.MemoryMd, ic.SoulMd} {
			if extra != "" {
				parts = append(parts, extra)
			}
		}
	}
	return kernel.Message{Role: kernel.RoleSystem, Content: strings.Join(parts, "\n\n")}
}

// AddMiddleware adds a context middleware and keeps the list in ascending priority
// order. Middlewares with the same priority keep the order they were added in (the
// sort is stable). The priorities are compared, not subtracted, so a huge
// priority cannot overflow; a nil middleware is ignored.
func (c *ContextManager) AddMiddleware(mw agentloop.Middleware) {
	if nilcheck.IsNil(mw) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.middlewares = append(c.middlewares, mw)
	slices.SortStableFunc(c.middlewares, func(a, b agentloop.Middleware) int {
		return cmp.Compare(a.Priority(), b.Priority())
	})
}

// snapshot returns the middlewares in priority order. The hooks run outside the
// lock, so a hook may add a middleware without deadlocking.
func (c *ContextManager) snapshot() []agentloop.Middleware {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.middlewares)
}

// PrepareMessages returns the system message (with the skill index) followed by
// msgs, rewritten by every BeforeModel hook in priority order.
func (c *ContextManager) PrepareMessages(ctx context.Context, msgs []kernel.Message, mc agentloop.MiddlewareContext) ([]kernel.Message, error) {
	prepared, _, err := c.Prepare(ctx, msgs, mc)
	return prepared, err
}

// Prepare (A-104) is PrepareMessages plus the labelled sections the system message was
// built from (agentloop.SectionedContext): the profile's sections, then the skill,
// subagent and secret indexes that are not empty. The messages are the same as
// PrepareMessages returns.
func (c *ContextManager) Prepare(ctx context.Context, msgs []kernel.Message, mc agentloop.MiddlewareContext) ([]kernel.Message, []agentloop.ContextSection, error) {
	prepared := make([]kernel.Message, 0, len(msgs)+1)
	system, sections := c.profileParts()
	system, skills := c.withSkillIndex(ctx, system)
	if skills != "" {
		sections = append(sections, agentloop.ContextSection{Key: agentloop.ContextSkills, Text: skills})
	}
	if c.subagentIndex != nil {
		if index, ok := c.subagentIndex(ctx, mc.Session); ok && index != "" {
			system = withIndex(system, index)
			sections = append(sections, agentloop.ContextSection{Key: agentloop.ContextAgents, Text: index})
		}
	}
	// A-215: the variable index goes with the secret index (one "secrets" section).
	var secretsText string
	if c.secretIndex != nil {
		if index, ok := c.secretIndex(ctx); ok && index != "" {
			secretsText = index
		}
	}
	if c.variableIndex != nil {
		if index, ok := c.variableIndex(ctx); ok && index != "" {
			if secretsText != "" {
				secretsText += "\n\n" + index
			} else {
				secretsText = index
			}
		}
	}
	if secretsText != "" {
		system = withIndex(system, secretsText)
		sections = append(sections, agentloop.ContextSection{Key: agentloop.ContextSecrets, Text: secretsText})
	}
	var workspace string
	if c.workspaceIndex != nil {
		if index, ok := c.workspaceIndex(ctx, mc.Session); ok && index != "" {
			workspace = index
		}
	}
	// A-233: the client note sits with the folders (both say where the work shows).
	if c.clientIndex != nil {
		if note, ok := c.clientIndex(ctx, mc.Session); ok && note != "" {
			if workspace != "" {
				workspace += "\n\n" + note
			} else {
				workspace = note
			}
		}
	}
	if workspace != "" {
		system = withIndex(system, workspace)
		sections = append(sections, agentloop.ContextSection{Key: agentloop.ContextSystemPrompt, Text: workspace})
	}
	// A-227: the project's AGENTS.md files, right after the folders they belong to.
	if c.projectInstructions != nil {
		if block, ok := c.projectInstructions(ctx, mc.Session, msgs); ok && block != "" {
			system = withIndex(system, block)
			// Counted with the memory files, as Claude Code counts CLAUDE.md.
			sections = append(sections, agentloop.ContextSection{Key: agentloop.ContextMemoryFiles, Text: block})
		}
	}
	if c.mcpIndex != nil {
		if index, ok := c.mcpIndex(ctx, mc.Session); ok && index != "" {
			system = withIndex(system, index)
			sections = append(sections, agentloop.ContextSection{Key: agentloop.ContextSystemPrompt, Text: index})
		}
	}
	prepared = append(prepared, system)
	prepared = append(prepared, msgs...)
	for _, mw := range c.snapshot() {
		if hook, ok := mw.(agentloop.BeforeModelMiddleware); ok {
			var err error
			if prepared, err = hook.BeforeModel(ctx, prepared, mc); err != nil {
				return nil, nil, err
			}
		}
	}
	return prepared, sections, nil
}

// ProcessResponse runs every AfterModel hook on resp in priority order.
func (c *ContextManager) ProcessResponse(ctx context.Context, resp kernel.ModelResponse, mc agentloop.MiddlewareContext) (kernel.ModelResponse, error) {
	for _, mw := range c.snapshot() {
		if hook, ok := mw.(agentloop.AfterModelMiddleware); ok {
			var err error
			if resp, err = hook.AfterModel(ctx, resp, mc); err != nil {
				return kernel.ModelResponse{}, err
			}
		}
	}
	return resp, nil
}

// withSkillIndex returns a fresh copy of the system message with the skill index at
// its end: after a blank line when the message has content,
// as the whole content when it has none.
// Update (A-104): it also returns the index it added ("" for none), so Prepare can
// report it as a section.
func (c *ContextManager) withSkillIndex(ctx context.Context, system kernel.Message) (kernel.Message, string) {
	if c.skillIndex == nil {
		return system, ""
	}
	index, ok := c.skillIndex(ctx)
	if !ok || index == "" {
		return system, ""
	}
	return withIndex(system, index), index
}

// profileSections returns the profile's labelled parts of the always-loaded system
// message (A-104): the system prompt, and the initial context files that are not empty
// joined by a blank line.
func profileSections(p profile.AgentProfile) []agentloop.ContextSection {
	sections := []agentloop.ContextSection{{Key: agentloop.ContextSystemPrompt, Text: p.SystemPrompt}}
	if ic := p.InitialContext; ic != nil {
		var files []string
		for _, f := range []string{ic.UserMd, ic.MemoryMd, ic.SoulMd} {
			if f != "" {
				files = append(files, f)
			}
		}
		if len(files) > 0 {
			sections = append(sections, agentloop.ContextSection{Key: agentloop.ContextMemoryFiles, Text: strings.Join(files, "\n\n")})
		}
	}
	return sections
}

// withIndex returns system with an index (skills, A-105 subagents, A-101 secrets) at its end: after a
// blank line when the message has content, as the whole content when it has none. An
// empty index changes nothing.
func withIndex(system kernel.Message, index string) kernel.Message {
	if index == "" {
		return system
	}
	if system.Content != "" {
		system.Content += "\n\n" + index
	} else {
		system.Content = index
	}
	return system
}
