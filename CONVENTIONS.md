# AEC Agent Go SDK - Code Conventions

**Version:** 1.0
**Date:** November 30, 2026
**Purpose:** Package layout, naming and code patterns of `core/go/`. `AGENTS.md` holds the short rule list; this file shows how to follow it.

---

## Table of Contents

1. [Architecture](#1-architecture)
2. [Directory Structure & Naming](#2-directory-structure--naming)
3. [Main Patterns](#3-main-patterns)
4. [Options API](#4-options-api)
5. [Error Handling](#5-error-handling)
6. [Context, Goroutines and Dispose](#6-context-goroutines-and-dispose)
7. [Events](#7-events)
8. [Wire JSON and JS Semantics](#8-wire-json-and-js-semantics)
9. [Testing & Checks Before Committing](#9-testing--checks-before-committing)
10. [Key Rules Summary](#key-rules-summary)

---

## 1. Architecture

Each box may import only the boxes below it. The exact allow-list for each package is `layerTable` in `tests/arch/arch_test.go`, and `TestLayers` checks it for the host OS and for `GOOS=windows`.

```
┌─────────────────────────────────────────────────────────────┐
│  aec (root)   CreateAgent, AgentConfig, AgentCore, options  │
│               wires every hub; re-exports nothing           │
└────────────────────┬────────────────────────────────────────┘
                     │
┌────────────────────▼────────────────────────────────────────┐
│  components/orchestration (registry)  components/grouphub   │
└────────────────────┬────────────────────────────────────────┘
                     │
┌────────────────────▼────────────────────────────────────────┐
│  components/agent   Agent (thin) + its managers             │
│  (conversation_manager.go, tool_manager.go, mcp_manager.go) │
└────────────────────┬────────────────────────────────────────┘
                     │
┌────────────────────▼────────────────────────────────────────┐
│  components/agent/agentloop  the tool-calling loop,         │
│  talks to the rest only through its consumer-side ports     │
└────────────────────┬────────────────────────────────────────┘
                     │
┌────────────────────▼────────────────────────────────────────┐
│  HUBS  skillhub, artifacthub, secrethub, variablehub,       │
│        mcphub, subagenthub, channelplatformhub              │
└────────────────────┬────────────────────────────────────────┘
                     │
┌────────────────────▼────────────────────────────────────────┐
│  components/persistence  store contracts, in-memory stores, │
│                          PersistenceHub                     │
│  components/llmhub → components/toolhub → sandboxhub        │
└────────────────────┬────────────────────────────────────────┘
                     │
┌────────────────────▼────────────────────────────────────────┐
│  CONTRACT LEAVES (type-only): skill, artifact, memory, job, │
│  subagent, secret, variable, channel, mcpserver, group      │
└────────────────────┬────────────────────────────────────────┘
                     │
┌────────────────────▼────────────────────────────────────────┐
│  components/events, components/trace                        │
└────────────────────┬────────────────────────────────────────┘
                     │
┌────────────────────▼────────────────────────────────────────┐
│  kernel, kernel/ordered       internal/* (jsonx, jsstr, ...)│
└─────────────────────────────────────────────────────────────┘

Opt-in leaves (never linked by the root, see tests/arch/deps_test.go):
  components/llmhub/providers/{anthropic,openaicompat,bedrock,openaisub,gemini,all}
  components/sandboxhub/{host,docker}   components/mcphub/stdio
  components/channelplatformhub/{telegram,slack,discord,teams}
Public test helpers (above agentloop): aecmock, conformance
```

`components/agent` follows the root `AGENTS.md`: `Agent` only wires its managers together, and each manager owns its own logic. `components/agent/AGENTS.md` repeats that rule for that folder.

---

## 2. Directory Structure & Naming

### 2.1 Directory Structure

```
core/go/
├── aec.go                     # package doc + Version (bump for a release, RELEASE.md)
├── agentcore.go               # AgentCore: hubs, Use*, SpawnAgent, Initialize, Dispose
├── agentcore_options.go       # AgentCoreOption: WithPersistence, WithEventBus, ...
├── createagent.go, types.go   # CreateAgent + AgentConfig
├── api_snapshot_test.go       # pins the root API in tests/testdata/api/aec.txt
├── main_test.go               # goleak.VerifyTestMain (one per test package)
├── kernel/                    # shared types, typed errors, Plugin, EncodeJSON, ids, clock
│   └── ordered/               # insertion-ordered JSON Object / Map
├── components/
│   ├── events/                # typed event bus: kinds.go, types_payloads.go, typed.go
│   ├── trace/                 # spans and sinks
│   ├── llmhub/                # provider contract, hub, registry
│   │   └── providers/         # opt-in vendor leaves; all/ blank-imports them
│   ├── toolhub/               # tool contracts, hub, policy, approval
│   │   └── builtin/           # workspace, artifacts, skills, web, clarify, jobs, ...
│   ├── persistence/           # types_<store>.go contracts + inmem_<store>.go defaults
│   ├── sandboxhub/            # sandbox hub and View; opt-in host/, docker/
│   ├── <name>hub/             # hub.go, options.go, hub_test.go, main_test.go
│   │   └── <name>/            # the type-only contract the hub shares with its stores
│   ├── agent/                 # Agent + <x>_manager.go; agentloop/, profile/, job/, ...
│   └── orchestration/         # the registry of an AgentCore's agents
├── internal/                  # module-private: jsonx, jsstr, nilcheck, redact, toolkit, ...
├── aecmock/                   # PUBLIC fakes for apps built on the SDK
├── conformance/               # PUBLIC suites for custom stores, providers, tools
├── tests/
│   ├── arch/                  # module-wide guards (layers, deps, host access, wire, goleak)
│   ├── e2e/                   # full turns through AgentCore / CreateAgent on aecmock
│   └── testdata/              # golden/, written/, api/aec.txt  (byte-compared, -text)
└── scripts/                   # racecheck/, releasecheck/, smoke/ (bash, LF)
```

### 2.2 Naming Conventions

| Thing | File | Identifier |
|------|------|-----------|
| Package | `components/variablehub/` | `package variablehub` (last path element) |
| Hub | `components/variablehub/hub.go` | `type VariableHub struct`, `func NewVariableHub(...)` |
| Hub options | `components/variablehub/options.go` | `type Option func(*VariableHub)`, `WithLogger`, `WithEvents`, `WithClock` |
| Contract leaf | `components/variablehub/variable/` | `variable.Info`, `variable.Definition`, `variable.Error` |
| Contracts in a package | `types.go`, `types_session.go`, `types_deps.go` | `persistence.SessionStore`, `agent.Deps` |
| In-memory default store | `components/persistence/inmem_variable.go` | `persistence.NewMemoryVariableStore()` |
| Agent manager | `components/agent/command_manager.go` | `type commandManager struct`, `newCommandManager(d commandManagerDeps)` |
| Typed error | `<pkg>/errors.go` | `type Error struct`, `type ErrorCode string`, `CodeNotFound`, `NewError` |
| Sentinel error | `components/agent/errors.go` | `ErrNoActiveSession` (exported), `errNoStore` (unexported) |
| Event kind | `components/events/kinds.go` | `VariableCreated = Kind[VariableChangedPayload]{Name: "variable:created"}` |
| Opt-in provider | `components/llmhub/providers/anthropic/` | registers itself in `init()` |
| Conformance suite | `conformance/sessionstore.go` | `func SessionStore(t *testing.T, newStore SessionStoreFactory)` |
| Fake | `aecmock/scripted_provider.go` | `aecmock.NewScriptedProvider(name, turns, opts...)` |
| Method that needs the lock held | `channel_manager.go` | `homesLocked()`, with "The caller holds mu." in its doc |
| Tests | `hub_test.go`, `x_internal_test.go`, `export_test.go` | `TestHubRefusesASecretsValue`, `...MatchesGolden` |

- Hubs keep the `Hub` suffix even though it stutters (`toolhub.ToolHub`). revive's stutter check is off on purpose in `.golangci.yml`.
- Newer agent managers are unexported (`channelManager`, `commandManager`, `mcpManager`). Older ones are still exported (`ConversationManager`, `ContextManager`, `ArtifactManager`). Make a new manager unexported unless SDK users need to call it.
- Doc comments are full sentences that end with a period (`godot`). Every exported identifier has one.
- A comment tagged `A-xxx:` names the task that added the code. When the behaviour changes later, add an `Update (A-xxx): ...` line under the old text instead of rewriting it.

### 2.3 Imports

goimports groups the standard library first and this module last (`local-prefixes: [github.com/Phong95/aec-agent-go]`). Test files import the root package as `aec`:

```go
// tests/e2e/agentcore_test.go
import (
	"context"
	"testing"

	aec "github.com/Phong95/aec-agent-go"
	"github.com/Phong95/aec-agent-go/aecmock"
	"github.com/Phong95/aec-agent-go/components/toolhub"
	"github.com/Phong95/aec-agent-go/kernel"
)
```

---

## 3. Main Patterns

### 3.1 Root entry point

The root holds only `CreateAgent`, `AgentCore` and their options. A capability is added as an `AgentCore.Use*` method or a hub accessor (`LLM()`, `ToolHub()`, `SkillHub()`, `PersistenceHub()`, ...), and the logic stays in the owning package.

```go
// aec.go
// AgentCore is the API; there is no Kernel interface. Its lifecycle (Initialize,
// Dispose), Use* (UseLLMProvider, UseTool, UsePersistence, UseSkill,
// UseSandboxProvider, UseCommand, UseMcp) and agent methods (SpawnAgent, Agent, ListAgents,
// DisposeAgent, RemoveAgent) cover what an application needs.
```

When you add a `Use*` method, update this list and the one in `kernel/plugin.go`, then run `make api` (§9.4).

### 3.2 Hub over a swappable store

A hub reads its store through a function on every call, so `AgentCore.UsePersistence` reaches it. Write operations are serialized by the hub's own mutex. Events are published after the lock is released, so a subscriber can call the hub again.

```go
// components/variablehub/hub.go
type VariableHub struct {
	getStore    func() persistence.VariableStore
	events      events.Bus
	logger      *slog.Logger
	now         func() int64
	secretCheck SecretValueCheck

	opMu sync.Mutex
}

func NewVariableHub(getStore func() persistence.VariableStore, opts ...Option) *VariableHub {
	h := &VariableHub{getStore: getStore, logger: slog.Default(), now: kernel.NowMillis}
	for _, o := range opts {
		if o != nil {
			o(h)
		}
	}
	return h
}

func (h *VariableHub) Create(ctx context.Context, in CreateInput) (variable.Info, error) {
	// ... validate with variable.CheckName / CheckValue ...
	v, err := h.createLocked(ctx, st, variable.Info{ /* ... */ })
	if err != nil {
		return variable.Info{}, err
	}
	// Published outside the write lock, so a subscriber may call the hub.
	h.publish(ctx, events.VariableCreated, v, nil)
	return v, nil
}
```

`AgentCore` wires the hub in `NewAgentCore`:

```go
// agentcore.go
c.variables = variablehub.NewVariableHub(func() persistence.VariableStore { return c.PersistenceHub().Variables },
	variablehub.WithLogger(c.logger), variablehub.WithEvents(c.events),
	variablehub.WithSecretValueCheck(c.secrets.IsSecretValue))
```

### 3.3 Contract leaf and store

When a hub and its store share types, those types go in a type-only subpackage (`variablehub/variable`). It imports only `kernel` and `internal/*`. Then `persistence` can import the contract without importing the hub, and the hub can import `persistence`. The store contract is `persistence/types_variable.go`, the in-memory default is `persistence/inmem_variable.go`, and a store with a durable form gets a `conformance` suite.

### 3.4 Adding a package

1. Create the folder; the package name is the last path element.
2. Add a row to `layerTable` in `tests/arch/arch_test.go` with the module packages it may import and a `// A-xxx:` comment saying why.
3. If it is a wire package, add it to `wirePackages` in `tests/arch/wire_test.go`. If it must not reach the host, add it to `hostAccessGuarded` in `tests/arch/hostaccess_test.go`.
4. Add `main_test.go` with `goleak.VerifyTestMain(m)`.
5. If it brings in an external module, add the module to `vendorAllowed` in `tests/arch/vendor_test.go`, then run `go mod tidy` and `make tidy-check`.

### 3.5 Tools

```go
// README.md, "Writing a tool"
logDelivery := toolhub.NewTypedTool(toolhub.Definition{
	Name:        "log_delivery",
	Description: "Logs a material delivery on site.",
	Risk:        toolhub.RiskDraft,
	Parameters: toolhub.Object(
		toolhub.Prop("item", toolhub.String("What was delivered")),
		toolhub.Prop("quantity", toolhub.Integer("How many units")),
	).Require("item", "quantity"),
}, func(_ context.Context, a deliveryArgs, _ toolhub.Context) (toolhub.Output, error) {
	return toolhub.Text(fmt.Sprintf("logged %d x %s", a.Quantity, a.Item)), nil
})
```

The built-in tools in `components/toolhub/builtin/*` reach files only through `sandboxhub.View` and reach agent state only through `toolhub.Context` (`Jobs`, `Secrets`, `Variables`, `Channels`, ...). Their shared helpers live in `internal/toolkit`.

---

## 4. Options API

- A constructor takes its required inputs as parameters, then `opts ...Option`. `Option` is `func(*T)` or `func(*options)` over a private options struct.
- A nil option is skipped. An option given a nil or typed-nil value keeps the default; check it with `internal/nilcheck.IsNil`, not `== nil`, for interface values.
- The doc comment of each option names the default.

```go
// agentcore_options.go
// AgentCoreOption configures NewAgentCore. A nil option, and an option holding a
// nil or typed-nil value, keeps the default.
type AgentCoreOption func(*coreOptions)

// WithEventBus sets the event bus every agent of the core emits to (default
// events.New()).
func WithEventBus(b events.Bus) AgentCoreOption {
	return func(o *coreOptions) {
		if !nilcheck.IsNil(b) {
			o.bus = b
		}
	}
}
```

- Per-call options of the agent are in `components/agent/chat_options.go`. `ModelOption` is a `func(*llmhub.ModelOptions)` (`WithModel`, `WithTemperature`, ...). `ChatOption` and `CompleteOption` are interfaces, so one option value can fit both (`WithChatSession`, `WithCompleteSession`).
- Options of sub-components are passed through rather than duplicated: `agent.WithLoopOptions(opts ...agentloop.Option)`, `agent.WithMemoryOptions(...)`.
- Hooks that only tests need go in `export_test.go` (`agent.WithMemoryWrap`), so they never become part of the API.

---

## 5. Error Handling

### 5.1 The kernel hierarchy

`kernel/errors.go` defines `SDKError` and the classes `ModelError`, `ToolError`, `PolicyError`, `SessionError` and `SkillError`. `kernel/errors_derived.go` adds `SandboxError` and `ArtifactError`. Callers match errors like this:

```go
errors.As(err, &sdk)                                   // sdk *kernel.SDKError: any SDK error
errors.Is(err, &kernel.ModelError{})                   // class level (empty Code = wildcard)
kernel.HasCode(err, kernel.ModelCodeRateLimit)         // exact code
errors.Is(err, kernel.ErrModelRateLimit)               // the same, sentinel form
kernel.IsRetryable(err)
```

Attach the lower-level error with `kernel.WithCause`. The cause never appears in `Error()`, but `errors.Is` and `errors.As` reach it:

```go
// kernel/errors.go (doc example)
return kernel.WithCause(kernel.NewModelError("Connection error.", kernel.ModelCodeProvider, true), err)
```

Never log the cause's `Error()`: a vendor error can contain the request URL and its query.

### 5.2 A package error

A component's error embeds `kernel.SDKError`. Its codes are string constants whose values are stable on the wire and match `core/ts`:

```go
// components/mcphub/mcpserver/errors.go
type ErrorCode string

const (
	CodeNotFound ErrorCode = "not_found"
	CodeTimeout  ErrorCode = "timeout"
	// ...
)

type Error struct {
	kernel.SDKError
	Code ErrorCode
}

func NewError(message string, code ErrorCode) *Error {
	retryable := code == CodeTimeout || code == CodeClosed || code == CodeNotConnected
	return &Error{SDKError: kernel.SDKError{Message: message, Retryable: retryable}, Code: code}
}

func (e *Error) Name() string { return "McpError" } // the name core/ts uses

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return &e.SDKError
}

func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return e != nil && ok && t != nil && (t.Code == "" || t.Code == e.Code)
}
```

Tests match an error by its code: `errors.Is(err, &variable.Error{Code: variable.CodeAlreadyExists})`.

### 5.3 Other rules

- **Typed-nil trap:** a function returning `error` returns a literal `nil`, never a nil `*Error`.
- **Sentinels:** use `ErrX` when callers match the error and `errX` when they only see it. Plain internal errors start with the package name: `errors.New("variablehub: the persistence variable store is not configured")`.
- **User-facing text:** `core/ts` uses some capitalised messages, and Go keeps them. Mark such a line with `//nolint:staticcheck // a user-facing message, capitalised`.
- **No `panic`:** forbidigo bans it outside tests and `conformance/`. Background code recovers a panic and reports it through `internal/redact.Panic`, which never logs the payload.
- **Cancellation is a result:** a turn cancelled through `ctx` returns a result with `Aborted == true` and a nil error.

---

## 6. Context, Goroutines and Dispose

### 6.1 Never store a ctx

golangci-lint `contextcheck` flags a ctx kept in a struct field and then passed on. Pass the ctx to each method instead, or return a derived one:

```go
// components/agent/agentloop/run_state.go
// runState is everything one Run call carries from step to step.
// ... A ctx is never a field; every method that touches a store
// takes it as a parameter (a stored ctx is a contextcheck finding and a contract
// hazard).
```

### 6.2 Lifetime context

Work that must outlive the request (memory passes, job workers, MCP connections) runs on the agent's lifetime context. That context derives from `context.Background()`, so it does not carry the request's values. Mark each such line, and give the reason:

```go
// components/agent/agent.go
lifetime: lifetime, //nolint:contextcheck // the lifetime derives from Background on purpose (10-SECURITY UF-3)
```

Use `context.WithoutCancel(ctx)` for a write that must finish after the caller cancels (conversation writes).

### 6.3 Locks

- Name the mutex `mu`. Use `sync.RWMutex` when reads dominate, and add a purpose prefix when one type has several (`opMu`, `disposeMu`). Say in the field comment which fields the mutex guards.
- A method that expects the caller to hold the lock ends in `Locked`, and its doc says "The caller holds mu." (`channel_manager.go`). `variablehub.createLocked` takes the lock itself; that is an exception.
- Never publish an event, call a subscriber or call another hub while you hold your own lock. Copy what you need, unlock, then act (`SandboxHub.Dispose` copies `h.unsubscribe` and `h.runners` before it unlocks).

### 6.4 Dispose

Everything that starts a goroutine or holds a subscription has `Dispose(ctx context.Context) error`. Dispose is idempotent, stops new work, cancels running work and waits for it within `ctx`.

```go
// components/agent/agent.go
func (a *Agent) dispose(ctx context.Context, removeData bool) error {
	a.disposeMu.Lock()
	if a.disposeDone != nil {
		done := a.disposeDone
		a.disposeMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
		return a.removeDataAgain(ctx, removeData)
	}
	done := make(chan struct{})
	a.disposeDone = done
	a.disposeMu.Unlock()
	defer close(done)
	// ... stop channels, jobs, turns; collect errs; errors.Join(errs...)
}
```

`AgentCore.Dispose` disposes the agents in parallel, then cleans up the hubs, giving each step its own time budget (`disposeStepTimeout`). Plugins expose the optional hooks `kernel.Initializer` and `kernel.Disposer`. Call those hooks through `kernel.Initialize(ctx, p)` and `kernel.Dispose(ctx, p)`, which also accept a nil `p`.

---

## 7. Events

The bus is `events.Bus` (`components/events/types.go`); `events.Dispatcher` is the in-memory implementation. Publishing is synchronous: `Publish` returns once every handler has returned. A panicking handler is recovered and logged, and the other handlers still run.

**Declaring a kind:**

```go
// components/events/kinds.go
VariableCreated = Kind[VariableChangedPayload]{Name: "variable:created"}
```

When you add a kind, put its payload struct (with `json` tags) in `types_payloads.go`, add the name to `KindNames()` (update the count note in its doc), and add a case to the table in `components/events/typed_test.go`.

**Publishing**, outside your locks, with the call's ctx:

```go
// components/variablehub/hub.go
func (h *VariableHub) publish(ctx context.Context, k events.Kind[events.VariableChangedPayload], v variable.Info, valueChanged *bool) {
	if h.events == nil {
		return
	}
	events.Publish(ctx, h.events, k, "", events.VariableChangedPayload{Name: v.Name, OwnerAgentID: v.OwnerAgentID, ValueChanged: valueChanged})
}
```

**Subscribing:** keep the `Unsubscribe` and call it in `Dispose`:

```go
// components/sandboxhub/hub.go
h.unsubscribe = events.SubscribeCtx(b, events.AgentRemoved, func(ctx context.Context, _ kernel.Event, p events.AgentRemovedPayload) {
	if err := h.ReleaseAgentData(ctx, p.AgentID); err != nil {
		h.log().Warn("sandbox: could not delete the agent's sandbox files", "agent", p.AgentID, "error", err)
	}
})
```

Use an event when another component reacts to a change you make: a deleted skill is disabled for every agent, and a removed agent's sandbox data is released. Do not add a direct call from the hub to that component.

---

## 8. Wire JSON and JS Semantics

- **JSON:** `kernel.EncodeJSON(v)` and `internal/jsonx.Marshal` produce the same bytes as `JSON.stringify`: no HTML escaping, and U+2028/2029 handled the same way. `json.Marshal` and `json.NewEncoder` are banned by forbidigo and `TestNoStdlibMarshalOnWirePaths`. Only `internal/jsonx` wraps `encoding/json`.
- **Tags:** exported fields of exported structs in `wirePackages` (`kernel`, `events`, `trace`, `sandboxhub`, `toolhub`, `llmhub`, `persistence`, `profile`, `memory`, `skill`, `artifact`) need `json` tags (`TestWireStructsHaveJSONTags`). A struct that is never sent goes in `nonWireTypes`.
- **Ordered objects:** use `kernel/ordered.Object` when key order is part of the output.
- **JS behaviour:** use `internal/jsstr` and `kernel.UTF16Len`:

| JS | Go |
|----|----|
| `s.length` | `kernel.UTF16Len(s)`; `jsstr.TruncateUTF16(s, n)` |
| `trim()`, whitespace split | `jsstr.Trim`, `TrimStart`, `TrimEnd`, `Fields` |
| `toLowerCase()`, `\p{P}` | `jsstr.ToLower`, `jsstr.IsPunct` (V8 Unicode 16 tables) |
| `parseInt`, `Date.parse`, `toFixed`, `Math.round` | `jsstr.ParseInt`, `ParseDate`, `ToFixed`, `Round` |
| `localeCompare` | `jsstr.LocaleCompare` |

`internal/jsstr` must not use Go's `unicode` tables, `regexp`, `strings.ToUpper` or `strings.EqualFold` (`TestGeneratedTablesComparable`). Go 1.25 and the `stable` toolchain ship different Unicode versions, so a result would change with the toolchain. Background: `.knowledge/concepts/js-semantics-in-go.md`.

---

## 9. Testing & Checks Before Committing

### 9.1 Test style

- The standard `testing` package only, with `t.Fatal`/`t.Errorf` and `t.Context()`. testify is not a dependency.
- The default is an external test package (`package variablehub_test`). Use `x_internal_test.go` (package-internal) or `export_test.go` (test hooks) only when you need the internals.
- `testing` may be imported by non-test code only in `conformance`, `conformance/internal/check`, `internal/wiretest`, `internal/clonecheck`, `internal/streamcheck`, `internal/servicecheck` and `internal/llmtest` (`testingAllowed`). Test files may import one external module, `go.uber.org/goleak`.

### 9.2 goleak and synctest

Every test package has exactly one `TestMain` that verifies goroutine leaks:

```go
// main_test.go (every test package)
// TestMain fails the package if any test leaves a goroutine running. goleak is
// never called inside a testing/synctest bubble: there it would report the
// bubble's own goroutines.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
```

Use `testing/synctest` for timers, retries, backoff and schedulers. Inside the bubble, time is virtual and exact:

```go
// aecmock/scripted_provider_test.go
synctest.Test(t, func(t *testing.T) {
	p := aecmock.NewScriptedProvider("scripted", []aecmock.ScriptedTurn{{Content: "never"}},
		aecmock.WithCallHook(func(ctx context.Context, _ int) { <-ctx.Done() }))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	time.AfterFunc(40*time.Millisecond, cancel)
	start := time.Now()
	_, err := p.Chat(ctx, nil, llmhub.ModelOptions{})
	// ... errors.Is(err, context.Canceled); time.Since(start) == 40ms
})
```

Never assert on the process-wide `runtime.NumGoroutine`.

### 9.3 Architecture guards (`tests/arch`)

`tests/arch/main_test.go` changes to the module root before the tests run.

| File | What it enforces |
|------|------------------|
| `arch_test.go` | `layerTable`: every package is listed, and it imports only its allowed module packages; no package imports the root; `testing` in non-test code only where allowed |
| `deps_test.go` | `go 1.25.0` with no `toolchain` line; no dependency raises the floor; the root and the default packages link no vendor SDK and neither sandbox backend |
| `vendor_test.go` | `vendorAllowed` / `testVendorAllowed`: each provider leaf imports only its own vendor module |
| `hostaccess_test.go` | stores, hubs, the loop, the agent and the built-in tools reach no host APIs; files go through `sandboxhub.View` (web tools may use `net`, `net/http`) |
| `process_test.go` | `os/exec`, `syscall`, `plugin`, `os.StartProcess` only in `sandboxhub/host`, `sandboxhub/docker`, `mcphub/stdio` |
| `llmtree_test.go` | `llmhub` and `internal/llmtransport` cannot read the environment or files |
| `wire_test.go` | no `json.Marshal` / `json.NewEncoder` on wire paths; `json` tags on wire structs |
| `internalleak_test.go` | the exported API of `conformance` and `aecmock` names no `internal` type |
| `goleak_test.go` | every test package has a `TestMain` that calls `goleak.VerifyTestMain` |

### 9.4 Conformance, aecmock, golden data and the API snapshot

- **conformance:** one entry function per contract, taking `*testing.T` and a factory (`SessionStore`, `MessageStore`, `AgentStore`, `JobStore`, `SecretStore`, `EventBus`, `Provider`, `ToolPolicy`, `SandboxView`, `AgentLoop`, ...). `server/go` runs them on its Postgres and SQLite stores.

  ```go
  // conformance/sessionstore_test.go
  conformance.SessionStore(t, func(_ *testing.T) persistence.SessionStore {
  	return aecmock.NewInMemorySessionStore(nil)
  })
  ```

- **aecmock:** fakes for full turns without a network: `NewScriptedProvider`, `NewMockProvider`, `NewScriptedInteraction`, `NewInMemoryProvider` (sandbox), `NewInMemorySessionStore`. `tests/e2e` registers a scripted provider through `llmhub.NewRegistry()` and `aec.WithProviderRegistry(reg)`.
- **Golden data:** `tests/testdata/golden` holds frozen scenario files that tests compare against (`...MatchesGolden`). Edit them by hand in the same commit as a deliberate behaviour change. `tests/testdata/written` holds Go-written records; refresh them with `make written` (`AEC_WIRE_UPDATE=1`) and review the diff. These files, the embedded essential skills and the Docker helper are `-text` in `.gitattributes`, so never let an editor or script change their line endings.
- **API snapshot:** `TestAPISnapshot` compares the root API with `tests/testdata/api/aec.txt`. After an intended change, run `make api` (`go test -run TestAPISnapshot -update .`) and commit the reviewed diff.
- **Opt-in suites:** `make docker-test` (`AEC_DOCKER_TESTS=1`, needs Docker), `make live-test` (`RUN_LIVE_TESTS=1`).

### 9.5 Checks before committing

Run them from `core/go`:

```bash
make check                     # go mod tidy -diff, go build, go vet + GOOS=windows go vet, golangci-lint run, go test -count=1
make race                      # go test -race -count=1 ./...  (needs cgo)
make racecheck                 # the same in a golang:1.25 container, for Windows without cgo
make fmt                       # golangci-lint fmt: gofumpt + goimports
make api-check                 # when the root API may have changed
make ci                        # what the core-go CI job runs: adds the consumer smoke test and -race
```

The same steps without make:

```bash
go mod tidy -diff
go build ./...
go vet ./...
GOOS=windows go vet ./...
golangci-lint run ./...        # CI pins v2.14.0; a CI-only finding is often a local version difference
go test -race ./...
bash scripts/smoke/smoke.sh    # a clean Go 1.25 module can require the SDK and build
```

CI (`.github/workflows/ci.yml`, job `core-go`) runs these on Go `1.25.x` and `stable` with `GOTOOLCHAIN=local`. Job `core-go-docker` runs the Docker tests. Before a release, follow the checklist in `RELEASE.md` (`make preflight`).

---

## Key Rules Summary

### 🚫 NEVER DO

1. **Never write private data in `core/go`.** It is published to a public mirror.
2. **Never re-export from the root `aec` package**, or put feature logic there or in `Agent`.
3. **Never add a package without its `layerTable` row**, or let the root link a provider, `sandboxhub/host` or `sandboxhub/docker`.
4. **Never store a `ctx` in a struct field.** Pass it as a parameter; mark deliberate lifetime contexts with `//nolint:contextcheck // reason`.
5. **Never start a goroutine without a `Dispose(ctx)` that stops it and waits.**
6. **Never use `json.Marshal` / `json.NewEncoder`** for wire output, or Go's `unicode` tables for JS behaviour.
7. **Never use `fmt.Print*` or `panic`** in SDK code, or reach the host outside the sandbox backends.
8. **Never return a typed-nil error pointer**, or log an error's cause.
9. **Never publish an event or call out while holding your own lock.**
10. **Never reformat, re-encode or regenerate `-text` fixtures** without reviewing the diff, and never commit CRLF Go files.
11. **Never rewrite or delete a comment** when behaviour changes: add an `Update (A-xxx):` line.

### ✅ ALWAYS DO

1. **Always put a contract with its owner** (`types_<topic>.go`, or a type-only leaf in the hub's folder).
2. **Always use functional options** that ignore nil and typed-nil values, and name the default in the doc comment.
3. **Always return typed errors** that embed `kernel.SDKError`, with stable codes and `Name()`, `Unwrap()` and `Is()`.
4. **Always announce cross-component changes as typed events** and unsubscribe in `Dispose`.
5. **Always add `main_test.go` with goleak** to a new test package, and use `testing/synctest` for time.
6. **Always add a `conformance` suite** for a new store contract, and use `aecmock` fakes in end-to-end tests.
7. **Always keep the `Use*` lists in `aec.go` and `kernel/plugin.go` in step**, and refresh the API snapshot after an intended root API change.
8. **Always port a change to `core/ts`** (and from it) with the same structure and names (root `AGENTS.md`).
9. **Always run** `make check` and `make race` (or `make racecheck`) before committing.

---
