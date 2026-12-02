package screen

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"tether/internal/hypr"
)

// Options configures screen capture via grim and Go stdlib image encoding.
type Options struct {
	ActiveWindow    bool    `json:"active_window,omitempty"`
	Region          string  `json:"region,omitempty"` // "x,y wxh"
	Format          string  `json:"format,omitempty"` // "jpeg" (default) or "png"
	Quality         int     `json:"quality,omitempty"`
	Scale           float64 `json:"scale,omitempty"`
	OutputPath      string  `json:"output_path,omitempty"`
	WaitChange      bool    `json:"wait_change,omitempty"`
	ChangeTimeoutMs int     `json:"change_timeout_ms,omitempty"`

	// Test hooks (unexported in JSON)
	GrimFunc          func(ctx context.Context, region string) ([]byte, error) `json:"-"`
	ActiveRegionFunc  func(ctx context.Context) (string, error)                `json:"-"`
	DesktopBoundsFunc func(ctx context.Context) (int, int, int, int, error)    `json:"-"`
}

// Result holds the encoded screenshot bytes and metadata.
type Result struct {
	Data          []byte  `json:"-"`
	Base64        string  `json:"base64,omitempty"`
	Format        string  `json:"format"`
	Width         int     `json:"width"`
	Height        int     `json:"height"`
	LogicalWidth  int     `json:"logical_width,omitempty"`
	LogicalHeight int     `json:"logical_height,omitempty"`
	OriginX       int     `json:"origin_x"`
	OriginY       int     `json:"origin_y"`
	Scale         float64 `json:"scale,omitempty"`
	Bytes         int     `json:"bytes"`
}

// Capture grabs the screen (or region / active window) using grim and encodes it.
func Capture(ctx context.Context, opts Options) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	format := strings.ToLower(strings.TrimSpace(opts.Format))
	switch format {
	case "", "jpeg", "jpg":
		format = "jpeg"
	case "png":
	default:
		return Result{}, fmt.Errorf("screen: unsupported format %q (expected jpeg or png)", format)
	}

	if !math.IsNaN(opts.Scale) && !math.IsInf(opts.Scale, 0) && (opts.Scale < 0 || opts.Scale > 4.0) {
		return Result{}, fmt.Errorf("screen: scale %v out of range (expected 0 < scale <= 4, e.g. 0.5)", opts.Scale)
	}

	region := strings.TrimSpace(opts.Region)
	if opts.ActiveWindow && region == "" {
		var err error
		if opts.ActiveRegionFunc != nil {
			region, err = opts.ActiveRegionFunc(ctx)
		} else {
			region, err = activeWindowRegion(ctx)
		}
		if err != nil {
			return Result{}, err
		}
		region = strings.TrimSpace(region)
	}

	var originX, originY, logicalW, logicalH int
	if region != "" {
		x, y, w, h, ok := parseRegion(region)
		if !ok {
			return Result{}, fmt.Errorf("screen: invalid region %q (expected \"x,y wxh\" with positive width and height, e.g. \"0,0 1920x1080\")", region)
		}
		originX, originY, logicalW, logicalH = x, y, w, h
		region = fmt.Sprintf("%d,%d %dx%d", x, y, w, h)
	}

	var img image.Image
	if opts.GrimFunc == nil && opts.WaitChange {
		ppmBytes, err := runGrimFormat(ctx, region, "ppm")
		if err != nil {
			return Result{}, err
		}
		timeoutMs := opts.ChangeTimeoutMs
		if timeoutMs <= 0 {
			timeoutMs = 5000
		}
		deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
		baseline := ppmBytes
		for {
			rem := time.Until(deadline)
			if rem <= 0 {
				break
			}
			wait := 120 * time.Millisecond
			if rem < wait {
				wait = rem
			}
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-time.After(wait):
			}
			next, err := runGrimFormat(ctx, region, "ppm")
			if err != nil {
				return Result{}, err
			}
			if ppmFramesDiffer(baseline, next) {
				ppmBytes = next
				break
			}
		}
		img, err = decodePPM(ppmBytes)
		if err != nil {
			return Result{}, fmt.Errorf("screen: decode grim ppm: %w", err)
		}
	} else {
		grab := func(gctx context.Context) ([]byte, error) {
			if opts.GrimFunc != nil {
				return opts.GrimFunc(gctx, region)
			}
			return runGrim(gctx, region)
		}

		pngBytes, err := grab(ctx)
		if err != nil {
			return Result{}, err
		}
		if opts.WaitChange {
			timeoutMs := opts.ChangeTimeoutMs
			if timeoutMs <= 0 {
				timeoutMs = 5000
			}
			deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
			baseline := pngBytes
			for {
				rem := time.Until(deadline)
				if rem <= 0 {
					break
				}
				wait := 120 * time.Millisecond
				if rem < wait {
					wait = rem
				}
				select {
				case <-ctx.Done():
					return Result{}, ctx.Err()
				case <-time.After(wait):
				}
				next, err := grab(ctx)
				if err != nil {
					return Result{}, err
				}
				if !bytes.Equal(next, baseline) {
					pngBytes = next
					break
				}
			}
		}
		img, err = png.Decode(bytes.NewReader(pngBytes))
		if err != nil {
			return Result{}, fmt.Errorf("screen: decode grim png: %w", err)
		}
	}

	if region == "" {
		if opts.DesktopBoundsFunc != nil {
			if x, y, w, h, bErr := opts.DesktopBoundsFunc(ctx); bErr == nil {
				originX, originY, logicalW, logicalH = x, y, w, h
			}
		} else if opts.GrimFunc == nil {
			if x, y, w, h, bErr := desktopLogicalBounds(ctx); bErr == nil {
				originX, originY, logicalW, logicalH = x, y, w, h
			}
		}
	}

	appliedScale := 1.0
	if opts.Scale > 0 && opts.Scale != 1.0 && !math.IsNaN(opts.Scale) && !math.IsInf(opts.Scale, 0) {
		img = scaleImage(img, opts.Scale)
		appliedScale = opts.Scale
	}

	quality := opts.Quality
	if quality <= 0 || quality > 100 {
		quality = 60
	}

	var out bytes.Buffer
	switch format {
	case "jpeg":
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}); err != nil {
			return Result{}, fmt.Errorf("screen: encode jpeg: %w", err)
		}
	case "png":
		if err := png.Encode(&out, img); err != nil {
			return Result{}, fmt.Errorf("screen: encode png: %w", err)
		}
	}

	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	data := out.Bytes()
	if opts.OutputPath != "" {
		if err := os.WriteFile(opts.OutputPath, data, 0o644); err != nil {
			return Result{}, fmt.Errorf("screen: write %s: %w", opts.OutputPath, err)
		}
	}

	b := img.Bounds()
	resScale := appliedScale
	if logicalW > 0 {
		resScale = math.Round(float64(b.Dx())/float64(logicalW)*10000) / 10000
	}
	return Result{
		Data:          data,
		Base64:        base64.StdEncoding.EncodeToString(data),
		Format:        format,
		Width:         b.Dx(),
		Height:        b.Dy(),
		LogicalWidth:  logicalW,
		LogicalHeight: logicalH,
		OriginX:       originX,
		OriginY:       originY,
		Scale:         resScale,
		Bytes:         len(data),
	}, nil
}

func runGrim(ctx context.Context, region string) ([]byte, error) {
	return runGrimFormat(ctx, region, "png")
}

func runGrimFormat(ctx context.Context, region, format string) ([]byte, error) {
	grimPath := "/usr/bin/grim"
	if info, err := os.Stat(grimPath); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		p, lErr := exec.LookPath("grim")
		if lErr != nil {
			return nil, errors.New("screen: grim not found in PATH (install grim for Wayland screen capture)")
		}
		grimPath = p
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	var args []string
	if region != "" {
		args = append(args, "-g", region)
	}
	args = append(args, "-t", format, "-")

	cmd := exec.CommandContext(ctx, grimPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("screen: grim failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func isPPMWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// parsePPM parses a binary P6 PPM image into dimensions and raw RGB24 pixel bytes.
func parsePPM(data []byte) (w, h int, pixels []byte, err error) {
	i := 0
	n := len(data)
	nextToken := func() (string, error) {
		for i < n {
			if isPPMWhitespace(data[i]) {
				i++
				continue
			}
			if data[i] == '#' {
				for i < n && data[i] != '\n' {
					i++
				}
				continue
			}
			break
		}
		start := i
		for i < n && !isPPMWhitespace(data[i]) && data[i] != '#' {
			i++
		}
		if start == i {
			return "", errors.New("unexpected EOF in PPM header")
		}
		return string(data[start:i]), nil
	}

	magic, err := nextToken()
	if err != nil {
		return 0, 0, nil, err
	}
	if magic != "P6" {
		return 0, 0, nil, fmt.Errorf("unsupported PPM magic %q", magic)
	}
	wTok, err := nextToken()
	if err != nil {
		return 0, 0, nil, err
	}
	hTok, err := nextToken()
	if err != nil {
		return 0, 0, nil, err
	}
	maxTok, err := nextToken()
	if err != nil {
		return 0, 0, nil, err
	}
	w, err = strconv.Atoi(wTok)
	if err != nil || w <= 0 {
		return 0, 0, nil, fmt.Errorf("invalid PPM width %q", wTok)
	}
	h, err = strconv.Atoi(hTok)
	if err != nil || h <= 0 {
		return 0, 0, nil, fmt.Errorf("invalid PPM height %q", hTok)
	}
	maxVal, err := strconv.Atoi(maxTok)
	if err != nil || maxVal <= 0 || maxVal > 255 {
		return 0, 0, nil, fmt.Errorf("unsupported PPM maxval %q", maxTok)
	}
	if i >= n || !isPPMWhitespace(data[i]) {
		return 0, 0, nil, errors.New("missing whitespace after PPM maxval")
	}
	i++ // single whitespace byte before binary RGB data
	need := w * h * 3
	if len(data)-i < need {
		return 0, 0, nil, fmt.Errorf("truncated PPM pixel data: got %d, want %d", len(data)-i, need)
	}
	return w, h, data[i : i+need], nil
}

func decodePPM(data []byte) (image.Image, error) {
	w, h, pix, err := parsePPM(data)
	if err != nil {
		return nil, err
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		srcRow := y * w * 3
		dstRow := y * img.Stride
		for x := 0; x < w; x++ {
			si := srcRow + x*3
			di := dstRow + x*4
			img.Pix[di+0] = pix[si+0]
			img.Pix[di+1] = pix[si+1]
			img.Pix[di+2] = pix[si+2]
			img.Pix[di+3] = 255
		}
	}
	return img, nil
}

// ppmFramesDiffer compares two PPM frames using a small per-channel noise threshold
// and minimum changed pixel count so subpixel jitter doesn't false-trigger.
func ppmFramesDiffer(a, b []byte) bool {
	w1, h1, pixA, err1 := parsePPM(a)
	w2, h2, pixB, err2 := parsePPM(b)
	if err1 != nil || err2 != nil || w1 != w2 || h1 != h2 {
		return !bytes.Equal(a, b)
	}
	const channelThreshold = 3
	minChanged := 8
	if w1*h1 < 64 {
		minChanged = 1
	}
	changed := 0
	for i := 0; i < len(pixA); i += 3 {
		dr := int(pixA[i+0]) - int(pixB[i+0])
		dg := int(pixA[i+1]) - int(pixB[i+1])
		db := int(pixA[i+2]) - int(pixB[i+2])
		if dr < -channelThreshold || dr > channelThreshold ||
			dg < -channelThreshold || dg > channelThreshold ||
			db < -channelThreshold || db > channelThreshold {
			changed++
			if changed >= minChanged {
				return true
			}
		}
	}
	return false
}

func activeWindowRegion(ctx context.Context) (string, error) {
	c, err := hypr.NewClient()
	if err != nil {
		return "", err
	}
	raw, err := c.ActiveWindow(ctx)
	if err != nil {
		return "", err
	}
	var win struct {
		At   [2]int `json:"at"`
		Size [2]int `json:"size"`
	}
	if err := json.Unmarshal(raw, &win); err != nil {
		return "", fmt.Errorf("screen: parse activewindow: %w", err)
	}
	if win.Size[0] <= 0 || win.Size[1] <= 0 {
		return "", errors.New("screen: active window has zero size")
	}
	return fmt.Sprintf("%d,%d %dx%d", win.At[0], win.At[1], win.Size[0], win.Size[1]), nil
}

func parseRegion(region string) (x, y, w, h int, ok bool) {
	fields := strings.Fields(region)
	if len(fields) != 2 {
		return 0, 0, 0, 0, false
	}
	xy := strings.Split(fields[0], ",")
	wh := strings.Split(fields[1], "x")
	if len(xy) != 2 || len(wh) != 2 {
		return 0, 0, 0, 0, false
	}
	var err error
	if x, err = strconv.Atoi(xy[0]); err != nil {
		return 0, 0, 0, 0, false
	}
	if y, err = strconv.Atoi(xy[1]); err != nil {
		return 0, 0, 0, 0, false
	}
	if w, err = strconv.Atoi(wh[0]); err != nil || w <= 0 {
		return 0, 0, 0, 0, false
	}
	if h, err = strconv.Atoi(wh[1]); err != nil || h <= 0 {
		return 0, 0, 0, 0, false
	}
	return x, y, w, h, true
}

func desktopLogicalBounds(ctx context.Context) (int, int, int, int, error) {
	c, err := hypr.NewClient()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	minX, minY, w, h, err := c.DesktopGeometry(ctx)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return int(minX), int(minY), int(w), int(h), nil
}

// scaleImage resizes src by scale using box-filter area averaging (preserving thin
// HiDPI UI strokes when downscaling) with zero-allocation fast paths for RGBA/NRGBA.
func scaleImage(src image.Image, scale float64) image.Image {
	sb := src.Bounds()
	sw := sb.Dx()
	sh := sb.Dy()
	dw := int(math.Round(float64(sw) * scale))
	dh := int(math.Round(float64(sh) * scale))
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))

	switch s := src.(type) {
	case *image.RGBA:
		scalePix(dst, s.Pix, s.Stride, sw, sh, dw, dh, false)
		return dst
	case *image.NRGBA:
		scalePix(dst, s.Pix, s.Stride, sw, sh, dw, dh, true)
		return dst
	}

	for y := 0; y < dh; y++ {
		y0 := sb.Min.Y + (y*sh)/dh
		y1 := sb.Min.Y + ((y+1)*sh)/dh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < dw; x++ {
			x0 := sb.Min.X + (x*sw)/dw
			x1 := sb.Min.X + ((x+1)*sw)/dw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var rSum, gSum, bSum, aSum uint64
			var n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					r, g, b, a := src.At(sx, sy).RGBA()
					rSum += uint64(r)
					gSum += uint64(g)
					bSum += uint64(b)
					aSum += uint64(a)
					n++
				}
			}
			di := y*dst.Stride + x*4
			dst.Pix[di+0] = uint8((rSum / n) >> 8)
			dst.Pix[di+1] = uint8((gSum / n) >> 8)
			dst.Pix[di+2] = uint8((bSum / n) >> 8)
			dst.Pix[di+3] = uint8((aSum / n) >> 8)
		}
	}
	return dst
}

func scalePix(dst *image.RGBA, srcPix []byte, srcStride, sw, sh, dw, dh int, premultiply bool) {
	for y := 0; y < dh; y++ {
		y0 := (y * sh) / dh
		y1 := ((y + 1) * sh) / dh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		diRow := y * dst.Stride
		for x := 0; x < dw; x++ {
			x0 := (x * sw) / dw
			x1 := ((x + 1) * sw) / dw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var rSum, gSum, bSum, aSum uint32
			var n uint32
			for sy := y0; sy < y1; sy++ {
				siRow := sy * srcStride
				for sx := x0; sx < x1; sx++ {
					si := siRow + sx*4
					r := uint32(srcPix[si+0])
					g := uint32(srcPix[si+1])
					b := uint32(srcPix[si+2])
					a := uint32(srcPix[si+3])
					if premultiply && a < 255 {
						r = (r*a + 127) / 255
						g = (g*a + 127) / 255
						b = (b*a + 127) / 255
					}
					rSum += r
					gSum += g
					bSum += b
					aSum += a
					n++
				}
			}
			di := diRow + x*4
			dst.Pix[di+0] = uint8(rSum / n)
			dst.Pix[di+1] = uint8(gSum / n)
			dst.Pix[di+2] = uint8(bSum / n)
			dst.Pix[di+3] = uint8(aSum / n)
		}
	}
}
