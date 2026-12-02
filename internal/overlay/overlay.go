// Package overlay renders a click-through virtual agent cursor on Wayland
// using zwlr_layer_shell_v1 and wl_shm over $XDG_RUNTIME_DIR/$WAYLAND_DISPLAY
// with zero external dependencies.
package overlay

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	cursorSize = 48

	// Wayland opcodes
	wlDisplaySync        = 0
	wlDisplayGetRegistry = 1

	wlRegistryBind = 0

	wlCompositorCreateSurface = 0
	wlCompositorCreateRegion  = 1

	wlShmCreatePool     = 0
	wlShmPoolCreateBuf  = 0
	wlShmPoolDestroy    = 1
	wlShmFormatARGB8888 = 0

	wlSurfaceAttach         = 1
	wlSurfaceDamage         = 2
	wlSurfaceSetInputRegion = 5
	wlSurfaceCommit         = 6

	wlRegionDestroy = 0

	wlrLayerShellGetLayerSurface = 0
	wlrLayerOverlay              = 3

	wlrLayerSurfaceSetSize          = 0
	wlrLayerSurfaceSetAnchor        = 1
	wlrLayerSurfaceSetExclusiveZone = 2
	wlrLayerSurfaceSetMargin        = 3
	wlrLayerSurfaceSetKbdInteract   = 4
	wlrLayerSurfaceAckConfigure     = 6
	wlrLayerSurfaceDestroy          = 7

	wlrAnchorTop  = 1
	wlrAnchorLeft = 4

	// Wayland events
	wlDisplayEventError   = 0
	wlDisplayEventDone    = 0 // on wl_callback
	wlRegistryEventGlobal = 0
	wlrLayerEventConfig   = 0
	wlrLayerEventClosed   = 1
)

// Cursor displays a floating, click-through agent cursor overlay on Wayland.
type Cursor struct {
	mu           sync.Mutex
	conn         *net.UnixConn
	closed       bool
	visible      bool
	lastX        int32
	lastY        int32
	surfaceID    uint32
	layerSurfID  uint32
	normalBufID  uint32
	pulseBufID   uint32
	shmFile      *os.File
	idleTimer    *time.Timer
	pulseTimer   *time.Timer
	idleHideWait time.Duration
}

// Connect opens a Wayland connection to $XDG_RUNTIME_DIR/$WAYLAND_DISPLAY and
// initializes a click-through zwlr_layer_shell_v1 overlay surface.
func Connect() (*Cursor, error) {
	sock := waylandSocketPath()
	if sock == "" {
		return nil, errors.New("overlay: WAYLAND_DISPLAY or XDG_RUNTIME_DIR not set")
	}
	return ConnectPath(sock)
}

func waylandSocketPath() string {
	disp := os.Getenv("WAYLAND_DISPLAY")
	if disp == "" {
		return ""
	}
	if filepath.IsAbs(disp) {
		return disp
	}
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		return ""
	}
	return filepath.Join(rt, disp)
}

// ConnectPath connects to a specific Wayland Unix socket path.
func ConnectPath(sockPath string) (*Cursor, error) {
	addr, err := net.ResolveUnixAddr("unix", sockPath)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		return nil, fmt.Errorf("overlay: dial %s: %w", sockPath, err)
	}

	c := &Cursor{
		conn:         conn,
		idleHideWait: 2500 * time.Millisecond,
	}
	if err := c.initWayland(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *Cursor) initWayland() error {
	const (
		displayID  uint32 = 1
		registryID uint32 = 2
		syncCBID   uint32 = 3
	)
	if err := sendMsg(c.conn, displayID, wlDisplayGetRegistry, encodeUint32(registryID), nil); err != nil {
		return err
	}
	if err := sendMsg(c.conn, displayID, wlDisplaySync, encodeUint32(syncCBID), nil); err != nil {
		return err
	}

	type global struct {
		name    uint32
		version uint32
	}
	globals := map[string]global{}

	_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()

	for {
		objID, opcode, payload, err := readEvent(c.conn)
		if err != nil {
			return fmt.Errorf("overlay: registry read: %w", err)
		}
		if objID == displayID && opcode == wlDisplayEventError {
			return fmt.Errorf("overlay: wayland display error: %s", parseDisplayError(payload))
		}
		if objID == registryID && opcode == wlRegistryEventGlobal && len(payload) >= 12 {
			name := binary.LittleEndian.Uint32(payload[0:4])
			iface, off := readWLString(payload[4:])
			if 4+off+4 <= len(payload) {
				ver := binary.LittleEndian.Uint32(payload[4+off : 8+off])
				globals[iface] = global{name: name, version: ver}
			}
		}
		if objID == syncCBID && opcode == wlDisplayEventDone {
			break
		}
	}

	compG, okComp := globals["wl_compositor"]
	shmG, okShm := globals["wl_shm"]
	layerG, okLayer := globals["zwlr_layer_shell_v1"]
	if !okComp || !okShm || !okLayer {
		return fmt.Errorf("overlay: missing required Wayland globals (compositor=%v shm=%v layer_shell=%v)", okComp, okShm, okLayer)
	}

	const (
		compositorID uint32 = 4
		shmID        uint32 = 5
		layerShellID uint32 = 6
		surfaceID    uint32 = 7
		regionID     uint32 = 8
		layerSurfID  uint32 = 9
		shmPoolID    uint32 = 10
		normalBufID  uint32 = 11
		pulseBufID   uint32 = 12
		initSyncID   uint32 = 13
	)

	compVer := minUint32(compG.version, 4)
	layerVer := minUint32(layerG.version, 4)

	if err := sendMsg(c.conn, registryID, wlRegistryBind, encodeBind(compG.name, "wl_compositor", compVer, compositorID), nil); err != nil {
		return err
	}
	if err := sendMsg(c.conn, registryID, wlRegistryBind, encodeBind(shmG.name, "wl_shm", 1, shmID), nil); err != nil {
		return err
	}
	if err := sendMsg(c.conn, registryID, wlRegistryBind, encodeBind(layerG.name, "zwlr_layer_shell_v1", layerVer, layerShellID), nil); err != nil {
		return err
	}

	// Create surface + empty input region so clicks pass through.
	if err := sendMsg(c.conn, compositorID, wlCompositorCreateSurface, encodeUint32(surfaceID), nil); err != nil {
		return err
	}
	if err := sendMsg(c.conn, compositorID, wlCompositorCreateRegion, encodeUint32(regionID), nil); err != nil {
		return err
	}
	if err := sendMsg(c.conn, surfaceID, wlSurfaceSetInputRegion, encodeUint32(regionID), nil); err != nil {
		return err
	}
	_ = sendMsg(c.conn, regionID, wlRegionDestroy, nil, nil)

	// Create layer surface on overlay layer anchored top-left.
	var lsArgs bytes.Buffer
	writeUint32(&lsArgs, layerSurfID)
	writeUint32(&lsArgs, surfaceID)
	writeUint32(&lsArgs, 0) // any output
	writeUint32(&lsArgs, wlrLayerOverlay)
	writeWLString(&lsArgs, "tether-cursor")
	if err := sendMsg(c.conn, layerShellID, wlrLayerShellGetLayerSurface, lsArgs.Bytes(), nil); err != nil {
		return err
	}

	if err := sendMsg(c.conn, layerSurfID, wlrLayerSurfaceSetSize, encodeUint32Pair(cursorSize, cursorSize), nil); err != nil {
		return err
	}
	if err := sendMsg(c.conn, layerSurfID, wlrLayerSurfaceSetAnchor, encodeUint32(wlrAnchorTop|wlrAnchorLeft), nil); err != nil {
		return err
	}
	if err := sendMsg(c.conn, layerSurfID, wlrLayerSurfaceSetExclusiveZone, encodeInt32(-1), nil); err != nil {
		return err
	}
	if err := sendMsg(c.conn, layerSurfID, wlrLayerSurfaceSetKbdInteract, encodeUint32(0), nil); err != nil {
		return err
	}
	if err := sendMsg(c.conn, surfaceID, wlSurfaceCommit, nil, nil); err != nil {
		return err
	}

	// Wait for initial zwlr_layer_surface_v1.configure
	for {
		objID, opcode, payload, err := readEvent(c.conn)
		if err != nil {
			return fmt.Errorf("overlay: wait configure: %w", err)
		}
		if objID == displayID && opcode == wlDisplayEventError {
			return fmt.Errorf("overlay: wayland error: %s", parseDisplayError(payload))
		}
		if objID == layerSurfID && opcode == wlrLayerEventConfig && len(payload) >= 4 {
			serial := binary.LittleEndian.Uint32(payload[0:4])
			if err := sendMsg(c.conn, layerSurfID, wlrLayerSurfaceAckConfigure, encodeUint32(serial), nil); err != nil {
				return err
			}
			break
		}
	}

	// Allocate 2 ARGB8888 buffers (normal + pulse) in shared memory.
	stride := cursorSize * 4
	bufBytes := stride * cursorSize
	totalSize := bufBytes * 2
	f, data, err := createShmFile(totalSize)
	if err != nil {
		return err
	}
	c.shmFile = f
	drawCursorARGB(data[:bufBytes], cursorSize, false)
	drawCursorARGB(data[bufBytes:], cursorSize, true)
	_ = syscall.Munmap(data)

	oob := syscall.UnixRights(int(f.Fd()))
	if err := sendMsg(c.conn, shmID, wlShmCreatePool, encodeUint32Pair(shmPoolID, uint32(totalSize)), oob); err != nil {
		return err
	}

	for idx, bufID := range []uint32{normalBufID, pulseBufID} {
		var bArgs bytes.Buffer
		writeUint32(&bArgs, bufID)
		writeInt32(&bArgs, int32(idx*bufBytes))
		writeInt32(&bArgs, cursorSize)
		writeInt32(&bArgs, cursorSize)
		writeInt32(&bArgs, int32(stride))
		writeUint32(&bArgs, wlShmFormatARGB8888)
		if err := sendMsg(c.conn, shmPoolID, wlShmPoolCreateBuf, bArgs.Bytes(), nil); err != nil {
			return err
		}
	}
	_ = sendMsg(c.conn, shmPoolID, wlShmPoolDestroy, nil, nil)
	_ = sendMsg(c.conn, displayID, wlDisplaySync, encodeUint32(initSyncID), nil)

	c.surfaceID = surfaceID
	c.layerSurfID = layerSurfID
	c.normalBufID = normalBufID
	c.pulseBufID = pulseBufID

	go c.drainEvents()
	return nil
}

func (c *Cursor) drainEvents() {
	for {
		objID, opcode, _, err := readEvent(c.conn)
		if err != nil {
			return
		}
		if objID == c.layerSurfID && opcode == wlrLayerEventClosed {
			_ = c.Close()
			return
		}
	}
}

// Move positions the virtual agent cursor at logical desktop coordinates (x, y).
func (c *Cursor) Move(x, y int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return
	}
	c.lastX = x
	c.lastY = y
	c.renderLocked(x, y, false)
	c.resetIdleLocked()
}

// PulseClick flashes a click ripple at the cursor's current (or given) coordinates.
func (c *Cursor) PulseClick(x, y int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return
	}
	c.lastX = x
	c.lastY = y
	c.renderLocked(x, y, true)
	if c.pulseTimer != nil {
		c.pulseTimer.Stop()
	}
	c.pulseTimer = time.AfterFunc(180*time.Millisecond, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if !c.closed && c.visible {
			c.renderLocked(c.lastX, c.lastY, false)
		}
	})
	c.resetIdleLocked()
}

// Hide hides the virtual cursor overlay.
func (c *Cursor) Hide() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil || !c.visible {
		return
	}
	c.visible = false
	var args bytes.Buffer
	writeUint32(&args, 0) // null buffer hides surface
	writeInt32(&args, 0)
	writeInt32(&args, 0)
	_ = sendMsg(c.conn, c.surfaceID, wlSurfaceAttach, args.Bytes(), nil)
	_ = sendMsg(c.conn, c.surfaceID, wlSurfaceCommit, nil, nil)
}

func (c *Cursor) resetIdleLocked() {
	if c.idleHideWait <= 0 {
		return
	}
	if c.idleTimer != nil {
		c.idleTimer.Stop()
	}
	c.idleTimer = time.AfterFunc(c.idleHideWait, func() {
		c.Hide()
	})
}

func (c *Cursor) renderLocked(x, y int32, pulse bool) {
	// Tip of arrow is at (8, 8) inside the 48x48 buffer so the ripple has room around it.
	left := x - 8
	top := y - 8
	if left < 0 {
		left = 0
	}
	if top < 0 {
		top = 0
	}

	var mArgs bytes.Buffer
	writeInt32(&mArgs, top)
	writeInt32(&mArgs, 0)
	writeInt32(&mArgs, 0)
	writeInt32(&mArgs, left)
	_ = sendMsg(c.conn, c.layerSurfID, wlrLayerSurfaceSetMargin, mArgs.Bytes(), nil)

	bufID := c.normalBufID
	if pulse {
		bufID = c.pulseBufID
	}
	var aArgs bytes.Buffer
	writeUint32(&aArgs, bufID)
	writeInt32(&aArgs, 0)
	writeInt32(&aArgs, 0)
	_ = sendMsg(c.conn, c.surfaceID, wlSurfaceAttach, aArgs.Bytes(), nil)

	var dArgs bytes.Buffer
	writeInt32(&dArgs, 0)
	writeInt32(&dArgs, 0)
	writeInt32(&dArgs, cursorSize)
	writeInt32(&dArgs, cursorSize)
	_ = sendMsg(c.conn, c.surfaceID, wlSurfaceDamage, dArgs.Bytes(), nil)
	_ = sendMsg(c.conn, c.surfaceID, wlSurfaceCommit, nil, nil)
	c.visible = true
}

// Close destroys the overlay surface and closes the Wayland socket.
func (c *Cursor) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	if c.idleTimer != nil {
		c.idleTimer.Stop()
	}
	if c.pulseTimer != nil {
		c.pulseTimer.Stop()
	}
	if c.conn != nil {
		_ = sendMsg(c.conn, c.layerSurfID, wlrLayerSurfaceDestroy, nil, nil)
		_ = c.conn.Close()
		c.conn = nil
	}
	if c.shmFile != nil {
		_ = c.shmFile.Close()
		c.shmFile = nil
	}
	return nil
}

// drawCursorARGB renders a cyan-accented agent pointer (with optional click ripple)
// into a premultiplied ARGB8888 buffer of size*size*4 bytes.
func drawCursorARGB(buf []byte, size int, pulse bool) {
	clear(buf)
	setPx := func(x, y int, a, r, g, b uint8) {
		if x < 0 || y < 0 || x >= size || y >= size {
			return
		}
		off := (y*size + x) * 4
		// Premultiply RGB by alpha (little-endian BGRA in memory = ARGB8888)
		pa := uint32(a)
		buf[off+0] = uint8(uint32(b) * pa / 255)
		buf[off+1] = uint8(uint32(g) * pa / 255)
		buf[off+2] = uint8(uint32(r) * pa / 255)
		buf[off+3] = a
	}

	// Optional outer glow / click ripple centered on tip (8, 8)
	if pulse {
		for y := 0; y < size; y++ {
			for x := 0; x < size; x++ {
				dist := math.Hypot(float64(x-8), float64(y-8))
				if dist >= 10 && dist <= 14.5 {
					setPx(x, y, 210, 56, 189, 248) // bright cyan ring
				} else if dist >= 5 && dist < 10 {
					setPx(x, y, 70, 56, 189, 248)
				}
			}
		}
	}

	// Crisp pointer polygon anchored at tip (8, 8)
	// Triangle/arrow: height 20, width 14
	for dy := 0; dy <= 20; dy++ {
		maxDX := dy * 14 / 20
		if dy > 14 {
			maxDX = (20 - dy) * 8 / 6
		}
		for dx := 0; dx <= maxDX; dx++ {
			isBorder := dx == 0 || dx == maxDX || dy == 20 || (dy >= 14 && dx >= maxDX-1)
			if isBorder {
				setPx(8+dx, 8+dy, 255, 13, 17, 23) // dark outline
			} else {
				setPx(8+dx, 8+dy, 255, 56, 189, 248) // cyan fill
			}
		}
	}
	// White specular highlight along left inner edge
	for dy := 2; dy <= 14; dy++ {
		setPx(9, 8+dy, 255, 224, 242, 254)
	}
}

func createShmFile(size int) (*os.File, []byte, error) {
	f, err := os.CreateTemp("", "tether-wl-shm-*")
	if err != nil {
		return nil, nil, fmt.Errorf("overlay: create shm file: %w", err)
	}
	_ = os.Remove(f.Name())
	if err := f.Truncate(int64(size)); err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("overlay: truncate shm: %w", err)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("overlay: mmap shm: %w", err)
	}
	return f, data, nil
}

func sendMsg(conn *net.UnixConn, objID uint32, opcode uint16, payload []byte, oob []byte) error {
	total := 8 + len(payload)
	pkt := make([]byte, total)
	binary.LittleEndian.PutUint32(pkt[0:4], objID)
	binary.LittleEndian.PutUint32(pkt[4:8], (uint32(total)<<16)|uint32(opcode))
	copy(pkt[8:], payload)
	_, _, err := conn.WriteMsgUnix(pkt, oob, nil)
	return err
}

func readEvent(conn *net.UnixConn) (uint32, uint16, []byte, error) {
	var hdr [8]byte
	if _, err := readFullUnix(conn, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	objID := binary.LittleEndian.Uint32(hdr[0:4])
	word := binary.LittleEndian.Uint32(hdr[4:8])
	size := int(word >> 16)
	opcode := uint16(word & 0xffff)
	if size < 8 || size > 65536 {
		return 0, 0, nil, fmt.Errorf("invalid wayland event size %d", size)
	}
	payload := make([]byte, size-8)
	if len(payload) > 0 {
		if _, err := readFullUnix(conn, payload); err != nil {
			return 0, 0, nil, err
		}
	}
	return objID, opcode, payload, nil
}

func readFullUnix(conn *net.UnixConn, buf []byte) (int, error) {
	read := 0
	for read < len(buf) {
		n, _, _, _, err := conn.ReadMsgUnix(buf[read:], nil)
		if n > 0 {
			read += n
		}
		if err != nil {
			return read, err
		}
		if n == 0 {
			return read, errors.New("unexpected EOF")
		}
	}
	return read, nil
}

func encodeUint32(v uint32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	return b[:]
}

func encodeInt32(v int32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], uint32(v))
	return b[:]
}

func encodeUint32Pair(a, b uint32) []byte {
	var out [8]byte
	binary.LittleEndian.PutUint32(out[0:4], a)
	binary.LittleEndian.PutUint32(out[4:8], b)
	return out[:]
}

func encodeBind(name uint32, iface string, version, id uint32) []byte {
	var buf bytes.Buffer
	writeUint32(&buf, name)
	writeWLString(&buf, iface)
	writeUint32(&buf, version)
	writeUint32(&buf, id)
	return buf.Bytes()
}

func writeUint32(buf *bytes.Buffer, v uint32) {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	buf.Write(b[:])
}

func writeInt32(buf *bytes.Buffer, v int32) {
	writeUint32(buf, uint32(v))
}

func writeWLString(buf *bytes.Buffer, s string) {
	n := uint32(len(s) + 1)
	writeUint32(buf, n)
	buf.WriteString(s)
	buf.WriteByte(0)
	for buf.Len()%4 != 0 {
		buf.WriteByte(0)
	}
}

func readWLString(b []byte) (string, int) {
	if len(b) < 4 {
		return "", len(b)
	}
	n := int(binary.LittleEndian.Uint32(b[0:4]))
	if n <= 0 || 4+n > len(b) {
		return "", len(b)
	}
	s := string(b[4 : 4+n-1])
	padded := (4 + n + 3) &^ 3
	if padded > len(b) {
		padded = len(b)
	}
	return s, padded
}

func parseDisplayError(payload []byte) string {
	if len(payload) < 12 {
		return "unknown"
	}
	obj := binary.LittleEndian.Uint32(payload[0:4])
	code := binary.LittleEndian.Uint32(payload[4:8])
	msg, _ := readWLString(payload[8:])
	return fmt.Sprintf("obj=%d code=%d msg=%q", obj, code, msg)
}

func minUint32(a, b uint32) uint32 {
	if a < b {
		return a
	}
	return b
}

var _ = unsafe.Sizeof(0)
