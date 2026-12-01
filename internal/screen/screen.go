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
	}

	grab := func() ([]byte, error) {
		if opts.GrimFunc != nil {
			return opts.GrimFunc(ctx, region)
		}
		return runGrim(ctx, region)
	}

	pngBytes, err := grab()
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
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-time.After(120 * time.Millisecond):
			}
			next, err := grab()
			if err != nil {
				return Result{}, err
			}
			if !bytes.Equal(next, baseline) {
				pngBytes = next
				break
			}
		}
	}

	var originX, originY, logicalW, logicalH int
	if region != "" {
		if x, y, w, h, ok := parseRegion(region); ok {
			originX, originY, logicalW, logicalH = x, y, w, h
		}
	} else if opts.DesktopBoundsFunc != nil {
		if x, y, w, h, bErr := opts.DesktopBoundsFunc(ctx); bErr == nil {
			originX, originY, logicalW, logicalH = x, y, w, h
		}
	} else if opts.GrimFunc == nil {
		if x, y, w, h, bErr := desktopLogicalBounds(ctx); bErr == nil {
			originX, originY, logicalW, logicalH = x, y, w, h
		}
	}

	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return Result{}, fmt.Errorf("screen: decode grim png: %w", err)
	}

	appliedScale := 1.0
	if opts.Scale > 0 && opts.Scale != 1.0 && !math.IsInf(opts.Scale, 1) {
		img = scaleImage(img, opts.Scale)
		appliedScale = opts.Scale
	}

	format := strings.ToLower(strings.TrimSpace(opts.Format))
	if format == "" {
		format = "jpeg"
	}
	quality := opts.Quality
	if quality <= 0 || quality > 100 {
		quality = 60
	}

	var out bytes.Buffer
	switch format {
	case "jpeg", "jpg":
		format = "jpeg"
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}); err != nil {
			return Result{}, fmt.Errorf("screen: encode jpeg: %w", err)
		}
	case "png":
		if err := png.Encode(&out, img); err != nil {
			return Result{}, fmt.Errorf("screen: encode png: %w", err)
		}
	default:
		return Result{}, fmt.Errorf("screen: unsupported format %q (expected jpeg or png)", format)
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
	grimPath := "/usr/bin/grim"
	if info, err := os.Stat(grimPath); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		p, lErr := exec.LookPath("grim")
		if lErr != nil {
			return nil, errors.New("screen: grim not found")
		}
		grimPath = p
	}
	var args []string
	if region != "" {
		args = append(args, "-g", region)
	}
	args = append(args, "-t", "png", "-")

	cmd := exec.CommandContext(ctx, grimPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("screen: grim failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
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
	raw, err := c.Monitors(ctx)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	var monitors []struct {
		X         int     `json:"x"`
		Y         int     `json:"y"`
		Width     int     `json:"width"`
		Height    int     `json:"height"`
		Scale     float64 `json:"scale"`
		Transform int     `json:"transform"`
	}
	if err := json.Unmarshal(raw, &monitors); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("screen: parse monitors: %w", err)
	}
	if len(monitors) == 0 {
		return 0, 0, 0, 0, errors.New("screen: no monitors returned")
	}
	minX, minY := math.MaxInt, math.MaxInt
	maxX, maxY := math.MinInt, math.MinInt
	for _, m := range monitors {
		scale := m.Scale
		if scale <= 0 {
			scale = 1
		}
		lw := float64(m.Width) / scale
		lh := float64(m.Height) / scale
		if m.Transform%2 == 1 {
			lw, lh = lh, lw
		}
		w := int(math.Round(lw))
		h := int(math.Round(lh))
		if m.X < minX {
			minX = m.X
		}
		if m.Y < minY {
			minY = m.Y
		}
		if m.X+w > maxX {
			maxX = m.X + w
		}
		if m.Y+h > maxY {
			maxY = m.Y + h
		}
	}
	if maxX <= minX || maxY <= minY {
		return 0, 0, 0, 0, fmt.Errorf("screen: invalid monitor bounds %d,%d..%d,%d", minX, minY, maxX, maxY)
	}
	return minX, minY, maxX - minX, maxY - minY, nil
}

func scaleImage(src image.Image, scale float64) image.Image {
	sb := src.Bounds()
	sw := sb.Dx()
	sh := sb.Dy()
	dw := int(float64(sw) * scale)
	dh := int(float64(sh) * scale)
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		sy := sb.Min.Y + (y*sh)/dh
		for x := 0; x < dw; x++ {
			sx := sb.Min.X + (x*sw)/dw
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}
