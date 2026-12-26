package native

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
)

func findRead(t *testing.T, reads []RegisterRead, key RegisterSelector) RegisterRead {
	t.Helper()
	for _, read := range reads {
		if read.Selector == key {
			return read
		}
	}
	t.Fatalf("missing read %+v", key)
	return RegisterRead{}
}

func TestVaillantRegisterSweep(t *testing.T) {
	instances := map[RegisterGroup][]byte{
		{0x02, 0x02}: {2},
		{0x02, 0x03}: {3},
		{0x02, 0x09}: {4},
		{0x06, 0x09}: {6},
	}
	covered := RegisterSelector{0xb5, 0x24, 0x02, 0x01, 0, 4}
	scheduled := map[RegisterSelector]bool{covered: true}
	reads := RegisterSweep(nativepoints.DeviceClassController, "controller-700", instances, scheduled)
	for _, read := range reads {
		key := read.Selector
		if key == covered || (key.Opcode == 2 && key.Group == 2 && key.Instance != 2) ||
			(key.Opcode == 2 && key.Group == 3 && key.Instance != 3) {
			t.Errorf("unexpected read %+v", key)
		}
		if frame := read.Request(0x31, 0x15); frame.Data[1] != 0 {
			t.Errorf("expected read operation, got %x", frame.Data)
		}
	}
	for _, reg := range []uint16{0x0016, 0x0042, 0x0043, 0x00a4} {
		key := RegisterSelector{0xb5, 0x24, 0x02, 0, 4, reg}
		read := findRead(t, reads, key)
		frame := read.Request(0x31, 0x15)
		if frame.Source != 0x31 || frame.Target != 0x15 || frame.Primary != 0xb5 || frame.Secondary != 0x24 ||
			!bytes.Equal(frame.Data, []byte{0x02, 0x00, 0x00, 0x04, byte(reg), 0x00}) {
			t.Errorf("VRC700 request = %+v", frame)
		}
		if entry := read.Retain(nil, time.Time{}); entry.Selector != key {
			t.Errorf("retained VRC700 selector = %+v", entry.Selector)
		}
	}
	reads720 := RegisterSweep(nativepoints.DeviceClassController, "controller-720", instances, scheduled)
	local := findRead(t, reads720, RegisterSelector{0xb5, 0x24, 2, 9, 4, 2})
	remote := findRead(t, reads720, RegisterSelector{0xb5, 0x24, 6, 9, 6, 2})
	if !bytes.Equal(local.Request(0x31, 0x15).Data, []byte{2, 0, 9, 4, 2, 0}) ||
		!bytes.Equal(remote.Request(0x31, 0x15).Data, []byte{6, 0, 9, 6, 2, 0}) {
		t.Fatal("local ventilation and remote device requests lost their opcode or instance")
	}
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	temperature := findRead(t, reads, RegisterSelector{0xb5, 0x24, 2, 1, 0, 5})
	payload := []byte{0, 0, 0x48, 0x42}
	good := temperature.Retain(payload, now)
	payload[0] = 0xff
	short := temperature.Retain([]byte{0x42}, now)
	if good.Selector != temperature.Selector || good.ReceivedAt != now || good.Age(now.Add(time.Second)) != time.Second ||
		!bytes.Equal(good.Raw, []byte{0, 0, 0x48, 0x42}) || good.Native == nil ||
		good.Native.Native != "50" || good.Native.NativeUnit != "°C" ||
		good.SI == nil || good.SI.SI != "323.15" || good.SI.SIUnit != "K" {
		t.Fatalf("retained temperature = %+v", good)
	}
	if short.Native != nil || short.SI != nil || short.DecodeError == nil ||
		!hasDecodeFailure(short.DecodeError, nativepoints.DecodeShortReply) || !bytes.Equal(short.Raw, []byte{0x42}) {
		t.Fatalf("retained short reply = %+v", short)
	}
	group, instance := byte(1), byte(0)
	other := good
	other.Selector.Instance++
	wrongName := good
	wrongName.Name = "another_register"
	wrongGroup := good
	wrongGroup.Selector.Group++
	entries := []RetainedRegister{remote.Retain(nil, now), local.Retain(nil, now), wrongName, other, wrongGroup, good}
	selected := SelectRetainedRegisters(entries, &group, &instance, "dhw_temperature")
	if len(selected) != 1 || selected[0].Selector != good.Selector {
		t.Fatalf("selected = %+v", selected)
	}
	ordered := SelectRetainedRegisters(entries, nil, nil, "")
	wantOrder := []RetainedRegister{wrongName, good, other, wrongGroup, local.Retain(nil, now), remote.Retain(nil, now)}
	for i, want := range wantOrder {
		if ordered[i].Selector != want.Selector || ordered[i].Name != want.Name {
			t.Fatalf("entry %d = %+v; want %+v", i, ordered[i], want)
		}
	}

	boiler := RegisterSweep(nativepoints.DeviceClassBoiler, "", nil, nil)
	flow := findRead(t, boiler, RegisterSelector{0xb5, 0x09, 0x0d, 0, 0, 0x1800})
	if payload := flow.Request(0x31, 0x08).Data; !bytes.Equal(payload, []byte{0x0d, 0x18, 0}) {
		t.Fatalf("B509 read payload = %x", payload)
	}
}

func TestVaillantControllerWidthCandidates(t *testing.T) {
	for _, family := range []string{"controller-700", "controller-720"} {
		t.Run(family, func(t *testing.T) {
			reads := RegisterSweep(nativepoints.DeviceClassController, family, map[RegisterGroup][]byte{{2, 3}: {1}}, nil)
			zone := findRead(t, reads, RegisterSelector{0xb5, 0x24, 2, 3, 1, 0x001b})
			if zone.point.Codec != nativepoints.CodecUint16LE {
				t.Fatalf("catalogue codec = %s", zone.point.Codec)
			}
			for _, tc := range []struct {
				code        byte
				want, label string
			}{{2, "2", ""}, {7, "7", "Holiday"}, {9, "9", ""}} {
				for _, raw := range [][]byte{{tc.code}, {tc.code, 0}} {
					got := zone.Retain(raw, time.Time{})
					if got.Native == nil || got.Native.ValueClass != nativepoints.ValueEnumeration ||
						got.Native.Native != tc.want || got.Native.Label != tc.label || got.DecodeError != nil ||
						got.Candidate == nil || got.Candidate.Width != 1 || got.Candidate.Level != "Unknown" ||
						!bytes.Equal(got.Raw, raw) || got.SI != nil {
						t.Fatalf("width candidate %x = %+v", raw, got)
					}
				}
			}
			keys := []RegisterSelector{{0xb5, 0x24, 2, 0, 0, 0x000a}, {0xb5, 0x24, 2, 3, 1, 0x0011}}
			if family == "controller-720" {
				keys = append(keys, RegisterSelector{0xb5, 0x24, 2, 3, 1, 0x0027}, RegisterSelector{0xb5, 0x24, 2, 3, 1, 0x002c})
			}
			for _, key := range keys {
				read := findRead(t, reads, key)
				if read.point.Codec != nativepoints.CodecUint16LE {
					t.Errorf("boolean codec of %+v = %s", key, read.point.Codec)
				}
				for _, raw := range [][]byte{{0}, {1}, {2}, {0, 0}, {1, 0}, {2, 0}} {
					got := read.Retain(raw, time.Time{})
					if raw[0] > 1 {
						if got.Native != nil || got.DecodeError == nil || !hasDecodeFailure(got.DecodeError, nativepoints.DecodeOutOfRange) {
							t.Errorf("%+v boolean %x = %+v", key, raw, got)
						}
						continue
					}
					want := []string{"false", "true"}[raw[0]]
					if got.Native == nil || got.Native.ValueClass != nativepoints.ValueBoolean || got.Native.Native != want ||
						got.Candidate == nil || got.Candidate.Width != 1 || got.Candidate.Level != "Unknown" ||
						!bytes.Equal(got.Raw, raw) || got.SI != nil {
						t.Errorf("%+v boolean %x = %+v", key, raw, got)
					}
				}
			}
		})
	}
}

func TestRegisterSweepUsesFullScheduledSelector(t *testing.T) {
	key := RegisterSelector{0xb5, 0x24, 0x02, 0x03, 3, 0x001b}
	instances := map[RegisterGroup][]byte{{0x02, 0x03}: {3}}
	for _, test := range []struct {
		name string
		vary func(*RegisterSelector)
	}{
		{"primary", func(key *RegisterSelector) { key.Primary++ }},
		{"secondary", func(key *RegisterSelector) { key.Secondary++ }},
		{"opcode", func(key *RegisterSelector) { key.Opcode = 0x06 }},
		{"group", func(key *RegisterSelector) { key.Group-- }},
		{"instance", func(key *RegisterSelector) { key.Instance++ }},
		{"register", func(key *RegisterSelector) { key.Register++ }},
	} {
		t.Run(test.name, func(t *testing.T) {
			other := key
			test.vary(&other)
			reads := RegisterSweep(nativepoints.DeviceClassController, "controller-720", instances, map[RegisterSelector]bool{other: true})
			findRead(t, reads, key)
		})
	}
	reads := RegisterSweep(nativepoints.DeviceClassController, "controller-720", instances, map[RegisterSelector]bool{key: true})
	for _, read := range reads {
		if read.Selector == key {
			t.Fatalf("scheduled selector was issued again: %+v", read.Selector)
		}
	}
}

func TestRegisterSweepDistinguishesHeatPumpInterfaceTypes(t *testing.T) {
	reads := RegisterSweep(nativepoints.DeviceClassHeatPumpInterfaceUnit, "", nil, nil)
	for _, tt := range []struct {
		reg  uint16
		name string
	}{
		{0xc509, "building_pump_output_level"},
		{0xc50b, "building_pump_start_count"},
	} {
		key := RegisterSelector{0xb5, 0x09, 0x54, 0x02, 0, tt.reg}
		read := findRead(t, reads, key)
		frame := read.Request(0x31, 0x08)
		if read.Name != tt.name || !bytes.Equal(frame.Data, []byte{0x54, 0x02, 0x00, 0xc5, byte(tt.reg)}) {
			t.Fatalf("interface read %+v sent %x", read.Selector, frame.Data)
		}
	}
}

func TestRegisterSweepRetainsUnnamedAndUnknownFamilyReplies(t *testing.T) {
	for _, tt := range []struct {
		family string
		reg    uint16
		name   string
	}{
		{"controller-720", 0x0075, ""},
		{"", 0x0002, "continuous_heating_outdoor_temperature_limit"},
	} {
		reads := RegisterSweep(nativepoints.DeviceClassController, tt.family, nil, nil)
		read := findRead(t, reads, RegisterSelector{0xb5, 0x24, 2, 0, 0, tt.reg})
		raw := []byte{0, 0, 0x48, 0x42}
		got := read.Retain(raw, time.Time{})
		if got.Name != tt.name || got.Level != "Unknown" || !bytes.Equal(raw, got.Raw) ||
			got.Native != nil || got.SI != nil || got.DecodeError != nil {
			t.Fatalf("retained raw reply = %+v", got)
		}
	}
}

func hasDecodeFailure(err error, failure nativepoints.DecodeFailure) bool {
	var decoded *nativepoints.DecodeError
	return errors.As(err, &decoded) && decoded.Failure == failure
}

func TestRegisterReadRetainsUnexpectedDecodeError(t *testing.T) {
	read := findRead(t, RegisterSweep(nativepoints.DeviceClassController, "controller-700", nil, nil),
		RegisterSelector{0xb5, 0x24, 2, 1, 0, 5})
	cause := errors.New("decoder failed")
	now := time.Unix(123, 0)
	got := read.retain([]byte{0x42}, now, func(nativepoints.Point, []byte) (nativepoints.NativeValue, error) {
		return nativepoints.NativeValue{}, cause
	})
	if !errors.Is(got.DecodeError, cause) || got.Native != nil || got.SI != nil ||
		got.ReceivedAt != now || !bytes.Equal(got.Raw, []byte{0x42}) {
		t.Fatalf("retained reply = %+v", got)
	}
}

func TestRegisterSweepSkipsMalformedSelectors(t *testing.T) {
	for _, malformed := range []string{"GG HH", "18", "180000", "1800 Z"} {
		t.Run(malformed, func(t *testing.T) {
			table := []registerRow{
				{point: nativepoints.Point{DeviceClass: nativepoints.DeviceClassBoiler, Primary: 0xb5, Secondary: 9,
					Locations: []nativepoints.Location{{Opcode: 0x0d, Selector: malformed, InstanceRule: nativepoints.InstanceSingle}}}},
				{point: nativepoints.Point{DeviceClass: nativepoints.DeviceClassBoiler, Primary: 0xb5, Secondary: 9,
					Locations: []nativepoints.Location{{Opcode: 0x0d, Selector: "18 00", InstanceRule: nativepoints.InstanceSingle}}}},
			}
			reads := registerSweep([][]registerRow{table}, nativepoints.DeviceClassBoiler, "", nil, nil)
			if len(reads) != 1 || reads[0].Selector.Register != 0x1800 {
				t.Fatalf("reads = %+v", reads)
			}
		})
	}
}

func TestVaillantRegisterSweepSkipsAbsentZonesAndCircuits(t *testing.T) {
	for _, family := range []string{"controller-700", "controller-720"} {
		t.Run(family, func(t *testing.T) {
			reads := RegisterSweep(nativepoints.DeviceClassController, family, nil, nil)
			findRead(t, reads, RegisterSelector{0xb5, 0x24, 2, 1, 0, 5})
			for _, read := range reads {
				key := read.Selector
				if key.Opcode == 2 && (key.Group == 2 || key.Group == 3 || key.Group == 9) {
					t.Errorf("read for absent instance: %+v", key)
				}
				if family == "controller-700" && key.Opcode == 2 && key.Group == 0 {
					switch key.Register {
					case 0x16, 0x42, 0x43, 0xa4:
						t.Errorf("ventilation read for absent instance: %+v", key)
					}
				}
			}
		})
	}
}

// Identity fields of the circuit status selector, and the production mutation
// each case catches: command, opcode, group and register decode a neighbouring
// value with the raw unit; a fixed instance drops the unit of another circuit.
func TestRegisterSweepCircuitStatusIsRaw(t *testing.T) {
	var status RegisterRead
	for _, family := range []string{"controller-700", "controller-720"} {
		instances := map[RegisterGroup][]byte{{Opcode: 2, Group: 2}: {3}}
		reads := RegisterSweep(nativepoints.DeviceClassController, family, instances, nil)
		index := slices.IndexFunc(reads, func(read RegisterRead) bool {
			return read.Selector == (RegisterSelector{Primary: 0xb5, Secondary: 0x24, Opcode: 2, Group: 2, Instance: 3, Register: 0x0020})
		})
		if index < 0 {
			t.Fatalf("%s does not read the circuit status", family)
		}
		status = reads[index]
		for raw, native := range map[byte]string{0: "0", 1: "1", 10: "10", 100: "100", 200: "200", 255: "255"} {
			entry := status.Retain([]byte{raw}, time.Unix(1, 0))
			if entry.DecodeError != nil || entry.SI != nil || entry.Native == nil ||
				entry.Native.Native != native || entry.Native.NativeUnit != "raw" {
				t.Fatalf("%s status %d: %+v", family, raw, entry)
			}
		}
		for _, payload := range [][]byte{{}, {0, 0}, {0, 0, 0x28, 0x42}} {
			entry := status.Retain(payload, time.Unix(1, 0))
			if entry.DecodeError == nil || entry.Native != nil || entry.SI != nil {
				t.Fatalf("%s status %x: %+v", family, payload, entry)
			}
		}
		for _, member := range RetainedPointMembers(nativepoints.DeviceClassController, family, "scope") {
			if member.Read.Selector.Group == 2 && member.Read.Selector.Register == 0x0020 && member.Read.Selector.Opcode == 2 {
				t.Fatalf("%s circuit status is a point member: %+v", family, member.Spec)
			}
		}
	}
	other := status.Selector
	other.Instance = 9
	if _, ok := circuitRawStatus(other, []byte{1}); !ok {
		t.Fatal("another circuit instance has no raw status")
	}
	for name, mutate := range map[string]func(*RegisterSelector){
		"secondary": func(key *RegisterSelector) { key.Secondary = 0x09 },
		"opcode":    func(key *RegisterSelector) { key.Opcode = 6 },
		"group":     func(key *RegisterSelector) { key.Group = 3 },
		"register":  func(key *RegisterSelector) { key.Register = 0x001d },
	} {
		key := status.Selector
		mutate(&key)
		if value, ok := circuitRawStatus(key, []byte{1}); ok {
			t.Fatalf("another %s has a raw status: %+v", name, value)
		}
	}
}
