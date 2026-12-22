package agent_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"iter"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/Phong95/aec-agent-go/aecmock"
	"github.com/Phong95/aec-agent-go/components/agent"
	"github.com/Phong95/aec-agent-go/components/agent/profile"
	"github.com/Phong95/aec-agent-go/components/channelplatformhub"
	"github.com/Phong95/aec-agent-go/components/channelplatformhub/channel"
	"github.com/Phong95/aec-agent-go/components/llmhub"
	"github.com/Phong95/aec-agent-go/components/persistence"
	"github.com/Phong95/aec-agent-go/components/sandboxhub"
	"github.com/Phong95/aec-agent-go/components/toolhub"
	"github.com/Phong95/aec-agent-go/components/toolhub/builtin/clarify"
	"github.com/Phong95/aec-agent-go/kernel"
)

// A-241 - files sent in a chat: documents and photos reach the agent's turn (saved in the
// session's workspace, or as images for a model that sees them), albums become one turn,
// and a file sent as the answer to a question is not lost. (core/ts: channel-files.test.ts.)

// seeingProvider replies with what it got: the user message and how many images it
// carried. With clarify set it asks a question first.
type seeingProvider struct {
	clarify bool

	mu   sync.Mutex
	last *kernel.Message
}

func (*seeingProvider) Name() string                     { return "seeing" }
func (*seeingProvider) Version() string                  { return "1.0.0" }
func (*seeingProvider) Initialize(context.Context) error { return nil }
func (*seeingProvider) Dispose(context.Context) error    { return nil }
func (*seeingProvider) CountTokens(context.Context, []kernel.Message) (int, error) {
	return 1, nil
}

func (p *seeingProvider) lastUser() *kernel.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last
}

func (p *seeingProvider) respond(msgs []kernel.Message) kernel.ModelResponse {
	if p.clarify && len(msgs) > 0 && msgs[len(msgs)-1].Role == kernel.RoleUser {
		return kernel.ModelResponse{
			Message:    kernel.Message{Role: kernel.RoleAssistant, ToolCalls: []kernel.ToolCall{{ID: "tc-1", Name: "clarify", Arguments: kernel.Arguments(`{"question":"Which drawing?"}`)}}},
			StopReason: kernel.StopToolUse,
		}
	}
	var user *kernel.Message
	result, hasResult := "", false
	for i := len(msgs) - 1; i >= 0; i-- {
		if user == nil && msgs[i].Role == kernel.RoleUser && len(msgs[i].ToolResults) == 0 {
			m := msgs[i]
			user = &m
		}
		if !hasResult && len(msgs[i].ToolResults) > 0 {
			result, hasResult = msgs[i].ToolResults[0].Content, true
		}
	}
	p.mu.Lock()
	p.last = user
	p.mu.Unlock()
	reply := ""
	switch {
	case hasResult:
		reply = "answer: " + result
	case user != nil:
		reply = fmt.Sprintf("got: %s | images: %d", user.Content, len(user.Attachments))
	}
	return kernel.ModelResponse{Message: kernel.Message{Role: kernel.RoleAssistant, Content: reply}, StopReason: kernel.StopEndTurn}
}

func (p *seeingProvider) Chat(_ context.Context, msgs []kernel.Message, _ llmhub.ModelOptions) (kernel.ModelResponse, error) {
	return p.respond(msgs), nil
}

func (p *seeingProvider) Stream(_ context.Context, msgs []kernel.Message, _ llmhub.ModelOptions) iter.Seq2[kernel.StreamChunk, error] {
	r := p.respond(msgs)
	return func(yield func(kernel.StreamChunk, error) bool) {
		if len(r.Message.ToolCalls) > 0 {
			if !yield(kernel.StreamChunk{Type: kernel.ChunkToolCall, ToolCall: &r.Message.ToolCalls[0]}, nil) {
				return
			}
		} else if !yield(kernel.StreamChunk{Type: kernel.ChunkText, Content: &r.Message.Content}, nil) {
			return
		}
		yield(kernel.StreamChunk{Type: kernel.ChunkDone, Usage: &kernel.TokenUsage{InputTokens: 1, OutputTokens: 1}}, nil)
	}
}

type fileRig struct {
	a        *agent.Agent
	provider *seeingProvider
	adapter  *aecmock.FakeChannelAdapter
}

type fileRigOptions struct {
	vision  *bool
	clarify bool
	access  *channel.AccessInput
	runner  channel.TurnRunner
}

func newFileRig(t *testing.T, o fileRigOptions) *fileRig {
	t.Helper()
	e := newEnv(t, "unused")
	e.llm = llmhub.NewLLMHub()
	provider := &seeingProvider{clarify: o.clarify}
	mustOK(t, e.llm.Register(provider))
	mustOK(t, e.sandboxes.Register(aecmock.NewInMemoryProvider(aecmock.WithCapabilities(
		sandboxhub.CapabilityFSRead, sandboxhub.CapabilityFSWrite, sandboxhub.CapabilityFSSearch, sandboxhub.CapabilityExec, sandboxhub.CapabilityFSStream,
	))))
	mustOK(t, e.sandboxes.ConfigureShared(sandboxhub.Spec{Kind: sandboxhub.KindDocker}))
	if o.vision != nil {
		mustOK(t, e.hub.Providers.Save(t.Context(), persistence.ProviderRecord{
			Name: "seeing", Type: persistence.ProviderOpenAICompatible,
			Models: []llmhub.ModelRecord{{ID: "m1", Provider: "seeing", Capabilities: &llmhub.ModelCapabilities{Vision: o.vision}}},
		}))
	}
	var tools []string
	if o.clarify {
		mustOK(t, e.tools.Register(clarify.NewTool()))
		tools = []string{"clarify"}
	}
	hub := channelplatformhub.New()
	platform := aecmock.NewFakeChannelPlatformWithCapabilities("fake", channel.Capabilities{MaxMessageLength: 4000, MaxDownloadBytes: 1000})
	mustOK(t, hub.Register(platform))
	deps := e.deps()
	deps.ChannelPlatformHub = hub
	if o.runner != nil {
		deps.ChannelRunner = func() channel.TurnRunner { return o.runner }
	}
	p := testProfile("files-agent")
	p.Provider, p.LLMModel, p.Tools = "seeing", "m1", tools
	retries := 0
	p.LoopConfig = &profile.LoopConfig{MaxToolRetries: &retries}
	a, err := agent.New(t.Context(), deps, p)
	mustOK(t, err)
	t.Cleanup(func() { _ = a.Dispose(context.WithoutCancel(t.Context())) })
	access := o.access
	if access == nil {
		allow := channel.DmAllowlist
		access = &channel.AccessInput{DmPolicy: &allow, AllowFrom: []string{"u1"}}
	}
	ch, err := a.Channels().Create(t.Context(), channel.CreateInput{Platform: "fake", Credentials: map[string]string{"token": "t"}, Access: access})
	mustOK(t, err)
	return &fileRig{a: a, provider: provider, adapter: platform.AdapterFor(ch.ID)}
}

var (
	pdfAttachment   = channel.Attachment{ID: "f-pdf", Name: "report.pdf", MediaType: "application/pdf", Size: 4, Kind: channel.AttachmentDocument}
	photoAttachment = channel.Attachment{ID: "f-photo", Name: "photo-7.jpg", MediaType: "image/jpeg", Size: 3, Kind: channel.AttachmentImage}
)

func withFiles(m channel.InboundMessage, atts ...channel.Attachment) channel.InboundMessage {
	m.Attachments = atts
	return m
}

func waitCount(t *testing.T, a *aecmock.FakeChannelAdapter, n int) []string {
	t.Helper()
	waitFor(t, fmt.Sprintf("%d messages", n), func() bool { return len(a.SentTexts()) >= n })
	return a.SentTexts()
}

func readFile(t *testing.T, a *agent.Agent, path string) string {
	t.Helper()
	env, err := a.Sandbox(t.Context())
	mustOK(t, err)
	fc, err := env.ReadFile(t.Context(), path, sandboxhub.ReadOptions{})
	mustOK(t, err)
	return fc.Content
}

var savedPath = regexp.MustCompile("- `([^`]+)`")

func TestChannelFileWithCaptionIsSavedAndNamedInTheMessage(t *testing.T) {
	r := newFileRig(t, fileRigOptions{})
	r.adapter.SetFile("f-pdf", []byte("%PDF"))
	mustOK(t, r.adapter.Receive(withFiles(aecmock.FakeDirectMessage("u1", "summarise this"), pdfAttachment)))
	waitFor(t, "the reply", func() bool { return strings.HasPrefix(lastText(r.adapter), "got: ") })
	content := r.provider.lastUser().Content
	if !regexp.MustCompile("^summarise this\n\n\\[The user sent a file, saved in the workspace:\n- `\\S+/files/report\\.pdf` \\(application/pdf, 4 B\\)\\]$").MatchString(content) {
		t.Fatalf("content = %q", content)
	}
	if got := readFile(t, r.a, savedPath.FindStringSubmatch(content)[1]); got != "%PDF" {
		t.Fatalf("saved = %q", got)
	}
}

func TestChannelFileWithoutCaptionStartsATurnAndIsNeverOverwritten(t *testing.T) {
	r := newFileRig(t, fileRigOptions{})
	r.adapter.SetFile("f-pdf", []byte("%PDF"))
	mustOK(t, r.adapter.Receive(withFiles(aecmock.FakeDirectMessage("u1", ""), pdfAttachment)))
	waitCount(t, r.adapter, 1)
	if c := r.provider.lastUser().Content; !strings.HasPrefix(c, "[The user sent a file, saved in the workspace:\n- `") || !strings.Contains(c, "/files/report.pdf`") {
		t.Fatalf("content = %q", c)
	}
	r.adapter.SetFile("f-pdf", []byte("%PDF2"))
	mustOK(t, r.adapter.Receive(withFiles(aecmock.FakeDirectMessage("u1", ""), pdfAttachment)))
	waitCount(t, r.adapter, 2)
	second := savedPath.FindStringSubmatch(r.provider.lastUser().Content)[1]
	if !strings.HasSuffix(second, "/files/report (1).pdf") || readFile(t, r.a, second) != "%PDF2" {
		t.Fatalf("second = %q", second)
	}
}

func TestChannelPhotoGoesToAVisionModelAndIsSavedForOneWithout(t *testing.T) {
	yes, no := true, false
	seeing := newFileRig(t, fileRigOptions{vision: &yes})
	seeing.adapter.SetFile("f-photo", []byte("jpg"))
	mustOK(t, seeing.adapter.Receive(withFiles(aecmock.FakeDirectMessage("u1", "what is this?"), photoAttachment)))
	waitFor(t, "the reply", func() bool { return strings.HasSuffix(lastText(seeing.adapter), "images: 1") })
	last := seeing.provider.lastUser()
	if len(last.Attachments) != 1 || last.Attachments[0].MIMEType != "image/jpeg" || last.Attachments[0].Data != base64.StdEncoding.EncodeToString([]byte("jpg")) {
		t.Fatalf("attachments = %+v", last.Attachments)
	}
	if last.Content != "what is this?\n\n[The user sent an image, attached to this message: photo-7.jpg]" {
		t.Fatalf("content = %q", last.Content)
	}

	blind := newFileRig(t, fileRigOptions{vision: &no})
	blind.adapter.SetFile("f-photo", []byte("jpg"))
	mustOK(t, blind.adapter.Receive(withFiles(aecmock.FakeDirectMessage("u1", "what is this?"), photoAttachment)))
	waitFor(t, "the reply", func() bool { return strings.HasSuffix(lastText(blind.adapter), "images: 0") })
	if c := blind.provider.lastUser().Content; !strings.HasSuffix(c, "/files/photo-7.jpg` (image/jpeg, 3 B)]") {
		t.Fatalf("content = %q", c)
	}
}

func TestChannelHostRunnerGetsTheFilesAndImages(t *testing.T) {
	yes := true
	got := make(chan channel.TurnContext, 1)
	r := newFileRig(t, fileRigOptions{vision: &yes, runner: func(_ context.Context, tc channel.TurnContext) (channel.TurnResult, error) {
		got <- tc
		return channel.TurnResult{Output: "ok"}, nil
	}})
	r.adapter.SetFile("f-pdf", []byte("%PDF"))
	r.adapter.SetFile("f-photo", []byte("jpg"))
	mustOK(t, r.adapter.Receive(withFiles(aecmock.FakeDirectMessage("u1", ""), pdfAttachment, photoAttachment)))
	tc := <-got
	if len(tc.Attachments) != 1 || len(tc.Files) != 2 {
		t.Fatalf("turn = %+v", tc)
	}
	if f := tc.Files[0]; f.Name != "report.pdf" || f.Kind != channel.AttachmentDocument || f.Bytes != 4 || !strings.HasSuffix(f.Path, "/files/report.pdf") {
		t.Fatalf("file = %+v", f)
	}
	if f := tc.Files[1]; f != (channel.ReceivedFile{Name: "photo-7.jpg", Kind: channel.AttachmentImage, MediaType: "image/jpeg", Bytes: 3, Attached: true}) {
		t.Fatalf("image = %+v", f)
	}
}

func TestChannelFileOverTheLimitIsRefusedBeforeDownloading(t *testing.T) {
	r := newFileRig(t, fileRigOptions{})
	big := pdfAttachment
	big.Size = 5000
	mustOK(t, r.adapter.Receive(withFiles(aecmock.FakeDirectMessage("u1", "read it"), big)))
	texts := waitCount(t, r.adapter, 1)
	if texts[0] != "Your file was not passed to the agent.\n\"report.pdf\" is 5 KB: the most this chat can hand over is 1000 B." {
		t.Fatalf("reply = %q", texts[0])
	}
	if len(r.adapter.Downloads()) != 0 || r.provider.lastUser() != nil {
		t.Fatal("the file was downloaded or a turn ran")
	}
}

func TestChannelFailedDownloadIsToldAndNoTurnRuns(t *testing.T) {
	r := newFileRig(t, fileRigOptions{})
	mustOK(t, r.adapter.Receive(withFiles(aecmock.FakeDirectMessage("u1", "read it"), pdfAttachment)))
	texts := waitCount(t, r.adapter, 1)
	if texts[0] != "Your file was not passed to the agent.\nCould not fetch \"report.pdf\": no file f-pdf." {
		t.Fatalf("reply = %q", texts[0])
	}
	if r.provider.lastUser() != nil {
		t.Fatal("a turn ran")
	}
}

func TestChannelSenderNotAllowedGetsNoDownload(t *testing.T) {
	r := newFileRig(t, fileRigOptions{})
	r.adapter.SetFile("f-pdf", []byte("%PDF"))
	mustOK(t, r.adapter.Receive(withFiles(aecmock.FakeDirectMessage("stranger", ""), pdfAttachment)))
	texts := waitCount(t, r.adapter, 1)
	if !strings.Contains(texts[0], "This bot is private") || len(r.adapter.Downloads()) != 0 {
		t.Fatalf("reply = %q, downloads = %v", texts[0], r.adapter.Downloads())
	}
}

func TestChannelUnsupportedMediaIsNamed(t *testing.T) {
	r := newFileRig(t, fileRigOptions{})
	m := aecmock.FakeDirectMessage("u1", "")
	m.Unsupported = "a voice message"
	mustOK(t, r.adapter.Receive(m))
	texts := waitCount(t, r.adapter, 1)
	if texts[0] != "I can't read a voice message yet. Send text, a document or a photo." || r.provider.lastUser() != nil {
		t.Fatalf("reply = %q", texts[0])
	}
}

func albumPart(m channel.InboundMessage, id, group, file string) channel.InboundMessage {
	m.MessageID, m.MediaGroupID = id, group
	m.Attachments = []channel.Attachment{{ID: file, Name: file + ".pdf", Kind: channel.AttachmentDocument}}
	return m
}

func TestChannelAlbumIsOneTurnWithAllItsFilesAndCaption(t *testing.T) {
	r := newFileRig(t, fileRigOptions{})
	r.adapter.SetFile("a", []byte("one"))
	r.adapter.SetFile("b", []byte("two"))
	mustOK(t, r.adapter.Receive(albumPart(aecmock.FakeDirectMessage("u1", "compare these"), "10", "g1", "a")))
	mustOK(t, r.adapter.Receive(albumPart(aecmock.FakeDirectMessage("u1", ""), "11", "g1", "b")))
	waitCount(t, r.adapter, 1)
	c := r.provider.lastUser().Content
	if !regexp.MustCompile("^compare these\n\n\\[The user sent 2 files, saved in the workspace:\n- `\\S+/a\\.pdf` \\(3 B\\)\n- `\\S+/b\\.pdf` \\(3 B\\)\\]$").MatchString(c) {
		t.Fatalf("content = %q", c)
	}
}

func TestChannelAlbumWithoutCaptionIsOneTurn(t *testing.T) {
	r := newFileRig(t, fileRigOptions{})
	r.adapter.SetFile("a", []byte("one"))
	r.adapter.SetFile("b", []byte("two"))
	mustOK(t, r.adapter.Receive(albumPart(aecmock.FakeDirectMessage("u1", ""), "21", "g2", "a")))
	mustOK(t, r.adapter.Receive(albumPart(aecmock.FakeDirectMessage("u1", ""), "22", "g2", "b")))
	waitCount(t, r.adapter, 1)
	if c := r.provider.lastUser().Content; !strings.HasPrefix(c, "[The user sent 2 files") {
		t.Fatalf("content = %q", c)
	}
	if n := len(r.adapter.SentTexts()); n != 1 {
		t.Fatalf("replies = %d", n)
	}
}

func TestChannelAlbumMentionInTheCaptionCoversAllItsFiles(t *testing.T) {
	open, yes := channel.GroupOpen, true
	r := newFileRig(t, fileRigOptions{access: &channel.AccessInput{GroupPolicy: &open, RequireMention: &yes}})
	r.adapter.SetFile("a", []byte("one"))
	r.adapter.SetFile("b", []byte("two"))
	// Not addressed to the bot: ignored, nothing downloaded.
	mustOK(t, r.adapter.Receive(albumPart(aecmock.FakeGroupMessage("grp", "u2", ""), "31", "g3", "a")))
	mustOK(t, r.adapter.Receive(albumPart(aecmock.FakeGroupMessage("grp", "u2", ""), "32", "g3", "b")))
	// The caption of the first part mentions the bot.
	first := albumPart(aecmock.FakeGroupMessage("grp", "u2", "@fake_bot look"), "33", "g4", "a")
	first.MentionsBot = true
	mustOK(t, r.adapter.Receive(first))
	mustOK(t, r.adapter.Receive(albumPart(aecmock.FakeGroupMessage("grp", "u2", ""), "34", "g4", "b")))
	waitCount(t, r.adapter, 1)
	if c := r.provider.lastUser().Content; !strings.HasPrefix(c, "[User u2]: look\n\n[The user sent 2 files") {
		t.Fatalf("content = %q", c)
	}
	if d := r.adapter.Downloads(); len(d) != 2 || d[0].ID != "a" || d[1].ID != "b" {
		t.Fatalf("downloads = %v", d)
	}
}

func TestChannelFileSentAsAnAnswerIsSavedAndNamed(t *testing.T) {
	r := newFileRig(t, fileRigOptions{clarify: true})
	r.adapter.SetFile("f-pdf", []byte("%PDF"))
	mustOK(t, r.adapter.Receive(aecmock.FakeDirectMessage("u1", "check the drawing")))
	waitFor(t, "the question", func() bool {
		_, ok := findSent(r.adapter, func(m aecmock.FakeSentMessage) bool { return strings.HasPrefix(m.Text, "Question (#") })
		return ok
	})
	mustOK(t, r.adapter.Receive(withFiles(aecmock.FakeDirectMessage("u1", "this one"), pdfAttachment)))
	waitFor(t, "the answer", func() bool { return strings.HasPrefix(lastText(r.adapter), "answer: ") })
	if last := lastText(r.adapter); !regexp.MustCompile("this one\n\n\\[The user sent a file, saved in the workspace:\n- `\\S+/files/report\\.pdf`").MatchString(last) {
		t.Fatalf("answer = %q", last)
	}
}

func TestSafeFileName(t *testing.T) {
	cases := map[string]string{
		"Floor plan.pdf":   "Floor plan.pdf",
		"../../etc/passwd": "_.._etc_passwd",
		"..":               "file",
		".env":             "env",
		"a\x00b:c?.txt":    "a_b_c_.txt",
	}
	for in, want := range cases {
		if got := agent.SafeFileName(in); got != want {
			t.Errorf("SafeFileName(%q) = %q, want %q", in, got, want)
		}
	}
	long := agent.SafeFileName(strings.Repeat("x", 300) + ".pdf")
	if len(long) != 200 || !strings.HasSuffix(long, ".pdf") {
		t.Fatalf("long = %q (%d)", long, len(long))
	}
}

// keep the toolhub import used by the rig's clarify tool registration.
var _ toolhub.Handler = clarify.NewTool()
