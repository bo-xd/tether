package hypr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Client communicates with Hyprland over its native Unix domain sockets.
type Client struct {
	SocketPath      string
	EventSocketPath string
	Timeout         time.Duration
}

// NewClient constructs a Hyprland IPC client from environment variables.
func NewClient() (*Client, error) {
	sig := os.Getenv("HYPRLAND_INSTANCE_SIGNATURE")
	if sig == "" {
		return nil, errors.New("hypr: HYPRLAND_INSTANCE_SIGNATURE is not set")
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	base := filepath.Join(runtimeDir, "hypr", sig)
	return &Client{
		SocketPath:      filepath.Join(base, ".socket.sock"),
		EventSocketPath: filepath.Join(base, ".socket2.sock"),
		Timeout:         5 * time.Second,
	}, nil
}

// Send sends a raw Hyprland IPC command and returns the response bytes.
func (c *Client) Send(ctx context.Context, cmd string) ([]byte, error) {
	if c.SocketPath == "" {
		return nil, errors.New("hypr: empty socket path")
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	var d net.Dialer
	d.Timeout = timeout
	conn, err := d.DialContext(ctx, "unix", c.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("hypr: dial %s: %w", c.SocketPath, err)
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}

	if _, err := io.WriteString(conn, cmd); err != nil {
		return nil, fmt.Errorf("hypr: write %q: %w", cmd, err)
	}
	data, err := io.ReadAll(conn)
	if err != nil {
		return nil, fmt.Errorf("hypr: read response: %w", err)
	}
	return data, nil
}

// QueryJSON sends a `j/<endpoint>` command and returns raw JSON.
func (c *Client) QueryJSON(ctx context.Context, endpoint string) (json.RawMessage, error) {
	if !strings.HasPrefix(endpoint, "j/") {
		endpoint = "j/" + endpoint
	}
	data, err := c.Send(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(data))
	if !json.Valid([]byte(trimmed)) {
		return nil, fmt.Errorf("hypr: invalid json from %s: %s", endpoint, trimmed)
	}
	return json.RawMessage(trimmed), nil
}

func (c *Client) Workspaces(ctx context.Context) (json.RawMessage, error) {
	return c.QueryJSON(ctx, "j/workspaces")
}

func (c *Client) Clients(ctx context.Context) (json.RawMessage, error) {
	return c.QueryJSON(ctx, "j/clients")
}

func (c *Client) ActiveWindow(ctx context.Context) (json.RawMessage, error) {
	return c.QueryJSON(ctx, "j/activewindow")
}

func (c *Client) Monitors(ctx context.Context) (json.RawMessage, error) {
	return c.QueryJSON(ctx, "j/monitors")
}

// Dispatch executes a Hyprland dispatcher command (e.g. "workspace", "2").
func (c *Client) Dispatch(ctx context.Context, dispatcher string, args ...string) error {
	if dispatcher == "" {
		return errors.New("hypr: empty dispatcher")
	}
	parts := append([]string{"dispatch", dispatcher}, args...)
	cmd := strings.Join(parts, " ")
	resp, err := c.Send(ctx, cmd)
	if err != nil {
		return err
	}
	out := strings.TrimSpace(string(resp))
	if out != "ok" {
		return fmt.Errorf("hypr: dispatch %q failed: %s", cmd, out)
	}
	return nil
}

// Event represents a parsed line from Hyprland's .socket2.sock.
type Event struct {
	Name string `json:"name"`
	Data string `json:"data"`
}

// SubscribeEvents streams events from .socket2.sock until ctx is cancelled or EOF.
func (c *Client) SubscribeEvents(ctx context.Context, handler func(Event) error) error {
	if c.EventSocketPath == "" {
		return errors.New("hypr: empty event socket path")
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.EventSocketPath)
	if err != nil {
		return fmt.Errorf("hypr: dial event socket %s: %w", c.EventSocketPath, err)
	}
	defer conn.Close()

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		line := scanner.Text()
		name, data, _ := strings.Cut(line, ">>")
		if err := handler(Event{Name: name, Data: data}); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return scanner.Err()
}
