package native

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// vendorWriteSent calls one write method and reports whether a frame was sent.
func vendorWriteSent(t *testing.T, profile VendorProfile, method, arguments string) bool {
	t.Helper()
	reg := vendorWriteRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	sent := false
	if err := DeclareVendorWrites(reg, semdriver.NodeRef{}, "device", profile,
		func(_ context.Context, request func(byte) (protocol.Frame, error)) (*protocol.Frame, error) {
			if _, err := request(0); err != nil {
				return nil, err
			}
			sent = true
			return nil, nil
		}); err != nil {
		t.Fatal(err)
	}
	_, err := reg.methods[semdriver.MemberID(method)](context.Background(), []byte(arguments))
	if sent != (err == nil) {
		t.Fatalf("%s %s: sent %t, error %v", method, arguments, sent, err)
	}
	return sent
}

func TestEbusVendorWolfWriteRanges(t *testing.T) {
	profile := requireVendor(t, "0x19", "wolf")
	write := func(id string, value int) bool {
		return vendorWriteSent(t, profile, "service_parameter_write",
			fmt.Sprintf(`{"id":[%s],"value":%d,"trailer":[1,2,3,4]}`, id, value))
	}
	// The wire limits of each writable register the table gives a range.
	for id, limits := range map[string][2]int{
		"132,34,0": {50, 300}, "41,90,1": {25, 100}, "37,65,1": {0, 2}, "193,66,1": {0, 30}, "222,132,2": {400, 900},
		"157,67,1": {1, 30}, "121,64,1": {10, 300}, "185,85,1": {20, 100}, "93,86,1": {20, 100},
	} {
		for value, want := range map[int]bool{limits[0] - 1: false, limits[0]: true, limits[1]: true, limits[1] + 1: false} {
			if value >= 0 && write(id, value) != want {
				t.Errorf("register %s value %d: sent = %t", id, value, !want)
			}
		}
	}
	// The table states no range for the two boiler temperature limits.
	for _, id := range []string{"32,31,0", "244,39,0"} {
		if !write(id, 0) || !write(id, 0xffff) {
			t.Errorf("register %s is limited", id)
		}
	}
	listed := map[byte]bool{0x00: true, 0x01: true, 0x44: true, 0x55: true, 0x66: true,
		0xaa: true, 0xbb: true, 0xcc: true, 0xdd: true, 0xee: true}
	for state := range 256 {
		sent := vendorWriteSent(t, profile, "heat_request_status", fmt.Sprintf(`{"state":%d,"setpoint":60}`, state))
		if sent != listed[byte(state)] {
			t.Errorf("heat request state %#02x: sent = %t", state, sent)
		}
	}
	for method, arguments := range map[string]string{
		"solar_status": `{"status":1,"ignored":0}`, "solar_pump": `{"on":true,"ignored":0}`,
		"solar_power": `{"watts":1,"yield_high":0,"yield_sum_low":0}`,
	} {
		if !vendorWriteSent(t, profile, method, arguments) {
			t.Errorf("%s was not sent", method)
		}
	}
}

func TestEbusVendorBrinkRecognitionAnswer(t *testing.T) {
	sensor, parameter := VendorCommand{0x40, 0x22}, VendorCommand{0x40, 0x50}
	name := []byte("SYNTHETIC\x00\x00\x00\x00")
	five := []byte{100, 0, 50, 0, 0x2c, 1, 1, 0, 100, 0}
	for _, tc := range []struct {
		why            string
		command        VendorCommand
		request, reply []byte
		want           bool
	}{
		{"text register", sensor, []byte{0x52}, name, true},
		{"number register", sensor, []byte{0x07}, []byte{0xc8, 0}, true},
		{"parameter", parameter, []byte{0x01}, five, true},
		{"other primary", VendorCommand{0x50, 0x22}, []byte{0x07}, []byte{0xc8, 0}, false},
		{"other secondary", VendorCommand{0x40, 0x23}, []byte{0x07}, []byte{0xc8, 0}, false},
		{"error history", VendorCommand{0x40, 0x90}, []byte{0}, []byte{1, 2}, false},
		{"no request byte", sensor, nil, []byte{0xc8, 0}, false},
		{"two request bytes", sensor, []byte{0x07, 0}, []byte{0xc8, 0}, false},
		{"unlisted register", sensor, []byte{0x59}, []byte{0xc8, 0}, false},
		{"unlisted parameter", parameter, []byte{0x50}, five, false},
		{"empty reply", sensor, []byte{0x07}, nil, false},
		{"short number", sensor, []byte{0x07}, []byte{0xc8}, false},
		{"short text", sensor, []byte{0x52}, name[:12], false},
		{"control byte in text", sensor, []byte{0x52}, []byte("SYN\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00"), false},
		{"high byte in text", sensor, []byte{0x52}, []byte("SYN\xff\x00\x00\x00\x00\x00\x00\x00\x00\x00"), false},
		{"text after padding", sensor, []byte{0x52}, []byte("SYN\x00A\x00\x00\x00\x00\x00\x00\x00\x00"), false},
		{"short parameter", parameter, []byte{0x01}, five[:8], false},
	} {
		if got := BrinkAnswer(tc.command, tc.request, tc.reply); got != tc.want {
			t.Errorf("%s: answer = %t", tc.why, got)
		}
	}
	read := BrinkRecognitionRead()
	profile := BrinkProfile(registry.DeviceInfo{Address: 0x42})
	requireVendorRequest(t, profile, read.Command, false, map[string]any{"source": 0x31, "id": read.Params["id"]}, []byte{0x52})
}

func TestEbusVendorBrinkWriteDescriptions(t *testing.T) {
	for _, message := range BrinkProfile(registry.DeviceInfo{Address: 0x42}).Messages {
		if message.Write != (message.Description != "") {
			t.Errorf("%s description = %q", message.Name, message.Description)
		}
		if message.Name == "parameter_write" &&
			(!strings.Contains(message.Description, "0xD0") || !strings.Contains(message.Description, "restart")) {
			t.Errorf("parameter write description = %q", message.Description)
		}
	}
}
