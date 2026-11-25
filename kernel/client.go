package kernel

import (
	"slices"
	"strings"
)

// ---------------------------------------------------------------------------
// A-233: the client a turn comes from - where the user reads the reply. A web or desktop
// chat shows previews and service:// links in a panel next to the chat; a terminal app,
// a chat app (channel) and a job's run have no such panel, so tools and the system
// message give plain URLs there. The host says which one on each turn
// (agent.WithChatClient); unknown ("") = a panel (what every host had before A-233).
// (core/ts: kernel/client-surface.ts.)
// ---------------------------------------------------------------------------

// ClientSurface is where the user reads the turn's reply; "" means unknown.
type ClientSurface string

// The client surfaces (A-233).
const (
	ClientWeb      ClientSurface = "web"
	ClientDesktop  ClientSurface = "desktop"
	ClientTerminal ClientSurface = "terminal"
	ClientChannel  ClientSurface = "channel"
	ClientJob      ClientSurface = "job"
)

// ClientSurfaces returns every ClientSurface, for hosts that check a request's value.
// Every call returns a fresh slice.
func ClientSurfaces() []ClientSurface {
	return []ClientSurface{ClientWeb, ClientDesktop, ClientTerminal, ClientChannel, ClientJob}
}

// IsClientSurface reports whether value names a ClientSurface.
func IsClientSurface(value string) bool {
	return slices.Contains(ClientSurfaces(), ClientSurface(value))
}

// HasPreviewPanel reports whether the client shows previews and services live next to
// the chat (and opens service:// and artifact links): true for web and desktop, and
// when the host did not say.
func HasPreviewPanel(client ClientSurface) bool {
	return client == "" || client == ClientWeb || client == ClientDesktop
}

// ClientNote is the system message's note on the client (<client>); "" when it needs
// none (a client with a preview panel, or unknown). Channels and jobs have their own
// notes.
func ClientNote(client ClientSurface) string {
	if client != ClientTerminal {
		return ""
	}
	return strings.Join([]string{
		"<client>",
		"The user is in a terminal app: there is no preview panel next to the chat, and service:// and artifact links do not open there.",
		"Give plain URLs and file paths instead (http://127.0.0.1:<port> for a server running on the user's computer).",
		"</client>",
	}, "\n")
}
