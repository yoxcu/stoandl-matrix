package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// fakeHost is stoandl's side of the wire: it records every request and answers those reply knows.
type fakeHost struct {
	mu    sync.Mutex
	calls []map[string]any
	ext   *Ext
	reply func(method string, params map[string]any) map[string]any
}

func (h *fakeHost) Write(p []byte) (int, error) {
	for _, line := range bytes.Split(bytes.TrimSpace(p), []byte("\n")) {
		var msg map[string]any
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		h.mu.Lock()
		h.calls = append(h.calls, msg)
		h.mu.Unlock()
		method, _ := msg["method"].(string)
		params, _ := msg["params"].(map[string]any)
		rid, _ := msg["id"].(float64)
		go func() {
			res := h.reply(method, params)
			h.ext.pendMu.Lock()
			cb := h.ext.pending[int(rid)]
			h.ext.pendMu.Unlock()
			if res != nil && cb != nil {
				cb(res)
			}
		}()
	}
	return len(p), nil
}

func (h *fakeHost) named(method string) (out []map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.calls {
		if c["method"] == method {
			out = append(out, c["params"].(map[string]any))
		}
	}
	return out
}

func (h *fakeHost) order() (out []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.calls {
		out = append(out, c["method"].(string))
	}
	return out
}

func voiceClient(t *testing.T, reply func(string, map[string]any) map[string]any) (*MatrixClient, *fakeHost) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/example.org/note") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("OggS note"))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("TMPDIR", t.TempDir())
	ext := NewExt()
	h := &fakeHost{ext: ext, reply: reply}
	ext.out = bufio.NewWriter(h)
	m := NewMatrixClient(context.Background(), ext, config{notify: notifyAll, transcribeVoice: true, logLevel: "info"})
	cli, err := mautrix.NewClient(srv.URL, "@me:example.org", "token")
	if err != nil {
		t.Fatal(err)
	}
	m.cli = cli
	return m, h
}

func voiceEvent(url id.ContentURIString) (context.Context, *event.Event) {
	ctx := context.WithValue(context.Background(), mautrix.SyncTokenContextKey, "s1")
	return ctx, &event.Event{Sender: "@anna:example.org", RoomID: "!room:example.org", ID: "$voice", Type: event.EventMessage,
		Content: event.Content{Parsed: &event.MessageEventContent{MsgType: event.MsgAudio, Body: "note.ogg", FileName: "Voice message",
			URL: url, MSC3245Voice: &event.MSC3245Voice{}}}}
}

func waitForCall(t *testing.T, h *fakeHost, method string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if len(h.named(method)) > 0 {
			return
		}
	}
	t.Fatalf("no %s; got %v", method, h.order())
}

func TestVoiceNoteGoesOutOnceWithItsText(t *testing.T) {
	heard := ""
	m, h := voiceClient(t, func(method string, params map[string]any) map[string]any {
		switch method {
		case "keepAwake":
			return map[string]any{"token": "hold"}
		case "transcribe":
			if params["path"] == "" {
				return map[string]any{"error": map[string]any{"message": "error: no such file "}}
			}
			data, _ := os.ReadFile(params["path"].(string))
			heard = string(data)
			time.Sleep(50 * time.Millisecond)
			return map[string]any{"text": " bin gleich da "}
		}
		return nil
	})
	m.onMessage(voiceEvent("mxc://example.org/note"))
	waitForCall(t, h, "release")
	if n := h.named("notify"); len(n) != 1 || n[0]["body"] != "🎤 bin gleich da" {
		t.Fatalf("one notification with the text, got %v", n)
	}
	if heard != "OggS note" {
		t.Fatalf("the daemon reads the note, got %q", heard)
	}
	if got := strings.Join(h.order(), " "); got != "keepAwake transcribe transcribe notify release" {
		t.Fatalf("awake until it is sent, got %s", got)
	}
	if left, _ := os.ReadDir(os.TempDir()); len(left) != 0 {
		t.Fatalf("the note is left behind: %v", left)
	}
}

func TestVoiceNoteWithoutTextGoesOutAsItIs(t *testing.T) {
	off := func(method string, _ map[string]any) map[string]any {
		if method == "transcribe" {
			return map[string]any{"error": map[string]any{"message": "off"}}
		}
		return map[string]any{"error": map[string]any{"message": "method not found"}}
	}
	for _, url := range []id.ContentURIString{"mxc://example.org/note", "mxc://example.org/gone", ""} {
		m, h := voiceClient(t, off)
		m.onMessage(voiceEvent(url))
		waitForCall(t, h, "notify")
		if n := h.named("notify"); len(n) != 1 || n[0]["body"] != "🎤 Voice message" {
			t.Fatalf("%q: today's notification, got %v", url, n)
		}
	}
}

func TestVoiceNoteIsNotDownloadedWithVoiceOff(t *testing.T) {
	for _, why := range []string{"off", "unavailable: voice.command is empty", "error: no such file "} {
		m, h := voiceClient(t, func(method string, _ map[string]any) map[string]any {
			if method == "transcribe" {
				return map[string]any{"error": map[string]any{"message": why}}
			}
			return nil
		})
		var downloads atomic.Int32
		m.cli.Client = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			downloads.Add(1)
			return http.DefaultTransport.RoundTrip(r)
		})}
		m.onMessage(voiceEvent("mxc://example.org/note"))
		waitForCall(t, h, "notify")
		if on := strings.HasPrefix(why, "error:"); (downloads.Load() > 0) != on {
			t.Fatalf("%q: %d downloads", why, downloads.Load())
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVoiceNoteDoesNotWaitForever(t *testing.T) {
	m, h := voiceClient(t, func(string, map[string]any) map[string]any { return nil })
	_, evt := voiceEvent("mxc://example.org/note")
	start := time.Now()
	if text := m.voiceNoteText(context.Background(), evt.Content.AsMessage(), 300*time.Millisecond); text != "" {
		t.Fatalf("got %q", text)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("waited %s", took)
	}
	if len(h.named("transcribe")) != 1 {
		t.Fatal("asked once")
	}
}

// A receipt of ours clears the room off the watch; a message of it still held then must not arrive afterwards.
func TestVoiceNoteReadElsewhereWhileHeldIsNotSent(t *testing.T) {
	answer := make(chan struct{})
	m, h := voiceClient(t, func(method string, _ map[string]any) map[string]any {
		switch method {
		case "keepAwake":
			return map[string]any{"token": "hold"}
		case "transcribe":
			<-answer
			return map[string]any{"text": "bin gleich da"}
		}
		return nil
	})
	read := func(room id.RoomID) {
		m.onReceipt(context.Background(), &event.Event{RoomID: room, Type: event.EphemeralEventReceipt,
			Content: event.Content{Parsed: &event.ReceiptEventContent{"$voice": {event.ReceiptTypeRead: {"@me:example.org": {}}}}}})
	}
	m.onMessage(voiceEvent("mxc://example.org/note"))
	waitForCall(t, h, "transcribe")
	read("!other:example.org")
	read("!room:example.org")
	waitForCall(t, h, "release") // at once, not when the text is there
	close(answer)
	if n := h.named("notify"); len(n) != 0 {
		t.Fatalf("read already, got %v", n)
	}
	// The next one goes out, and nothing stays registered.
	m.onMessage(voiceEvent("mxc://example.org/note"))
	waitForCall(t, h, "notify")
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.held) != 0 {
		t.Fatalf("still held: %v", m.held)
	}
}
