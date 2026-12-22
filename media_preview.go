package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const (
	previewAppUUID = "6f1c26c5-7f04-4a45-b55a-3e7b7cfed001"

	previewKeyType   = 0
	previewKeyWidth  = 1
	previewKeyHeight = 2
	previewKeyStride = 3
	previewKeyTotal  = 4
	previewKeyOffset = 5
	previewKeyData   = 6
	previewKeyColor  = 7
	previewKeyScale  = 8

	previewMsgMeta  = 1
	previewMsgChunk = 2
	previewMsgDone  = 3
	previewMsgReady = 4
	previewMsgError = 5
	previewMsgQuery = 6

	imagePreviewTimeout = 30 * time.Second
	voiceNoteTimeout    = 25 * time.Second // how long a voice note's notification waits for its text
	previewReadyTimeout = 2500 * time.Millisecond
	previewQueryTimeout = 750 * time.Millisecond
	previewChunkBytes   = 96
)

type watchBitmap struct {
	Width  int
	Height int
	Stride int
	Color  bool
	Scale  int
	Data   []byte
}

type previewPlan struct {
	Width  int
	Height int
	Scale  int
}

type previewCaps struct {
	Width  int
	Height int
	Color  bool
}

type previewReadySignal struct {
	mu       sync.Mutex
	ch       chan previewCaps
	last     previewCaps
	haveLast bool
}

func (m *MatrixClient) openImagePreview(content *event.MessageEventContent) {
	m.previewMu.Lock()
	defer m.previewMu.Unlock()

	ctx, cancel := context.WithTimeout(m.ctx, imagePreviewTimeout)
	defer cancel()

	caps, err := m.launchPreviewApp(ctx)
	if err != nil {
		m.log.Warn().Err(err).Msg("failed to launch image preview watchapp")
		return
	}
	bmp, err := m.renderWatchBitmap(ctx, content, caps)
	if err != nil {
		m.log.Debug().Err(err).Msg("image preview unavailable")
		_ = m.sendPreviewError(ctx)
		return
	}
	if err := m.sendPreviewBitmap(ctx, bmp); err != nil {
		m.log.Warn().Err(err).Msg("failed to send image preview to watchapp")
	}
}

func (m *MatrixClient) renderWatchBitmap(ctx context.Context, content *event.MessageEventContent, caps previewCaps) (*watchBitmap, error) {
	plan := m.previewPlan(caps)
	data, err := m.downloadImagePreviewBytes(ctx, content, plan)
	if err != nil {
		return nil, err
	}
	bmp, err := encodeWatchBitmap(data, plan.Width, plan.Height, caps.Color, m.cfg.imagePreviewSaturation)
	if err != nil {
		return nil, err
	}
	bmp.Scale = plan.Scale
	return bmp, nil
}

func (m *MatrixClient) downloadImagePreviewBytes(ctx context.Context, content *event.MessageEventContent, plan previewPlan) ([]byte, error) {
	if info := content.Info; info != nil {
		if info.ThumbnailFile != nil && info.ThumbnailFile.URL != "" {
			return m.downloadContent(ctx, info.ThumbnailFile.URL, info.ThumbnailFile)
		}
		if info.ThumbnailURL != "" {
			return m.downloadContent(ctx, info.ThumbnailURL, nil)
		}
	}
	if content.URL != "" {
		if uri, err := content.URL.Parse(); err == nil {
			if data, err := m.downloadServerThumbnail(ctx, uri, plan); err == nil {
				return data, nil
			} else {
				m.log.Debug().Err(err).Msg("server thumbnail download failed; falling back to full image")
			}
		}
		return m.downloadContent(ctx, content.URL, nil)
	}
	if content.File != nil && content.File.URL != "" {
		return m.downloadContent(ctx, content.File.URL, content.File)
	}
	return nil, errors.New("image message has no downloadable media URL")
}

func (m *MatrixClient) downloadServerThumbnail(ctx context.Context, uri id.ContentURI, plan previewPlan) ([]byte, error) {
	resp, err := m.cli.DownloadThumbnail(
		ctx,
		uri,
		plan.Height,
		plan.Width,
		mautrix.DownloadThumbnailExtra{Method: "scale"},
	)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, err
	}
	return m.readMediaResponse(resp)
}

func (m *MatrixClient) downloadContent(ctx context.Context, uriString id.ContentURIString, encrypted *event.EncryptedFileInfo) ([]byte, error) {
	uri, err := uriString.Parse()
	if err != nil {
		return nil, err
	}
	resp, err := m.cli.Download(ctx, uri)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, err
	}
	data, err := m.readMediaResponse(resp)
	if err != nil {
		return nil, err
	}
	if encrypted != nil {
		if err := encrypted.DecryptInPlace(data); err != nil {
			return nil, err
		}
	}
	return data, nil
}

func (m *MatrixClient) readMediaResponse(resp *http.Response) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, errors.New("empty media response")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("media download returned HTTP %d", resp.StatusCode)
	}
	maxBytes := m.cfg.imagePreviewBytes
	if maxBytes <= 0 {
		maxBytes = 4 * 1024 * 1024
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("media too large for preview: %d bytes", resp.ContentLength)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("media too large for preview: >%d bytes", maxBytes)
	}
	return data, nil
}

func encodeWatchBitmap(data []byte, maxWidth, maxHeight int, color bool, saturation float64) (*watchBitmap, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return nil, errors.New("image has empty bounds")
	}
	w, h := previewBitmapSize(b.Dx(), b.Dy(), maxWidth, maxHeight)
	if color {
		stride := w
		out := make([]byte, stride*h)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				srcX := b.Min.X + (2*x+1)*b.Dx()/(2*w)
				srcY := b.Min.Y + (2*y+1)*b.Dy()/(2*h)
				pr, pg, pb := pixelRGB8(img, srcX, srcY)
				pr, pg, pb = boostChromaOKLab(pr, pg, pb, saturation)
				out[y*stride+x] = ditheredPebbleColor8(pr, pg, pb, blueNoiseThreshold(x, y))
			}
		}
		return &watchBitmap{Width: w, Height: h, Stride: stride, Color: true, Scale: 1, Data: out}, nil
	}
	stride := (w + 7) / 8
	out := make([]byte, stride*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			srcX := b.Min.X + (2*x+1)*b.Dx()/(2*w)
			srcY := b.Min.Y + (2*y+1)*b.Dy()/(2*h)
			lum := pixelLuminance(img, srcX, srcY)
			if lum < blueNoiseThreshold(x, y) {
				out[y*stride+x/8] |= 1 << uint(7-(x&7))
			}
		}
	}
	return &watchBitmap{Width: w, Height: h, Stride: stride, Scale: 1, Data: out}, nil
}

func previewBitmapSize(srcW, srcH, maxWidth, maxHeight int) (int, int) {
	if maxWidth < 1 {
		maxWidth = 200
	}
	if maxHeight < 1 {
		maxHeight = 228
	}
	scale := math.Min(float64(maxWidth)/float64(srcW), float64(maxHeight)/float64(srcH))
	if scale > 1 {
		scale = 1
	}
	w := max(1, int(math.Round(float64(srcW)*scale)))
	h := max(1, int(math.Round(float64(srcH)*scale)))
	return w, h
}

func pixelLuminance(img image.Image, x, y int) int {
	r, g, b := pixelRGB8(img, x, y)
	return (299*int(r) + 587*int(g) + 114*int(b)) / 1000
}

func pixelRGB8(img image.Image, x, y int) (uint8, uint8, uint8) {
	r, g, b, a := img.At(x, y).RGBA()
	if a < 0xffff {
		// Blend transparency against white. Color.RGBA returns premultiplied channels; the bounds
		// checks keep unusual Color implementations from overflowing the composite.
		if r > a || g > a || b > a {
			r = r * a / 0xffff
			g = g * a / 0xffff
			b = b * a / 0xffff
		}
		r += 0xffff - a
		g += 0xffff - a
		b += 0xffff - a
	}
	return uint8(clamp255(r / 257)), uint8(clamp255(g / 257)), uint8(clamp255(b / 257))
}

func clamp255(v uint32) uint32 {
	if v > 255 {
		return 255
	}
	return v
}

func ditheredPebbleColor8(r, g, b uint8, threshold int) byte {
	return 0xc0 |
		(ditheredPebbleChannel(r, threshold) << 4) |
		(ditheredPebbleChannel(g, threshold) << 2) |
		ditheredPebbleChannel(b, threshold)
}

func ditheredPebbleChannel(v uint8, threshold int) byte {
	scaled := int(v) * 3
	level := scaled / 255
	if level < 3 && scaled%255 > threshold {
		level++
	}
	return byte(level)
}

func (m *MatrixClient) launchPreviewApp(ctx context.Context) (previewCaps, error) {
	ready := m.waitForNextPreviewReady()
	m.ext.RegisterApp(previewAppUUID)
	m.ext.LaunchApp(previewAppUUID)
	if err := m.sendPreviewQuery(ctx); err != nil {
		m.log.Debug().Err(err).Msg("preview watchapp capability query failed")
	}
	select {
	case caps := <-ready:
		return m.normalizePreviewCaps(caps), nil
	case <-time.After(previewReadyTimeout):
		if caps, ok := m.lastPreviewCaps(); ok {
			m.log.Debug().Msg("preview watchapp did not signal ready before timeout; reusing last capabilities")
			return m.normalizePreviewCaps(caps), nil
		}
		m.log.Debug().Msg("preview watchapp did not signal ready before timeout; using monochrome fallback")
		return m.normalizePreviewCaps(previewCaps{}), nil
	case <-ctx.Done():
		return previewCaps{}, ctx.Err()
	}
}

func (m *MatrixClient) sendPreviewQuery(ctx context.Context) error {
	queryCtx, cancel := context.WithTimeout(ctx, previewQueryTimeout)
	defer cancel()
	return m.sendPreviewMessage(queryCtx, map[int]AppValue{previewKeyType: U8(previewMsgQuery)})
}

func (m *MatrixClient) sendPreviewBitmap(ctx context.Context, bmp *watchBitmap) error {
	scale := bmp.Scale
	if scale < 1 {
		scale = 1
	}
	total := (len(bmp.Data) + previewChunkBytes - 1) / previewChunkBytes
	if err := m.sendPreviewMessage(ctx, map[int]AppValue{
		previewKeyType:   U8(previewMsgMeta),
		previewKeyWidth:  U16(bmp.Width),
		previewKeyHeight: U16(bmp.Height),
		previewKeyStride: U16(bmp.Stride),
		previewKeyTotal:  U16(total),
		previewKeyColor:  U8(boolByte(bmp.Color)),
		previewKeyScale:  U8(scale),
	}); err != nil {
		return err
	}
	for offset := 0; offset < len(bmp.Data); offset += previewChunkBytes {
		end := min(offset+previewChunkBytes, len(bmp.Data))
		if err := m.sendPreviewMessage(ctx, map[int]AppValue{
			previewKeyType:   U8(previewMsgChunk),
			previewKeyOffset: U16(offset),
			previewKeyData:   Blob(bmp.Data[offset:end]),
		}); err != nil {
			return err
		}
	}
	return m.sendPreviewMessage(ctx, map[int]AppValue{previewKeyType: U8(previewMsgDone)})
}

func (m *MatrixClient) sendPreviewError(ctx context.Context) error {
	return m.sendPreviewMessage(ctx, map[int]AppValue{previewKeyType: U8(previewMsgError)})
}

func (m *MatrixClient) sendPreviewMessage(ctx context.Context, data map[int]AppValue) error {
	result := make(chan string, 1)
	m.ext.SendAppMessage(previewAppUUID, data, func(s string) {
		select {
		case result <- s:
		default:
		}
	})
	select {
	case r := <-result:
		if r != "ack" {
			return fmt.Errorf("watchapp AppMessage returned %s", r)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *MatrixClient) previewPlan(caps previewCaps) previewPlan {
	width, height := m.previewDisplayBounds(caps)
	scale := 1
	if caps.Color {
		colorWidth := min(width, m.cfg.imagePreviewColorWidth)
		colorHeight := min(height, m.cfg.imagePreviewColorHeight)
		if width > colorWidth || height > colorHeight {
			scale = 2
			width = min(colorWidth, max(1, width/2))
			height = min(colorHeight, max(1, height/2))
		} else {
			width = colorWidth
			height = colorHeight
		}
	}
	return previewPlan{Width: max(1, width), Height: max(1, height), Scale: scale}
}

func (m *MatrixClient) previewDisplayBounds(caps previewCaps) (int, int) {
	width := m.cfg.imagePreviewWidth
	height := m.cfg.imagePreviewHeight
	if caps.Width > 0 {
		width = min(width, caps.Width)
	}
	if caps.Height > 0 {
		height = min(height, caps.Height)
	}
	return max(1, width), max(1, height)
}

func (m *MatrixClient) normalizePreviewCaps(caps previewCaps) previewCaps {
	if caps.Width <= 0 {
		caps.Width = m.cfg.imagePreviewWidth
	}
	if caps.Height <= 0 {
		caps.Height = m.cfg.imagePreviewHeight
	}
	return caps
}

func boolByte(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (m *MatrixClient) waitForNextPreviewReady() <-chan previewCaps {
	ch := make(chan previewCaps, 1)
	m.previewReady.mu.Lock()
	m.previewReady.ch = ch
	m.previewReady.mu.Unlock()
	return ch
}

func (m *MatrixClient) markPreviewReady(caps previewCaps) {
	m.previewReady.mu.Lock()
	ch := m.previewReady.ch
	m.previewReady.ch = nil
	if caps.Width > 0 && caps.Height > 0 {
		m.previewReady.last = caps
		m.previewReady.haveLast = true
	}
	m.previewReady.mu.Unlock()
	if ch != nil {
		ch <- caps
		close(ch)
	}
}

func (m *MatrixClient) lastPreviewCaps() (previewCaps, bool) {
	m.previewReady.mu.Lock()
	defer m.previewReady.mu.Unlock()
	return m.previewReady.last, m.previewReady.haveLast
}

func previewCapsFromMessage(data map[string]any) previewCaps {
	return previewCaps{
		Width:  appMessageInt(data, previewKeyWidth),
		Height: appMessageInt(data, previewKeyHeight),
		Color:  appMessageInt(data, previewKeyColor) != 0,
	}
}

func appMessageInt(data map[string]any, key int) int {
	v := data[fmt.Sprintf("%d", key)]
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case uint8:
		return int(n)
	case string:
		var i int
		_, _ = fmt.Sscanf(n, "%d", &i)
		return i
	default:
		return 0
	}
}

// notificationImageSide is the thumbnail size asked of the server for an inline notification picture:
// stoandl shrinks it to what the watch asks for (at most 300 px).
const notificationImageSide = 320

// notificationImage is an image message's picture as a PNG data: URI for Notify, or "" when it can't be
// fetched or decoded in time (the notification then goes out without it). PNG because every stoandl
// decodes it (JPEG needs the full JRE).
func (m *MatrixClient) notificationImage(ctx context.Context, content *event.MessageEventContent) string {
	ctx, cancel := context.WithTimeout(ctx, imagePreviewTimeout)
	defer cancel()
	data, err := m.downloadImagePreviewBytes(ctx, content, previewPlan{Width: notificationImageSide, Height: notificationImageSide, Scale: 1})
	if err != nil {
		m.log.Debug().Err(err).Msg("notification image unavailable")
		return ""
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		m.log.Debug().Err(err).Msg("notification image undecodable")
		return ""
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

// canTranscribe asks the daemon, before a note is downloaded, whether it would transcribe one now: `off` and
// `unavailable: …` come before it looks at the file, and the empty path is an `error: …` otherwise. Asked each
// time, as the user can switch voice on or off meanwhile.
func (m *MatrixClient) canTranscribe(ctx context.Context) bool {
	answer := make(chan bool, 1)
	m.ext.Transcribe("", "", func(_ string, err error) {
		answer <- err == nil || strings.HasPrefix(err.Error(), "error:")
	})
	select {
	case can := <-answer:
		return can
	case <-ctx.Done():
		return false
	}
}

// voiceNoteText downloads (and decrypts) a voice note to a private temp file and has the daemon transcribe it.
// "" when there is no text within timeout: voice is off in stoandl, nothing was said, something failed, or ctx ended.
func (m *MatrixClient) voiceNoteText(ctx context.Context, content *event.MessageEventContent, timeout time.Duration) string {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if !m.canTranscribe(ctx) {
		return ""
	}
	var data []byte
	var err error
	switch {
	case content.File != nil && content.File.URL != "":
		data, err = m.downloadContent(ctx, content.File.URL, content.File)
	case content.URL != "":
		data, err = m.downloadContent(ctx, content.URL, nil)
	default:
		return ""
	}
	if err != nil {
		m.log.Debug().Err(err).Msg("voice note download failed")
		return ""
	}
	f, err := os.CreateTemp("", "stoandl-matrix-voice-*.ogg")
	if err != nil {
		return ""
	}
	defer os.Remove(f.Name())
	_, werr := f.Write(data)
	if cerr := f.Close(); werr != nil || cerr != nil {
		return ""
	}
	answer := make(chan string, 1)
	m.ext.Transcribe(f.Name(), "", func(text string, err error) {
		if err != nil {
			m.log.Debug().Err(err).Msg("voice note not transcribed")
		}
		answer <- strings.TrimSpace(text)
	})
	select {
	case text := <-answer:
		return text
	case <-ctx.Done():
		m.log.Debug().Msg("voice note not transcribed in time")
		return ""
	}
}
