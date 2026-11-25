package preview

import (
	"strings"
	"testing"

	"github.com/Phong95/aec-agent-go/components/sandboxhub"
	"github.com/Phong95/aec-agent-go/kernel"
)

// traitsView is a View that only answers Traits (the embedded nil interface makes any
// other call fail loudly).
type traitsView struct {
	sandboxhub.View
	traits sandboxhub.Traits
}

func (v traitsView) Traits() sandboxhub.Traits { return v.traits }

// A-233: where the user sees a service, by client and by where it runs (core/ts:
// runner-awareness.test.ts, the same texts).
func TestServiceShownText(t *testing.T) {
	runner := traitsView{traits: sandboxhub.Traits{Kind: sandboxhub.KindRemote}}
	sandbox := traitsView{traits: sandboxhub.Traits{Kind: sandboxhub.KindDocker, Isolated: true}}
	cases := []struct {
		env    sandboxhub.View
		client kernel.ClientSurface
		want   string
	}{
		{sandbox, kernel.ClientWeb, " " + emDash + " the user sees it live next to the chat."},
		{runner, kernel.ClientDesktop, " on the user's computer " + emDash + " the user sees it live next to the chat, and at http://127.0.0.1:3000/."},
		{runner, kernel.ClientTerminal, " on the user's computer: give the user http://127.0.0.1:3000/ to open it (their app has no preview panel)."},
	}
	for _, c := range cases {
		if got := serviceShownText(c.env, 3000, c.client); got != c.want {
			t.Errorf("serviceShownText(%s, %q) = %q, want %q", c.env.Traits().Kind, c.client, got, c.want)
		}
	}
	if got := serviceShownText(sandbox, 3000, kernel.ClientTerminal); !strings.Contains(got, "no preview panel and cannot reach that port") {
		t.Errorf("sandbox, terminal = %q", got)
	}
	link := kernel.ToolResultLink{URI: "service://web/", Name: "web", Type: "service"}
	if linkNoteFor(link, kernel.ClientWeb) == "" || linkNoteFor(link, kernel.ClientTerminal) != "" {
		t.Error("linkNoteFor is wrong")
	}
	if got := localURL(8080, "/docs"); got != "http://127.0.0.1:8080/docs" {
		t.Errorf("localURL = %q", got)
	}
}

// A-233: a preview for a client without a panel says what to give the user instead.
func TestWithoutPanel(t *testing.T) {
	if got := withoutPanel(&shown{label: "the service web", localURL: "http://127.0.0.1:3000/"}, false); got !=
		"The service web is ready, but the user's app has no preview panel next to the chat. It runs on the user's computer: give the user http://127.0.0.1:3000/ to open it." {
		t.Errorf("runner service = %q", got)
	}
	if got := withoutPanel(&shown{label: "site/index.html"}, false); !strings.Contains(got, "call again with public: true") {
		t.Errorf("page = %q", got)
	}
	if got := withoutPanel(&shown{label: "site/index.html"}, true); strings.Contains(got, "public: true") {
		t.Errorf("public page = %q", got)
	}
}
