// Package-local stoandl extension helper (Go) — a thin wrapper over the newline-delimited JSON-RPC
// protocol stoandl speaks to its extensions (see ../../docs/extensions.md). This is the Go counterpart
// of stoandl_ext.py: copy it next to your extension (keep it in `package main`) and drive it from your
// own service loop.
//
// An extension is a child process stoandl spawns. It reads requests/notifications on stdin and writes on
// stdout (one JSON object per line). NEVER write to stdout yourself — use Ext.Log() (which writes to
// stderr, folded into stoandl's log). stdout is the wire; a stray write corrupts the frame.
package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Namespace for turning a human-friendly ReplaceID string into a stable UUID (so a re-send is the
// same watch notification across daemon restarts). Arbitrary but fixed.
var replaceIDNamespace = [16]byte{0x9e, 0x4f, 0x21, 0xb7, 0x1c, 0x3a, 0x4d, 0x8e, 0xa6, 0x10, 0x77, 0x2b, 0xc3, 0x55, 0xd9, 0x01}

// Notification is one watch notification to push via Ext.Notify.
type Notification struct {
	Title    string
	Body     string
	AppName  string // THE policy key (per-app mute/style). Default = the extension name.
	Subtitle string
	// Sender is what the watch's notification history groups by (PebbleOS 4.39+), typically the
	// conversation (a group chat's name); empty groups by Title.
	Sender string

	// Actions become menu items; the chosen one comes back via OnAction(itemID, actionID).
	Actions [][2]string // each entry is {id, label}
	// CannedReplies adds a Reply menu; the chosen/dictated text comes back via OnReply(itemID, text).
	CannedReplies []string
	AllowVoice    bool

	ExtToken string // your own correlation tag, echoed back verbatim in callbacks
	Icon     string // iconCode (optional; per-app override wins)
	Color    string // optional
	Vibe     string // optional

	// ReplaceID: a stable string that makes a re-send the same watch notification instead of a duplicate.
	// It can't change one: the watch keeps the text it has and only closes its popup. Send it once, complete.
	ReplaceID string

	// Image: a picture shown in the notification on watches that can (a data: URI, a file: URI or an
	// absolute path; PNG or JPEG). Only sent while Ext.NotificationImages is true.
	Image string

	// OnItem, if set, is called with the daemon-issued watch item id once the watch accepts the
	// notification ("" if the app was muted or no watch is connected). Use it to correlate replies.
	OnItem func(itemID string)
}

// AppValue is a typed AppMessage dict value (JSON has one number type but watchapps distinguish widths).
type AppValue map[string]any

func U8(v int) AppValue      { return AppValue{"t": "uint8", "v": v} }
func U16(v int) AppValue     { return AppValue{"t": "uint16", "v": v} }
func U32(v int) AppValue     { return AppValue{"t": "uint", "v": v} }
func I8(v int) AppValue      { return AppValue{"t": "int8", "v": v} }
func I16(v int) AppValue     { return AppValue{"t": "int16", "v": v} }
func I32(v int) AppValue     { return AppValue{"t": "int", "v": v} }
func CStr(v string) AppValue { return AppValue{"t": "cstring", "v": v} }
func Blob(b []byte) AppValue {
	return AppValue{"t": "bytes", "v": base64.StdEncoding.EncodeToString(b)}
}

// Ext is a running extension: framing + dispatch to the On* handlers.
type Ext struct {
	out *bufio.Writer

	writeMu sync.Mutex
	idMu    sync.Mutex
	nextID  int

	pendMu  sync.Mutex
	pending map[int]func(map[string]any)

	// Populated from the initialize handshake.
	Config map[string]string // your extension.<name>.<key> settings
	Watch  map[string]any    // {"connected": bool, ...}

	// Optional handlers — assign before calling Run().
	OnInitialize func()
	// NotificationImages: the connected watch shows pictures attached to a Notify (set before
	// OnWatchConnected runs, on every connect).
	NotificationImages atomic.Bool
	OnWatchConnected   func()
	OnAction           func(itemID, action string)
	OnReply            func(itemID, text string)
	OnDismiss          func(itemID string)
	// OnDisplayed: the watch opened this notification in its window (the host's
	// notification.window_state, PebbleOS 4.40+), so the user is reading it.
	OnDisplayed  func(itemID string)
	OnAppMessage func(uuid string, txn int, data map[string]any)
}

func NewExt() *Ext {
	return &Ext{
		out:     bufio.NewWriter(os.Stdout),
		pending: map[int]func(map[string]any){},
		Config:  map[string]string{},
		Watch:   map[string]any{},
	}
}

func (e *Ext) send(obj map[string]any) {
	b, err := json.Marshal(obj)
	if err != nil {
		e.Log("marshal error: ", err)
		return
	}
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	e.out.Write(b)
	e.out.WriteByte('\n')
	e.out.Flush()
}

// Log writes to stderr (folded into stoandl's log under this extension's tag). NEVER use fmt.Print* —
// stdout is the protocol wire.
func (e *Ext) Log(args ...any) {
	fmt.Fprintln(os.Stderr, args...)
}

// Logf is the formatted variant of Log.
func (e *Ext) Logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

func (e *Ext) reqID() int {
	e.idMu.Lock()
	defer e.idMu.Unlock()
	e.nextID++
	return e.nextID
}

// Notify pushes a notification to the watch.
func (e *Ext) Notify(n Notification) {
	rid := e.reqID()
	params := map[string]any{"title": n.Title, "body": n.Body}
	if n.ReplaceID != "" {
		params["itemId"] = uuid5(replaceIDNamespace, n.ReplaceID)
	}
	if n.AppName != "" {
		params["appName"] = n.AppName
	}
	if n.Subtitle != "" {
		params["subtitle"] = n.Subtitle
	}
	if n.Sender != "" {
		params["sender"] = n.Sender
	}
	if n.ExtToken != "" {
		params["extToken"] = n.ExtToken
	}
	if n.Icon != "" {
		params["iconCode"] = n.Icon
	}
	if n.Color != "" {
		params["color"] = n.Color
	}
	if n.Vibe != "" {
		params["vibe"] = n.Vibe
	}
	if n.Image != "" {
		params["image"] = n.Image
	}
	if len(n.Actions) > 0 {
		acts := make([]map[string]any, 0, len(n.Actions))
		for _, a := range n.Actions {
			acts = append(acts, map[string]any{"id": a[0], "label": a[1]})
		}
		params["actions"] = acts
	}
	if len(n.CannedReplies) > 0 {
		params["reply"] = map[string]any{"cannedReplies": n.CannedReplies, "allowVoice": n.AllowVoice}
	}
	if n.OnItem != nil {
		onItem := n.OnItem
		e.pendMu.Lock()
		e.pending[rid] = func(res map[string]any) {
			itemID, _ := res["itemId"].(string)
			onItem(itemID)
		}
		e.pendMu.Unlock()
	}
	e.send(map[string]any{"jsonrpc": "2.0", "id": rid, "method": "notify", "params": params})
}

// Close clears a notification from the watch (e.g. the message was read elsewhere).
func (e *Ext) Close(itemID string) {
	e.send(map[string]any{"jsonrpc": "2.0", "method": "closeNotification", "params": map[string]any{"itemId": itemID}})
}

func (e *Ext) request(method string, params map[string]any, onResult func(map[string]any)) {
	rid := e.reqID()
	if onResult != nil {
		e.pendMu.Lock()
		e.pending[rid] = onResult
		e.pendMu.Unlock()
	}
	e.send(map[string]any{"jsonrpc": "2.0", "id": rid, "method": method, "params": params})
}

// Transcribe asks the daemon to turn the audio file at path (WAV or Ogg/Opus) into text with its own
// speech-to-text (stoandl's voice.* settings). done gets the text, or an error ("off" when the user hasn't
// set up voice).
func (e *Ext) Transcribe(path, language string, done func(text string, err error)) {
	params := map[string]any{"path": path}
	if language != "" {
		params["language"] = language
	}
	e.request("transcribe", params, func(res map[string]any) {
		if errObj, ok := res["error"].(map[string]any); ok {
			msg, _ := errObj["message"].(string)
			done("", fmt.Errorf("%s", msg))
			return
		}
		text, _ := res["text"].(string)
		done(text, nil)
	})
}

// KeepAwake asks the host to keep the machine out of suspend while this extension works, for total (at most a
// minute) or until the returned release is called. A host that refuses or doesn't know it changes nothing.
func (e *Ext) KeepAwake(why string, total time.Duration) (release func()) {
	var mu sync.Mutex
	token, released := "", false
	drop := func(t string) { e.request("release", map[string]any{"token": t}, nil) }
	e.request("keepAwake", map[string]any{"why": why, "maxMs": total.Milliseconds()}, func(res map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		if token, _ = res["token"].(string); token != "" && released {
			drop(token) // done before the host answered
		}
	})
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if released = true; token != "" {
			drop(token)
		}
	}
}

// RegisterApp arms inbound AppMessages from a watchapp UUID — they arrive via OnAppMessage.
func (e *Ext) RegisterApp(uuid string) {
	e.request("registerApp", map[string]any{"uuid": uuid}, nil)
}

// SendAppMessage sends an AppMessage; onResult (if set) receives "ack"/"nack"/"timeout"/"error".
func (e *Ext) SendAppMessage(uuid string, data map[int]AppValue, onResult func(string)) {
	d := map[string]any{}
	for k, v := range data {
		d[fmt.Sprintf("%d", k)] = v
	}
	var cb func(map[string]any)
	if onResult != nil {
		cb = func(res map[string]any) { s, _ := res["result"].(string); onResult(s) }
	}
	e.request("sendAppMessage", map[string]any{"uuid": uuid, "data": d}, cb)
}

func (e *Ext) LaunchApp(uuid string)  { e.request("launchApp", map[string]any{"uuid": uuid}, nil) }
func (e *Ext) StopApp(uuid string)    { e.request("stopApp", map[string]any{"uuid": uuid}, nil) }
func (e *Ext) InstallPbw(path string) { e.request("installPbw", map[string]any{"path": path}, nil) }

// Run blocks reading stdin and dispatching to the On* handlers until stoandl closes the pipe. name/
// capabilities/egress/cannedReplyDefaults are returned in the initialize handshake (informational).
func (e *Ext) Run(name string, capabilities, egress, cannedReplyDefaults []string) {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024) // allow long frames
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			e.Logf("ignoring non-JSON line: %.200s", line)
			continue
		}
		method, _ := msg["method"].(string)
		params, _ := msg["params"].(map[string]any)
		switch {
		case method == "initialize":
			if p, ok := params["config"].(map[string]any); ok {
				for k, v := range p {
					e.Config[k] = fmt.Sprintf("%v", v)
				}
			}
			if w, ok := params["watch"].(map[string]any); ok {
				e.Watch = w
			}
			e.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{
				"name":                name,
				"protocolVersion":     1,
				"capabilities":        capabilities,
				"egress":              egress,
				"cannedReplyDefaults": cannedReplyDefaults,
			}})
			if e.OnInitialize != nil {
				e.OnInitialize()
			}
		case method == "onWatchConnected":
			// Whether pictures attached to Notify show on the connected watch (it can, and the user
			// left notification.images on).
			images, _ := params["notificationImages"].(bool)
			e.NotificationImages.Store(images)
			if e.OnWatchConnected != nil {
				e.OnWatchConnected()
			}
		case method == "onAction":
			if e.OnAction != nil {
				e.OnAction(str(params, "itemId"), str(params, "action"))
			}
		case method == "onReply":
			if e.OnReply != nil {
				e.OnReply(str(params, "itemId"), str(params, "text"))
			}
		case method == "onDismiss":
			if e.OnDismiss != nil {
				e.OnDismiss(str(params, "itemId"))
			}
		case method == "onDisplayed":
			if e.OnDisplayed != nil {
				e.OnDisplayed(str(params, "itemId"))
			}
		case method == "onAppMessage":
			if e.OnAppMessage != nil {
				data := map[string]any{}
				if d, ok := params["data"].(map[string]any); ok {
					for k, tv := range d {
						if m, ok := tv.(map[string]any); ok {
							data[k] = m["v"]
						}
					}
				}
				txn := 0
				if f, ok := params["transactionId"].(float64); ok {
					txn = int(f)
				}
				e.OnAppMessage(str(params, "uuid"), txn, data)
			}
		case method == "shutdown":
			return
		case method == "" && msg["result"] != nil:
			id := 0
			if f, ok := msg["id"].(float64); ok {
				id = int(f)
			}
			e.pendMu.Lock()
			cb := e.pending[id]
			delete(e.pending, id)
			e.pendMu.Unlock()
			if cb != nil {
				if res, ok := msg["result"].(map[string]any); ok {
					cb(res)
				} else {
					cb(map[string]any{})
				}
			}
		case method == "" && msg["error"] != nil:
			// An error reply to one of our requests — drop the pending callback so it doesn't leak.
			id := 0
			if f, ok := msg["id"].(float64); ok {
				id = int(f)
			}
			e.pendMu.Lock()
			cb := e.pending[id]
			delete(e.pending, id)
			e.pendMu.Unlock()
			if cb != nil {
				// The callback sees {"error": {...}} instead of a result.
				cb(map[string]any{"error": msg["error"]})
			} else {
				e.Logf("request %d failed: %v", id, msg["error"])
			}
		}
	}
}

func str(m map[string]any, k string) string {
	if m == nil {
		return ""
	}
	s, _ := m[k].(string)
	return s
}

// uuid5 derives a stable v5 UUID string from (namespace, name).
func uuid5(ns [16]byte, name string) string {
	h := sha1.New()
	h.Write(ns[:])
	h.Write([]byte(name))
	s := h.Sum(nil)
	var u [16]byte
	copy(u[:], s[:16])
	u[6] = (u[6] & 0x0f) | 0x50 // version 5
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}
