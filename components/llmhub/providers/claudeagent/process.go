package claudeagent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Phong95/aec-agent-go/internal/jsonx"
	"github.com/Phong95/aec-agent-go/kernel"
)

// This file runs the user's own claude program as a child process. It is the only one of
// the package that touches the host (processes, files, environment): see
// tests/arch/process_test.go and llmtree_test.go.

const (
	// stderrTail is how many of the last characters of claude's stderr are kept.
	stderrTail = 2_000
	// maxLine bounds one line from claude: a broken program must not fill memory.
	maxLine        = 64 << 20
	exitGrace      = 2 * time.Second
	controlTimeout = 30 * time.Second
)

// inheritedEnv are the host's environment variables claude gets: enough to find its login
// and reach the network. ANTHROPIC_API_KEY and ANTHROPIC_AUTH_TOKEN are left out on
// purpose: claude would use them instead of the user's Claude plan.
func inheritedEnv() []string {
	shared := []string{"CLAUDE_CONFIG_DIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "NODE_EXTRA_CA_CERTS"}
	if runtime.GOOS == "windows" {
		return append(shared, "APPDATA", "HOMEDRIVE", "HOMEPATH", "LOCALAPPDATA", "PATH", "PATHEXT", "PROCESSOR_ARCHITECTURE", "SYSTEMDRIVE", "SYSTEMROOT", "TEMP", "TMP", "USERNAME", "USERPROFILE", "PROGRAMFILES", "WINDIR")
	}
	return append(shared, "HOME", "LOGNAME", "PATH", "SHELL", "USER", "LANG", "TMPDIR", "XDG_CONFIG_HOME")
}

// environment is the environment claude starts with, as KEY=VALUE pairs.
func environment() []string {
	keep := inheritedEnv()
	var out []string
	for _, kv := range os.Environ() {
		if key, _, ok := strings.Cut(kv, "="); ok && slices.Contains(keep, strings.ToUpper(key)) {
			out = append(out, kv)
		}
	}
	return append(out, launchEnv...)
}

// command is how to start claude. args go before ours (a wrapper script, or the fake
// claude of the tests).
type command struct {
	path string
	args []string
}

// findClaude returns the claude program: configured, else the first one on PATH, else the
// usual install folders (a desktop app is often started with a short PATH).
func findClaude(configured string) (string, error) {
	exists := func(path string) bool {
		info, err := os.Stat(path) //nolint:gosec // G703: only looks for the user's own claude program, on their PATH or where the host says
		return err == nil && !info.IsDir()
	}
	if configured != "" {
		if !exists(configured) {
			return "", notInstalled(configured)
		}
		return configured, nil
	}
	windows := runtime.GOOS == "windows"
	folders := filepath.SplitList(os.Getenv("PATH"))
	if home, err := os.UserHomeDir(); err == nil {
		folders = append(folders, filepath.Join(home, ".local", "bin"))
	}
	if !windows {
		folders = append(folders, "/usr/local/bin", "/opt/homebrew/bin")
	}
	for _, folder := range folders {
		if folder == "" {
			continue
		}
		if !windows {
			if program := filepath.Join(folder, "claude"); exists(program) {
				return program, nil
			}
			continue
		}
		if program := filepath.Join(folder, "claude.exe"); exists(program) {
			return program, nil
		}
		// An npm install on Windows puts a claude.cmd on PATH, which can't be started
		// without a shell.
		if exists(filepath.Join(folder, "claude.cmd")) {
			if program := filepath.Join(folder, "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe"); exists(program) {
				return program, nil
			}
		}
	}
	return "", notInstalled("")
}

// defaultWorkDir is the folder claude runs in: empty, private, and always the same, so a
// session can be resumed.
func defaultWorkDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".aec-agent", "claude-agent"), nil
}

// run runs claude once (auth status, for example) and returns what it printed. An exit
// code is not an error.
func (c command) run(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	//nolint:gosec // G204: the user's own claude program, found by findClaude or set by the host
	cmd := exec.CommandContext(ctx, c.path, append(slices.Clone(c.args), args...)...)
	cmd.Env = environment()
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || ctx.Err() != nil) {
		return "", err
	}
	return string(out), nil
}

var versionPattern = regexp.MustCompile(`\d+\.\d+\.\d+`)

// version is the version `claude --version` prints ("2.1.358 (Claude Code)").
func (c command) version(ctx context.Context) (string, error) {
	out, err := c.run(ctx, "--version")
	return versionPattern.FindString(out), err
}

// answer is claude's answer to a control request.
type answer struct {
	response json.RawMessage
	err      error
}

// process is one running claude: a line of JSON per message in both directions.
type process struct {
	cmd *exec.Cmd
	// onMessage gets every message but the answers to our requests, on the reading
	// goroutine: it must not block.
	onMessage func(message)
	// exited is closed once claude exited and its output was read to the end; exitErr is
	// set before.
	exited  chan struct{}
	exitErr error

	writeMu sync.Mutex
	stdin   io.WriteCloser

	mu         sync.Mutex
	stderr     string
	promptFile string
	nextID     int
	requests   map[string]chan answer
}

// startProcess starts claude in workDir. It runs until close, kill or its own exit.
func startProcess(c command, workDir, systemPrompt string, l launch, onMessage func(message)) (*process, error) {
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, err
	}
	promptFile := filepath.Join(workDir, "prompt-"+kernel.NewID()+".txt")
	if err := os.WriteFile(promptFile, []byte(systemPrompt), 0o600); err != nil {
		return nil, err
	}
	p := &process{
		onMessage: onMessage, exited: make(chan struct{}),
		promptFile: promptFile, requests: map[string]chan answer{},
	}
	if err := p.start(c, workDir, l.args(promptFile)); err != nil {
		p.dropPromptFile()
		if errors.Is(err, os.ErrNotExist) {
			return nil, notInstalled(c.path)
		}
		return nil, err
	}
	return p, nil
}

func (p *process) start(c command, workDir string, args []string) error {
	//nolint:gosec,noctx // G204: the user's own claude program; it must outlive the call that starts it, so close or kill ends it, not a ctx
	cmd := exec.Command(c.path, append(slices.Clone(c.args), args...)...)
	cmd.Env = environment()
	cmd.Dir = workDir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	p.cmd, p.stdin = cmd, stdin
	var readers sync.WaitGroup
	readers.Go(func() { p.readStdout(stdout) })
	readers.Go(func() { p.readStderr(stderr) })
	go func() {
		readers.Wait()
		_ = cmd.Wait()
		p.dropPromptFile()
		p.mu.Lock()
		tail := p.stderr
		p.mu.Unlock()
		if len(tail) > 500 {
			tail = tail[len(tail)-500:]
		}
		p.exitErr = stoppedEarly(strings.ToValidUTF8(tail, ""))
		close(p.exited)
	}()
	return nil
}

func (p *process) alive() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// send writes one message. A write to a claude that is gone is dropped: exited reports it.
func (p *process) send(v object) {
	b, err := jsonx.Marshal(v)
	if err != nil {
		return
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, _ = p.stdin.Write(append(b, '\n'))
}

// request sends a control request and waits for claude's answer.
func (p *process) request(ctx context.Context, timeout time.Duration, request object) (json.RawMessage, error) {
	reply := make(chan answer, 1)
	p.mu.Lock()
	p.nextID++
	id := "aec-" + strconv.Itoa(p.nextID)
	p.requests[id] = reply
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.requests, id)
		p.mu.Unlock()
	}()
	p.send(object{"type": "control_request", "request_id": id, "request": request})
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case a := <-reply:
		return a.response, a.err
	case <-p.exited:
		return nil, p.exitErr
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		subtype, _ := request["subtype"].(string)
		return nil, stoppedEarly("no answer to " + subtype)
	}
}

// notify sends a control request without waiting for the answer.
func (p *process) notify(request object) {
	p.mu.Lock()
	p.nextID++
	id := "aec-" + strconv.Itoa(p.nextID)
	p.mu.Unlock()
	p.send(object{"type": "control_request", "request_id": id, "request": request})
}

// dropPromptFile removes the prompt file; claude has read it once it answered initialize.
func (p *process) dropPromptFile() {
	p.mu.Lock()
	file := p.promptFile
	p.promptFile = ""
	p.mu.Unlock()
	if file != "" {
		_ = os.Remove(file)
	}
}

// close ends claude: closes its stdin, then kills it if it does not exit.
func (p *process) close() {
	p.writeMu.Lock()
	_ = p.stdin.Close()
	p.writeMu.Unlock()
	timer := time.NewTimer(exitGrace)
	defer timer.Stop()
	select {
	case <-p.exited:
	case <-timer.C:
		p.kill()
	}
}

// kill ends claude at once, without letting it finish what it does.
func (p *process) kill() {
	_ = p.cmd.Process.Kill()
	<-p.exited
}

func (p *process) readStdout(r io.Reader) {
	br := bufio.NewReaderSize(r, 64*1024)
	var line []byte
	for {
		chunk, isPrefix, err := br.ReadLine()
		if len(line)+len(chunk) <= maxLine {
			line = append(line, chunk...)
		}
		if err != nil {
			return
		}
		if isPrefix {
			continue
		}
		var m message
		ok := json.Unmarshal(line, &m) == nil
		line = line[:0]
		if !ok {
			continue // not a message
		}
		if m.Type != "control_response" {
			p.onMessage(m)
			continue
		}
		if m.Response == nil {
			continue
		}
		p.mu.Lock()
		reply := p.requests[m.Response.RequestID]
		delete(p.requests, m.Response.RequestID)
		p.mu.Unlock()
		if reply == nil {
			continue
		}
		a := answer{response: m.Response.Response}
		if m.Response.Subtype == "error" {
			a = answer{err: kernel.NewModelError("Claude Code refused a request: "+m.Response.Error, kernel.ModelCodeProvider, false)}
		}
		reply <- a
	}
}

func (p *process) readStderr(r io.Reader) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			p.mu.Lock()
			p.stderr += string(buf[:n])
			if len(p.stderr) > stderrTail {
				p.stderr = p.stderr[len(p.stderr)-stderrTail:]
			}
			p.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}
