package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestEncodeWatchBitmapBounds(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 320, 160))
	for y := 0; y < 160; y++ {
		for x := 0; x < 320; x++ {
			v := uint8(x * 255 / 319)
			img.SetRGBA(x, y, color.RGBA{R: v, G: v, B: v, A: 255})
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	bmp, err := encodeWatchBitmap(buf.Bytes(), 144, 144, false, 1.0)
	if err != nil {
		t.Fatal(err)
	}
	if bmp.Width != 144 || bmp.Height != 72 {
		t.Fatalf("expected aspect-fitted 144x72 bitmap, got %dx%d", bmp.Width, bmp.Height)
	}
	if bmp.Stride != 18 {
		t.Fatalf("expected stride 18, got %d", bmp.Stride)
	}
	if len(bmp.Data) != bmp.Stride*bmp.Height {
		t.Fatalf("expected %d bytes, got %d", bmp.Stride*bmp.Height, len(bmp.Data))
	}
	if allZero(bmp.Data) {
		t.Fatal("expected dithered bitmap to contain black pixels")
	}
}

func TestEncodeWatchBitmapColor(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 320, 160))
	for y := 0; y < 160; y++ {
		for x := 0; x < 320; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(x * 255 / 319),
				G: uint8(y * 255 / 159),
				B: 180,
				A: 255,
			})
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	bmp, err := encodeWatchBitmap(buf.Bytes(), 200, 228, true, 1.0)
	if err != nil {
		t.Fatal(err)
	}
	if bmp.Width != 200 || bmp.Height != 100 {
		t.Fatalf("expected aspect-fitted 200x100 bitmap, got %dx%d", bmp.Width, bmp.Height)
	}
	if !bmp.Color {
		t.Fatal("expected color bitmap")
	}
	if bmp.Stride != 200 {
		t.Fatalf("expected color stride 200, got %d", bmp.Stride)
	}
	if len(bmp.Data) != 200*100 {
		t.Fatalf("expected 20000 bytes, got %d", len(bmp.Data))
	}
	if allZero(bmp.Data) {
		t.Fatal("expected color bitmap data")
	}
}

func TestEncodeWatchBitmapColorDithersMidtones(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 128, G: 128, B: 128, A: 255})
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	bmp, err := encodeWatchBitmap(buf.Bytes(), 16, 16, true, 1.0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[byte]bool{}
	for _, b := range bmp.Data {
		seen[b] = true
	}
	if len(seen) < 2 {
		t.Fatalf("expected dithered midtone to use multiple Pebble colors, got %#v", seen)
	}
	if !seen[0xd5] || !seen[0xea] {
		t.Fatalf("expected neighboring gray levels 0xd5 and 0xea, got %#v", seen)
	}
}

func TestPreviewPlanUsesScaledColorLimit(t *testing.T) {
	m := &MatrixClient{cfg: config{
		imagePreviewWidth:       200,
		imagePreviewHeight:      228,
		imagePreviewColorWidth:  112,
		imagePreviewColorHeight: 128,
	}}

	plan := m.previewPlan(previewCaps{Width: 200, Height: 228, Color: true})
	if plan.Width != 100 || plan.Height != 114 || plan.Scale != 2 {
		t.Fatalf("expected scaled color plan 100x114 @2x, got %dx%d @%dx",
			plan.Width, plan.Height, plan.Scale)
	}

	plan = m.previewPlan(previewCaps{Width: 144, Height: 168})
	if plan.Width != 144 || plan.Height != 168 || plan.Scale != 1 {
		t.Fatalf("expected mono plan 144x168 @1x, got %dx%d @%dx",
			plan.Width, plan.Height, plan.Scale)
	}
}

func allZero(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}
