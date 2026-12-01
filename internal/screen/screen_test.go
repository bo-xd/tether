package screen

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func makeTestPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestCaptureJPEGScaleAndRegion(t *testing.T) {
	var gotRegion string
	outFile := filepath.Join(t.TempDir(), "shot.jpg")

	res, err := Capture(context.Background(), Options{
		ActiveWindow: true,
		Scale:        0.5,
		OutputPath:   outFile,
		ActiveRegionFunc: func(ctx context.Context) (string, error) {
			return "10,20 200x100", nil
		},
		GrimFunc: func(ctx context.Context, region string) ([]byte, error) {
			gotRegion = region
			return makeTestPNG(200, 100), nil
		},
	})
	if err != nil {
		t.Fatalf("Capture failed: %v", err)
	}
	if gotRegion != "10,20 200x100" {
		t.Fatalf("expected region '10,20 200x100', got %q", gotRegion)
	}
	if res.Format != "jpeg" || res.Width != 100 || res.Height != 50 {
		t.Fatalf("unexpected result: format=%s %dx%d", res.Format, res.Width, res.Height)
	}
	if _, err := jpeg.Decode(bytes.NewReader(res.Data)); err != nil {
		t.Fatalf("invalid jpeg output: %v", err)
	}
	if info, err := os.Stat(outFile); err != nil || info.Size() == 0 {
		t.Fatalf("output file missing or empty: %v", err)
	}
}

func TestCapturePNG(t *testing.T) {
	res, err := Capture(context.Background(), Options{
		Format: "png",
		GrimFunc: func(ctx context.Context, region string) ([]byte, error) {
			return makeTestPNG(64, 32), nil
		},
	})
	if err != nil {
		t.Fatalf("Capture PNG failed: %v", err)
	}
	if res.Format != "png" || res.Width != 64 || res.Height != 32 {
		t.Fatalf("unexpected PNG result: %+v", res)
	}
}

func TestCaptureIgnoresInfScale(t *testing.T) {
	res, err := Capture(context.Background(), Options{
		Format: "png",
		Scale:  math.Inf(1),
		GrimFunc: func(ctx context.Context, region string) ([]byte, error) {
			return makeTestPNG(40, 20), nil
		},
	})
	if err != nil {
		t.Fatalf("Capture failed: %v", err)
	}
	if res.Width != 40 || res.Height != 20 {
		t.Fatalf("expected 40x20 when scale is +Inf, got %dx%d", res.Width, res.Height)
	}
}

func TestCaptureNaNScaleAndUnsupportedFormat(t *testing.T) {
	res, err := Capture(context.Background(), Options{
		Format: "png",
		Scale:  math.NaN(),
		GrimFunc: func(ctx context.Context, region string) ([]byte, error) {
			return makeTestPNG(32, 16), nil
		},
	})
	if err != nil {
		t.Fatalf("Capture failed: %v", err)
	}
	if res.Width != 32 || res.Height != 16 {
		t.Fatalf("expected 32x16 when scale is NaN, got %dx%d", res.Width, res.Height)
	}

	_, err = Capture(context.Background(), Options{
		Format: "webp",
		GrimFunc: func(ctx context.Context, region string) ([]byte, error) {
			return makeTestPNG(16, 16), nil
		},
	})
	if err == nil {
		t.Fatal("expected error for unsupported format")
	}
}

func TestCaptureWaitChange(t *testing.T) {
	calls := 0
	res, err := Capture(context.Background(), Options{
		Format:          "png",
		WaitChange:      true,
		ChangeTimeoutMs: 1000,
		GrimFunc: func(ctx context.Context, region string) ([]byte, error) {
			calls++
			if calls < 3 {
				return makeTestPNG(20, 20), nil
			}
			return makeTestPNG(24, 24), nil
		},
	})
	if err != nil {
		t.Fatalf("Capture WaitChange failed: %v", err)
	}
	if calls != 3 || res.Width != 24 || res.Height != 24 {
		t.Fatalf("expected 3rd changed frame 24x24, got calls=%d %dx%d", calls, res.Width, res.Height)
	}
}
