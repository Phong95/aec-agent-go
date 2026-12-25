package claudeagent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// The fake claude, the same as core/ts tests/fixtures/claude-agent/fake-claude.mjs:
//
//	<test binary> fake-claude sim <state dir> [version] [signed-out]   answers by simple rules
//	<test binary> fake-claude replay <recording.jsonl>                 plays a recording back
//
// The provider's own arguments follow. The state dir holds starts.jsonl (one line per start)
// and the saved sessions, so --resume works.
const fakeMarker = "fake-claude"

type fakeStart struct {
	Args   []string `json:"args"`
	Prompt string   `json:"prompt"`
	Env    []string `json:"env"`
	PID    int      `json:"pid"`
}

type fake struct {
	version string
	args    []string
	out     sync.Mutex
}

func fakeClaude(argv []string) int {
	mode, target, rest := argv[0], argv[1], argv[2:]
	f := &fake{version: "2.1.358"}
	if len(rest) > 0 && strings.HasPrefix(rest[0], "2.") {
		f.version, rest = rest[0], rest[1:]
	}
	signedOut := len(rest) > 0 && rest[0] == "signed-out"
	if signedOut {
		rest = rest[1:]
	}
	f.args = rest
	switch {
	case rest[0] == "--version":
		fmt.Println(f.version + " (Claude Code)")
	case rest[0] == "auth":
		if signedOut {
			fmt.Println(`{"loggedIn":false,"subscriptionType":null}`)
			return 1
		}
		fmt.Println(`{"loggedIn":true,"email":"someone@example.com","subscriptionType":"max"}`)
	case mode == "replay":
		f.replay(target)
	default:
		return f.simulate(target)
	}
	return 0
}

func (f *fake) flag(name string) string {
	if i := slices.Index(f.args, name); i >= 0 {
		return f.args[i+1]
	}
	return ""
}

func (f *fake) write(v any) {
	b, _ := json.Marshal(v)
	f.out.Lock()
	defer f.out.Unlock()
	_, _ = os.Stdout.Write(append(b, '\n'))
}

func (f *fake) respond(id string, response object) {
	f.write(object{"type": "control_response", "response": object{"subtype": "success", "request_id": id, "response": response}})
}

func (f *fake) event(e object) {
	f.write(object{"type": "stream_event", "parent_tool_use_id": nil, "event": e})
}

func (f *fake) block(index int, start object, deltas ...object) {
	f.event(object{"type": "content_block_start", "index": index, "content_block": start})
	for _, d := range deltas {
		f.event(object{"type": "content_block_delta", "index": index, "delta": d})
	}
	f.event(object{"type": "content_block_stop", "index": index})
}

func fakeUsage(output int) object {
	return object{"input_tokens": 2, "cache_read_input_tokens": 100, "cache_creation_input_tokens": 10, "output_tokens": output}
}

func (f *fake) start() {
	f.event(object{"type": "message_start", "message": object{"usage": fakeUsage(1)}})
}

func (f *fake) stop(reason string) {
	f.event(object{"type": "message_delta", "delta": object{"stop_reason": reason}, "usage": fakeUsage(7)})
	f.event(object{"type": "message_stop"})
}

func (f *fake) say(text string) {
	f.start()
	f.block(0, object{"type": "text"}, object{"type": "text_delta", "text": text})
	f.stop("end_turn")
}

func (f *fake) result(extra object) {
	r := object{"type": "result", "subtype": "success", "is_error": false, "result": ""}
	for k, v := range extra {
		r[k] = v
	}
	f.write(r)
}

// stdinLine is what the fake reads.
type stdinLine struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype string `json:"subtype"`
		Model   string `json:"model"`
		Message struct {
			Method string `json:"method"`
		} `json:"message"`
	} `json:"request"`
	Message struct {
		Content []struct{ Type, Text string } `json:"content"`
	} `json:"message"`
	Response struct {
		Response struct {
			MCP struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
			} `json:"mcp_response"`
		} `json:"response"`
	} `json:"response"`
}

func readStdin(each func(stdinLine)) {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		var m stdinLine
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			panic(err)
		}
		each(m)
	}
}

func (f *fake) simulate(dir string) int {
	check := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	check(os.MkdirAll(dir, 0o700))
	prompt, err := os.ReadFile(f.flag("--system-prompt-file"))
	check(err)
	var env []string
	for _, kv := range os.Environ() {
		env = append(env, strings.SplitN(kv, "=", 2)[0])
	}
	line, _ := json.Marshal(fakeStart{Args: f.args, Prompt: string(prompt), Env: env, PID: os.Getpid()})
	starts, err := os.OpenFile(filepath.Join(dir, "starts.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	check(err)
	_, _ = starts.Write(append(line, '\n'))
	_ = starts.Close()

	id, seen := f.flag("--session-id"), []string{}
	if resume := f.flag("--resume"); resume != "" {
		id = resume
		saved, err := os.ReadFile(filepath.Join(dir, id+".json"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "No conversation found with session ID: "+id)
			return 1
		}
		check(json.Unmarshal(saved, &seen))
	}

	var mu sync.Mutex // guards the fields below
	model, turn, rpcID, serial := f.flag("--model"), 0, 0, 0
	var tools []string
	waiting := map[int]chan json.RawMessage{}
	rpc := func(method string, params object) json.RawMessage {
		mu.Lock()
		rpcID++
		n, reply := rpcID, make(chan json.RawMessage, 1)
		waiting[n] = reply
		mu.Unlock()
		f.write(object{"type": "control_request", "request_id": fmt.Sprintf("cc-%d", n), "request": object{
			"subtype": "mcp_message", "server_name": "aec",
			"message": object{"jsonrpc": "2.0", "id": n, "method": method, "params": params},
		}})
		return <-reply
	}
	list := func() {
		var listed struct{ Tools []struct{ Name string } }
		check(json.Unmarshal(rpc("tools/list", object{}), &listed))
		mu.Lock()
		defer mu.Unlock()
		tools = nil
		for _, t := range listed.Tools {
			tools = append(tools, t.Name)
		}
	}

	// reply is the "model": the last line of the user's text decides.
	reply := func(mine int, m stdinLine) {
		var parts []string
		for _, b := range m.Message.Content {
			if b.Type == "text" {
				parts = append(parts, b.Text)
			} else {
				parts = append(parts, "<"+b.Type+">")
			}
		}
		text := strings.Join(parts, "\n")
		seen = append(seen, text)
		all, _ := json.Marshal(seen)
		if id != "" {
			check(os.WriteFile(filepath.Join(dir, id+".json"), all, 0o600))
		}
		verb, arg, _ := strings.Cut(text[strings.LastIndex(text, "\n")+1:], " ")
		switch verb {
		case "die":
			os.Exit(3)
		case "hang":
			f.start()
			f.event(object{"type": "content_block_start", "index": 0, "content_block": object{"type": "text"}})
			f.event(object{"type": "content_block_delta", "index": 0, "delta": object{"type": "text_delta", "text": "partial"}})
			return // until an interrupt
		case "fail":
			if arg == "rate_limit" {
				f.write(object{"type": "rate_limit_event", "rate_limit_info": object{"status": "rejected", "rateLimitType": "five_hour", "resetsAt": 1800000000}})
			}
			f.write(object{"type": "assistant", "error": arg, "message": object{"content": []object{{"type": "text", "text": "failed: " + arg}}}})
			f.result(object{"is_error": true})
			return
		case "long":
			f.start()
			f.block(0, object{"type": "text"}, object{"type": "text_delta", "text": "cut"})
			f.stop("max_tokens")
			return // goes on by itself, until an interrupt
		case "call":
			// call <tool> <json>; <tool> <json>
			type call struct{ name, json, id string }
			var calls []call
			for part := range strings.SplitSeq(arg, "; ") {
				name, args, _ := strings.Cut(part, " ")
				serial++
				calls = append(calls, call{name, args, fmt.Sprintf("toolu_%d_%d", os.Getpid(), serial)})
			}
			f.start()
			f.block(0, object{"type": "thinking"}, object{"type": "thinking_delta", "thinking": "let me see"})
			for i, c := range calls {
				half := len(c.json) / 2
				f.block(i+1, object{"type": "tool_use", "id": c.id, "name": "mcp__aec__" + c.name},
					object{"type": "input_json_delta", "partial_json": c.json[:half]}, object{"type": "input_json_delta", "partial_json": c.json[half:]})
			}
			f.stop("tool_use")
			var answers []string
			for _, c := range calls {
				mu.Lock()
				offered := slices.Contains(tools, c.name)
				mu.Unlock()
				if !offered {
					answers = append(answers, "no such tool")
					continue
				}
				var r struct {
					IsError bool
					Content []struct{ Type, Text string }
				}
				check(json.Unmarshal(rpc("tools/call", object{"name": c.name, "_meta": object{"claudecode/toolUseId": c.id}}), &r))
				mu.Lock()
				stopped := mine != turn
				mu.Unlock()
				if stopped {
					return
				}
				got := ""
				if r.IsError {
					got = "ERROR "
				}
				for _, b := range r.Content {
					if b.Type == "text" {
						got += b.Text
					} else {
						got += "<" + b.Type + ">"
					}
				}
				answers = append(answers, got)
			}
			mu.Lock()
			names := strings.Join(tools, ",")
			mu.Unlock()
			f.say("results: " + strings.Join(answers, ", ") + "; tools: " + names)
		case "seen":
			f.say(string(all))
		case "model":
			f.say(model + " " + f.flag("--effort"))
		default:
			f.say(arg)
		}
		f.result(nil)
	}

	readStdin(func(m stdinLine) {
		switch {
		case m.Type == "user":
			mu.Lock()
			turn++
			mine := turn
			mu.Unlock()
			go reply(mine, m)
		case m.Type == "control_response":
			mu.Lock()
			ch := waiting[m.Response.Response.MCP.ID]
			mu.Unlock()
			ch <- m.Response.Response.MCP.Result
		case m.Request.Subtype == "initialize":
			go func() {
				rpc("initialize", object{"protocolVersion": "2025-11-25"})
				list()
				hello := object{"account": object{"email": "someone@example.com"}, "models": []object{
					{"value": "default", "displayName": "Default"},
					{"value": "opus", "displayName": "Opus 5.6", "description": "Most capable", "supportedEffortLevels": []string{"low", "high"}},
					{"value": "claude-haiku-4-5", "displayName": "Haiku 4.5"},
				}}
				if f.version != "2.1.257" { // which does not report its version here
					hello["claude_code_version"] = f.version
				}
				f.respond(m.RequestID, hello)
			}()
		case m.Request.Subtype == "interrupt":
			mu.Lock()
			turn++
			mu.Unlock()
			f.respond(m.RequestID, object{})
			f.result(object{"subtype": "error_during_execution", "is_error": true})
		case m.Request.Subtype == "mcp_message":
			f.respond(m.RequestID, object{})
			go list()
		case m.Request.Subtype == "set_model":
			model = m.Request.Model
			f.respond(m.RequestID, object{})
		case m.Request.Subtype == "get_context_usage":
			window := 200_000
			if model == "opus" {
				window = 1_000_000
			}
			f.respond(m.RequestID, object{"rawMaxTokens": window})
		}
	})
	return 0
}

// replay writes what claude wrote, and waits where it had waited for us.
func (f *fake) replay(file string) {
	raw, err := os.ReadFile(file)
	if err != nil {
		panic(err)
	}
	type entry struct {
		In, Out map[string]any
	}
	str := func(m map[string]any, path ...string) string {
		for _, p := range path[:len(path)-1] {
			m, _ = m[p].(map[string]any)
		}
		s, _ := m[path[len(path)-1]].(string)
		return s
	}
	// A tool that answered at once did so before message_stop. The agent loop always answers
	// after it, so such an answer (and claude's note of it) is moved behind the message_stop.
	var events, held []entry
	called := false
	for line := range strings.Lines(string(raw)) {
		var e entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			panic(err)
		}
		if str(e.Out, "request", "message", "method") == "tools/call" {
			called = true
		}
		stop := str(e.Out, "event", "type") == "message_stop"
		if called && !stop && (str(e.In, "type") == "control_response" || (len(held) > 0 && str(e.Out, "type") == "user")) {
			held = append(held, e)
			continue
		}
		events = append(events, e)
		if stop {
			events = append(events, held...)
			held, called = nil, false
		}
	}

	input := make(chan stdinLine, 100)
	go func() {
		readStdin(func(m stdinLine) {
			if m.Request.Subtype == "initialize" {
				f.respond(m.RequestID, object{"claude_code_version": f.version})
				return
			}
			input <- m
		})
		os.Exit(0)
	}()
	var pending []stdinLine
	take := func(kind string) stdinLine {
		for {
			if i := slices.IndexFunc(pending, func(m stdinLine) bool { return m.Type == kind }); i >= 0 {
				m := pending[i]
				pending = slices.Delete(pending, i, i+1)
				return m
			}
			pending = append(pending, <-input)
		}
	}
	ids, handshake := map[string]string{}, map[string]bool{}
	for _, e := range events {
		if e.In != nil {
			if str(e.In, "request", "subtype") == "initialize" {
				handshake[str(e.In, "request_id")] = true
				continue
			}
			got := take(str(e.In, "type"))
			if got.Type == "control_request" {
				ids[str(e.In, "request_id")] = got.RequestID
			}
			continue
		}
		if e.Out == nil || handshake[str(e.Out, "response", "request_id")] {
			continue
		}
		if str(e.Out, "type") == "control_response" {
			e.Out["response"].(map[string]any)["request_id"] = ids[str(e.Out, "response", "request_id")]
		}
		f.write(e.Out)
	}
	select {} // until stdin closes
}
