package tray

import (
	"bufio"
	"bytes"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMarshalUnmarshalPrimitivesAndContainers(t *testing.T) {
	type sampleStruct struct {
		ID   uint32
		Name string
		Flag bool
	}

	inByte := byte(0x7f)
	inBool := true
	inI16 := int16(-1234)
	inU16 := uint16(54321)
	inI32 := int32(-999999)
	inU32 := uint32(424242)
	inI64 := int64(-1234567890123)
	inU64 := uint64(9876543210987)
	inF64 := 3.14159265
	inStr := "hello-dbus"
	inPath := ObjectPath("/StatusNotifierItem")
	inSig := Signature("a{sv}")
	inArr := []string{"alpha", "beta", "gamma"}
	inDict := map[string]Variant{
		"label":   {"s", "tether"},
		"enabled": {"b", false},
		"count":   {"i", int32(7)},
	}
	inStruct := sampleStruct{ID: 99, Name: "ok", Flag: true}

	sig := "ybnqiuxtdsogasa{sv}(usb)"
	body, err := MarshalBody(sig,
		inByte, inBool, inI16, inU16, inI32, inU32, inI64, inU64, inF64,
		inStr, inPath, inSig, inArr, inDict, inStruct,
	)
	if err != nil {
		t.Fatalf("MarshalBody failed: %v", err)
	}

	var (
		outByte   byte
		outBool   bool
		outI16    int16
		outU16    uint16
		outI32    int32
		outU32    uint32
		outI64    int64
		outU64    uint64
		outF64    float64
		outStr    string
		outPath   ObjectPath
		outSig    Signature
		outArr    []string
		outDict   map[string]Variant
		outStruct sampleStruct
	)

	err = UnmarshalBody(sig, body,
		&outByte, &outBool, &outI16, &outU16, &outI32, &outU32, &outI64, &outU64, &outF64,
		&outStr, &outPath, &outSig, &outArr, &outDict, &outStruct,
	)
	if err != nil {
		t.Fatalf("UnmarshalBody failed: %v", err)
	}

	if outByte != inByte || outBool != inBool || outI16 != inI16 || outU16 != inU16 ||
		outI32 != inI32 || outU32 != inU32 || outI64 != inI64 || outU64 != inU64 ||
		outF64 != inF64 || outStr != inStr || outPath != inPath || outSig != inSig {
		t.Fatalf("primitive mismatch")
	}
	if len(outArr) != 3 || outArr[0] != "alpha" || outArr[2] != "gamma" {
		t.Fatalf("array mismatch: %+v", outArr)
	}
	if outDict["label"].Value != "tether" || outDict["enabled"].Value != false || outDict["count"].Value != int32(7) {
		t.Fatalf("dict mismatch: %+v", outDict)
	}
	if outStruct != inStruct {
		t.Fatalf("struct mismatch: got %+v, want %+v", outStruct, inStruct)
	}
}

func TestEncodeAndReadMessageRoundTrip(t *testing.T) {
	body, err := MarshalBody("ss", "org.kde.StatusNotifierItem", "IconPixmap")
	if err != nil {
		t.Fatalf("MarshalBody: %v", err)
	}
	msg := &DBusMessage{
		Type:        MsgMethodCall,
		Flags:       0,
		Serial:      42,
		Path:        "/StatusNotifierItem",
		Interface:   "org.freedesktop.DBus.Properties",
		Member:      "Get",
		Destination: "org.kde.StatusNotifierItem-123-1",
		Sender:      ":1.5",
		Signature:   "ss",
		Body:        body,
	}

	raw, err := EncodeMessage(msg)
	if err != nil {
		t.Fatalf("EncodeMessage: %v", err)
	}
	if len(raw)%8 != 0 && (len(raw)-len(body))%8 != 0 {
		t.Fatalf("header is not 8-byte aligned")
	}

	decoded, err := ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if decoded.Type != msg.Type || decoded.Serial != msg.Serial ||
		decoded.Path != msg.Path || decoded.Interface != msg.Interface ||
		decoded.Member != msg.Member || decoded.Destination != msg.Destination ||
		decoded.Sender != msg.Sender || decoded.Signature != msg.Signature {
		t.Fatalf("decoded header mismatch: %+v", decoded)
	}

	var iface, prop string
	if err := UnmarshalBody(decoded.Signature, decoded.Body, &iface, &prop); err != nil {
		t.Fatalf("UnmarshalBody: %v", err)
	}
	if iface != "org.kde.StatusNotifierItem" || prop != "IconPixmap" {
		t.Fatalf("unexpected decoded args: %q, %q", iface, prop)
	}
}

func TestDBusMenuLayoutSerialization(t *testing.T) {
	tr := NewTray(State{
		Paused:         false,
		ReadOnly:       false,
		AllowExec:      true,
		AllowHypr:      true,
		AllowUinput:    false,
		AllowCDP:       true,
		LastTool:       "hypr_clients",
		LastActionTime: time.Now().Add(-5 * time.Second),
	}, Callbacks{})

	rev, layout, ok := tr.GetLayout(0, -1, nil)
	if !ok {
		t.Fatal("GetLayout(0, -1) returned ok=false")
	}
	if rev != 1 {
		t.Fatalf("expected revision 1, got %d", rev)
	}
	if len(layout.Children) != 12 {
		t.Fatalf("expected 12 root children, got %d", len(layout.Children))
	}

	// Marshal and unmarshal full GetLayout response u(ia{sv}av) over wire format.
	raw, err := MarshalBody("u(ia{sv}av)", rev, layout)
	if err != nil {
		t.Fatalf("MarshalBody u(ia{sv}av): %v", err)
	}
	var outRev uint32
	var outLayout MenuItem
	if err := UnmarshalBody("u(ia{sv}av)", raw, &outRev, &outLayout); err != nil {
		t.Fatalf("UnmarshalBody u(ia{sv}av): %v", err)
	}
	if outRev != rev || outLayout.ID != 0 || len(outLayout.Children) != 12 {
		t.Fatalf("round-trip layout mismatch: rev=%d id=%d children=%d", outRev, outLayout.ID, len(outLayout.Children))
	}

	// Verify Permissions submenu (depth 1 on menuPermissions).
	_, permNode, ok := tr.GetLayout(menuPermissions, 1, nil)
	if !ok {
		t.Fatal("GetLayout(menuPermissions, 1) failed")
	}
	if len(permNode.Children) != 7 {
		t.Fatalf("expected 7 items in Permissions submenu, got %d", len(permNode.Children))
	}

	// Verify GetGroupProperties filtering.
	group := tr.GetGroupProperties([]int32{menuPauseToggle, menuModeStatus, menuPermExec}, []string{"label", "toggle-state"})
	if len(group) != 3 {
		t.Fatalf("expected 3 group items, got %d", len(group))
	}
	if group[0].Properties["label"].Value != "Pause Tether" {
		t.Fatalf("unexpected pause label: %v", group[0].Properties["label"].Value)
	}
	if group[1].Properties["label"].Value != "Mode: Full Control" {
		t.Fatalf("unexpected mode label: %v", group[1].Properties["label"].Value)
	}
	if group[2].Properties["toggle-state"].Value != int32(1) {
		t.Fatalf("expected Allow Exec checked (1), got %v", group[2].Properties["toggle-state"].Value)
	}
}

func TestSNIPropertiesAndStateUpdates(t *testing.T) {
	tr := NewTray(State{AllowExec: true}, Callbacks{})
	prov := &sniPropProvider{t: tr}

	props, err := prov.GetAllProperties(sniIface)
	if err != nil {
		t.Fatalf("GetAllProperties: %v", err)
	}
	if props["Id"].Value != "tether" {
		t.Fatalf("unexpected Id: %v", props["Id"].Value)
	}
	if props["Menu"].Value != menuPath {
		t.Fatalf("unexpected Menu path: %v", props["Menu"].Value)
	}
	pixmaps, ok := props["IconPixmap"].Value.([]IconPixmap)
	if !ok || len(pixmaps) != 1 || pixmaps[0].Width != 24 || pixmaps[0].Height != 24 || len(pixmaps[0].Data) != 24*24*4 {
		t.Fatalf("invalid IconPixmap: %+v", props["IconPixmap"].Value)
	}

	// Marshal all SNI properties as a{sv} to ensure full wire compatibility.
	raw, err := MarshalBody("a{sv}", props)
	if err != nil {
		t.Fatalf("MarshalBody SNI properties: %v", err)
	}
	var decoded map[string]Variant
	if err := UnmarshalBody("a{sv}", raw, &decoded); err != nil {
		t.Fatalf("UnmarshalBody SNI properties: %v", err)
	}
	if decoded["Title"].Value != "Tether" {
		t.Fatalf("unexpected decoded Title: %v", decoded["Title"].Value)
	}

	// Switch to Paused and verify icon + menu update.
	tr.UpdateState(State{Paused: true, ReadOnly: true})
	rev, _, _ := tr.GetLayout(0, 0, nil)
	if rev != 2 {
		t.Fatalf("expected revision 2 after UpdateState, got %d", rev)
	}
	pausedProps, _ := tr.itemProps(menuPauseToggle, []string{"label"})
	if pausedProps["label"].Value != "Resume Tether" {
		t.Fatalf("expected Resume Tether, got %v", pausedProps["label"].Value)
	}
	modeProps, _ := tr.itemProps(menuModeStatus, []string{"label"})
	if modeProps["label"].Value != "Paused" {
		t.Fatalf("expected Paused mode label, got %v", modeProps["label"].Value)
	}
}

func TestWireMalformedSignaturesAndTypeMismatchNoPanic(t *testing.T) {
	// 1. Type mismatch in UnmarshalBody must return error instead of reflect panic.
	body, err := MarshalBody("s", "not-an-int")
	if err != nil {
		t.Fatalf("MarshalBody: %v", err)
	}
	var dstInt int32
	if err := UnmarshalBody("s", body, &dstInt); err == nil {
		t.Fatal("expected error for string->int32 mismatch")
	}

	// 2. Malformed/empty variant signature on wire must return error without panic.
	badVariant := []byte{0, 0} // sig len 0, trailing NUL
	var v Variant
	if err := UnmarshalBody("v", badVariant, &v); err == nil {
		t.Fatal("expected error for empty variant signature")
	}

	truncArrayVariant := []byte{1, 'a', 0} // sig "a"
	if err := UnmarshalBody("v", truncArrayVariant, &v); err == nil {
		t.Fatal("expected error for truncated array variant signature")
	}

	// 3. Oversized fieldsLen in ReadMessage must return error instead of uint32 overflow panic.
	hdr := []byte{
		'l', 1, 0, 1, // endian, type, flags, version
		0, 0, 0, 0, // bodyLen = 0
		1, 0, 0, 0, // serial = 1
		0xff, 0xff, 0xff, 0xff, // fieldsLen = 0xffffffff
	}
	if _, err := ReadMessage(bytes.NewReader(hdr)); err == nil {
		t.Fatal("expected error for oversized dbus header fieldsLen")
	}
}

func TestWireEdgeCasesAndDepthBounds(t *testing.T) {
	// 1. Reject invalid signatures: empty struct, bare dict, container dict key.
	for _, badSig := range []string{"()", "{sv}", "a{(ii)s}"} {
		if _, err := splitSignature(badSig); err == nil {
			t.Fatalf("expected splitSignature(%q) to fail", badSig)
		}
	}

	// 2. Reject embedded NUL in strings and invalid ObjectPaths on marshal.
	if _, err := MarshalBody("s", "bad\x00str"); err == nil {
		t.Fatal("expected error marshaling string with NUL byte")
	}
	for _, badPath := range []ObjectPath{"", "relative/path", "/trailing/", "/double//slash", "/bad-char"} {
		if _, err := MarshalBody("o", badPath); err == nil {
			t.Fatalf("expected error marshaling invalid ObjectPath %q", badPath)
		}
	}

	// 3. Reject missing NUL terminator on unmarshal.
	noNulStr := []byte{2, 0, 0, 0, 'h', 'i', 'X'}
	var s string
	if err := UnmarshalBody("s", noNulStr, &s); err == nil {
		t.Fatal("expected error when string lacks NUL terminator")
	}

	// 4. Deeply nested variants exceeding maxWireDepth must return an error without stack overflow.
	var deep []byte
	for i := 0; i < maxWireDepth+8; i++ {
		deep = append(deep, 1, 'v', 0)
	}
	deep = append(deep, 1, 'y', 0, 0x2a)
	var v Variant
	if err := UnmarshalBody("v", deep, &v); err == nil {
		t.Fatal("expected error for variant nested beyond maxWireDepth")
	}

	// 5. Named byte slice type must unmarshal cleanly without reflect.Value.SetBytes panic.
	type customByte byte
	rawBytes, err := MarshalBody("ay", []byte{1, 2, 3, 4})
	if err != nil {
		t.Fatalf("MarshalBody ay: %v", err)
	}
	var customSlice []customByte
	if err := UnmarshalBody("ay", rawBytes, &customSlice); err != nil {
		t.Fatalf("UnmarshalBody into []customByte: %v", err)
	}
	if len(customSlice) != 4 || customSlice[3] != 4 {
		t.Fatalf("unexpected customSlice: %v", customSlice)
	}

	// 6. Variant containing non-string-keyed dict a{is} decodes cleanly via readAny.
	intDict := map[int32]string{1: "one", 2: "two"}
	vraw, err := MarshalBody("v", Variant{Sig: "a{is}", Value: intDict})
	if err != nil {
		t.Fatalf("MarshalBody Variant a{is}: %v", err)
	}
	var gotVar Variant
	if err := UnmarshalBody("v", vraw, &gotVar); err != nil {
		t.Fatalf("UnmarshalBody Variant a{is}: %v", err)
	}
	gotMap, ok := gotVar.Value.(map[any]any)
	if !ok || gotMap[int32(1)] != "one" || gotMap[int32(2)] != "two" {
		t.Fatalf("unexpected decoded generic dict: %#v", gotVar.Value)
	}
}

func TestDBusConnAndSNIEndToEndWithMockBus(t *testing.T) {
	clientSide, busSide := net.Pipe()
	t.Cleanup(func() {
		_ = clientSide.Close()
		_ = busSide.Close()
	})

	var (
		watcherOnline atomic.Bool
		regCount      atomic.Int32
		signalsMu     sync.Mutex
		signals       []*DBusMessage
		replyWaiters  = make(map[uint32]chan *DBusMessage)
		busWriteMu    sync.Mutex
		busSerial     atomic.Uint32
	)
	busSerial.Store(100)

	sendFromBus := func(m *DBusMessage) {
		m.Serial = busSerial.Add(1)
		raw, err := EncodeMessage(m)
		if err != nil {
			return
		}
		busWriteMu.Lock()
		_, _ = busSide.Write(raw)
		busWriteMu.Unlock()
	}

	callClient := func(path ObjectPath, iface, member, sig string, args ...any) *DBusMessage {
		t.Helper()
		body, err := MarshalBody(sig, args...)
		if err != nil {
			t.Fatalf("MarshalBody %s.%s: %v", iface, member, err)
		}
		replyCh := make(chan *DBusMessage, 1)
		reqSerial := busSerial.Add(1)

		signalsMu.Lock()
		waiters := replyWaiters
		waiters[reqSerial] = replyCh
		signalsMu.Unlock()

		raw, err := EncodeMessage(&DBusMessage{
			Type:        MsgMethodCall,
			Serial:      reqSerial,
			Path:        path,
			Interface:   iface,
			Member:      member,
			Sender:      ":1.99",
			Destination: ":1.1",
			Signature:   sig,
			Body:        body,
		})
		if err != nil {
			t.Fatalf("EncodeMessage: %v", err)
		}
		busWriteMu.Lock()
		_, err = busSide.Write(raw)
		busWriteMu.Unlock()
		if err != nil {
			t.Fatalf("busSide.Write: %v", err)
		}

		select {
		case rep := <-replyCh:
			return rep
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting for client reply to %s.%s", iface, member)
			return nil
		}
	}

	// Mock session bus goroutine: SASL EXTERNAL + Hello/RequestName/AddMatch/Watcher.
	go func() {
		br := bufio.NewReader(busSide)
		// Read NUL + AUTH EXTERNAL
		_, _ = br.ReadByte()
		_, _ = br.ReadString('\n')
		_, _ = busSide.Write([]byte("OK 0123456789abcdef0123456789abcdef\r\n"))
		// Read BEGIN
		_, _ = br.ReadString('\n')

		for {
			msg, err := ReadMessage(br)
			if err != nil {
				return
			}
			switch msg.Type {
			case MsgMethodCall:
				switch {
				case msg.Destination == "org.freedesktop.DBus" && msg.Member == "Hello":
					b, _ := MarshalBody("s", ":1.1")
					sendFromBus(&DBusMessage{Type: MsgMethodReturn, ReplySerial: msg.Serial, Destination: ":1.1", Signature: "s", Body: b})
				case msg.Destination == "org.freedesktop.DBus" && msg.Member == "RequestName":
					b, _ := MarshalBody("u", uint32(1))
					sendFromBus(&DBusMessage{Type: MsgMethodReturn, ReplySerial: msg.Serial, Destination: ":1.1", Signature: "u", Body: b})
				case msg.Destination == "org.freedesktop.DBus" && msg.Member == "AddMatch":
					sendFromBus(&DBusMessage{Type: MsgMethodReturn, ReplySerial: msg.Serial, Destination: ":1.1"})
				case msg.Destination == watcherDest && msg.Member == "RegisterStatusNotifierItem":
					if !watcherOnline.Load() {
						b, _ := MarshalBody("s", "watcher not running yet")
						sendFromBus(&DBusMessage{
							Type:        MsgError,
							ErrorName:   "org.freedesktop.DBus.Error.ServiceUnknown",
							ReplySerial: msg.Serial,
							Destination: ":1.1",
							Signature:   "s",
							Body:        b,
						})
					} else {
						regCount.Add(1)
						sendFromBus(&DBusMessage{Type: MsgMethodReturn, ReplySerial: msg.Serial, Destination: ":1.1"})
					}
				}
			case MsgMethodReturn, MsgError:
				signalsMu.Lock()
				ch, ok := replyWaiters[msg.ReplySerial]
				if ok {
					delete(replyWaiters, msg.ReplySerial)
				}
				signalsMu.Unlock()
				if ok {
					ch <- msg
				}
			case MsgSignal:
				signalsMu.Lock()
				signals = append(signals, msg)
				signalsMu.Unlock()
			}
		}
	}()

	conn, err := DialConn(clientSide)
	if err != nil {
		t.Fatalf("DialConn: %v", err)
	}
	defer conn.Close()

	// Register a panicking test object to verify panic recovery on D-Bus method calls.
	conn.RegisterObject("/PanicTest", func(msg *DBusMessage) (string, []any, error) {
		panic("boom")
	})

	var pauseToggled atomic.Int32
	var toggledPerm atomic.Value
	tr := NewTray(State{AllowExec: true, AllowScreen: true}, Callbacks{
		OnTogglePause:      func() { pauseToggled.Add(1) },
		OnTogglePermission: func(p string) { toggledPerm.Store(p) },
	})

	// Watcher is initially offline; StartWithConn must still succeed gracefully.
	if err := tr.StartWithConn(conn); err != nil {
		t.Fatalf("StartWithConn without watcher: %v", err)
	}
	if regCount.Load() != 0 {
		t.Fatalf("expected 0 registrations while watcher offline, got %d", regCount.Load())
	}

	// Bring watcher online and emit NameOwnerChanged -> Tray must auto-register!
	watcherOnline.Store(true)
	nocBody, _ := MarshalBody("sss", watcherDest, "", ":1.55")
	sendFromBus(&DBusMessage{
		Type:      MsgSignal,
		Path:      "/org/freedesktop/DBus",
		Interface: "org.freedesktop.DBus",
		Member:    "NameOwnerChanged",
		Sender:    "org.freedesktop.DBus",
		Signature: "sss",
		Body:      nocBody,
	})
	deadline := time.Now().Add(2 * time.Second)
	for regCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if regCount.Load() != 1 {
		t.Fatalf("expected auto-registration on NameOwnerChanged, got %d", regCount.Load())
	}

	// 1. Introspect "/" lists child object nodes ("MenuBar" and "StatusNotifierItem").
	introRep := callClient("/", "org.freedesktop.DBus.Introspectable", "Introspect", "")
	var rootXML string
	if err := UnmarshalBody(introRep.Signature, introRep.Body, &rootXML); err != nil {
		t.Fatalf("Unmarshal Introspect(/): %v", err)
	}
	if !strings.Contains(rootXML, `<node name="StatusNotifierItem"/>`) || !strings.Contains(rootXML, `<node name="MenuBar"/>`) {
		t.Fatalf("root Introspect missing child nodes: %s", rootXML)
	}

	// 2. Properties.GetAll("") with empty interface name works per D-Bus spec.
	allRep := callClient(sniPath, "org.freedesktop.DBus.Properties", "GetAll", "s", "")
	if allRep.Type == MsgError {
		t.Fatalf("Properties.GetAll('') failed: %v", decodeDBusError(allRep))
	}
	var sniProps map[string]Variant
	if err := UnmarshalBody(allRep.Signature, allRep.Body, &sniProps); err != nil {
		t.Fatalf("Unmarshal GetAll(''): %v", err)
	}
	if _, ok := sniProps["IconThemePath"]; !ok {
		t.Fatal("expected IconThemePath in SNI properties")
	}

	// 3. Panicking object handler returns Error.Failed without crashing daemon.
	panicRep := callClient("/PanicTest", "org.example.Test", "Explode", "")
	if panicRep.Type != MsgError || panicRep.ErrorName != "org.freedesktop.DBus.Error.Failed" {
		t.Fatalf("expected Error.Failed from panicking handler, got %+v", panicRep)
	}

	// 4. Signal deduplication + ItemsPropertiesUpdated with escaped underscores.
	signalsMu.Lock()
	signals = nil
	signalsMu.Unlock()

	// Identical state emits nothing.
	tr.UpdateState(State{AllowExec: true, AllowScreen: true})
	signalsMu.Lock()
	if len(signals) != 0 {
		t.Fatalf("expected 0 signals for unchanged state, got %d", len(signals))
	}
	signalsMu.Unlock()

	// Updating only LastTool emits ItemsPropertiesUpdated (not LayoutUpdated) with "__" mnemonic escape.
	now := time.Now()
	tr.UpdateState(State{
		AllowExec:      true,
		AllowScreen:    true,
		LastTool:       "hypr_clients",
		LastActionTime: now,
	})
	signalsMu.Lock()
	gotSignals := append([]*DBusMessage(nil), signals...)
	signalsMu.Unlock()

	var sawItemsUpdated bool
	for _, sig := range gotSignals {
		if sig.Member == "LayoutUpdated" {
			t.Fatal("did not expect full LayoutUpdated when only LastTool changed")
		}
		if sig.Member == "ItemsPropertiesUpdated" {
			sawItemsUpdated = true
			var updated []MenuItemProps
			var removed []menuItemRemoved
			if err := UnmarshalBody(sig.Signature, sig.Body, &updated, &removed); err != nil {
				t.Fatalf("Unmarshal ItemsPropertiesUpdated: %v", err)
			}
			if len(updated) != 1 || updated[0].Properties["label"].Value != "Last: hypr__clients (just now)" {
				t.Fatalf("unexpected ItemsPropertiesUpdated payload: %+v", updated)
			}
		}
	}
	if !sawItemsUpdated {
		t.Fatal("expected ItemsPropertiesUpdated signal")
	}

	// 5. Event validation and callbacks.
	badEv := callClient(menuPath, menuIface, "Event", "isvu", int32(9999), "clicked", Variant{"s", ""}, uint32(0))
	if badEv.Type != MsgError {
		t.Fatal("expected error for unknown menu ID in Event")
	}
	okEv := callClient(menuPath, menuIface, "Event", "isvu", menuPermScreen, "clicked", Variant{"s", ""}, uint32(0))
	if okEv.Type == MsgError {
		t.Fatalf("Event(menuPermScreen) failed: %v", decodeDBusError(okEv))
	}
	actRep := callClient(sniPath, sniIface, "Activate", "ii", int32(0), int32(0))
	if actRep.Type == MsgError {
		t.Fatalf("SNI Activate failed: %v", decodeDBusError(actRep))
	}
	deadline = time.Now().Add(time.Second)
	for (pauseToggled.Load() == 0 || toggledPerm.Load() != "screen") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if pauseToggled.Load() != 1 || toggledPerm.Load() != "screen" {
		t.Fatalf("callbacks not fired: pause=%d perm=%v", pauseToggled.Load(), toggledPerm.Load())
	}
}
