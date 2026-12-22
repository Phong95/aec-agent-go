package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Phong95/aec-agent-go/components/channelplatformhub/channel"
	"github.com/Phong95/aec-agent-go/components/sandboxhub"
	"github.com/Phong95/aec-agent-go/kernel"
)

// ---------------------------------------------------------------------------
// A-241: files sent in a chat (a document, a photo, an album of them). The channel manager
// fetches them through the adapter once the sender passed the access check, then:
//   - an image goes to the model as an image (kernel.MessageAttachment) when the session's
//     model can see images and it fits the image limits;
//   - every other file is saved in the chat session's workspace (files/<name>, never over
//     an existing file), and the user message names its path.
// When any file fails, nothing is handed on: the user is told in the chat, so the agent
// never answers as if there were no file. (core/ts: channel-files.ts.)
// ---------------------------------------------------------------------------

const (
	// MaxChannelFileBytes is the largest file a chat may hand over, whatever the platform allows.
	MaxChannelFileBytes int64 = 100 * 1024 * 1024
	// ChannelDownloadTimeout is how long one file may take to download.
	ChannelDownloadTimeout = 60 * time.Second
	// ChannelFilesDir is the workspace folder received files are saved in (the web upload's folder too).
	ChannelFilesDir = "files"
)

// channelFilesDeps is how the channel manager hands files over.
type channelFilesDeps struct {
	// saveFile saves bytes under the given name in the session's workspace and returns the
	// path. Nil = files are refused with a message in the chat.
	saveFile func(ctx context.Context, sessionID, name string, data []byte) (string, error)
	// imagesFor is how many images the session's model takes in one message: 0 when it
	// can't see images. Nil = images are saved as files like the others.
	imagesFor func(ctx context.Context, sessionID string) int
}

// receivedFiles is what receiveFiles hands over; problems is set instead when a file failed
// (empty problems with ok false = the turn was stopped).
type receivedFiles struct {
	ok          bool
	files       []channel.ReceivedFile
	attachments []kernel.MessageAttachment
	problems    []string
}

// receiveFiles downloads and hands over the files of one message. images false = save
// images as files too (a file sent as an answer to a question: an answer is text only).
func receiveFiles(ctx context.Context, adapter channel.Adapter, atts []channel.Attachment, sessionID string, d channelFilesDeps, images bool) receivedFiles {
	dl, ok := adapter.(channel.Downloader)
	if !ok {
		return receivedFiles{problems: []string{"This chat app can't hand files over to the agent."}}
	}
	if d.saveFile == nil {
		return receivedFiles{problems: []string{"This agent can't receive files: it has no workspace to save them in."}}
	}
	limit := MaxChannelFileBytes
	if m := adapter.Capabilities().MaxDownloadBytes; m > 0 && m < limit {
		limit = m
	}
	// Checked first, so nothing is downloaded when a file is known to be too large.
	var problems []string
	for _, a := range atts {
		if a.Size > limit {
			problems = append(problems, fmt.Sprintf("%q is %s: the most this chat can hand over is %s.", a.Name, formatBytes(a.Size), formatBytes(limit)))
		}
	}
	if len(problems) > 0 {
		return receivedFiles{problems: problems}
	}

	type download struct {
		att  channel.Attachment
		data []byte
	}
	downloaded := make([]download, 0, len(atts))
	for _, a := range atts {
		dctx, cancel := context.WithTimeout(ctx, ChannelDownloadTimeout)
		data, err := dl.Download(dctx, a, channel.DownloadOptions{MaxBytes: limit})
		cancel()
		if ctx.Err() != nil {
			return receivedFiles{}
		}
		if err != nil {
			var ce *channel.Error
			if errors.As(err, &ce) && ce.Code == channel.CodeTooLarge {
				problems = append(problems, ce.Message+".")
			} else {
				problems = append(problems, fmt.Sprintf("Could not fetch %q: %s.", a.Name, errorText(err)))
			}
			continue
		}
		downloaded = append(downloaded, download{att: a, data: data})
	}
	if len(problems) > 0 {
		return receivedFiles{problems: problems}
	}

	slots := 0
	if images && d.imagesFor != nil {
		slots = d.imagesFor(ctx, sessionID)
	}
	out := receivedFiles{ok: true}
	for _, dl := range downloaded {
		a, data := dl.att, dl.data
		if a.Kind == channel.AttachmentImage && slots > 0 && slices.Contains(kernel.ImageMIMETypes, a.MediaType) && len(data) <= kernel.MaxImageBytes {
			slots--
			out.attachments = append(out.attachments, kernel.MessageAttachment{
				Type: "image", MIMEType: a.MediaType, Data: base64.StdEncoding.EncodeToString(data), Name: a.Name,
			})
			out.files = append(out.files, channel.ReceivedFile{Name: a.Name, Kind: a.Kind, MediaType: a.MediaType, Bytes: int64(len(data)), Attached: true})
			continue
		}
		path, err := d.saveFile(ctx, sessionID, SafeFileName(a.Name), data)
		if err != nil {
			problems = append(problems, fmt.Sprintf("Could not save %q in the agent's workspace: %s.", a.Name, errorText(err)))
			continue
		}
		out.files = append(out.files, channel.ReceivedFile{Name: baseName(path), Kind: a.Kind, MediaType: a.MediaType, Bytes: int64(len(data)), Path: path})
	}
	if len(problems) > 0 {
		return receivedFiles{problems: problems}
	}
	return out
}

// filesNote is the lines added to the user message, so the agent knows what arrived and
// where it is.
func filesNote(files []channel.ReceivedFile) string {
	var saved, attached []channel.ReceivedFile
	for _, f := range files {
		if f.Path != "" {
			saved = append(saved, f)
		}
		if f.Attached {
			attached = append(attached, f)
		}
	}
	var lines []string
	if len(saved) > 0 {
		what := "a file"
		if len(saved) > 1 {
			what = strconv.Itoa(len(saved)) + " files"
		}
		lines = append(lines, "[The user sent "+what+", saved in the workspace:")
		for _, f := range saved {
			parts := []string{}
			if f.MediaType != "" {
				parts = append(parts, f.MediaType)
			}
			parts = append(parts, formatBytes(f.Bytes))
			// The path in backticks: a saved name may hold spaces ("report (1).pdf").
			lines = append(lines, "- `"+f.Path+"` ("+strings.Join(parts, ", ")+")")
		}
		lines[len(lines)-1] += "]"
	}
	if len(attached) > 0 {
		what := "an image"
		if len(attached) > 1 {
			what = strconv.Itoa(len(attached)) + " images"
		}
		names := make([]string, 0, len(attached))
		for _, f := range attached {
			names = append(names, f.Name)
		}
		lines = append(lines, "[The user sent "+what+", attached to this message: "+strings.Join(names, ", ")+"]")
	}
	return strings.Join(lines, "\n")
}

// problemsText is the chat message telling the user why their files did not reach the agent.
func problemsText(problems []string, count int) string {
	head := "Your file was not passed to the agent."
	if count > 1 {
		head = "Your files were not passed to the agent."
	}
	return strings.Join(append([]string{head}, problems...), "\n")
}

// SaveChannelFile (A-241) saves a received file in dir of a workspace, never over an
// existing file: "report.pdf" becomes "report (1).pdf", "report (2).pdf"... It returns the
// file's path. (The web upload names files the same way.)
func SaveChannelFile(ctx context.Context, env sandboxhub.View, name string, data []byte, dir string) (string, error) {
	sv, ok := sandboxhub.AsStreamView(env)
	if !ok {
		return "", channel.NewError("the workspace can't take files", channel.CodeInvalidArgument, "")
	}
	safe := SafeFileName(name)
	prefix := ""
	if d := strings.TrimRight(dir, "/"); d != "" {
		prefix = d + "/"
	}
	for n := range 1000 {
		candidate := safe
		if n > 0 {
			candidate = numberedName(safe, n)
		}
		if st, err := env.Stat(ctx, prefix+candidate); err != nil {
			return "", err
		} else if st != nil {
			continue
		}
		res, err := sv.WriteStream(ctx, prefix+candidate, bytes.NewReader(data), sandboxhub.WriteStreamOptions{MaxBytes: int64(len(data)), Exclusive: true})
		if err != nil {
			// Another writer took the name between Stat and the write: try the next one.
			if kernel.HasCode(err, kernel.SandboxCodeConflict) {
				continue
			}
			return "", err
		}
		return res.Path, nil
	}
	return "", channel.NewError(fmt.Sprintf("too many files named %q", safe), channel.CodeInvalidArgument, "")
}

var (
	unsafeNameChars = regexp.MustCompile(`[\x00-\x1f\x7f/\\:*?"<>|]`)
	spaces          = regexp.MustCompile(`\s+`)
)

// SafeFileName (A-241) is a plain file name from what a user sent: no folders, no control
// or reserved characters, not "." or "..", at most 200 characters (the extension kept).
// Empty = "file".
func SafeFileName(name string) string {
	safe := unsafeNameChars.ReplaceAllString(name, "_")
	safe = strings.TrimSpace(spaces.ReplaceAllString(safe, " "))
	safe = strings.TrimSpace(strings.TrimLeft(safe, "."))
	if safe == "" {
		return "file"
	}
	// Counted in UTF-16 units, as core/ts counts.
	if units := utf16Len(safe); units > 200 {
		ext := ""
		if dot := strings.LastIndex(safe, "."); dot > 0 && utf16Len(safe[dot:]) <= 16 {
			ext = safe[dot:]
		}
		safe = truncateUnits(safe[:len(safe)-len(ext)], 200-utf16Len(ext)) + ext
	}
	return safe
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// numberedName: "model.ifc" -> "model (2).ifc".
func numberedName(name string, n int) string {
	if dot := strings.LastIndex(name, "."); dot > 0 {
		return fmt.Sprintf("%s (%d)%s", name[:dot], n, name[dot:])
	}
	return fmt.Sprintf("%s (%d)", name, n)
}

func baseName(path string) string {
	return path[strings.LastIndex(path, "/")+1:]
}

func formatBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%d KB", int64(math.Round(float64(n)/1024)))
	default:
		return strconv.FormatFloat(math.Round(float64(n)/(1024*1024)*10)/10, 'f', -1, 64) + " MB"
	}
}

func errorText(err error) string {
	var ce *channel.Error
	if errors.As(err, &ce) {
		return ce.Message
	}
	return err.Error()
}

// withNote is the user message with the note about its files under it.
func withNote(text, note string) string {
	trimmed := strings.TrimSpace(text)
	switch {
	case note == "":
		return trimmed
	case trimmed == "":
		return note
	default:
		return trimmed + "\n\n" + note
	}
}

// unsupportedText is the reply to media the chat app's adapter can't pass on.
func unsupportedText(what string) string {
	return "I can't read " + what + " yet. Send text, a document or a photo."
}
