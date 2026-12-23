package native

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestVaillantB509BoilerPhoneWrite(t *testing.T) {
	payload := []byte{0x12, 0x34, 0x56, 0x78, 0xff, 0xff, 0xff, 0xff}
	const input, result = `"12345678"`, `"12345678"`
	for _, tc := range []struct {
		name     string
		readback []byte
		ok       bool
	}{
		{"raw", payload, true},
		{"address echo", append([]byte{0x81, 0x04}, payload...), true},
		{"operation echo", append([]byte{0x0d, 0x81, 0x04}, payload...), true},
		{"neighbor", append([]byte{0x81, 0x05}, payload...), false},
		{"mismatch", append([]byte{0x21}, payload[1:]...), false},
		{"short", payload[1:], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := &recordingRegistry{}
			var sent [][]byte
			resolve := fixedBoilerRoute(1, 2, func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				if frame.Primary != 0xb5 || frame.Secondary != 9 || frame.Source != 1 || frame.Target != 2 {
					t.Fatalf("frame = %+v", frame)
				}
				sent = append(sent, bytes.Clone(frame.Data))
				if len(sent) == 1 {
					return &protocol.Frame{Data: []byte{0x0e, 0x81, 0x04}}, nil
				}
				return &protocol.Frame{Data: tc.readback}, nil
			})
			if err := DeclareQualifiedBoilerPhoneWrite(registry, semdriver.NodeRef{}, "device", resolve); err != nil {
				t.Fatal(err)
			}
			if _, err := registry.method(context.Background(), []byte("null")); err == nil || len(sent) != 0 {
				t.Fatalf("rejected operation made %d sends, err %v", len(sent), err)
			}
			got, err := registry.method(context.Background(), []byte(input))
			if (err == nil) != tc.ok || (tc.ok && string(got) != result) {
				t.Fatalf("write = %s, %v", got, err)
			}
			if len(sent) != 2 || !bytes.Equal(sent[0], append([]byte{0x0e, 0x81, 4}, payload...)) ||
				!bytes.Equal(sent[1], []byte{0x0d, 0x81, 4}) {
				t.Fatalf("sent %x", sent)
			}
		})
	}
}

func fixedBoilerRoute(source, target byte, send func(context.Context, protocol.Frame) (*protocol.Frame, error)) func(context.Context) (BoilerConfigAccess, error) {
	return func(context.Context) (BoilerConfigAccess, error) {
		return BoilerConfigAccess{Source: source, Target: target, Send: send}, nil
	}
}

func TestVaillantB509QualifiedPhoneWriteKeepsLegacyDigits(t *testing.T) {
	registry := &recordingRegistry{}
	payload := []byte{0x12, 0x3f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	var frames []protocol.Frame
	resolve := func(context.Context) (BoilerConfigAccess, error) {
		return BoilerConfigAccess{Source: 1, Target: 2, Send: func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			frames = append(frames, frame)
			if frame.Data[0] == 0x0e {
				return &protocol.Frame{}, nil
			}
			return &protocol.Frame{Data: payload}, nil
		}}, nil
	}
	if err := DeclareQualifiedBoilerPhoneWrite(registry, semdriver.NodeRef{}, "device", resolve); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := registry.method(ctx, []byte(`"12345678901234567"`)); err == nil || len(frames) != 0 {
		t.Fatalf("oversized phone accepted: %v, frames %v", err, frames)
	}
	result, err := registry.method(ctx, []byte(`"+12-3"`))
	if err != nil || string(result) != `"123"` || len(frames) != 2 ||
		!bytes.Equal(frames[0].Data, append([]byte{0x0e, 0x81, 4}, payload...)) ||
		!bytes.Equal(frames[1].Data, []byte{0x0d, 0x81, 4}) {
		t.Fatalf("phone route returned %q, %v, frames %v", result, err, frames)
	}
}

func TestVaillantB509BoilerConfigWrites(t *testing.T) {
	for _, tc := range []struct {
		name                        semdriver.MemberID
		input, rejected, normalized string
		address                     []byte
		wire                        []byte
		fallback                    bool
	}{
		{"maximum_heating_flow_temperature_setpoint", "55.1", "81", "55.0625", []byte{0xa5, 0}, []byte{0x71, 3}, true},
		{"maximum_dhw_flow_temperature_setpoint", "30", "29", "30", []byte{0x0f, 4}, []byte{0xe0, 1}, false},
		{"maximum_dhw_flow_temperature_setpoint", "75", "80.0625", "75", []byte{0x0f, 4}, []byte{0xb0, 4}, false},
		{"maximum_dhw_flow_temperature_setpoint", "80", "80.0625", "80", []byte{0x0f, 4}, []byte{0, 5}, false},
		{"heating_partial_load_power", "40", "40.1", "40", []byte{7, 4}, []byte{40}, false},
		{"dhw_partial_load_power", "0", "-1", "0", []byte{8, 4}, []byte{0}, false},
	} {
		t.Run(string(tc.name), func(t *testing.T) {
			registry := &writeRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
			requests := [][]byte{}
			mismatch, refuse := false, false
			send := func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				if frame.Source != 1 || frame.Target != 2 || frame.Primary != 0xb5 || frame.Secondary != 9 ||
					frame.FrameType != protocol.FrameTypeInitiatorTarget {
					t.Fatalf("unexpected frame: %+v", frame)
				}
				requests = append(requests, bytes.Clone(frame.Data))
				switch {
				case bytes.Equal(frame.Data, []byte{0x0d, 0x0e, 4}):
					return &protocol.Frame{Data: []byte{0, 0x80}}, nil
				case frame.Data[0] == 0x0e && refuse:
					return &protocol.Frame{Data: []byte{0}}, nil
				case frame.Data[0] == 0x0e:
					return &protocol.Frame{Data: append([]byte{0x0e}, tc.address...)}, nil
				case mismatch && (!tc.fallback || len(requests) > 2):
					return &protocol.Frame{Data: []byte{0xff}}, nil
				default:
					return &protocol.Frame{Data: tc.wire}, nil
				}
			}
			if err := DeclareQualifiedBoilerConfigWrites(registry, semdriver.NodeRef{}, "device", fixedBoilerRoute(1, 2, send)); err != nil {
				t.Fatal(err)
			}
			method := registry.methods[tc.name]
			if method == nil || len(requests) != 0 {
				t.Fatalf("missing method or unsolicited requests: %x", requests)
			}
			for _, invalid := range []string{tc.rejected, "null"} {
				if _, err := method(context.Background(), []byte(invalid)); err == nil || len(requests) != 0 {
					t.Fatalf("invalid input %q: %v, requests %x", invalid, err, requests)
				}
			}
			want := [][]byte{}
			read := append([]byte{0x0d}, tc.address...)
			if tc.fallback {
				want = append(want, []byte{0x0d, 0x0e, 4}, read)
			}
			want = append(want, append(append([]byte{0x0e}, tc.address...), tc.wire...), read)
			got, err := method(context.Background(), []byte(tc.input))
			if err != nil || string(got) != tc.normalized || !slices.EqualFunc(requests, want, bytes.Equal) {
				t.Fatalf("write: %s, %v, requests %x; want %s, %x", got, err, requests, tc.normalized, want)
			}
			requests = nil
			refuse = true
			if _, err := method(context.Background(), []byte(tc.input)); err == nil ||
				!slices.EqualFunc(requests, want[:len(want)-1], bytes.Equal) {
				t.Fatalf("refused write: %v, requests %x", err, requests)
			}
			requests = nil
			refuse = false
			mismatch = true
			if _, err := method(context.Background(), []byte(tc.input)); err == nil ||
				!slices.EqualFunc(requests, want, bytes.Equal) {
				t.Fatalf("readback mismatch = %v, got %v", mismatch, err)
			}
		})
	}
}
