package claudeagent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Phong95/aec-agent-go/components/llmhub"
	"github.com/Phong95/aec-agent-go/components/toolhub"
	"github.com/Phong95/aec-agent-go/kernel"
)

const interruptTimeout = 5 * time.Second

// errStopped says that the consumer of a stream stopped reading.
var errStopped = errors.New("claudeagent: the consumer stopped reading")

// openOptions are the options of openSession.
type openOptions struct {
	command      command
	workDir      string
	systemPrompt string
	launch       launch
	tools        []toolhub.Definition
}

// stepResult is one model response, from the agent loop's point of view.
type stepResult struct {
	stopReason kernel.StopReason
	text       string
	reasoning  string
	toolCalls  []kernel.ToolCall
	usage      *kernel.TokenUsage
}

// claudeModel is a model as claude lists it in its answer to initialize.
type claudeModel struct {
	value string
	raw   json.RawMessage
}

// session is a running claude with one Claude session (A-246, A-247). A turn of Claude Code
// (user message to result) spans several steps of the agent loop: a step ends when the
// model called tools, and claude waits for their results until the next step brings them.
type session struct {
	proc  *process
	tools *toolServer
	// models is what claude answered to initialize.
	models []claudeModel

	mu    sync.Mutex
	queue []message
	limit *rateLimit
	// inTurn: a user message was sent and its result not read yet.
	inTurn bool
	// wake gets a value when the queue grew.
	wake chan struct{}
	// ready is closed once proc is set: claude can write before startProcess returned.
	ready chan struct{}
}

// openSession starts claude and checks its version. Nothing is sent to the model.
func openSession(ctx context.Context, o openOptions) (*session, error) {
	s := &session{tools: newToolServer(o.tools), wake: make(chan struct{}, 1), ready: make(chan struct{})}
	proc, err := startProcess(o.command, o.workDir, o.systemPrompt, o.launch, s.onMessage)
	if err != nil {
		return nil, err
	}
	s.proc = proc
	close(s.ready)
	if err := s.initialize(ctx, o.command); err != nil {
		s.kill()
		return nil, err
	}
	proc.dropPromptFile()
	return s, nil
}

func (s *session) initialize(ctx context.Context, c command) error {
	raw, err := s.proc.request(ctx, controlTimeout, object{"subtype": "initialize", "sdkMcpServers": []string{toolServerName}})
	if err != nil {
		return err
	}
	var hello struct {
		Version string            `json:"claude_code_version"`
		Models  []json.RawMessage `json:"models"`
	}
	_ = json.Unmarshal(raw, &hello)
	if hello.Version == "" {
		// Older versions leave it out of the answer.
		if hello.Version, err = c.version(ctx); err != nil {
			return err
		}
	}
	if hello.Version == "" || !versionAtLeast(hello.Version, MinimumVersion) {
		return tooOld(hello.Version)
	}
	for _, m := range hello.Models {
		var model struct {
			Value string `json:"value"`
		}
		if json.Unmarshal(m, &model) == nil && model.Value != "" {
			s.models = append(s.models, claudeModel{value: model.Value, raw: m})
		}
	}
	return nil
}

func (s *session) alive() bool { return s.proc.alive() }

// send starts a turn.
func (s *session) send(content []object) {
	s.mu.Lock()
	s.inTurn = true
	s.mu.Unlock()
	s.proc.send(userMessage(content))
}

// updateTools offers other tools from now on; false when claude did not read the new list.
func (s *session) updateTools(ctx context.Context, tools []toolhub.Definition) bool {
	if !s.tools.setTools(tools) {
		return true
	}
	read := s.tools.nextList()
	s.proc.notify(object{
		"subtype": "mcp_message", "server_name": toolServerName,
		"message": object{"jsonrpc": "2.0", "method": "notifications/tools/list_changed"},
	})
	timer := time.NewTimer(toolListTimeout)
	defer timer.Stop()
	select {
	case <-read:
		return true
	case <-timer.C:
	case <-s.proc.exited:
	case <-ctx.Done():
	}
	return false
}

// contextWindow is the context window of the model claude was started with, read without a
// model call; nil when claude does not say.
func (s *session) contextWindow(ctx context.Context) *int {
	raw, err := s.proc.request(ctx, controlTimeout, object{"subtype": "get_context_usage", "detail": "summary"})
	var usage struct {
		RawMaxTokens int `json:"rawMaxTokens"`
	}
	if err != nil || json.Unmarshal(raw, &usage) != nil || usage.RawMaxTokens <= 0 {
		return nil
	}
	return &usage.RawMaxTokens
}

// openCall is a tool call the model is writing.
type openCall struct {
	id, name string
	json     strings.Builder
}

// stepState is what a step remembers between messages.
type stepState struct {
	stepResult
	open *openCall
	// input is the usage of the last response, output the tokens of the ones before it.
	input          claudeUsage
	hasInput       bool
	output         int
	responseOutput int
	stop           string
	failed         bool
	failKind       string
	failText       string
}

// step reads until the model called tools (stopReason tool_use; claude waits for the
// results) or the turn is over. It returns a *kernel.ModelError when the turn failed,
// ctx.Err() when ctx is done and errStopped when yield returned false; after the last two
// the session has to be interrupted.
func (s *session) step(ctx context.Context, yield func(kernel.StreamChunk) bool) (stepResult, error) {
	st := &stepState{}
	for {
		m, err := s.next(ctx)
		if err != nil {
			return stepResult{}, err
		}
		if m.ParentToolUseID != "" {
			continue
		}
		switch m.Type {
		case "result":
			s.mu.Lock()
			s.inTurn = false
			limit := s.limit
			s.mu.Unlock()
			if m.IsError || st.failed {
				text := st.failText
				if text == "" {
					text = m.Result
				}
				if text == "" {
					text = strings.Join(m.Errors, "; ")
				}
				return stepResult{}, turnError(st.failKind, text, limit)
			}
			if st.stop == "refusal" {
				return st.end(kernel.StopError), nil
			}
			return st.end(kernel.StopEndTurn), nil
		case "assistant":
			if m.Error != "" {
				st.failed, st.failKind = true, m.Error
				if m.Message != nil {
					st.failText = contentText(m.Message.Content)
				}
			}
		case "stream_event":
			if m.Event == nil {
				continue
			}
			for _, chunk := range s.apply(st, m.Event) {
				if !yield(chunk) {
					return stepResult{}, errStopped
				}
			}
			if m.Event.Type != "message_stop" {
				continue
			}
			// claude would go on by itself (it asks the model again): the agent loop
			// decides that.
			if st.stop == "max_tokens" {
				return st.end(kernel.StopMaxTokens), nil
			}
			if len(st.toolCalls) > 0 {
				return st.end(kernel.StopToolUse), nil
			}
		}
	}
}

// apply takes one event of the model's response into st and returns its chunks.
func (s *session) apply(st *stepState, ev *streamEvent) []kernel.StreamChunk {
	switch ev.Type {
	case "message_start":
		// Several responses in one step (claude answered a call to an unknown tool itself):
		// the context is the last one's, the output is all of them.
		st.output += st.responseOutput
		st.responseOutput, st.stop, st.failed, st.failKind, st.failText = 0, "", false, "", ""
		if ev.Message != nil && ev.Message.Usage != nil {
			st.input = *ev.Message.Usage
			st.hasInput = st.input.InputTokens != nil
			if st.input.OutputTokens != nil {
				st.responseOutput = *st.input.OutputTokens
			}
		}
	case "content_block_start":
		if ev.ContentBlock == nil || ev.ContentBlock.Type != "tool_use" {
			break
		}
		name := s.tools.originalName(ev.ContentBlock.Name)
		// A tool we did not offer: claude tells the model so itself and goes on.
		if name == "" || ev.ContentBlock.ID == "" {
			break
		}
		st.open = &openCall{id: ev.ContentBlock.ID, name: name}
		return []kernel.StreamChunk{{Type: kernel.ChunkToolCallStart, ToolCallProgress: &kernel.ToolCallProgress{ID: st.open.id, Name: name}}}
	case "content_block_delta":
		if ev.Delta == nil {
			break
		}
		switch {
		case ev.Delta.Type == "text_delta" && ev.Delta.Text != "":
			st.text += ev.Delta.Text
			return []kernel.StreamChunk{{Type: kernel.ChunkText, Content: &ev.Delta.Text}}
		case ev.Delta.Type == "thinking_delta" && ev.Delta.Thinking != "":
			st.reasoning += ev.Delta.Thinking
			return []kernel.StreamChunk{{Type: kernel.ChunkReasoning, Content: &ev.Delta.Thinking}}
		case ev.Delta.Type == "input_json_delta" && ev.Delta.PartialJSON != "" && st.open != nil:
			st.open.json.WriteString(ev.Delta.PartialJSON)
			return []kernel.StreamChunk{{Type: kernel.ChunkToolCallDelta, ToolCallProgress: &kernel.ToolCallProgress{
				ID: st.open.id, Name: st.open.name, ArgumentsDelta: ev.Delta.PartialJSON,
			}}}
		}
	case "content_block_stop":
		if st.open == nil {
			break
		}
		call := kernel.ToolCall{ID: st.open.id, Name: st.open.name}
		call.Arguments, call.ArgumentsError = llmhub.ParseToolArguments(st.open.json.String())
		st.open = nil
		st.toolCalls = append(st.toolCalls, call)
		return []kernel.StreamChunk{{Type: kernel.ChunkToolCall, ToolCall: &call}}
	case "message_delta":
		if ev.Delta != nil && ev.Delta.StopReason != "" {
			st.stop = ev.Delta.StopReason
		}
		if u := ev.Usage; u != nil {
			// Absent counts keep the value of message_start.
			if u.InputTokens != nil {
				st.input.InputTokens, st.hasInput = u.InputTokens, true
			}
			if u.CacheReadInputTokens != nil {
				st.input.CacheReadInputTokens = u.CacheReadInputTokens
			}
			if u.CacheCreationInputTokens != nil {
				st.input.CacheCreationInputTokens = u.CacheCreationInputTokens
			}
			if u.OutputTokens != nil {
				st.responseOutput = *u.OutputTokens
			}
		}
	}
	return nil
}

func (st *stepState) end(reason kernel.StopReason) stepResult {
	r := st.stepResult
	r.stopReason = reason
	if st.hasInput {
		usage := llmhub.NewTokenUsage(llmhub.ProviderUsage{
			Input:              *st.input.InputTokens,
			Output:             st.output + st.responseOutput,
			CacheRead:          st.input.CacheReadInputTokens,
			CacheWrite:         st.input.CacheCreationInputTokens,
			InputExcludesCache: true,
		})
		r.usage = &usage
	}
	return r
}

// interrupt stops the running turn; false when claude had to be ended for it.
func (s *session) interrupt(ctx context.Context) bool {
	s.mu.Lock()
	running := s.inTurn
	s.mu.Unlock()
	if running && s.alive() {
		ctx, cancel := context.WithTimeout(ctx, interruptTimeout)
		defer cancel()
		_, err := s.proc.request(ctx, interruptTimeout, object{"subtype": "interrupt"})
		// The next turn may only start after the result of this one.
		for err == nil {
			var m message
			if m, err = s.next(ctx); err == nil && m.Type == "result" {
				break
			}
		}
		if err != nil {
			s.kill()
			return false
		}
		s.mu.Lock()
		s.inTurn = false
		s.mu.Unlock()
	}
	s.tools.clear()
	return s.alive()
}

func (s *session) close() {
	s.mu.Lock()
	running := s.inTurn
	s.mu.Unlock()
	if running {
		s.proc.kill()
		return
	}
	s.proc.close()
}

func (s *session) kill() { s.proc.kill() }

// next returns the next message, ctx.Err() when ctx is done, or the exit error once claude
// is gone and everything it wrote was read.
func (s *session) next(ctx context.Context) (message, error) {
	for {
		if err := ctx.Err(); err != nil {
			return message{}, err
		}
		if m, ok := s.pop(); ok {
			return m, nil
		}
		select {
		case <-s.wake:
		case <-ctx.Done():
		case <-s.proc.exited:
			// exited is closed after the last message was queued.
			if m, ok := s.pop(); ok {
				return m, nil
			}
			return message{}, s.proc.exitErr
		}
	}
}

func (s *session) pop() (message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return message{}, false
	}
	m := s.queue[0]
	s.queue = s.queue[1:]
	return m, true
}

// onMessage runs on the reading goroutine of the process.
func (s *session) onMessage(m message) {
	if m.Type == "control_request" {
		<-s.ready
		s.answer(m)
		return
	}
	s.mu.Lock()
	switch {
	case m.Type == "rate_limit_event":
		s.limit = m.RateLimitInfo
	case s.inTurn:
		// Between turns nothing is read: what claude reports meanwhile is not collected.
		s.queue = append(s.queue, m)
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// answer answers a request of claude: MCP messages for our tool server, nothing else is
// supported.
func (s *session) answer(m message) {
	respond := func(response object) {
		response["request_id"] = m.RequestID
		s.proc.send(object{"type": "control_response", "response": response})
	}
	r := m.Request
	if r == nil || r.Subtype != "mcp_message" || r.ServerName != toolServerName || r.Message == nil {
		respond(object{"subtype": "error", "error": "not supported"})
		return
	}
	id := r.Message.ID
	if len(id) == 0 {
		id = json.RawMessage("0")
	}
	s.tools.handle(r.Message, func(result object) {
		respond(object{
			"subtype":  "success",
			"response": object{"mcp_response": object{"jsonrpc": "2.0", "id": id, "result": result}},
		})
	})
}

func contentText(raw json.RawMessage) string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &blocks)
	var text strings.Builder
	for _, b := range blocks {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	return text.String()
}
