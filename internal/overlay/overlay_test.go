package overlay

import (
	"bytes"
	"encoding/binary"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestDrawCursorARGB(t *testing.T) {
	buf := make([]byte, cursorSize*cursorSize*4)
	drawCursorARGB(buf, cursorSize, false)
	// Tip at (8,8) should have non-zero alpha
	off := (8*cursorSize + 8) * 4
	if buf[off+3] == 0 {
		t.Fatalf("expected non-zero alpha at tip (8,8)")
	}
	// Pulse adds outer ripple pixels around radius 12 from (8,8), e.g. (20,8)
	pulseBuf := make([]byte, cursorSize*cursorSize*4)
	drawCursorARGB(pulseBuf, cursorSize, true)
	rOff := (8*cursorSize + 20) * 4
	if pulseBuf[rOff+3] == 0 {
		t.Fatalf("expected non-zero alpha in pulse ripple at (20,8)")
	}
}

func TestConnectPathMockWayland(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "wayland-test.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer ln.Close()

	done := make(chan error, 1)
	go func() {
		conn, err := ln.AcceptUnix()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()

		// Read get_registry (id 2) and sync (id 3)
		for i := 0; i < 2; i++ {
			if _, _, _, err := readEvent(conn); err != nil {
				done <- err
				return
			}
		}

		// Send globals: wl_compositor, wl_shm, zwlr_layer_shell_v1
		sendGlobal := func(name uint32, iface string, ver uint32) error {
			var b bytes.Buffer
			writeUint32(&b, name)
			writeWLString(&b, iface)
			writeUint32(&b, ver)
			return sendMsg(conn, 2, wlRegistryEventGlobal, b.Bytes(), nil)
		}
		if err := sendGlobal(1, "wl_compositor", 4); err != nil {
			done <- err
			return
		}
		if err := sendGlobal(2, "wl_shm", 1); err != nil {
			done <- err
			return
		}
		if err := sendGlobal(3, "zwlr_layer_shell_v1", 4); err != nil {
			done <- err
			return
		}
		// Send sync done for callback 3
		if err := sendMsg(conn, 3, wlDisplayEventDone, encodeUint32(1), nil); err != nil {
			done <- err
			return
		}

		// Read bind x3, create_surface, create_region, set_input_region, destroy, get_layer_surface, set_size, set_anchor, set_excl, set_kbd, commit (13 msgs)
		for i := 0; i < 13; i++ {
			if _, _, _, err := readEvent(conn); err != nil {
				done <- err
				return
			}
		}

		// Send layer_surface.configure (obj 9)
		var cfg bytes.Buffer
		writeUint32(&cfg, 42)
		writeUint32(&cfg, cursorSize)
		writeUint32(&cfg, cursorSize)
		if err := sendMsg(conn, 9, wlrLayerEventConfig, cfg.Bytes(), nil); err != nil {
			done <- err
			return
		}

		// Read ack_configure, shm.create_pool, create_buffer x2, pool.destroy, sync, plus Move/Pulse/Hide/Close
		for {
			_, _, _, err := readEvent(conn)
			if err != nil {
				done <- nil
				return
			}
		}
	}()

	c, err := ConnectPath(sock)
	if err != nil {
		t.Fatalf("ConnectPath: %v", err)
	}
	c.Move(100, 200)
	c.PulseClick(100, 200)
	time.Sleep(20 * time.Millisecond)
	c.Hide()
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("mock wayland server error: %v", err)
	}
}

func TestWLStringRoundTrip(t *testing.T) {
	var b bytes.Buffer
	writeWLString(&b, "zwlr_layer_shell_v1")
	if b.Len()%4 != 0 {
		t.Fatalf("expected 4-byte aligned string, got len %d", b.Len())
	}
	got, n := readWLString(b.Bytes())
	if got != "zwlr_layer_shell_v1" || n != b.Len() {
		t.Fatalf("got (%q, %d), want (%q, %d)", got, n, "zwlr_layer_shell_v1", b.Len())
	}
	_ = binary.LittleEndian
}
