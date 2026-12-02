package screen

import (
	"bytes"
	"context"
	"fmt"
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
	if res.OriginX != 10 || res.OriginY != 20 || res.LogicalWidth != 200 || res.LogicalHeight != 100 || res.Scale != 0.5 {
		t.Fatalf("unexpected logical metadata: origin=(%d,%d) logical=%dx%d scale=%v",
			res.OriginX, res.OriginY, res.LogicalWidth, res.LogicalHeight, res.Scale)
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

func TestCaptureHiDPIScaleMetadata(t *testing.T) {
	// Simulate 2x HiDPI: logical 1440x900, grim outputs 2880x1800 physical.
	// With scale=0.5, output image is 1440x900, so effective Scale relative to logical is 1.0.
	res, err := Capture(context.Background(), Options{
		Format: "png",
		Scale:  0.5,
		DesktopBoundsFunc: func(ctx context.Context) (int, int, int, int, error) {
			return 0, 0, 1440, 900, nil
		},
		GrimFunc: func(ctx context.Context, region string) ([]byte, error) {
			return makeTestPNG(288, 180), nil // 1/10th scale stand-in for 2880x1800
		},
	})
	if err != nil {
		t.Fatalf("Capture failed: %v", err)
	}
	if res.Width != 144 || res.Height != 90 || res.LogicalWidth != 1440 || res.LogicalHeight != 900 || res.Scale != 0.1 {
		t.Fatalf("unexpected HiDPI scaled metadata: %+v", res)
	}

	// Active window on 2x HiDPI: region "5,39 100x50", grim outputs 200x100, scale=0.5 -> 100x50, Scale=1.0.
	res2, err := Capture(context.Background(), Options{
		Format: "png",
		Region: "-10,39 100x50",
		Scale:  0.5,
		GrimFunc: func(ctx context.Context, region string) ([]byte, error) {
			return makeTestPNG(200, 100), nil
		},
	})
	if err != nil {
		t.Fatalf("Capture region failed: %v", err)
	}
	if res2.OriginX != -10 || res2.OriginY != 39 || res2.LogicalWidth != 100 || res2.LogicalHeight != 50 || res2.Width != 100 || res2.Height != 50 || res2.Scale != 1.0 {
		t.Fatalf("unexpected region HiDPI metadata: %+v", res2)
	}
}

func TestCaptureRegionScaleValidationAndBoxDownscale(t *testing.T) {
	grimCalled := false
	_, err := Capture(context.Background(), Options{
		Region: "10,20,300,200", // invalid syntax
		GrimFunc: func(ctx context.Context, region string) ([]byte, error) {
			grimCalled = true
			return makeTestPNG(10, 10), nil
		},
	})
	if err == nil || grimCalled {
		t.Fatalf("expected invalid region error before GrimFunc, got err=%v grimCalled=%v", err, grimCalled)
	}

	// Out-of-range finite scale (e.g. 50 passed instead of 0.5) must error instead of OOMing.
	for _, badScale := range []float64{-0.5, 50.0} {
		_, err := Capture(context.Background(), Options{
			Scale: badScale,
			GrimFunc: func(ctx context.Context, region string) ([]byte, error) {
				grimCalled = true
				return makeTestPNG(10, 10), nil
			},
		})
		if err == nil || grimCalled {
			t.Fatalf("scale=%v: expected range error before GrimFunc, got err=%v grimCalled=%v", badScale, err, grimCalled)
		}
	}

	// Pre-cancelled context returns context.Canceled immediately.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Capture(cctx, Options{}); err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Box-averaging downscale at 0.5 preserves odd-column 1px white stroke (instead of dropping to 0).
	src := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			v := uint8(0)
			if x == 1 { // odd column that point-sampling at x=0,2 would completely miss
				v = 200
			}
			src.SetRGBA(x, y, color.RGBA{R: v, G: v, B: v, A: 255})
		}
	}
	scaled := scaleImage(src, 0.5).(*image.RGBA)
	if scaled.RGBAAt(0, 0).R == 0 {
		t.Fatalf("expected box-averaged pixel (0,0) to retain odd-column stroke, got 0")
	}
}

func makeTestPPM(w, h int, fill color.RGBA, comment string) []byte {
	var buf bytes.Buffer
	if comment != "" {
		fmt.Fprintf(&buf, "P6\n# %s\n%d %d\n255\n", comment, w, h)
	} else {
		fmt.Fprintf(&buf, "P6\n%d %d\n255\n", w, h)
	}
	for i := 0; i < w*h; i++ {
		buf.WriteByte(fill.R)
		buf.WriteByte(fill.G)
		buf.WriteByte(fill.B)
	}
	return buf.Bytes()
}

func TestPPMParseDecodeAndDiff(t *testing.T) {
	ppm1 := makeTestPPM(10, 10, color.RGBA{R: 10, G: 20, B: 30, A: 255}, "grim test")
	img, err := decodePPM(ppm1)
	if err != nil {
		t.Fatalf("decodePPM failed: %v", err)
	}
	rgba := img.(*image.RGBA)
	if rgba.Bounds().Dx() != 10 || rgba.Bounds().Dy() != 10 {
		t.Fatalf("unexpected PPM bounds: %v", rgba.Bounds())
	}
	if got := rgba.RGBAAt(5, 5); got != (color.RGBA{R: 10, G: 20, B: 30, A: 255}) {
		t.Fatalf("unexpected decoded pixel: %+v", got)
	}

	if ppmFramesDiffer(ppm1, ppm1) {
		t.Fatal("identical PPM frames should not differ")
	}

	// Small noise (<= 3 per channel) should be ignored.
	ppmNoise := makeTestPPM(10, 10, color.RGBA{R: 12, G: 21, B: 28, A: 255}, "")
	if ppmFramesDiffer(ppm1, ppmNoise) {
		t.Fatal("sub-threshold PPM noise should not trigger diff")
	}

	// Real change across >= 8 pixels should trigger diff.
	ppmChanged := append([]byte(nil), ppm1...)
	hdrLen := len(ppmChanged) - 10*10*3
	for p := 0; p < 10; p++ {
		ppmChanged[hdrLen+p*3] = 200
	}
	if !ppmFramesDiffer(ppm1, ppmChanged) {
		t.Fatal("expected changed PPM pixels to trigger diff")
	}

	// Different dimensions should trigger diff.
	ppmResized := makeTestPPM(12, 10, color.RGBA{R: 10, G: 20, B: 30, A: 255}, "")
	if !ppmFramesDiffer(ppm1, ppmResized) {
		t.Fatal("expected different-dimension PPM frames to differ")
	}

	// Invalid PPM returns error.
	if _, err := decodePPM([]byte("P5\n2 2\n255\n1234")); err == nil {
		t.Fatal("expected error for P5 non-P6 PPM")
	}
}
