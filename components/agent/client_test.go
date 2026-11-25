package agent_test

import (
	"context"
	"strings"
	"testing"

	"github.com/Phong95/aec-agent-go/components/agent"
	"github.com/Phong95/aec-agent-go/components/toolhub"
	"github.com/Phong95/aec-agent-go/kernel"
)

// A-233: the client of a turn reaches tools (toolhub.Context.Client) and the system
// message (<client>) while the turn runs. (core/ts: runner-awareness.test.ts.)

// clientEcho answers with the client its call saw ("-" for none).
type clientEcho struct{}

func (clientEcho) Name() string    { return "tool:client_probe" }
func (clientEcho) Version() string { return "1.0.0" }
func (clientEcho) Definition() toolhub.Definition {
	return toolhub.Definition{Name: "client_probe", Description: "probe", Parameters: toolhub.JSONSchema{Type: "object"}, Risk: toolhub.RiskReadOnly}
}

func (clientEcho) Execute(_ context.Context, _ kernel.Arguments, tc toolhub.Context) (toolhub.Output, error) {
	if tc.Client == "" {
		return toolhub.Output{Content: "-"}, nil
	}
	return toolhub.Output{Content: string(tc.Client)}, nil
}

func TestChatClientReachesToolsAndSystemMessage(t *testing.T) {
	e := newEnv(t)
	model := oneToolCallProvider(t, "one-tool-call", "client_probe")
	if err := e.llm.Register(model); err != nil {
		t.Fatal(err)
	}
	if err := e.tools.Register(clientEcho{}); err != nil {
		t.Fatal(err)
	}
	p := testProfile("client-agent")
	p.Provider = "one-tool-call"
	p.Tools = []string{"client_probe"}
	a := e.spawn(t, p)

	// systemHasNote reports whether every model call since `from` had the terminal note.
	systemHasNote := func(from int) (every, some bool) {
		every = true
		for _, c := range model.Calls()[from:] {
			has := len(c.Messages) > 0 && c.Messages[0].Role == kernel.RoleSystem && strings.Contains(c.Messages[0].Content, "<client>")
			every = every && has
			some = some || has
		}
		return every, some
	}

	cases := []struct {
		client   kernel.ClientSurface
		want     string
		wantNote bool
	}{
		{kernel.ClientTerminal, "terminal", true},
		{kernel.ClientWeb, "web", false},
		{"", "-", false},
	}
	for _, tc := range cases {
		s, err := a.StartSession(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		from := len(model.Calls())
		opts := []agent.ChatOption{agent.WithChatSession(s.ID)}
		if tc.client != "" {
			opts = append(opts, agent.WithChatClient(tc.client))
		}
		if _, err := a.Chat(t.Context(), "probe", opts...); err != nil {
			t.Fatal(err)
		}
		if got := lastToolResult(model); got != tc.want {
			t.Fatalf("client %q: the tool saw %q, want %q", tc.client, got, tc.want)
		}
		every, some := systemHasNote(from)
		if tc.wantNote && !every {
			t.Fatalf("client %q: a model call had no <client> note", tc.client)
		}
		if !tc.wantNote && some {
			t.Fatalf("client %q: a model call had a <client> note", tc.client)
		}
	}
}
