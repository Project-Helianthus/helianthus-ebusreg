package native

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestVaillantB509BoilerPhoneWrite(t *testing.T) {
	raw := []byte{0xde, 0xad, 0xbe, 0xef, 0xff, 0xff, 0xff, 0xff}
	input, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		readback []byte
		ok       bool
	}{
		{"raw", raw, true},
		{"address echo", append([]byte{0x81, 0x04}, raw...), true},
		{"operation echo", append([]byte{0x0d, 0x81, 0x04}, raw...), true},
		{"neighbor", append([]byte{0x81, 0x05}, raw...), false},
		{"mismatch", append([]byte{0xff}, raw[1:]...), false},
		{"short", raw[1:], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := &recordingRegistry{}
			var sent [][]byte
			send := func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				if frame.Primary != 0xb5 || frame.Secondary != 9 || frame.Source != 1 || frame.Target != 2 {
					t.Fatalf("frame = %+v", frame)
				}
				sent = append(sent, bytes.Clone(frame.Data))
				if len(sent) == 1 {
					return &protocol.Frame{}, nil
				}
				return &protocol.Frame{Data: tc.readback}, nil
			}
			if err := DeclareBoilerPhoneWrite(registry, semdriver.NodeRef{}, "device", 1, 2, send); err != nil {
				t.Fatal(err)
			}
			if _, err := registry.method(context.Background(), []byte(`""`)); err == nil || len(sent) != 0 {
				t.Fatalf("rejected operation made %d sends, err %v", len(sent), err)
			}
			result, err := registry.method(context.Background(), input)
			if (err == nil) != tc.ok || (tc.ok && !bytes.Equal(result, input)) {
				t.Fatalf("write = %s, %v", result, err)
			}
			if len(sent) != 2 || !bytes.Equal(sent[0], []byte{0x0e, 0x81, 4, 0xde, 0xad, 0xbe, 0xef, 255, 255, 255, 255}) ||
				!bytes.Equal(sent[1], []byte{0x0d, 0x81, 4}) {
				t.Fatalf("sent %x", sent)
			}
		})
	}
}
