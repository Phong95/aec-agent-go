package claudeagent

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sync"
	"time"

	"github.com/Phong95/aec-agent-go/components/toolhub"
	"github.com/Phong95/aec-agent-go/internal/jsonx"
	"github.com/Phong95/aec-agent-go/kernel"
)

const (
	toolPrefix = "mcp__" + toolServerName + "__"
	// maxToolName is the longest tool name Claude accepts, the prefix included.
	maxToolName = 64
)

var (
	plainToolName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	oddToolChars  = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
)

// mcpToolName is the name a tool has on the MCP server: its own, or a short one with a hash
// when it does not fit.
func mcpToolName(name string) string {
	limit := maxToolName - len(toolPrefix)
	if len(name) <= limit && plainToolName.MatchString(name) {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	short := oddToolChars.ReplaceAllString(name, "_")
	if len(short) > limit-11 {
		short = short[:limit-11]
	}
	return short + "_" + hex.EncodeToString(sum[:])[:10]
}

// toolServer is the agent's tools as an MCP server for one claude, spoken over its stdin and
// stdout (A-247). A tools/call is not run here: it waits until the agent loop - which
// approved and ran the call - brings the result in the next Stream (deliver).
type toolServer struct {
	mu     sync.Mutex
	tools  []toolhub.Definition
	listed string
	// results wait for their call, calls for their result.
	results map[string]object
	calls   map[string]func(object)
	// read is closed when claude got the tool list again; nil when nobody waits for it.
	read chan struct{}
}

func newToolServer(tools []toolhub.Definition) *toolServer {
	s := &toolServer{results: map[string]object{}, calls: map[string]func(object){}}
	s.setTools(tools)
	return s
}

// originalName is the agent's name of a tool claude calls; "" for one it was not offered.
func (s *toolServer) originalName(claudeName string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tools {
		if toolPrefix+mcpToolName(t.Name) == claudeName {
			return t.Name
		}
	}
	return ""
}

// setTools replaces the tools; changed says that claude has to read the list again.
func (s *toolServer) setTools(tools []toolhub.Definition) (changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = tools
	b, _ := jsonx.Marshal(s.listLocked())
	changed = string(b) != s.listed
	s.listed = string(b)
	return changed
}

// nextList returns a channel that is closed once claude got the tool list again.
func (s *toolServer) nextList() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.read = make(chan struct{})
	return s.read
}

// listSent is called after the answer to a tools/list was sent.
func (s *toolServer) listSent() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.read != nil {
		close(s.read)
		s.read = nil
	}
}

// deliver hands over the results of the calls claude waits for. A call may still be on its
// way.
func (s *toolServer) deliver(results []kernel.ToolResult) {
	for _, r := range results {
		result := mcpResult(r)
		s.mu.Lock()
		call := s.calls[r.ToolCallID]
		delete(s.calls, r.ToolCallID)
		if call == nil {
			s.results[r.ToolCallID] = result
		}
		s.mu.Unlock()
		if call != nil {
			call(result)
		}
	}
}

// clear forgets waiting calls and results nobody asked for (after an interrupt).
func (s *toolServer) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.calls)
	clear(s.results)
}

// handle answers one MCP message through respond, at once or, for a tools/call, when its
// result comes. It never blocks.
func (s *toolServer) handle(m *rpcRequest, respond func(object)) {
	switch m.Method {
	case "initialize":
		version := m.Params.ProtocolVersion
		if version == "" {
			version = "2025-06-18"
		}
		respond(object{
			"protocolVersion": version,
			"capabilities":    object{"tools": object{"listChanged": true}},
			"serverInfo":      object{"name": toolServerName, "version": "1.0.0"},
		})
	case "tools/list":
		s.mu.Lock()
		list := s.listLocked()
		s.mu.Unlock()
		respond(object{"tools": list})
		s.listSent()
	case "tools/call":
		// Always matched by the id of the model's tool call, never by order.
		id, _ := m.Params.Meta["claudecode/toolUseId"].(string)
		if id == "" {
			respond(object{"content": []object{{"type": "text", "text": "This tool call has no id."}}, "isError": true})
			return
		}
		s.mu.Lock()
		ready, ok := s.results[id]
		if ok {
			delete(s.results, id)
		} else {
			s.calls[id] = respond
		}
		s.mu.Unlock()
		if ok {
			respond(ready)
		}
	default:
		respond(object{})
	}
}

func (s *toolServer) listLocked() []object {
	list := make([]object, 0, len(s.tools))
	for _, t := range s.tools {
		list = append(list, object{
			"name":        mcpToolName(t.Name),
			"description": t.Description,
			"inputSchema": t.Parameters,
			// The harness limits tool output already: without this a long result is cut to
			// its first 2 KB.
			"_meta": object{"anthropic/maxResultSizeChars": 500_000, "anthropic/alwaysLoad": true},
		})
	}
	return list
}

func mcpResult(r kernel.ToolResult) object {
	text := r.Content
	if text == "" {
		text = "(no output)"
	}
	content := []object{{"type": "text", "text": text}}
	for _, img := range r.Images {
		content = append(content, object{"type": "image", "data": img.Data, "mimeType": img.MIMEType})
	}
	result := object{"content": content}
	if r.IsError != nil && *r.IsError {
		result["isError"] = true
	}
	return result
}

// toolListTimeout is how long claude may take to read a changed tool list.
const toolListTimeout = 3 * time.Second
