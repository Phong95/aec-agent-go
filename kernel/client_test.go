package kernel

import (
	"strings"
	"testing"
)

// A-233: the client surface (core/ts: runner-awareness.test.ts).
func TestClientSurface(t *testing.T) {
	for _, c := range []ClientSurface{"", ClientWeb, ClientDesktop} {
		if !HasPreviewPanel(c) {
			t.Errorf("HasPreviewPanel(%q) = false", c)
		}
	}
	for _, c := range []ClientSurface{ClientTerminal, ClientChannel, ClientJob} {
		if HasPreviewPanel(c) {
			t.Errorf("HasPreviewPanel(%q) = true", c)
		}
	}
	if !IsClientSurface("terminal") || IsClientSurface("tv") || IsClientSurface("") {
		t.Error("IsClientSurface is wrong")
	}
	if note := ClientNote(ClientTerminal); !strings.HasPrefix(note, "<client>\n") || !strings.HasSuffix(note, "\n</client>") {
		t.Errorf("ClientNote(terminal) = %q", note)
	}
	for _, c := range []ClientSurface{"", ClientWeb, ClientChannel, ClientJob} {
		if note := ClientNote(c); note != "" {
			t.Errorf("ClientNote(%q) = %q", c, note)
		}
	}
}
