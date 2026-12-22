package telegram_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Phong95/aec-agent-go/components/channelplatformhub/channel"
	"github.com/Phong95/aec-agent-go/components/channelplatformhub/telegram"
)

// A-241 - documents and photos: described on the inbound message, fetched with Download.

func TestTelegramDescribesDocumentsPhotosAlbumsAndUnsupportedMedia(t *testing.T) {
	f := newFakeBotAPI(t)
	from, chat := `"from":{"id":5,"first_name":"Ann"}`, `"chat":{"id":5,"type":"private"}`
	f.batches = []string{`{"ok":true,"result":[
		{"update_id":1,"message":{"message_id":1,` + from + `,` + chat + `,"caption":"the report","media_group_id":"alb","document":{"file_id":"D1","file_name":"report.pdf","mime_type":"application/pdf","file_size":1234}}},
		{"update_id":2,"message":{"message_id":2,` + from + `,` + chat + `,"photo":[
			{"file_id":"P-small","width":90,"height":60,"file_size":10},
			{"file_id":"P-big","width":1280,"height":960,"file_size":99},
			{"file_id":"P-mid","width":320,"height":240,"file_size":40}]}},
		{"update_id":3,"message":{"message_id":3,` + from + `,` + chat + `,"voice":{"file_id":"V"}}},
		{"update_id":4,"message":{"message_id":4,` + from + `,` + chat + `,"animation":{"file_id":"A"},"document":{"file_id":"A"}}}]}`}
	s := &sink{}
	if _, err := f.adapter(t).Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "four messages", func() bool { m, _ := s.snapshot(); return len(m) == 4 })
	m, _ := s.snapshot()

	if m[0].Text != "the report" || m[0].MediaGroupID != "alb" ||
		!reflect.DeepEqual(m[0].Attachments, []channel.Attachment{{ID: "D1", Name: "report.pdf", MediaType: "application/pdf", Size: 1234, Kind: channel.AttachmentDocument}}) {
		t.Fatalf("document = %+v", m[0])
	}
	if m[1].Text != "" || !reflect.DeepEqual(m[1].Attachments, []channel.Attachment{{ID: "P-big", Name: "photo-2.jpg", MediaType: "image/jpeg", Size: 99, Kind: channel.AttachmentImage}}) {
		t.Fatalf("photo = %+v", m[1])
	}
	if m[2].Unsupported != "a voice message" || m[2].Attachments != nil {
		t.Fatalf("voice = %+v", m[2])
	}
	if m[3].Unsupported != "an animation" || m[3].Attachments != nil {
		t.Fatalf("animation = %+v", m[3])
	}
}

// fileAPI answers getFile from file (or getFileError) and the file URL with body (or status).
type fileAPI struct {
	srv          *httptest.Server
	file         string
	getFileError string
	body         string
	status       int

	mu   sync.Mutex
	urls []string
}

func newFileAPI(t *testing.T, configure func(*fileAPI)) (*fileAPI, *telegram.Adapter) {
	t.Helper()
	f := &fileAPI{file: `{"file_id":"D1","file_path":"documents/file_1.pdf","file_size":4}`, body: "%PDF"}
	if configure != nil {
		configure(f)
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.urls = append(f.urls, r.URL.Path)
		f.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/getFile") {
			if f.getFileError != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"`+f.getFileError+`"}`)
				return
			}
			_, _ = io.WriteString(w, `{"ok":true,"result":`+f.file+`}`)
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
		}
		_, _ = io.WriteString(w, f.body)
	}))
	t.Cleanup(f.srv.Close)
	return f, telegram.NewAdapter("123:secret", telegram.Options{APIBaseURL: f.srv.URL})
}

var doc = channel.Attachment{ID: "D1", Name: "report.pdf", Kind: channel.AttachmentDocument}

func TestTelegramDownloadFetchesTheFileThroughGetFile(t *testing.T) {
	f, a := newFileAPI(t, nil)
	if got := a.Capabilities().MaxDownloadBytes; got != 20*1024*1024 {
		t.Fatalf("MaxDownloadBytes = %d", got)
	}
	data, err := a.Download(t.Context(), doc, channel.DownloadOptions{MaxBytes: 1000})
	if err != nil || string(data) != "%PDF" {
		t.Fatalf("Download = %q, %v", data, err)
	}
	want := []string{"/bot123:secret/getFile", "/file/bot123:secret/documents/file_1.pdf"}
	if !reflect.DeepEqual(f.urls, want) {
		t.Fatalf("urls = %v", f.urls)
	}
}

func TestTelegramDownloadRefusesAFileOverTheLimit(t *testing.T) {
	cases := map[string]struct {
		att       channel.Attachment
		configure func(*fileAPI)
	}{
		"known size":      {att: channel.Attachment{ID: "D1", Name: "report.pdf", Size: 5000}},
		"getFile size":    {att: doc, configure: func(f *fileAPI) { f.file = `{"file_id":"D1","file_path":"x","file_size":5000}` }},
		"getFile too big": {att: doc, configure: func(f *fileAPI) { f.getFileError = "Bad Request: file is too big" }},
		"body too long":   {att: doc, configure: func(f *fileAPI) { f.body = strings.Repeat("x", 2000) }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, a := newFileAPI(t, c.configure)
			_, err := a.Download(t.Context(), c.att, channel.DownloadOptions{MaxBytes: 1000})
			var ce *channel.Error
			if !errors.As(err, &ce) || ce.Code != channel.CodeTooLarge {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestTelegramDownloadFailuresNeverCarryTheToken(t *testing.T) {
	cases := map[string]func(*fileAPI){
		"404":         func(f *fileAPI) { f.status = http.StatusNotFound },
		"bad file id": func(f *fileAPI) { f.getFileError = "Bad Request: wrong file_id" },
	}
	for name, configure := range cases {
		t.Run(name, func(t *testing.T) {
			_, a := newFileAPI(t, configure)
			_, err := a.Download(t.Context(), doc, channel.DownloadOptions{MaxBytes: 1000})
			var ce *channel.Error
			if !errors.As(err, &ce) || ce.Code != channel.CodeDownloadFailed {
				t.Fatalf("err = %v", err)
			}
			if !strings.Contains(err.Error(), "report.pdf") || strings.Contains(err.Error(), "secret") {
				t.Fatalf("message = %q", err.Error())
			}
		})
	}
	// A server that cannot be reached: the client's error names the URL, which holds the token.
	a := telegram.NewAdapter("123:secret", telegram.Options{APIBaseURL: "http://127.0.0.1:1"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := a.Download(ctx, doc, channel.DownloadOptions{MaxBytes: 1000})
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err = %v", err)
	}
}
