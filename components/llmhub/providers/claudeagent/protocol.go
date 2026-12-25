package claudeagent

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/Phong95/aec-agent-go/internal/jsonx"
)

// toolServerName is the name of our MCP server inside claude: its tools are listed as
// mcp__aec__<tool>.
const toolServerName = "aec"

// MinimumVersion is the oldest Claude Code the provider talks to. It is checked before the
// first message: an older version may ignore client_composed, and would then read a file of
// this computer that a user message names with @path.
const MinimumVersion = "2.1.257"

type object = map[string]any

// claudeUsage is the token usage of the Messages API.
type claudeUsage struct {
	InputTokens              *int `json:"input_tokens"`
	OutputTokens             *int `json:"output_tokens"`
	CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
}

// streamEvent is an event of the model's response, as the Messages API streams it.
type streamEvent struct {
	Type    string `json:"type"`
	Message *struct {
		Usage *claudeUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *claudeUsage `json:"usage"`
}

// rateLimit is the state of a plan limit.
type rateLimit struct {
	Status        string `json:"status"`
	ResetsAt      int64  `json:"resetsAt"`
	RateLimitType string `json:"rateLimitType"`
}

// message is one line from claude, with the fields the provider reads.
type message struct {
	Type string `json:"type"`
	// ParentToolUseID is set on messages of a subagent of Claude Code, which this provider
	// never starts.
	ParentToolUseID string       `json:"parent_tool_use_id"`
	Event           *streamEvent `json:"event"`
	// Error is set on an assistant message claude wrote itself to report a failure.
	Error   string `json:"error"`
	Message *struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	IsError       bool       `json:"is_error"`
	Result        string     `json:"result"`
	Errors        []string   `json:"errors"`
	RateLimitInfo *rateLimit `json:"rate_limit_info"`
	// RequestID and Request are set on a control_request from claude.
	RequestID string `json:"request_id"`
	Request   *struct {
		Subtype    string      `json:"subtype"`
		ServerName string      `json:"server_name"`
		Message    *rpcRequest `json:"message"`
	} `json:"request"`
	// Response is set on a control_response to one of our requests.
	Response *struct {
		Subtype   string          `json:"subtype"`
		RequestID string          `json:"request_id"`
		Response  json.RawMessage `json:"response"`
		Error     string          `json:"error"`
	} `json:"response"`
}

// rpcRequest is an MCP message for our tool server.
type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		ProtocolVersion string         `json:"protocolVersion"`
		Meta            map[string]any `json:"_meta"`
	} `json:"params"`
}

// launch are the options claude starts with.
type launch struct {
	model  string
	effort string
	// sessionID is a new session's id, resume the one to continue. Neither = nothing is
	// saved (a side call).
	sessionID string
	resume    string
}

// args are the arguments claude starts with: our tools only, none of the user's Claude Code
// settings. promptFile holds the system prompt: a long one does not fit on a Windows
// command line.
func (l launch) args(promptFile string) []string {
	servers, _ := jsonx.Marshal(object{"mcpServers": object{toolServerName: object{"type": "sdk", "name": toolServerName}}})
	args := []string{
		"--print",
		"--verbose",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--thinking-display", "summarized",
		"--tools", "",
		"--strict-mcp-config",
		"--mcp-config", string(servers),
		"--allowedTools", "mcp__" + toolServerName + "__*",
		"--permission-mode", "dontAsk",
		"--setting-sources", "",
		"--disable-slash-commands",
		"--system-prompt-file", promptFile,
		// Without this a resumed session keeps the system prompt it was started with.
		"--system-prompt-snapshot", "off",
	}
	if l.model != "" {
		args = append(args, "--model", l.model)
	}
	if l.effort != "" {
		args = append(args, "--effort", l.effort)
	}
	switch {
	case l.resume != "":
		return append(args, "--resume", l.resume)
	case l.sessionID != "":
		return append(args, "--session-id", l.sessionID)
	default:
		return append(args, "--no-session-persistence")
	}
}

// launchEnv are the settings claude takes from its environment.
var launchEnv = []string{
	"CLAUDE_CODE_DISABLE_CLAUDE_MDS=1",
	"CLAUDE_CODE_DISABLE_AUTO_MEMORY=1",
	// The host's folder, platform and shell: wrong for an agent that works in a sandbox.
	"CLAUDE_CODE_DISABLE_ENVIRONMENT_INFO=1",
	// Never attach a file of this computer because a message names it (@path). userMessage
	// sets client_composed for the same reason; each one alone is enough.
	"CLAUDE_CODE_DISABLE_FILE_MENTIONS=1",
	"CLAUDE_CODE_DISABLE_ATTACHMENTS=1",
	// The agent loop compacts the conversation.
	"DISABLE_AUTO_COMPACT=1",
	"ENABLE_TOOL_SEARCH=false",
	// The harness limits tool output already.
	"MAX_MCP_OUTPUT_TOKENS=200000",
}

// userMessage is a user message for claude's stdin. client_composed: the text is taken as
// written, so @path attaches no file of this computer and /name runs no Claude Code command.
func userMessage(content []object) object {
	return object{
		"type": "user", "client_composed": true, "parent_tool_use_id": nil,
		"message": object{"role": "user", "content": content},
	}
}

// versionAtLeast says whether version ("2.1.358") is at least minimum; a pre-release suffix
// is ignored.
func versionAtLeast(version, minimum string) bool {
	parse := func(v string) []int {
		if i := strings.IndexAny(v, "-+ "); i >= 0 {
			v = v[:i]
		}
		var out []int
		for part := range strings.SplitSeq(v, ".") {
			n, _ := strconv.Atoi(part)
			out = append(out, n)
		}
		return out
	}
	have := parse(version)
	for i, want := range parse(minimum) {
		got := 0
		if i < len(have) {
			got = have[i]
		}
		if got != want {
			return got > want
		}
	}
	return true
}
