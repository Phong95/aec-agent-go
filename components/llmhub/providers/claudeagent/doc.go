// Package claudeagent runs agents on the user's Claude plan through their own Claude Code
// login (A-244). It starts the installed claude program, which holds the login and calls
// the model; the agent loop keeps its tools, approvals, sandboxes and compaction. No
// Claude token is ever read or stored.
//
// It is for a host on the user's own computer only. It starts a host process, so - like
// mcphub/stdio - it is an opt-in package: providers/all does not import it, and a host that
// wants the "claude-agent" provider imports it itself:
//
//	import _ "github.com/Phong95/aec-agent-go/components/llmhub/providers/claudeagent"
//
// Temperature, TopP, StopSequences, MaxTokens and PromptCaching have no effect: Claude
// Code has no such settings.
//
// claude is spoken to with newline-delimited JSON on its stdin and stdout (--input-format
// and --output-format stream-json). The recordings of the real program and the notes on the
// protocol are in tests/testdata/claude-agent (README.md).
//
// It is core/ts components/llm-provider-hub/providers/claude-agent: protocol.go (what is
// said), process.go (the only file that touches the host), toolserver.go (the agent's
// tools as an MCP server), history.go (what a live session still needs), session.go (one
// running claude) and provider.go (the chats and their sessions).
package claudeagent
