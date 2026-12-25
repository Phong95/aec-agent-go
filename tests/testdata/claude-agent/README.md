# claude stream-json recordings (A-245)

Recorded on 2026-12-25 with Claude Code 2.1.358 on Windows, signed in with a Claude plan. They are the
test data for the `claude-agent` provider in both SDKs.

Each line is one event: `t` (ms since start) and one of `in` (we wrote it to stdin), `out` (claude wrote
it to stdout) or `exit`. Ids and signatures are replaced, and only the fields the provider reads are kept,
so a real process sends more fields than these files show.

| File | Shows |
|---|---|
| `text` | two turns in one process |
| `text-interrupt` | interrupt while text streams, then another turn |
| `tools-single`, `tools-denied` | one tool call; a result with `isError` |
| `tools-parallel` | two calls of one tool (`readOnlyHint: true`), the second answered first |
| `tools-interrupt` | interrupt while a call waits, a late result, then another turn |
| `killed`, `resumed` | process killed while a call waits, then `--resume` with a new system prompt |
| `logged-out`, `api-error` | not signed in; unknown model |
| `image` | image input |

## Start

```
claude --print --verbose --input-format stream-json --output-format stream-json --include-partial-messages
  --model <id> --effort <level> --tools "" --strict-mcp-config --setting-sources "" --permission-mode dontAsk
  --disable-slash-commands --system-prompt-file <file> --system-prompt-snapshot off
  --mcp-config '{"mcpServers":{"aec":{"type":"sdk","name":"aec"}}}' --allowedTools "mcp__aec__*"
  --session-id <uuid> | --resume <uuid> | --no-session-persistence
```

Environment: `CLAUDE_CODE_DISABLE_CLAUDE_MDS=1`, `CLAUDE_CODE_DISABLE_AUTO_MEMORY=1`, `DISABLE_AUTO_COMPACT=1`,
`ENABLE_TOOL_SEARCH=false`, `MAX_MCP_OUTPUT_TOKENS=200000`, `CLAUDE_CODE_DISABLE_ENVIRONMENT_INFO=1`.
Never pass on `ANTHROPIC_API_KEY` / `ANTHROPIC_AUTH_TOKEN`: claude uses them instead of the plan.

## Messages

- **Control channel** (undocumented; Anthropic's Agent SDK uses it): `control_request` / `control_response`
  matched by `request_id`. We send `initialize` (with `sdkMcpServers: ["aec"]`; the answer lists models, efforts and
  the account), `interrupt` and `get_context_usage` (the context window of the running model). `set_model` works too, but
  takes over a second for a full model name. claude sends `mcp_message` with the MCP requests for our tools.
- **Tools**: `tools/call` carries the tool use id in `params._meta["claudecode/toolUseId"]`. Calls come one after
  another unless the tool has `readOnlyHint: true`. A call can arrive before `message_stop`.
- **Large results**: over 50,000 characters needs `_meta["anthropic/maxResultSizeChars"]` on the tool, or the model
  only sees the first 2 KB.
- **Interrupt**: the turn ends with a `result` whose `terminal_reason` is `aborted_streaming` or `aborted_tools`.
- **Usage**: read it per response from the `message_delta` event. `result.usage` is the total of the turn.
- **Errors**: `result.is_error` can be true while `subtype` is `success`. The kind is in `error` on the assistant
  message (`authentication_failed`, `model_not_found`).
- **Added context**: claude puts a reminder with the signed-in account's email address (and the date) in front of every
  conversation, also with a system prompt of our own, and has no switch for it. The provider's system prompt says to
  ignore it: without that, 3 of 3 conversation summaries mentioned it.
- **`@path` in a user message**: claude attaches that file of the host, past our tools and approvals. `client_composed:
  true` on the message and `CLAUDE_CODE_DISABLE_FILE_MENTIONS` / `CLAUDE_CODE_DISABLE_ATTACHMENTS` each stop it (checked
  on 2.1.257 and 2.1.358). The provider uses all three and refuses older versions.
