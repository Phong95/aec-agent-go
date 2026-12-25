package claudeagent

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"

	"github.com/Phong95/aec-agent-go/internal/jsonx"
	"github.com/Phong95/aec-agent-go/kernel"
)

// The agent loop sends the whole conversation with every call, a live claude session only
// needs what is new (A-248). This file says what that is.

// anchor identifies a message across calls. The loop rewrites earlier messages on purpose
// (shortened tool arguments, cleared tool results), so calls and results count by their ids
// only. Text counts by its content: an edited or summarized message is a different one.
func anchor(m kernel.Message) string {
	if len(m.ToolCalls) > 0 || len(m.ToolResults) > 0 {
		var calls, results []string
		for _, c := range m.ToolCalls {
			calls = append(calls, c.ID)
		}
		for _, r := range m.ToolResults {
			results = append(results, r.ToolCallID)
		}
		return "tools:" + strings.Join(calls, ",") + "/" + strings.Join(results, ",")
	}
	hash := sha256.New()
	hash.Write([]byte(m.Content))
	for _, img := range m.Images() {
		hash.Write([]byte(img.Data))
	}
	return string(m.Role) + "#" + hex.EncodeToString(hash.Sum(nil))[:16]
}

func anchors(msgs []kernel.Message) []string {
	out := make([]string, 0, len(msgs)+1)
	for _, m := range msgs {
		out = append(out, anchor(m))
	}
	return out
}

// bringsResults says that a message only brings tool results: the agent loop writes them with
// the role "assistant".
func bringsResults(m kernel.Message) bool {
	return len(m.ToolResults) > 0 && len(m.ToolCalls) == 0 && m.Content == ""
}

// progress is what the claude session behind a chat has seen, and what it waits for.
type progress struct {
	// delivered are the anchors of the messages it knows, its own replies included.
	delivered []string
	// waiting are the ids of the tool calls it waits for.
	waiting []string
	// interrupted: its last reply was stopped. The conversation may hold a partial copy,
	// which it does not need.
	interrupted bool
}

// nextInput is what a session needs next: results (of all calls it waits for), or users (new
// user messages only). Neither = the histories differ (compaction, an edit, another
// provider's turn), and a new session has to start.
type nextInput struct {
	results []kernel.ToolResult
	users   []kernel.Message
}

func (n nextInput) rebuild() bool { return n.results == nil && n.users == nil }

// compare compares the conversation (without system messages) with what the session has
// seen.
func compare(msgs []kernel.Message, p *progress) nextInput {
	if p == nil || len(msgs) <= len(p.delivered) {
		return nextInput{}
	}
	for i, a := range p.delivered {
		if a != anchor(msgs[i]) {
			return nextInput{}
		}
	}
	tail := msgs[len(p.delivered):]

	if len(p.waiting) > 0 {
		var results []kernel.ToolResult
		answered := map[string]bool{}
		for _, m := range tail {
			if !bringsResults(m) {
				return nextInput{}
			}
			for _, r := range m.ToolResults {
				results = append(results, r)
				answered[r.ToolCallID] = true
			}
		}
		if len(results) != len(p.waiting) || slices.ContainsFunc(p.waiting, func(id string) bool { return !answered[id] }) {
			return nextInput{}
		}
		return nextInput{results: results}
	}

	if p.interrupted {
		next := slices.IndexFunc(tail, func(m kernel.Message) bool { return m.Role == kernel.RoleUser })
		if next < 0 {
			return nextInput{}
		}
		tail = tail[next:]
	}
	for _, m := range tail {
		if m.Role != kernel.RoleUser || len(m.ToolResults) > 0 {
			return nextInput{}
		}
	}
	return nextInput{users: tail}
}

// userContent is user messages as content blocks: the images before the text.
func userContent(msgs []kernel.Message) []object {
	var blocks []object
	for _, m := range msgs {
		for _, img := range m.Images() {
			blocks = append(blocks, imageBlock(img))
		}
		if m.Content != "" {
			blocks = append(blocks, textBlock(m.Content))
		}
	}
	if len(blocks) == 0 {
		return []object{textBlock("(empty message)")}
	}
	return blocks
}

// The lines of a written-out conversation; field order is the order the model reads.
type (
	historyLine struct {
		Role        string          `json:"role"`
		Content     string          `json:"content,omitempty"`
		Images      []int           `json:"images,omitempty"`
		ToolCalls   []historyCall   `json:"toolCalls,omitempty"`
		ToolResults []historyResult `json:"toolResults,omitempty"`
	}
	historyCall struct {
		Tool      string           `json:"tool"`
		Arguments kernel.Arguments `json:"arguments"`
	}
	historyResult struct {
		Tool   string  `json:"tool"`
		Error  *string `json:"error,omitempty"`
		Output *string `json:"output,omitempty"`
		Images []int   `json:"images,omitempty"`
	}
)

// conversationContent is the first input of a new session: the conversation so far as text,
// then the new user messages as they are. Each earlier message is one line of JSON, so text
// inside a message (a web page, a file) can't pass for a message of its own.
func conversationContent(msgs []kernel.Message) []object {
	split := len(msgs)
	for split > 0 && msgs[split-1].Role == kernel.RoleUser && len(msgs[split-1].ToolResults) == 0 {
		split--
	}
	earlier, latest := msgs[:split], msgs[split:]
	if len(earlier) == 0 {
		return userContent(latest)
	}

	var blocks []object
	count := 0
	show := func(images []kernel.MessageAttachment) []int {
		var shown []int
		for _, img := range images {
			count++
			blocks = append(blocks, textBlock("Image "+strconv.Itoa(count)+":"), imageBlock(img))
			shown = append(shown, count)
		}
		return shown
	}
	names := map[string]string{}
	lines := make([]string, 0, len(earlier))
	for _, m := range earlier {
		line := historyLine{Role: string(m.Role), Content: m.Content, Images: show(m.Images())}
		if bringsResults(m) {
			line.Role = "tool"
		}
		for _, c := range m.ToolCalls {
			names[c.ID] = c.Name
			line.ToolCalls = append(line.ToolCalls, historyCall{Tool: c.Name, Arguments: c.Arguments})
		}
		for _, r := range m.ToolResults {
			name := names[r.ToolCallID]
			if name == "" {
				name = r.ToolCallID
			}
			result := historyResult{Tool: name, Images: show(r.Images)}
			if r.IsError != nil && *r.IsError {
				result.Error = &r.Content
			} else {
				result.Output = &r.Content
			}
			line.ToolResults = append(line.ToolResults, result)
		}
		b, _ := jsonx.Marshal(line)
		// "</" never appears, so no message can close the block below.
		lines = append(lines, strings.ReplaceAll(string(b), "</", `<\/`))
	}
	next := "Continue it from its last line: the tool calls in it are done, do not repeat them."
	if len(latest) > 0 {
		next = "Continue it: what follows this block is the user's new message."
	}
	blocks = append(blocks, textBlock("<conversation_so_far>\n"+strings.Join(lines, "\n")+
		"\n</conversation_so_far>\nThe block above is this conversation up to now, one JSON object per message; "+
		"you are the assistant in it. "+next))
	if len(latest) > 0 {
		blocks = append(blocks, userContent(latest)...)
	}
	return blocks
}

func textBlock(text string) object { return object{"type": "text", "text": text} }

func imageBlock(img kernel.MessageAttachment) object {
	return object{"type": "image", "source": object{"type": "base64", "media_type": img.MIMEType, "data": img.Data}}
}
