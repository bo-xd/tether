package tray

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// D-Bus message types.
const (
	MsgMethodCall   byte = 1
	MsgMethodReturn byte = 2
	MsgError        byte = 3
	MsgSignal       byte = 4
)

// D-Bus header flags.
const (
	FlagNoReplyExpected byte = 1
	FlagNoAutoStart     byte = 2
)

// D-Bus header field codes.
const (
	FieldPath        byte = 1
	FieldInterface   byte = 2
	FieldMember      byte = 3
	FieldErrorName   byte = 4
	FieldReplySerial byte = 5
	FieldDestination byte = 6
	FieldSender      byte = 7
	FieldSignature   byte = 8
	FieldUnixFDs     byte = 9
)

// ObjectPath represents a D-Bus object path ('o').
type ObjectPath string

// Signature represents a D-Bus type signature ('g').
type Signature string

// Variant represents a D-Bus variant ('v').
type Variant struct {
	Sig   string
	Value any
}

// DBusError represents a D-Bus error response.
type DBusError struct {
	Name string
	Body []any
}

func (e *DBusError) Error() string {
	if len(e.Body) > 0 {
		return fmt.Sprintf("dbus error %s: %v", e.Name, e.Body[0])
	}
	return fmt.Sprintf("dbus error %s", e.Name)
}

// DBusMessage represents a decoded or outgoing D-Bus message.
type DBusMessage struct {
	Type        byte
	Flags       byte
	Serial      uint32
	Path        ObjectPath
	Interface   string
	Member      string
	ErrorName   string
	ReplySerial uint32
	Destination string
	Sender      string
	Signature   string
	Body        []byte
}

// MethodHandler handles incoming D-Bus method calls for a registered object path.
// It returns the output signature, return values, and an optional *DBusError or error.
type MethodHandler func(msg *DBusMessage) (outSig string, outArgs []any, err error)

// PropertyProvider serves org.freedesktop.DBus.Properties for an interface on a path.
type PropertyProvider interface {
	GetProperty(iface, prop string) (Variant, error)
	SetProperty(iface, prop string, val Variant) error
	GetAllProperties(iface string) (map[string]Variant, error)
}

// DBusConn is a pure-Go D-Bus session bus client over a Unix domain socket.
type DBusConn struct {
	conn       net.Conn
	reader     *bufio.Reader
	uniqueName string
	nextSerial atomic.Uint32

	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[uint32]chan *DBusMessage

	handlerMu  sync.RWMutex
	handlers   map[ObjectPath]MethodHandler
	properties map[ObjectPath]map[string]PropertyProvider
	introspect map[ObjectPath]string

	signalMu sync.RWMutex
	onSignal func(*DBusMessage)

	closedCh  chan struct{}
	closeOnce sync.Once
}

// machineID is the (fixed) 128-bit hex id returned for Peer.GetMachineId.
const machineID = "74657468657274657468657274657468"

// callTimeout bounds how long Call waits for a reply (the libdbus default).
const callTimeout = 25 * time.Second

// maxWireDepth bounds container/variant nesting while decoding untrusted data
// (the D-Bus spec allows at most 64 levels of nesting).
const maxWireDepth = 64

// DialSessionBus connects to $DBUS_SESSION_BUS_ADDRESS, authenticates via EXTERNAL,
// and calls org.freedesktop.DBus.Hello.
func DialSessionBus() (*DBusConn, error) {
	addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
	if addr == "" {
		return nil, errors.New("DBUS_SESSION_BUS_ADDRESS is not set")
	}
	return DialAddress(addr)
}

// DialAddress connects to a D-Bus bus address string (e.g. "unix:path=/run/user/1000/bus").
func DialAddress(addr string) (*DBusConn, error) {
	netAddr, err := parseUnixAddress(addr)
	if err != nil {
		return nil, err
	}
	rawConn, err := net.DialTimeout("unix", netAddr, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("dial dbus unix socket %q: %w", netAddr, err)
	}
	return DialConn(rawConn)
}

// DialConn authenticates via SASL EXTERNAL and completes D-Bus Hello over rawConn.
func DialConn(rawConn net.Conn) (*DBusConn, error) {
	reader := bufio.NewReader(rawConn)
	if err := authenticateExternal(rawConn, reader); err != nil {
		rawConn.Close()
		return nil, err
	}

	c := &DBusConn{
		conn:       rawConn,
		reader:     reader,
		pending:    make(map[uint32]chan *DBusMessage),
		handlers:   make(map[ObjectPath]MethodHandler),
		properties: make(map[ObjectPath]map[string]PropertyProvider),
		introspect: make(map[ObjectPath]string),
		closedCh:   make(chan struct{}),
	}
	c.nextSerial.Store(1)

	go c.readLoop()

	if err := c.hello(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func parseUnixAddress(addr string) (string, error) {
	// D-Bus addresses can be semicolon-separated; pick the first unix: transport.
	for _, part := range strings.Split(addr, ";") {
		part = strings.TrimSpace(part)
		if !strings.HasPrefix(part, "unix:") {
			continue
		}
		kvStr := strings.TrimPrefix(part, "unix:")
		for _, kv := range strings.Split(kvStr, ",") {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			v = unescapeDBusValue(v)
			switch k {
			case "path":
				return v, nil
			case "abstract":
				return "@" + v, nil
			}
		}
	}
	return "", fmt.Errorf("unsupported DBUS_SESSION_BUS_ADDRESS: %q", addr)
}

func unescapeDBusValue(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func authenticateExternal(conn net.Conn, r *bufio.Reader) error {
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	defer conn.SetDeadline(time.Time{})
	// D-Bus SASL starts with a single NUL byte.
	if _, err := conn.Write([]byte{0}); err != nil {
		return fmt.Errorf("write sasl nul: %w", err)
	}
	uidHex := hex.EncodeToString([]byte(strconv.Itoa(os.Getuid())))
	authCmd := fmt.Sprintf("AUTH EXTERNAL %s\r\n", uidHex)
	if _, err := conn.Write([]byte(authCmd)); err != nil {
		return fmt.Errorf("write AUTH EXTERNAL: %w", err)
	}

	line, err := r.ReadString('\n')
	if err != nil {
		return fmt.Errorf("read sasl response: %w", err)
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "OK ") && line != "OK" {
		return fmt.Errorf("dbus sasl auth failed: %q", line)
	}

	if _, err := conn.Write([]byte("BEGIN\r\n")); err != nil {
		return fmt.Errorf("write BEGIN: %w", err)
	}
	return nil
}

func (c *DBusConn) hello() error {
	resp, err := c.Call(
		"org.freedesktop.DBus",
		"/org/freedesktop/DBus",
		"org.freedesktop.DBus",
		"Hello",
		"",
	)
	if err != nil {
		return fmt.Errorf("dbus Hello: %w", err)
	}
	var name string
	if err := UnmarshalBody(resp.Signature, resp.Body, &name); err != nil {
		return fmt.Errorf("unmarshal Hello reply: %w", err)
	}
	c.uniqueName = name
	return nil
}

// UniqueName returns the bus unique name assigned by Hello (e.g. ":1.42").
func (c *DBusConn) UniqueName() string {
	return c.uniqueName
}

// Close closes the underlying Unix socket connection.
func (c *DBusConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.closedCh)
		err = c.conn.Close()
		c.pendingMu.Lock()
		for serial, ch := range c.pending {
			close(ch)
			delete(c.pending, serial)
		}
		c.pendingMu.Unlock()
	})
	return err
}

// Closed returns a channel that is closed when the connection terminates.
func (c *DBusConn) Closed() <-chan struct{} {
	return c.closedCh
}

// RegisterObject registers a method handler for an object path.
func (c *DBusConn) RegisterObject(path ObjectPath, handler MethodHandler) {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	c.handlers[path] = handler
}

// RegisterProperties registers a PropertyProvider for a (path, interface) pair.
func (c *DBusConn) RegisterProperties(path ObjectPath, iface string, provider PropertyProvider) {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	if c.properties[path] == nil {
		c.properties[path] = make(map[string]PropertyProvider)
	}
	c.properties[path][iface] = provider
}

// RegisterIntrospection registers XML introspection data for an object path.
func (c *DBusConn) RegisterIntrospection(path ObjectPath, xml string) {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	c.introspect[path] = xml
}

// RequestName requests a well-known bus name on org.freedesktop.DBus.
func (c *DBusConn) RequestName(name string, flags uint32) (uint32, error) {
	resp, err := c.Call(
		"org.freedesktop.DBus",
		"/org/freedesktop/DBus",
		"org.freedesktop.DBus",
		"RequestName",
		"su",
		name, flags,
	)
	if err != nil {
		return 0, err
	}
	var res uint32
	if err := UnmarshalBody(resp.Signature, resp.Body, &res); err != nil {
		return 0, err
	}
	return res, nil
}

// Call invokes a D-Bus method and waits for its reply.
func (c *DBusConn) Call(dest string, path ObjectPath, iface, method, sig string, args ...any) (*DBusMessage, error) {
	body, err := MarshalBody(sig, args...)
	if err != nil {
		return nil, fmt.Errorf("marshal %s.%s: %w", iface, method, err)
	}
	serial := c.nextSerial.Add(1)
	msg := &DBusMessage{
		Type:        MsgMethodCall,
		Serial:      serial,
		Path:        path,
		Interface:   iface,
		Member:      method,
		Destination: dest,
		Signature:   sig,
		Body:        body,
	}

	ch := make(chan *DBusMessage, 1)
	c.pendingMu.Lock()
	select {
	case <-c.closedCh:
		c.pendingMu.Unlock()
		return nil, errors.New("dbus connection closed")
	default:
	}
	c.pending[serial] = ch
	c.pendingMu.Unlock()

	if err := c.sendMessage(msg); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, serial)
		c.pendingMu.Unlock()
		return nil, err
	}

	timer := time.NewTimer(callTimeout)
	defer timer.Stop()
	select {
	case reply, ok := <-ch:
		if !ok || reply == nil {
			return nil, errors.New("dbus connection closed while waiting for reply")
		}
		if reply.Type == MsgError {
			return nil, decodeDBusError(reply)
		}
		return reply, nil
	case <-c.closedCh:
		return nil, errors.New("dbus connection closed")
	case <-timer.C:
		c.pendingMu.Lock()
		delete(c.pending, serial)
		c.pendingMu.Unlock()
		return nil, fmt.Errorf("dbus call %s.%s to %s timed out after %s", iface, method, dest, callTimeout)
	}
}

// OnSignal registers fn to receive every incoming signal message. fn runs on
// the connection's read loop, so it must not block or issue D-Bus calls.
func (c *DBusConn) OnSignal(fn func(*DBusMessage)) {
	c.signalMu.Lock()
	c.onSignal = fn
	c.signalMu.Unlock()
}

// AddMatch subscribes to messages matching rule via org.freedesktop.DBus.AddMatch.
func (c *DBusConn) AddMatch(rule string) error {
	_, err := c.Call("org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "AddMatch", "s", rule)
	return err
}

// EmitSignal broadcasts a D-Bus signal.
func (c *DBusConn) EmitSignal(path ObjectPath, iface, member, sig string, args ...any) error {
	body, err := MarshalBody(sig, args...)
	if err != nil {
		return fmt.Errorf("marshal signal %s.%s: %w", iface, member, err)
	}
	msg := &DBusMessage{
		Type:      MsgSignal,
		Serial:    c.nextSerial.Add(1),
		Path:      path,
		Interface: iface,
		Member:    member,
		Signature: sig,
		Body:      body,
	}
	return c.sendMessage(msg)
}

func decodeDBusError(msg *DBusMessage) *DBusError {
	de := &DBusError{Name: msg.ErrorName}
	if msg.Signature == "s" && len(msg.Body) > 0 {
		var s string
		if err := UnmarshalBody("s", msg.Body, &s); err == nil {
			de.Body = []any{s}
		}
	}
	return de
}

func (c *DBusConn) sendMessage(msg *DBusMessage) error {
	raw, err := EncodeMessage(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.conn.Write(raw)
	return err
}

func (c *DBusConn) readLoop() {
	defer c.Close()
	r := io.Reader(c.conn)
	if c.reader != nil {
		r = c.reader
	}
	for {
		msg, err := ReadMessage(r)
		if err != nil {
			return
		}
		switch msg.Type {
		case MsgMethodReturn, MsgError:
			c.pendingMu.Lock()
			ch, ok := c.pending[msg.ReplySerial]
			if ok {
				delete(c.pending, msg.ReplySerial)
			}
			c.pendingMu.Unlock()
			if ok {
				ch <- msg
			}
		case MsgMethodCall:
			go c.handleMethodCall(msg)
		case MsgSignal:
			c.signalMu.RLock()
			fn := c.onSignal
			c.signalMu.RUnlock()
			if fn != nil {
				fn(msg)
			}
		}
	}
}

func (c *DBusConn) handleMethodCall(msg *DBusMessage) {
	defer func() {
		// A buggy handler must not take the whole daemon down.
		if r := recover(); r != nil && msg.Flags&FlagNoReplyExpected == 0 {
			body, _ := MarshalBody("s", fmt.Sprintf("handler panic: %v", r))
			_ = c.sendMessage(&DBusMessage{
				Type:        MsgError,
				Serial:      c.nextSerial.Add(1),
				ErrorName:   "org.freedesktop.DBus.Error.Failed",
				ReplySerial: msg.Serial,
				Destination: msg.Sender,
				Signature:   "s",
				Body:        body,
			})
		}
	}()
	if msg.Flags&FlagNoReplyExpected != 0 {
		_, _, _ = c.dispatchMethod(msg)
		return
	}
	outSig, outArgs, err := c.dispatchMethod(msg)
	if err != nil {
		errName := "org.freedesktop.DBus.Error.Failed"
		errMsg := err.Error()
		var de *DBusError
		if errors.As(err, &de) {
			errName = de.Name
			if len(de.Body) > 0 {
				if s, ok := de.Body[0].(string); ok {
					errMsg = s
				}
			}
		}
		body, _ := MarshalBody("s", errMsg)
		reply := &DBusMessage{
			Type:        MsgError,
			Serial:      c.nextSerial.Add(1),
			ErrorName:   errName,
			ReplySerial: msg.Serial,
			Destination: msg.Sender,
			Signature:   "s",
			Body:        body,
		}
		_ = c.sendMessage(reply)
		return
	}

	body, err := MarshalBody(outSig, outArgs...)
	if err != nil {
		errBody, _ := MarshalBody("s", err.Error())
		_ = c.sendMessage(&DBusMessage{
			Type:        MsgError,
			Serial:      c.nextSerial.Add(1),
			ErrorName:   "org.freedesktop.DBus.Error.Failed",
			ReplySerial: msg.Serial,
			Destination: msg.Sender,
			Signature:   "s",
			Body:        errBody,
		})
		return
	}

	reply := &DBusMessage{
		Type:        MsgMethodReturn,
		Serial:      c.nextSerial.Add(1),
		ReplySerial: msg.Serial,
		Destination: msg.Sender,
		Signature:   outSig,
		Body:        body,
	}
	_ = c.sendMessage(reply)
}

func (c *DBusConn) dispatchMethod(msg *DBusMessage) (string, []any, error) {
	switch msg.Interface {
	case "org.freedesktop.DBus.Peer":
		switch msg.Member {
		case "Ping":
			return "", nil, nil
		case "GetMachineId":
			return "s", []any{machineID}, nil
		default:
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownMethod", Body: []any{msg.Member}}
		}
	case "org.freedesktop.DBus.Introspectable":
		if msg.Member == "Introspect" {
			return "s", []any{c.introspectXML(msg.Path)}, nil
		}
		return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownMethod", Body: []any{msg.Member}}
	case "org.freedesktop.DBus.Properties":
		return c.handlePropertiesCall(msg)
	}

	c.handlerMu.RLock()
	h, ok := c.handlers[msg.Path]
	c.handlerMu.RUnlock()
	if !ok {
		return "", nil, &DBusError{
			Name: "org.freedesktop.DBus.Error.UnknownObject",
			Body: []any{fmt.Sprintf("unknown object path %s", msg.Path)},
		}
	}
	return h(msg)
}

func (c *DBusConn) introspectXML(path ObjectPath) string {
	c.handlerMu.RLock()
	xml := c.introspect[path]
	var children []string
	if xml == "" {
		prefix := string(path)
		if prefix == "" {
			prefix = "/"
		}
		if prefix != "/" {
			prefix += "/"
		}
		seen := make(map[string]struct{})
		collect := func(p ObjectPath) {
			s := string(p)
			if !strings.HasPrefix(s, prefix) || s == string(path) {
				return
			}
			rest := strings.TrimPrefix(s, prefix)
			if rest == "" {
				return
			}
			child, _, _ := strings.Cut(rest, "/")
			if child != "" {
				if _, ok := seen[child]; !ok {
					seen[child] = struct{}{}
					children = append(children, child)
				}
			}
		}
		for p := range c.handlers {
			collect(p)
		}
		for p := range c.properties {
			collect(p)
		}
		for p := range c.introspect {
			collect(p)
		}
	}
	c.handlerMu.RUnlock()

	if xml != "" {
		return xml
	}
	sort.Strings(children)
	var b strings.Builder
	b.WriteString(`<!DOCTYPE node PUBLIC "-//freedesktop//DTD D-BUS Object Introspection 1.0//EN" "http://www.freedesktop.org/standards/dbus/1.0/introspect.dtd"><node>`)
	for _, ch := range children {
		b.WriteString(`<node name="`)
		b.WriteString(ch)
		b.WriteString(`"/>`)
	}
	b.WriteString(`</node>`)
	return b.String()
}

func (c *DBusConn) lookupPropertyProviders(path ObjectPath) (map[string]PropertyProvider, bool) {
	c.handlerMu.RLock()
	defer c.handlerMu.RUnlock()
	byIface := c.properties[path]
	_, hasObj := c.handlers[path]
	_, hasXML := c.introspect[path]
	if len(byIface) == 0 {
		return nil, hasObj || hasXML
	}
	cp := make(map[string]PropertyProvider, len(byIface))
	for k, v := range byIface {
		cp[k] = v
	}
	return cp, true
}

func sortedProviderIfaces(byIface map[string]PropertyProvider) []string {
	names := make([]string, 0, len(byIface))
	for k := range byIface {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func (c *DBusConn) handlePropertiesCall(msg *DBusMessage) (string, []any, error) {
	byIface, pathExists := c.lookupPropertyProviders(msg.Path)
	if !pathExists {
		return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownObject", Body: []any{string(msg.Path)}}
	}

	switch msg.Member {
	case "Get":
		var iface, prop string
		if err := UnmarshalBody(msg.Signature, msg.Body, &iface, &prop); err != nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{err.Error()}}
		}
		if iface == "" {
			// Per D-Bus spec, an empty interface name searches registered interfaces on the object.
			for _, candidate := range sortedProviderIfaces(byIface) {
				if v, err := byIface[candidate].GetProperty(candidate, prop); err == nil {
					return "v", []any{v}, nil
				}
			}
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownProperty", Body: []any{prop}}
		}
		p := byIface[iface]
		if p == nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownInterface", Body: []any{iface}}
		}
		v, err := p.GetProperty(iface, prop)
		if err != nil {
			return "", nil, err
		}
		return "v", []any{v}, nil

	case "Set":
		var iface, prop string
		var val Variant
		if err := UnmarshalBody(msg.Signature, msg.Body, &iface, &prop, &val); err != nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{err.Error()}}
		}
		if iface == "" {
			var lastErr error
			for _, candidate := range sortedProviderIfaces(byIface) {
				err := byIface[candidate].SetProperty(candidate, prop, val)
				if err == nil {
					return "", nil, nil
				}
				lastErr = err
			}
			if lastErr != nil {
				return "", nil, lastErr
			}
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownProperty", Body: []any{prop}}
		}
		p := byIface[iface]
		if p == nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownInterface", Body: []any{iface}}
		}
		if err := p.SetProperty(iface, prop, val); err != nil {
			return "", nil, err
		}
		return "", nil, nil

	case "GetAll":
		var iface string
		if err := UnmarshalBody(msg.Signature, msg.Body, &iface); err != nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{err.Error()}}
		}
		if iface == "" {
			merged := make(map[string]Variant)
			for _, candidate := range sortedProviderIfaces(byIface) {
				props, err := byIface[candidate].GetAllProperties(candidate)
				if err != nil {
					return "", nil, err
				}
				for k, v := range props {
					merged[k] = v
				}
			}
			return "a{sv}", []any{merged}, nil
		}
		p := byIface[iface]
		if p == nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownInterface", Body: []any{iface}}
		}
		props, err := p.GetAllProperties(iface)
		if err != nil {
			return "", nil, err
		}
		return "a{sv}", []any{props}, nil
	}

	return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownMethod", Body: []any{msg.Member}}
}

// --- Wire Protocol Encoding & Decoding ---

// EncodeMessage serializes a DBusMessage into little-endian D-Bus wire format.
func EncodeMessage(msg *DBusMessage) ([]byte, error) {
	if msg.Serial == 0 {
		return nil, errors.New("dbus message serial must be > 0")
	}

	type headerField struct {
		Code  byte
		Value Variant
	}
	var fields []headerField
	if msg.Path != "" {
		fields = append(fields, headerField{FieldPath, Variant{"o", msg.Path}})
	}
	if msg.Interface != "" {
		fields = append(fields, headerField{FieldInterface, Variant{"s", msg.Interface}})
	}
	if msg.Member != "" {
		fields = append(fields, headerField{FieldMember, Variant{"s", msg.Member}})
	}
	if msg.ErrorName != "" {
		fields = append(fields, headerField{FieldErrorName, Variant{"s", msg.ErrorName}})
	}
	if msg.ReplySerial != 0 {
		fields = append(fields, headerField{FieldReplySerial, Variant{"u", msg.ReplySerial}})
	}
	if msg.Destination != "" {
		fields = append(fields, headerField{FieldDestination, Variant{"s", msg.Destination}})
	}
	if msg.Sender != "" {
		fields = append(fields, headerField{FieldSender, Variant{"s", msg.Sender}})
	}
	if msg.Signature != "" {
		fields = append(fields, headerField{FieldSignature, Variant{"g", Signature(msg.Signature)}})
	}

	w := &wireWriter{}
	// Fixed 12-byte header.
	w.writeByte('l') // little-endian
	w.writeByte(msg.Type)
	w.writeByte(msg.Flags)
	w.writeByte(1) // protocol version
	w.writeUint32(uint32(len(msg.Body)))
	w.writeUint32(msg.Serial)

	// Header fields array a(yv).
	if err := w.writeValue("a(yv)", fields); err != nil {
		return nil, err
	}
	w.align(8)

	out := make([]byte, len(w.buf)+len(msg.Body))
	copy(out, w.buf)
	copy(out[len(w.buf):], msg.Body)
	return out, nil
}

// ReadMessage reads a single D-Bus message from r.
func ReadMessage(r io.Reader) (*DBusMessage, error) {
	var fixed [16]byte
	if _, err := io.ReadFull(r, fixed[:]); err != nil {
		return nil, err
	}

	var order binary.ByteOrder
	switch fixed[0] {
	case 'l':
		order = binary.LittleEndian
	case 'B':
		order = binary.BigEndian
	default:
		return nil, fmt.Errorf("invalid dbus endianness %q", fixed[0])
	}
	if fixed[3] != 1 {
		return nil, fmt.Errorf("unsupported dbus protocol version %d", fixed[3])
	}

	bodyLen := order.Uint32(fixed[4:8])
	serial := order.Uint32(fixed[8:12])
	fieldsLen := order.Uint32(fixed[12:16])

	const (
		maxDBusHeaderLen = 64 * 1024 * 1024
		maxDBusBodyLen   = 128 * 1024 * 1024
	)
	if fieldsLen > maxDBusHeaderLen {
		return nil, fmt.Errorf("dbus header fields too large: %d", fieldsLen)
	}
	if bodyLen > maxDBusBodyLen {
		return nil, fmt.Errorf("dbus body too large: %d", bodyLen)
	}

	// Header fields start at offset 16; header ends padded to 8-byte boundary.
	paddedFieldsLen := (uint64(fieldsLen) + 7) &^ 7
	restHeader := make([]byte, paddedFieldsLen)
	if _, err := io.ReadFull(r, restHeader); err != nil {
		return nil, err
	}

	body := make([]byte, bodyLen)
	if bodyLen > 0 {
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
	}

	// In wire format, the array length is at offset 12 (4-byte aligned),
	// and the first element (struct (yv)) is at offset 16 (8-byte aligned).
	// Prepend 12 bytes so the wireReader sees the same alignment offsets.
	alignedFields := make([]byte, 12+4+fieldsLen)
	order.PutUint32(alignedFields[12:16], fieldsLen)
	copy(alignedFields[16:], restHeader[:fieldsLen])

	type headerField struct {
		Code  byte
		Value Variant
	}
	var fields []headerField
	dec := &wireReader{buf: alignedFields, pos: 12, order: order}
	if err := dec.readValue("a(yv)", reflect.ValueOf(&fields).Elem()); err != nil {
		return nil, fmt.Errorf("decode header fields: %w", err)
	}

	msg := &DBusMessage{
		Type:   fixed[1],
		Flags:  fixed[2],
		Serial: serial,
		Body:   body,
	}
	for _, f := range fields {
		switch f.Code {
		case FieldPath:
			if v, ok := f.Value.Value.(ObjectPath); ok {
				msg.Path = v
			}
		case FieldInterface:
			if v, ok := f.Value.Value.(string); ok {
				msg.Interface = v
			}
		case FieldMember:
			if v, ok := f.Value.Value.(string); ok {
				msg.Member = v
			}
		case FieldErrorName:
			if v, ok := f.Value.Value.(string); ok {
				msg.ErrorName = v
			}
		case FieldReplySerial:
			if v, ok := f.Value.Value.(uint32); ok {
				msg.ReplySerial = v
			}
		case FieldDestination:
			if v, ok := f.Value.Value.(string); ok {
				msg.Destination = v
			}
		case FieldSender:
			if v, ok := f.Value.Value.(string); ok {
				msg.Sender = v
			}
		case FieldSignature:
			if v, ok := f.Value.Value.(Signature); ok {
				msg.Signature = string(v)
			}
		}
	}
	return msg, nil
}

// MarshalBody encodes values according to the D-Bus signature.
func MarshalBody(sig string, args ...any) ([]byte, error) {
	if sig == "" {
		if len(args) == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("empty signature with %d args", len(args))
	}
	types, err := splitSignature(sig)
	if err != nil {
		return nil, err
	}
	if len(types) != len(args) {
		return nil, fmt.Errorf("signature %q expects %d args, got %d", sig, len(types), len(args))
	}
	w := &wireWriter{}
	for i, t := range types {
		if err := w.writeValue(t, args[i]); err != nil {
			return nil, fmt.Errorf("arg %d (%s): %w", i, t, err)
		}
	}
	return w.buf, nil
}

// UnmarshalBody decodes a D-Bus message body into pointers according to sig.
func UnmarshalBody(sig string, body []byte, ptrs ...any) error {
	if sig == "" {
		if len(ptrs) == 0 {
			return nil
		}
		return fmt.Errorf("empty signature with %d target pointers", len(ptrs))
	}
	types, err := splitSignature(sig)
	if err != nil {
		return err
	}
	if len(types) != len(ptrs) {
		return fmt.Errorf("signature %q has %d types, got %d pointers", sig, len(types), len(ptrs))
	}
	r := &wireReader{buf: body, order: binary.LittleEndian}
	for i, t := range types {
		rv := reflect.ValueOf(ptrs[i])
		if rv.Kind() != reflect.Ptr || rv.IsNil() {
			return fmt.Errorf("target %d must be a non-nil pointer", i)
		}
		if err := r.readValue(t, rv.Elem()); err != nil {
			return fmt.Errorf("arg %d (%s): %w", i, t, err)
		}
	}
	return nil
}

// --- Signature Parser ---

func splitSignature(sig string) ([]string, error) {
	var out []string
	i := 0
	for i < len(sig) {
		end, err := nextCompleteType(sig, i)
		if err != nil {
			return nil, err
		}
		out = append(out, sig[i:end])
		i = end
	}
	return out, nil
}

func nextCompleteType(sig string, i int) (int, error) {
	if i >= len(sig) {
		return 0, errors.New("unexpected end of signature")
	}
	switch sig[i] {
	case 'y', 'b', 'n', 'q', 'i', 'u', 'x', 't', 'd', 's', 'o', 'g', 'v', 'h':
		return i + 1, nil
	case 'a':
		return nextCompleteType(sig, i+1)
	case '(':
		j := i + 1
		if j < len(sig) && sig[j] == ')' {
			return 0, fmt.Errorf("empty struct in signature %q", sig)
		}
		for j < len(sig) && sig[j] != ')' {
			var err error
			j, err = nextCompleteType(sig, j)
			if err != nil {
				return 0, err
			}
		}
		if j >= len(sig) || sig[j] != ')' {
			return 0, fmt.Errorf("unclosed struct in signature %q", sig)
		}
		return j + 1, nil
	case '{':
		if i == 0 || sig[i-1] != 'a' {
			return 0, fmt.Errorf("dict entry outside array in signature %q", sig)
		}
		j := i + 1
		keyEnd, err := nextCompleteType(sig, j)
		if err != nil {
			return 0, err
		}
		if keyEnd-j != 1 || !strings.Contains("ybnqiuxtdsogh", sig[j:keyEnd]) {
			return 0, fmt.Errorf("invalid dict key type %q in signature %q", sig[j:keyEnd], sig)
		}
		j, err = nextCompleteType(sig, keyEnd)
		if err != nil {
			return 0, err
		}
		if j >= len(sig) || sig[j] != '}' {
			return 0, fmt.Errorf("unclosed dict entry in signature %q", sig)
		}
		return j + 1, nil
	default:
		return 0, fmt.Errorf("unknown type %q in signature %q", sig[i], sig)
	}
}

func typeAlignment(sig string) int {
	if sig == "" {
		return 1
	}
	switch sig[0] {
	case 'y', 'g', 'v':
		return 1
	case 'n', 'q':
		return 2
	case 'b', 'i', 'u', 'h', 's', 'o', 'a':
		return 4
	case 'x', 't', 'd', '(', '{':
		return 8
	default:
		return 1
	}
}

// --- Wire Writer ---

type wireWriter struct {
	buf []byte
}

func (w *wireWriter) align(n int) {
	if n <= 1 {
		return
	}
	rem := len(w.buf) % n
	if rem != 0 {
		pad := n - rem
		w.buf = append(w.buf, make([]byte, pad)...)
	}
}

func (w *wireWriter) writeByte(b byte) {
	w.buf = append(w.buf, b)
}

func (w *wireWriter) writeUint16(v uint16) {
	w.align(2)
	var b [2]byte
	binary.LittleEndian.PutUint16(b[:], v)
	w.buf = append(w.buf, b[:]...)
}

func (w *wireWriter) writeUint32(v uint32) {
	w.align(4)
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	w.buf = append(w.buf, b[:]...)
}

func (w *wireWriter) writeUint64(v uint64) {
	w.align(8)
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	w.buf = append(w.buf, b[:]...)
}

func (w *wireWriter) writeString(s string) {
	w.writeUint32(uint32(len(s)))
	w.buf = append(w.buf, s...)
	w.buf = append(w.buf, 0)
}

func (w *wireWriter) writeSignature(s string) {
	w.writeByte(byte(len(s)))
	w.buf = append(w.buf, s...)
	w.buf = append(w.buf, 0)
}

func (w *wireWriter) writeValue(sig string, val any) error {
	if sig == "" {
		return errors.New("empty type signature")
	}
	switch sig[0] {
	case 'y':
		v, ok := toUint64(val)
		if !ok {
			return fmt.Errorf("expected byte, got %T", val)
		}
		w.writeByte(byte(v))
	case 'b':
		b, ok := val.(bool)
		if !ok {
			return fmt.Errorf("expected bool, got %T", val)
		}
		if b {
			w.writeUint32(1)
		} else {
			w.writeUint32(0)
		}
	case 'n':
		v, ok := toInt64(val)
		if !ok {
			return fmt.Errorf("expected int16, got %T", val)
		}
		w.writeUint16(uint16(int16(v)))
	case 'q':
		v, ok := toUint64(val)
		if !ok {
			return fmt.Errorf("expected uint16, got %T", val)
		}
		w.writeUint16(uint16(v))
	case 'i':
		v, ok := toInt64(val)
		if !ok {
			return fmt.Errorf("expected int32, got %T", val)
		}
		w.writeUint32(uint32(int32(v)))
	case 'u', 'h':
		v, ok := toUint64(val)
		if !ok {
			return fmt.Errorf("expected uint32, got %T", val)
		}
		w.writeUint32(uint32(v))
	case 'x':
		v, ok := toInt64(val)
		if !ok {
			return fmt.Errorf("expected int64, got %T", val)
		}
		w.writeUint64(uint64(v))
	case 't':
		v, ok := toUint64(val)
		if !ok {
			return fmt.Errorf("expected uint64, got %T", val)
		}
		w.writeUint64(v)
	case 'd':
		switch f := val.(type) {
		case float64:
			w.writeUint64(uint64FromFloat64(f))
		case float32:
			w.writeUint64(uint64FromFloat64(float64(f)))
		default:
			return fmt.Errorf("expected float64, got %T", val)
		}
	case 's':
		rv := reflect.ValueOf(val)
		if rv.Kind() != reflect.String {
			return fmt.Errorf("expected string, got %T", val)
		}
		str := rv.String()
		if strings.IndexByte(str, 0) >= 0 {
			return errors.New("dbus string cannot contain NUL byte")
		}
		w.writeString(str)
	case 'o':
		var p string
		switch s := val.(type) {
		case ObjectPath:
			p = string(s)
		case string:
			p = s
		default:
			return fmt.Errorf("expected ObjectPath, got %T", val)
		}
		if !isValidObjectPath(p) {
			return fmt.Errorf("invalid dbus object path %q", p)
		}
		w.writeString(p)
	case 'g':
		var gs string
		switch s := val.(type) {
		case Signature:
			gs = string(s)
		case string:
			gs = s
		default:
			return fmt.Errorf("expected Signature, got %T", val)
		}
		if len(gs) > 255 {
			return fmt.Errorf("signature too long (%d bytes)", len(gs))
		}
		if gs != "" {
			if _, err := splitSignature(gs); err != nil {
				return fmt.Errorf("invalid signature %q: %w", gs, err)
			}
		}
		w.writeSignature(gs)
	case 'v':
		vr, ok := val.(Variant)
		if !ok {
			return fmt.Errorf("expected Variant, got %T", val)
		}
		if len(vr.Sig) > 255 {
			return fmt.Errorf("variant signature too long (%d bytes)", len(vr.Sig))
		}
		if end, err := nextCompleteType(vr.Sig, 0); err != nil || end != len(vr.Sig) {
			return fmt.Errorf("invalid variant signature %q", vr.Sig)
		}
		w.writeSignature(vr.Sig)
		return w.writeValue(vr.Sig, vr.Value)
	case 'a':
		elemSig := sig[1:]
		if elemSig == "" {
			return fmt.Errorf("incomplete array signature %q", sig)
		}
		w.align(4)
		lenPos := len(w.buf)
		w.writeUint32(0) // placeholder
		w.align(typeAlignment(elemSig))
		dataStart := len(w.buf)

		if elemSig == "y" {
			if b, ok := val.([]byte); ok {
				w.buf = append(w.buf, b...)
				binary.LittleEndian.PutUint32(w.buf[lenPos:lenPos+4], uint32(len(w.buf)-dataStart))
				return nil
			}
		}

		rv := reflect.ValueOf(val)
		if elemSig[0] == '{' {
			if rv.Kind() != reflect.Map {
				return fmt.Errorf("expected map for %s, got %T", sig, val)
			}
			inner := elemSig[1 : len(elemSig)-1]
			kvSigs, err := splitSignature(inner)
			if err != nil || len(kvSigs) != 2 {
				return fmt.Errorf("invalid dict sig %q", sig)
			}
			iter := rv.MapRange()
			for iter.Next() {
				w.align(8)
				if err := w.writeValue(kvSigs[0], iter.Key().Interface()); err != nil {
					return err
				}
				if err := w.writeValue(kvSigs[1], iter.Value().Interface()); err != nil {
					return err
				}
			}
		} else {
			if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
				return fmt.Errorf("expected slice for %s, got %T", sig, val)
			}
			for i := 0; i < rv.Len(); i++ {
				if err := w.writeValue(elemSig, rv.Index(i).Interface()); err != nil {
					return err
				}
			}
		}
		binary.LittleEndian.PutUint32(w.buf[lenPos:lenPos+4], uint32(len(w.buf)-dataStart))
	case '(':
		if len(sig) < 2 || sig[len(sig)-1] != ')' {
			return fmt.Errorf("invalid struct signature %q", sig)
		}
		w.align(8)
		inner := sig[1 : len(sig)-1]
		fieldSigs, err := splitSignature(inner)
		if err != nil {
			return err
		}
		rv := reflect.ValueOf(val)
		if rv.Kind() == reflect.Ptr {
			if rv.IsNil() {
				return fmt.Errorf("nil struct pointer for %s", sig)
			}
			rv = rv.Elem()
		}
		if rv.Kind() != reflect.Struct {
			return fmt.Errorf("expected struct for %s, got %T", sig, val)
		}
		exported := exportedFields(rv)
		if len(exported) != len(fieldSigs) {
			return fmt.Errorf("struct %s has %d exported fields, sig %s has %d", rv.Type(), len(exported), sig, len(fieldSigs))
		}
		for i, fs := range fieldSigs {
			if err := w.writeValue(fs, exported[i].Interface()); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported dbus type %q", sig)
	}
	return nil
}

// --- Wire Reader ---

type wireReader struct {
	buf   []byte
	pos   int
	order binary.ByteOrder
	depth int
}

// enter tracks nesting depth so hostile "vvvv..." or "((((" payloads cannot
// exhaust the stack. Callers must defer r.depth--.
func (r *wireReader) enter() error {
	r.depth++
	if r.depth > maxWireDepth {
		return errors.New("dbus value nested too deeply")
	}
	return nil
}

func (r *wireReader) align(n int) error {
	if n <= 1 {
		return nil
	}
	rem := r.pos % n
	if rem != 0 {
		pad := n - rem
		if r.pos+pad > len(r.buf) {
			return io.ErrUnexpectedEOF
		}
		r.pos += pad
	}
	return nil
}

func (r *wireReader) readByte() (byte, error) {
	if r.pos >= len(r.buf) {
		return 0, io.ErrUnexpectedEOF
	}
	b := r.buf[r.pos]
	r.pos++
	return b, nil
}

func (r *wireReader) readUint16() (uint16, error) {
	if err := r.align(2); err != nil {
		return 0, err
	}
	if r.pos+2 > len(r.buf) {
		return 0, io.ErrUnexpectedEOF
	}
	v := r.order.Uint16(r.buf[r.pos : r.pos+2])
	r.pos += 2
	return v, nil
}

func (r *wireReader) readUint32() (uint32, error) {
	if err := r.align(4); err != nil {
		return 0, err
	}
	if r.pos+4 > len(r.buf) {
		return 0, io.ErrUnexpectedEOF
	}
	v := r.order.Uint32(r.buf[r.pos : r.pos+4])
	r.pos += 4
	return v, nil
}

func (r *wireReader) readUint64() (uint64, error) {
	if err := r.align(8); err != nil {
		return 0, err
	}
	if r.pos+8 > len(r.buf) {
		return 0, io.ErrUnexpectedEOF
	}
	v := r.order.Uint64(r.buf[r.pos : r.pos+8])
	r.pos += 8
	return v, nil
}

func (r *wireReader) readString() (string, error) {
	n, err := r.readUint32()
	if err != nil {
		return "", err
	}
	if int64(n)+1 > int64(len(r.buf)-r.pos) {
		return "", io.ErrUnexpectedEOF
	}
	if r.buf[r.pos+int(n)] != 0 {
		return "", errors.New("dbus string missing NUL terminator")
	}
	s := string(r.buf[r.pos : r.pos+int(n)])
	if strings.IndexByte(s, 0) >= 0 {
		return "", errors.New("dbus string contains embedded NUL")
	}
	r.pos += int(n) + 1 // skip trailing NUL
	return s, nil
}

func (r *wireReader) readSignature() (string, error) {
	n, err := r.readByte()
	if err != nil {
		return "", err
	}
	if r.pos+int(n)+1 > len(r.buf) {
		return "", io.ErrUnexpectedEOF
	}
	if r.buf[r.pos+int(n)] != 0 {
		return "", errors.New("dbus signature missing NUL terminator")
	}
	s := string(r.buf[r.pos : r.pos+int(n)])
	r.pos += int(n) + 1
	return s, nil
}

func (r *wireReader) readValue(sig string, dst reflect.Value) error {
	if sig == "" {
		return errors.New("empty type signature")
	}
	if err := r.enter(); err != nil {
		r.depth--
		return err
	}
	defer func() { r.depth-- }()
	if dst.Kind() == reflect.Interface {
		v, err := r.readAny(sig)
		if err != nil {
			return err
		}
		if v != nil {
			dst.Set(reflect.ValueOf(v))
		}
		return nil
	}

	switch sig[0] {
	case 'y':
		if !isUintKind(dst.Kind()) {
			return fmt.Errorf("expected uint for %s, got %s", sig, dst.Type())
		}
		v, err := r.readByte()
		if err != nil {
			return err
		}
		dst.SetUint(uint64(v))
	case 'b':
		if dst.Kind() != reflect.Bool {
			return fmt.Errorf("expected bool for %s, got %s", sig, dst.Type())
		}
		v, err := r.readUint32()
		if err != nil {
			return err
		}
		dst.SetBool(v != 0)
	case 'n':
		if !isIntKind(dst.Kind()) {
			return fmt.Errorf("expected int for %s, got %s", sig, dst.Type())
		}
		v, err := r.readUint16()
		if err != nil {
			return err
		}
		dst.SetInt(int64(int16(v)))
	case 'q':
		if !isUintKind(dst.Kind()) {
			return fmt.Errorf("expected uint for %s, got %s", sig, dst.Type())
		}
		v, err := r.readUint16()
		if err != nil {
			return err
		}
		dst.SetUint(uint64(v))
	case 'i':
		if !isIntKind(dst.Kind()) {
			return fmt.Errorf("expected int for %s, got %s", sig, dst.Type())
		}
		v, err := r.readUint32()
		if err != nil {
			return err
		}
		dst.SetInt(int64(int32(v)))
	case 'u', 'h':
		if !isUintKind(dst.Kind()) {
			return fmt.Errorf("expected uint for %s, got %s", sig, dst.Type())
		}
		v, err := r.readUint32()
		if err != nil {
			return err
		}
		dst.SetUint(uint64(v))
	case 'x':
		if !isIntKind(dst.Kind()) {
			return fmt.Errorf("expected int for %s, got %s", sig, dst.Type())
		}
		v, err := r.readUint64()
		if err != nil {
			return err
		}
		dst.SetInt(int64(v))
	case 't':
		if !isUintKind(dst.Kind()) {
			return fmt.Errorf("expected uint for %s, got %s", sig, dst.Type())
		}
		v, err := r.readUint64()
		if err != nil {
			return err
		}
		dst.SetUint(v)
	case 'd':
		if !isFloatKind(dst.Kind()) {
			return fmt.Errorf("expected float for %s, got %s", sig, dst.Type())
		}
		v, err := r.readUint64()
		if err != nil {
			return err
		}
		dst.SetFloat(float64FromUint64(v))
	case 's', 'o':
		if dst.Kind() != reflect.String {
			return fmt.Errorf("expected string for %s, got %s", sig, dst.Type())
		}
		s, err := r.readString()
		if err != nil {
			return err
		}
		dst.SetString(s)
	case 'g':
		if dst.Kind() != reflect.String {
			return fmt.Errorf("expected string for %s, got %s", sig, dst.Type())
		}
		s, err := r.readSignature()
		if err != nil {
			return err
		}
		dst.SetString(s)
	case 'v':
		if dst.Type() != reflect.TypeOf(Variant{}) {
			return fmt.Errorf("expected Variant for %s, got %s", sig, dst.Type())
		}
		vsig, err := r.readSignature()
		if err != nil {
			return err
		}
		if end, err := nextCompleteType(vsig, 0); err != nil || end != len(vsig) {
			return fmt.Errorf("invalid variant signature %q", vsig)
		}
		val, err := r.readAny(vsig)
		if err != nil {
			return err
		}
		dst.Set(reflect.ValueOf(Variant{Sig: vsig, Value: val}))
	case 'a':
		elemSig := sig[1:]
		if elemSig == "" {
			return fmt.Errorf("incomplete array signature %q", sig)
		}
		byteLen, err := r.readUint32()
		if err != nil {
			return err
		}
		if err := r.align(typeAlignment(elemSig)); err != nil {
			return err
		}
		if int64(byteLen) > int64(len(r.buf)-r.pos) {
			return io.ErrUnexpectedEOF
		}
		endPos := r.pos + int(byteLen)

		if elemSig[0] == '{' {
			if len(elemSig) < 4 || elemSig[len(elemSig)-1] != '}' {
				return fmt.Errorf("invalid dict sig %q", sig)
			}
			if dst.Kind() != reflect.Map {
				return fmt.Errorf("expected map for %s, got %s", sig, dst.Type())
			}
			if dst.IsNil() {
				dst.Set(reflect.MakeMap(dst.Type()))
			}
			inner := elemSig[1 : len(elemSig)-1]
			kvSigs, err := splitSignature(inner)
			if err != nil || len(kvSigs) != 2 {
				return fmt.Errorf("invalid dict sig %q", sig)
			}
			keyType := dst.Type().Key()
			valType := dst.Type().Elem()
			for r.pos < endPos {
				if err := r.align(8); err != nil {
					return err
				}
				k := reflect.New(keyType).Elem()
				v := reflect.New(valType).Elem()
				if err := r.readValue(kvSigs[0], k); err != nil {
					return err
				}
				if err := r.readValue(kvSigs[1], v); err != nil {
					return err
				}
				dst.SetMapIndex(k, v)
			}
			if r.pos != endPos {
				return fmt.Errorf("dict entries overran array length in %q", sig)
			}
		} else {
			if dst.Kind() != reflect.Slice {
				return fmt.Errorf("expected slice for %s, got %s", sig, dst.Type())
			}
			if elemSig == "y" && dst.Type() == reflect.TypeFor[[]byte]() {
				// Fast path: byte arrays (icons, blobs) can be huge.
				b := make([]byte, byteLen)
				copy(b, r.buf[r.pos:endPos])
				r.pos = endPos
				dst.SetBytes(b)
				return nil
			}
			slice := reflect.MakeSlice(dst.Type(), 0, 0)
			elemType := dst.Type().Elem()
			for r.pos < endPos {
				elem := reflect.New(elemType).Elem()
				if err := r.readValue(elemSig, elem); err != nil {
					return err
				}
				slice = reflect.Append(slice, elem)
			}
			if r.pos != endPos {
				return fmt.Errorf("array elements overran declared length in %q", sig)
			}
			dst.Set(slice)
		}
	case '(':
		if len(sig) < 2 || sig[len(sig)-1] != ')' {
			return fmt.Errorf("invalid struct signature %q", sig)
		}
		if err := r.align(8); err != nil {
			return err
		}
		inner := sig[1 : len(sig)-1]
		fieldSigs, err := splitSignature(inner)
		if err != nil {
			return err
		}
		if dst.Kind() != reflect.Struct {
			return fmt.Errorf("expected struct for %s, got %s", sig, dst.Type())
		}
		exported := exportedFields(dst)
		if len(exported) != len(fieldSigs) {
			return fmt.Errorf("struct %s has %d exported fields, sig %s has %d", dst.Type(), len(exported), sig, len(fieldSigs))
		}
		for i, fs := range fieldSigs {
			if err := r.readValue(fs, exported[i]); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported dbus type %q", sig)
	}
	return nil
}

func (r *wireReader) readAny(sig string) (any, error) {
	if sig == "" {
		return nil, errors.New("empty type signature")
	}
	if err := r.enter(); err != nil {
		r.depth--
		return nil, err
	}
	defer func() { r.depth-- }()
	switch sig[0] {
	case 'y':
		return r.readByte()
	case 'b':
		v, err := r.readUint32()
		return v != 0, err
	case 'n':
		v, err := r.readUint16()
		return int16(v), err
	case 'q':
		return r.readUint16()
	case 'i':
		v, err := r.readUint32()
		return int32(v), err
	case 'u', 'h':
		return r.readUint32()
	case 'x':
		v, err := r.readUint64()
		return int64(v), err
	case 't':
		return r.readUint64()
	case 'd':
		v, err := r.readUint64()
		return float64FromUint64(v), err
	case 's':
		return r.readString()
	case 'o':
		s, err := r.readString()
		return ObjectPath(s), err
	case 'g':
		s, err := r.readSignature()
		return Signature(s), err
	case 'v':
		var vr Variant
		err := r.readValue("v", reflect.ValueOf(&vr).Elem())
		return vr, err
	case 'a':
		if len(sig) < 2 {
			return nil, fmt.Errorf("incomplete array signature %q", sig)
		}
		if sig[1] == '{' {
			if len(sig) < 5 || sig[len(sig)-1] != '}' {
				return nil, fmt.Errorf("invalid dict sig %q", sig)
			}
			inner := sig[2 : len(sig)-1]
			kvSigs, err := splitSignature(inner)
			if err != nil || len(kvSigs) != 2 {
				return nil, fmt.Errorf("invalid dict sig %q", sig)
			}
			if kvSigs[0] == "s" && kvSigs[1] == "v" {
				var m map[string]Variant
				err := r.readValue(sig, reflect.ValueOf(&m).Elem())
				return m, err
			}
			var m map[string]string
			if kvSigs[0] == "s" && kvSigs[1] == "s" {
				err := r.readValue(sig, reflect.ValueOf(&m).Elem())
				return m, err
			}
		}
		if sig == "as" {
			var s []string
			err := r.readValue(sig, reflect.ValueOf(&s).Elem())
			return s, err
		}
		if sig == "ay" {
			var b []byte
			err := r.readValue(sig, reflect.ValueOf(&b).Elem())
			return b, err
		}
		if sig == "ai" {
			var s []int32
			err := r.readValue(sig, reflect.ValueOf(&s).Elem())
			return s, err
		}
		if sig == "au" {
			var s []uint32
			err := r.readValue(sig, reflect.ValueOf(&s).Elem())
			return s, err
		}
		// Generic slice of any.
		byteLen, err := r.readUint32()
		if err != nil {
			return nil, err
		}
		elemSig := sig[1:]
		if err := r.align(typeAlignment(elemSig)); err != nil {
			return nil, err
		}
		if int64(byteLen) > int64(len(r.buf)-r.pos) {
			return nil, io.ErrUnexpectedEOF
		}
		endPos := r.pos + int(byteLen)
		if elemSig[0] == '{' {
			// Generic dict: keys are basic types, so they are always hashable.
			if len(elemSig) < 4 || elemSig[len(elemSig)-1] != '}' {
				return nil, fmt.Errorf("invalid dict sig %q", sig)
			}
			kvSigs, err := splitSignature(elemSig[1 : len(elemSig)-1])
			if err != nil || len(kvSigs) != 2 || len(kvSigs[0]) != 1 || !strings.Contains("ybnqiuxtdsogh", kvSigs[0]) {
				return nil, fmt.Errorf("invalid dict sig %q", sig)
			}
			m := map[any]any{}
			for r.pos < endPos {
				if err := r.align(8); err != nil {
					return nil, err
				}
				k, err := r.readAny(kvSigs[0])
				if err != nil {
					return nil, err
				}
				v, err := r.readAny(kvSigs[1])
				if err != nil {
					return nil, err
				}
				m[k] = v
			}
			if r.pos != endPos {
				return nil, fmt.Errorf("dict entries overran array length in %q", sig)
			}
			return m, nil
		}
		var out []any
		for r.pos < endPos {
			v, err := r.readAny(elemSig)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		if r.pos != endPos {
			return nil, fmt.Errorf("array elements overran declared length in %q", sig)
		}
		return out, nil
	case '(':
		if len(sig) < 2 || sig[len(sig)-1] != ')' {
			return nil, fmt.Errorf("invalid struct signature %q", sig)
		}
		if err := r.align(8); err != nil {
			return nil, err
		}
		inner := sig[1 : len(sig)-1]
		fieldSigs, err := splitSignature(inner)
		if err != nil {
			return nil, err
		}
		out := make([]any, len(fieldSigs))
		for i, fs := range fieldSigs {
			v, err := r.readAny(fs)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported dbus type %q", sig)
	}
}

func isIntKind(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return true
	default:
		return false
	}
}

func isUintKind(k reflect.Kind) bool {
	switch k {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	default:
		return false
	}
}

func isFloatKind(k reflect.Kind) bool {
	return k == reflect.Float32 || k == reflect.Float64
}

func exportedFields(v reflect.Value) []reflect.Value {
	t := v.Type()
	var fields []reflect.Value
	for i := 0; i < t.NumField(); i++ {
		if t.Field(i).IsExported() {
			fields = append(fields, v.Field(i))
		}
	}
	return fields
}

func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int8:
		return int64(x), true
	case int16:
		return int64(x), true
	case int32:
		return int64(x), true
	case int64:
		return x, true
	default:
		return 0, false
	}
}

func toUint64(v any) (uint64, bool) {
	switch x := v.(type) {
	case uint:
		return uint64(x), true
	case uint8:
		return uint64(x), true
	case uint16:
		return uint64(x), true
	case uint32:
		return uint64(x), true
	case uint64:
		return x, true
	case int:
		if x >= 0 {
			return uint64(x), true
		}
	case int8:
		if x >= 0 {
			return uint64(x), true
		}
	case int16:
		if x >= 0 {
			return uint64(x), true
		}
	case int32:
		if x >= 0 {
			return uint64(x), true
		}
	case int64:
		if x >= 0 {
			return uint64(x), true
		}
	}
	return 0, false
}

func isValidObjectPath(p string) bool {
	if p == "" || p[0] != '/' {
		return false
	}
	if p == "/" {
		return true
	}
	if p[len(p)-1] == '/' {
		return false
	}
	for i := 1; i < len(p); i++ {
		c := p[i]
		if c == '/' {
			if p[i-1] == '/' {
				return false
			}
			continue
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func uint64FromFloat64(f float64) uint64 { return math.Float64bits(f) }

func float64FromUint64(u uint64) float64 { return math.Float64frombits(u) }
