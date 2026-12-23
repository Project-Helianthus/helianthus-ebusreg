package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// The synthetic device that no profile matches.
var recordStranger = registry.DeviceInfo{
	Address: 0x26, Manufacturer: "0x99", DeviceID: "ZQ99", SerialNumber: "SYNTHSERIAL0123456789",
	MacAddress: "02:00:00:00:00:01", SoftwareVersion: "0102", HardwareVersion: "7603",
}

// newRecordFixture starts an admitted instance whose registry holds the given devices and whose bus
// answers with the given replies, keyed like the Explorer recording, and no other request.
func newRecordFixture(t *testing.T, replies map[string]string, devices ...registry.DeviceInfo) (*explorerFixture, *registry.DeviceRegistry) {
	t.Helper()
	gate := &explorerGate{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	known := registry.NewDeviceRegistry(vaillant.Default())
	for _, info := range devices {
		known.Register(info)
	}
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		wire := &retainedCallsWire{reply: func(frame protocol.Frame) []byte {
			request := fmt.Sprintf("%02x %02x %x", frame.Target, frame.Secondary, frame.Data)
			text, answered := replies[request]
			gate.pass(request)
			if !answered {
				return nil
			}
			reply, err := hex.DecodeString(text)
			if err != nil {
				t.Error(err)
			}
			return reply
		}}
		bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
		bus.Run(ctx)
		return owner.Substrate{Bus: bus, Transport: wire, Registry: known}, nil
	})
	f := &explorerFixture{methodFixture: &methodFixture{tree: newOwnedCaptureTree(t)}, factory: factory, gate: gate}
	if err := f.tree.Registry.Reserve(semdriver.Namespace{Owner: Kind, Key: "ebusreg"}, []semdriver.InstanceKey{explorerTestKey}); err != nil {
		t.Fatal(err)
	}
	f.built = constructRetainedCalls(t, factory, explorerTestKey, 0x31)
	awaitFactoryAdmission(t, f.built)
	bound, err := f.tree.Registry.Bind("ebusreg", f.built.key, 1)
	if err != nil {
		t.Fatal(err)
	}
	f.registry = &methodRegistry{InstanceRegistry: bound, methods: map[string]semdriver.NativeMethod{}}
	if err := f.built.Start(context.Background(), lentBusTreeSession{registry: f.registry}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.built.Stop(context.Background()) })
	admitFactoryInstance(t, f.built, 0x31, 0x36)
	retainedCallsFrames(f.built)
	return f, known
}

func recordDocument(t *testing.T, f *explorerFixture, arguments string) (string, deviceRecord) {
	t.Helper()
	data, err := f.registry.methods["record_device"](context.Background(), []byte(arguments))
	if err != nil {
		t.Fatalf("record_device %s: %v", arguments, err)
	}
	var record deviceRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	return string(data), record
}

type recordedBundles struct {
	Replies  map[string]string `json:"replies"`
	Redacted map[string]any    `json:"redacted"`
	Personal map[string]any    `json:"personal"`
}

func loadRecordedBundles(t *testing.T) recordedBundles {
	t.Helper()
	data, err := os.ReadFile("testdata/device_record_recorded.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded recordedBundles
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatal(err)
	}
	if len(recorded.Replies) == 0 || recorded.Redacted == nil || recorded.Personal == nil {
		t.Fatal("the recording is incomplete")
	}
	return recorded
}

// withoutRecordTimes drops the times and keeps of an error text only that there is one: the two buses word it
// differently.
func withoutRecordTimes(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for name, member := range typed {
			switch {
			case name == "timestamp":
			case name == "error" && member != "":
				out[name] = "failed"
			default:
				out[name] = withoutRecordTimes(member)
			}
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, member := range typed {
			out[i] = withoutRecordTimes(member)
		}
		return out
	}
	return value
}

// The recording is the bundle that the gateway's dump command wrote for the same device and replies.
func TestDeviceRecordHoldsTheReadingsAndFramesOfTheGatewayBundle(t *testing.T) {
	recorded := loadRecordedBundles(t)
	for _, tc := range []struct {
		name, arguments string
		want            map[string]any
	}{
		{"redacted", `{"address":38,"include_frames":true}`, recorded.Redacted},
		{"personal", `{"address":38,"include_frames":true,"include_pii":true}`, recorded.Personal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newRecordFixture(t, recorded.Replies, recordStranger)
			before := time.Now()
			document, record := recordDocument(t, f, tc.arguments)
			var sent []any
			for _, frame := range retainedCallsFrames(f.built) {
				sent = append(sent, frame)
			}
			if !reflect.DeepEqual(sent, tc.want["sent"]) {
				t.Errorf("sent %v, the command sends %v", sent, tc.want["sent"])
			}
			got := decodeMethodJSON(t, document).(map[string]any)
			for _, part := range []string{"identification", "b509", "b524", "frames"} {
				if !reflect.DeepEqual(withoutRecordTimes(got[part]), withoutRecordTimes(tc.want[part])) {
					t.Errorf("%s =\n%v, the bundle has\n%v", part, got[part], tc.want[part])
				}
			}
			manifest, want := got["manifest"].(map[string]any), tc.want["manifest"].(map[string]any)
			for _, member := range []string{"schema_version", "captures", "unknown_reason"} {
				if !reflect.DeepEqual(manifest[member], want[member]) {
					t.Errorf("manifest %s = %v, the bundle has %v", member, manifest[member], want[member])
				}
			}
			privacy, wantPrivacy := manifest["privacy"].(map[string]any), want["privacy"].(map[string]any)
			for _, member := range []string{"include_pii", "redactions", "retention", "regulations"} {
				if !reflect.DeepEqual(privacy[member], wantPrivacy[member]) {
					t.Errorf("privacy %s = %v, the bundle has %v", member, privacy[member], wantPrivacy[member])
				}
			}
			device := manifest["device"].(map[string]any)
			for field, value := range map[string]string{
				"device_id_hash": recordStranger.DeviceID, "serial_number_hash": recordStranger.SerialNumber,
				"mac_address_hash": recordStranger.MacAddress,
			} {
				digest := sha256.Sum256([]byte(value))
				if tc.name == "redacted" && device[field] != hex.EncodeToString(digest[:]) {
					t.Errorf("%s = %v", field, device[field])
				}
				delete(device, field)
			}
			if !reflect.DeepEqual(device, want["device"]) {
				t.Errorf("manifest device = %v, the bundle has %v", device, want["device"])
			}
			created, err := time.Parse(time.RFC3339Nano, record.Manifest.CreatedAt)
			if err != nil || created.Before(before.UTC().Add(-time.Second)) || created.After(time.Now().Add(time.Second)) {
				t.Errorf("created_at = %q, %v", record.Manifest.CreatedAt, err)
			}
			if want := deviceRecordDriverVersion(debug.ReadBuildInfo()); record.Manifest.DriverVersion != want || want == "" {
				t.Errorf("driver_version = %q, want %q", record.Manifest.DriverVersion, want)
			}
		})
	}
}

func TestDeviceRecordFramesAreOnlyRecordedOnRequest(t *testing.T) {
	recorded := loadRecordedBundles(t)
	f, _ := newRecordFixture(t, recorded.Replies, recordStranger)
	document, record := recordDocument(t, f, `{"address":38}`)
	object := portalObject(t, decodeMethodJSON(t, document), "manifest", "identification", "b509", "b524")
	if record.Manifest.Captures.TrafficFrames != 0 || object["manifest"].(map[string]any)["privacy"].(map[string]any)["include_pii"] != false {
		t.Errorf("manifest = %+v", record.Manifest)
	}
}

// recordSecrets are the serial number and the owner texts of the scripted device, in the places a device
// can return them: the registry, register replies and the identification reply.
func recordSecrets() (replies map[string]string, secrets []string) {
	reply := func(data string) string { return hex.EncodeToString([]byte(data)) }
	serial := recordStranger.SerialNumber
	replies = map[string]string{
		// Manufacturer, device ID, versions and then text.
		"26 04 ":       "99" + reply("ZQ99 ") + "01027603" + reply("Ada Example"),
		"26 09 0d2800": reply(serial),
		"26 09 0d2820": "00" + reply(serial[:8]),
		"26 09 0d2840": "00" + reply(serial[8:16]) + "00",
		"26 09 0d2860": reply(recordStranger.MacAddress),
		"26 09 0d2880": reply("Example Street 7") + "0000",
		// A Latin-1 and a UTF-8 name, a telephone number and a short name, behind the reply header.
		"26 24 020000000000": "01000000" + reply("J\xf6rg"),
		"26 24 020000000100": "01000100" + reply("Zoë Öz"),
		"26 24 020000000200": "01000200" + reply("+40 000 000 000") + "00",
		"26 24 020000000300": "01000300" + reply("Bob"),
		"26 24 020000000400": "01000400" + reply("Живот"),
		"26 24 020000000500": "010005000000a841",
	}
	secrets = []string{
		serial, serial[:8], serial[8:16], recordStranger.MacAddress, recordStranger.DeviceID,
		"Ada Example", "Example Street 7", "J\xf6rg", "Zoë Öz", "+40 000 000 000", "Bob", "Живот",
	}
	return replies, secrets
}

func TestDeviceRecordHoldsNoPersonalValueByDefault(t *testing.T) {
	replies, secrets := recordSecrets()
	f, _ := newRecordFixture(t, replies, recordStranger)
	holds := func(document, secret string) bool {
		return strings.Contains(document, secret) || strings.Contains(document, hex.EncodeToString([]byte(secret)))
	}
	personal, _ := recordDocument(t, f, `{"address":38,"include_frames":true,"include_pii":true}`)
	for _, secret := range secrets {
		// A value of the registry is in the document as text, a value of a reply as hex.
		if !holds(personal, secret) {
			t.Errorf("the record with personal values lacks %q, so its absence would prove nothing", secret)
		}
	}
	for _, arguments := range []string{`{"address":38,"include_frames":true}`, `{"address":38,"include_pii":false}`, `{"address":38}`} {
		document, record := recordDocument(t, f, arguments)
		for _, secret := range secrets {
			if holds(document, secret) {
				t.Errorf("%s holds %q", arguments, secret)
			}
		}
		want := []string{"device_id", "serial_number", "mac_address", "reply_text"}
		if !slices.Equal(record.Manifest.Privacy.Redactions, want) || record.Manifest.Privacy.IncludePII {
			t.Errorf("%s privacy = %+v", arguments, record.Manifest.Privacy)
		}
		// No part of a text is left, not only the whole of it.
		for _, read := range record.B509.Requests[:5] {
			if strings.Trim(read.Response.Data, "0") != "" || !read.TextReplaced {
				t.Errorf("%s reply with a text = %+v", arguments, read)
			}
		}
		for _, read := range record.B524.Requests[:5] {
			if strings.Trim(read.Response.Data[8:], "0") != "" || !read.TextReplaced {
				t.Errorf("%s reply with a text = %+v", arguments, read)
			}
		}
		// The bytes around a text and the numbers stay, and a read says that its text was replaced.
		if got := record.B524.Requests[0]; got.Response.Data != "0100000000000000" || !got.TextReplaced {
			t.Errorf("reply with a name = %+v", got)
		}
		if got := record.B524.Requests[5]; got.Response.Data != "010005000000a841" || got.TextReplaced {
			t.Errorf("reply with a number = %+v", got)
		}
		if got := record.Identification.Response.Data; got != "99"+"0000000000"+"01027603"+strings.Repeat("00", 11) {
			t.Errorf("identification reply = %s", got)
		}
	}
}

// A device that the registry does not know still has its identification replaced.
func TestDeviceRecordNamesWhatItReplacedOfAnUnlistedDevice(t *testing.T) {
	f, _ := newRecordFixture(t, map[string]string{"26 04 ": "995a5139392001027603"})
	_, record := recordDocument(t, f, `{"address":38}`)
	if !slices.Equal(record.Manifest.Privacy.Redactions, []string{"device_id"}) || record.Manifest.UnknownReason != "" ||
		record.Manifest.Device != (deviceRecordDevice{Address: "0x26"}) {
		t.Errorf("manifest = %+v", record.Manifest)
	}
	for reply, want := range map[string]string{
		"995a5139":             "99000000",         // too short for a device ID: the text goes
		"995a51393920":         "990000000000",     // a device ID and no versions
		"995a513939200102":     "9900000000000102", // no hardware version
		"9901020304050607":     "9900000000000607",
		"99000000000001027603": "99000000000001027603",
	} {
		recorder := &deviceRecorder{}
		payload, err := hex.DecodeString(reply)
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(recorder.replaceIdentification(payload)); got != want {
			t.Errorf("identification %s = %s, want %s", reply, got, want)
		}
	}
}

func TestDeviceRecordTextRule(t *testing.T) {
	for input, want := range map[string]string{
		"":                         "",
		"Ann":                      "\x00\x00\x00",
		"Al":                       "Al", // shorter than three characters
		"\x01Room 1\x00\x02":       "\x01\x00\x00\x00\x00\x00\x00\x00\x02",
		"\x00\x00\xa8\x41":         "\x00\x00\xa8\x41", // 21.0
		"\xcd\xcc\xcc\x3d":         "\xcd\xcc\xcc\x3d", // 0.1
		"\xcd\xcc\xa0\x41":         "\xcd\xcc\xa0\x41", // 20.1
		"\x33\x33\xb3\x41":         "\x33\x33\xb3\x41", // 22.4
		"\x0d\x28\x40\x01":         "\x0d\x28\x40\x01",
		"\x66\x66\x66\x3f":         "\x00\x00\x00\x00", // 0.9 reads as text and is replaced
		"ab\x00cd\x00efg\x00":      "ab\x00cd\x00\x00\x00\x00\x00",
		"\xc3\xa9\xc3\xa9\xc3\xa9": "\x00\x00\x00\x00\x00\x00",
	} {
		got, found := replaceReplyText([]byte(input))
		if string(got) != want || found != (input != want) {
			t.Errorf("text rule of %x = %x, %t, want %x", input, got, found, want)
		}
	}
}

func TestDeviceRecordOfASilentDeviceSaysSoForEachGroup(t *testing.T) {
	f, _ := newRecordFixture(t, nil, recordStranger)
	_, record := recordDocument(t, f, `{"address":38,"include_frames":true}`)
	if record.Identification.Error == "" || record.Identification.Parsed != nil || record.Manifest.Captures.Identify {
		t.Errorf("identification = %+v", record.Identification)
	}
	for name, group := range map[string]deviceRecordRegisters{"b509": record.B509, "b524": record.B524} {
		if group.Error != deviceRecordUnanswered || len(group.Requests) != 8 ||
			slices.ContainsFunc(group.Requests, func(read deviceRecordRead) bool { return read.Error == "" }) {
			t.Errorf("%s = %+v", name, group)
		}
	}
	// One request and one failure for each of the 17 reads, each read sent once.
	if frames := retainedCallsFrames(f.built); len(frames) != 17 || len(record.Frames) != 34 {
		t.Errorf("sent %d requests and recorded %d frames", len(frames), len(record.Frames))
	}
}

func TestDeviceRecordCancelledCallSendsNothingMore(t *testing.T) {
	recorded := loadRecordedBundles(t)
	f, _ := newRecordFixture(t, recorded.Replies, recordStranger)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := f.registry.methods["record_device"](cancelled, []byte(`{"address":38}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("record_device of a cancelled caller = %s, %v", got, err)
	}
	if frames := retainedCallsFrames(f.built); len(frames) != 0 {
		t.Fatalf("sent %v", frames)
	}
	for _, tc := range []struct {
		request string
		sent    int
	}{{"26 04 ", 1}, {"26 09 0d2840", 4}, {"26 24 020000000700", 17}} {
		reached, release := f.gate.hold(tc.request, 0)
		t.Cleanup(release)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := f.registry.methods["record_device"](ctx, []byte(`{"address":38}`))
			done <- err
		}()
		awaitMethodStep(t, "the held request", reached)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("cancelled at %q = %v", tc.request, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("cancelled at %q did not return", tc.request)
		}
		release()
		time.Sleep(3 * explorerRetryBackoff)
		if frames := retainedCallsFrames(f.built); len(frames) != tc.sent {
			t.Errorf("cancelled at %q sent %d requests %v, want %d", tc.request, len(frames), frames, tc.sent)
		}
	}
}

func TestDeviceRecordOfAStoppingInstanceIsRefused(t *testing.T) {
	recorded := loadRecordedBundles(t)
	f, _ := newRecordFixture(t, recorded.Replies, recordStranger)
	reached, release := f.gate.hold("26 09 0d2820", 0)
	t.Cleanup(release)
	done := make(chan []byte, 1)
	go func() {
		data, err := f.registry.methods["record_device"](context.Background(), []byte(`{"address":38}`))
		if err != nil {
			t.Error(err)
		}
		done <- data
	}()
	awaitMethodStep(t, "the held request", reached)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		f.built.Stop(context.Background())
	}()
	waitSubstrate(t, "the stop signal", func() bool {
		select {
		case <-f.built.stopSignal():
			return true
		default:
			return false
		}
	})
	release()
	awaitMethodStep(t, "the stop", stopped)
	select {
	case data := <-done:
		if reply, _ := decodeMethodJSON(t, string(data)).(map[string]any); explorerCode(reply) != explorerCodeSource || len(reply) != 1 {
			t.Errorf("record_device of a stopping instance = %s", data)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("record_device did not return")
	}
	if frames := retainedCallsFrames(f.built); len(frames) > 3 {
		t.Errorf("sent %v", frames)
	}
}

func TestDeviceRecordReadsEveryKnownAddress(t *testing.T) {
	profiled := registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00"}
	paired := registry.DeviceInfo{Address: 0x10, Manufacturer: "0x99", DeviceID: "ZQ10"}
	// The same identity at a second address that takes requests: the registry joins both into one entry.
	twin := recordStranger
	twin.Address = 0x64
	f, devices := newRecordFixture(t, nil, profiled, paired, recordStranger, twin)
	if entry, ok := devices.LookupEntrySnapshot(0x64); !ok || !slices.Contains(entry.Addresses, byte(0x26)) {
		t.Fatalf("the two addresses are not one entry: %+v", entry)
	}
	if err := devices.AliasAddresses(0x10, 0x15); err != nil {
		t.Fatal(err)
	}
	if entry, ok := devices.Lookup(0x08); !ok || len(entry.Planes()) == 0 {
		t.Fatal("the profiled device has no profile")
	}
	for _, tc := range []struct {
		arguments, address, manufacturer, reason string
		target                                   byte
	}{
		{`{"address":8}`, "0x08", "Vaillant", "", 0x08},
		{`{"address":38}`, "0x26", "0x99", "no plane providers matched device info", 0x26},
		// Each target address of a device with several is read and named as asked.
		{`{"address":100}`, "0x64", "0x99", "no plane providers matched device info", 0x64},
		// A device on a pair of addresses is read at the one that takes requests, by either of them.
		{`{"address":16}`, "0x10", "0x99", "no plane providers matched device info", 0x15},
		{`{"address":21}`, "0x10", "0x99", "no plane providers matched device info", 0x15},
		{`{"address":82}`, "0x52", "", "", 0x52},
		{`{"address":0}`, "0x00", "", "", 0x00},
	} {
		_, record := recordDocument(t, f, tc.arguments)
		manifest := record.Manifest
		if manifest.Device.Address != tc.address || manifest.Device.Manufacturer != tc.manufacturer || manifest.UnknownReason != tc.reason {
			t.Errorf("%s manifest = %+v", tc.arguments, manifest)
		}
		frames := retainedCallsFrames(f.built)
		if len(frames) != 17 || slices.ContainsFunc(frames, func(frame string) bool {
			return !strings.HasPrefix(frame, fmt.Sprintf("31>%02x ", tc.target))
		}) {
			t.Errorf("%s sent %v, want 17 requests to %02x", tc.arguments, frames, tc.target)
		}
	}
}

func TestDeviceRecordRefusedCallsSendNothing(t *testing.T) {
	f, _ := newRecordFixture(t, nil, recordStranger)
	for _, arguments := range []string{`{"address":-1}`, `{"address":256}`, `{"address":254}`, `{"address":170}`, `{"address":169}`} {
		if reply := f.object(t, "record_device", arguments); explorerCode(reply) != explorerCodeArgument || len(reply) != 1 {
			t.Errorf("%s = %v", arguments, reply)
		}
	}
	for arguments, name := range map[string]string{
		`{}`: `"address" is required`, `{"address":38,"include_pii":"yes"}`: "decode arguments", `{"address":38,"frames":true}`: `"frames"`,
	} {
		if got, err := f.registry.methods["record_device"](context.Background(), []byte(arguments)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s = %s, %v", arguments, got, err)
		}
	}
	unadmitted := newExplorerFixture(t, nil)
	if reply := unadmitted.object(t, "record_device", `{"address":8}`); explorerCode(reply) != explorerCodeSource {
		t.Errorf("without a source = %v", reply)
	}
	if frames := append(retainedCallsFrames(f.built), retainedCallsFrames(unadmitted.built)...); len(frames) != 0 {
		t.Errorf("sent %v", frames)
	}
}

func TestDevicesWithoutProfile(t *testing.T) {
	profiled := registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", SerialNumber: "PROFILEDSERIAL"}
	other := registry.DeviceInfo{Address: 0x52, Manufacturer: "0x99"}
	f, _ := newRecordFixture(t, nil, other, profiled, recordStranger)
	got := f.object(t, "devices_without_profile", "{}")
	want := decodeMethodJSON(t, `{"devices":[`+
		`{"address":38,"addresses":[38],"manufacturer":"0x99","device_id":"ZQ99","software_version":"0102","hardware_version":"7603"},`+
		`{"address":82,"addresses":[82],"manufacturer":"0x99","device_id":"","software_version":"","hardware_version":""}]}`)
	if !reflect.DeepEqual(any(got), want) {
		t.Errorf("devices_without_profile = %v", got)
	}
	empty, _ := newRecordFixture(t, nil, profiled)
	if got := empty.object(t, "devices_without_profile", ""); !reflect.DeepEqual(got, map[string]any{"devices": []any{}}) {
		t.Errorf("without unknown devices = %v", got)
	}
	if frames := retainedCallsFrames(f.built); len(frames) != 0 {
		t.Errorf("sent %v", frames)
	}
}

func TestDeviceRecordDriverVersion(t *testing.T) {
	module := func(path, version string) debug.Module { return debug.Module{Path: path, Version: version} }
	dependency := module(deviceRecordModulePath, "v1.2.3")
	replaced := module(deviceRecordModulePath, "v1.2.3")
	replacement := module("example.invalid/fork", "v9.9.9")
	replaced.Replace = &replacement
	local := module(deviceRecordModulePath, "v1.2.3")
	local.Replace = &debug.Module{Path: "../local"}
	host := module("example.invalid/host", "v4.0.0")
	for _, tc := range []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"dependency of a host", &debug.BuildInfo{Main: host, Deps: []*debug.Module{&dependency}}, "v1.2.3"},
		{"replaced", &debug.BuildInfo{Main: host, Deps: []*debug.Module{&replaced}}, "v9.9.9"},
		{"replaced by a directory", &debug.BuildInfo{Main: host, Deps: []*debug.Module{&local}}, "unknown"},
		{"main module", &debug.BuildInfo{Main: module(deviceRecordModulePath, "(devel)")}, "(devel)"},
		{"not linked", &debug.BuildInfo{Main: host}, "unknown"},
		{"no build information", nil, "unknown"},
	} {
		if got := deviceRecordDriverVersion(tc.info, tc.info != nil); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}
