package agent

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Phong95/aec-agent-go/components/channelplatformhub/channel"
	"github.com/Phong95/aec-agent-go/internal/jsstr"
)

// ---------------------------------------------------------------------------
// A-241: albums. Telegram sends each file of an album as its own message with a shared
// media_group_id (InboundMessage.MediaGroupID), a moment apart. They are collected until
// no new part has arrived for the wait, then handed on as one message: all the files, the
// caption, and "mentions the bot" when any part did (a mention in the caption covers the
// whole album in a group). (core/ts: channel-albums.ts.)
// ---------------------------------------------------------------------------

// AlbumWait is how long to wait for the next part of an album.
const AlbumWait = 1500 * time.Millisecond

// maxAlbumParts is the most parts one album may have (Telegram: 10). More start a new album.
const maxAlbumParts = 10

type pendingAlbum struct {
	parts []channel.InboundMessage
	timer *time.Timer
	flush func(channel.InboundMessage)
}

// channelAlbums collects the parts of albums. Safe for concurrent use.
type channelAlbums struct {
	wait    time.Duration
	mu      sync.Mutex
	pending map[string]*pendingAlbum
}

func newChannelAlbums(wait time.Duration) *channelAlbums {
	if wait <= 0 {
		wait = AlbumWait
	}
	return &channelAlbums{wait: wait, pending: map[string]*pendingAlbum{}}
}

// add adds a part; flush gets the whole album once it is complete (on a timer goroutine).
func (a *channelAlbums) add(key string, msg channel.InboundMessage, flush func(channel.InboundMessage)) {
	a.mu.Lock()
	if p := a.pending[key]; p != nil {
		p.timer.Stop()
		p.parts = append(p.parts, msg)
		p.flush = flush
		if len(p.parts) >= maxAlbumParts {
			delete(a.pending, key)
			parts := p.parts
			a.mu.Unlock()
			flush(mergeAlbum(parts))
			return
		}
		p.timer = time.AfterFunc(a.wait, func() { a.finish(key, p) })
		a.mu.Unlock()
		return
	}
	p := &pendingAlbum{parts: []channel.InboundMessage{msg}, flush: flush}
	p.timer = time.AfterFunc(a.wait, func() { a.finish(key, p) })
	a.pending[key] = p
	a.mu.Unlock()
}

func (a *channelAlbums) finish(key string, p *pendingAlbum) {
	a.mu.Lock()
	if a.pending[key] != p {
		a.mu.Unlock()
		return
	}
	delete(a.pending, key)
	parts, flush := p.parts, p.flush
	a.mu.Unlock()
	flush(mergeAlbum(parts))
}

// cancelPrefix drops the albums of keys starting with prefix (their channel stopped).
func (a *channelAlbums) cancelPrefix(prefix string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, p := range a.pending {
		if strings.HasPrefix(key, prefix) {
			p.timer.Stop()
			delete(a.pending, key)
		}
	}
}

// mergeAlbum is one message from an album's parts, in the order the user sent them.
func mergeAlbum(parts []channel.InboundMessage) channel.InboundMessage {
	ordered := slices.Clone(parts)
	slices.SortStableFunc(ordered, func(x, y channel.InboundMessage) int {
		return albumOrder(x.MessageID) - albumOrder(y.MessageID)
	})
	out := ordered[0]
	out.MediaGroupID, out.Unsupported, out.Attachments = "", "", nil
	var captions []string
	for _, p := range ordered {
		if t := jsstr.Trim(p.Text); t != "" {
			captions = append(captions, t)
		}
		out.MentionsBot = out.MentionsBot || p.MentionsBot
		out.ReplyToBot = out.ReplyToBot || p.ReplyToBot
		out.Attachments = append(out.Attachments, p.Attachments...)
		if out.Unsupported == "" {
			out.Unsupported = p.Unsupported
		}
	}
	out.Text = strings.Join(captions, "\n\n")
	return out
}

// albumOrder: message ids are numbers on Telegram; anything else keeps arrival order.
func albumOrder(id string) int {
	n, err := strconv.Atoi(id)
	if err != nil {
		return 0
	}
	return n
}
