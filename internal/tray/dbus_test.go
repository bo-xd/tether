package tray

import (
	"bytes"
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
