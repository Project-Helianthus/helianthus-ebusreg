package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
)

type recordingRegistry struct {
	semdriver.NativeRegistry
	spec   semdriver.MethodSpec
	method semdriver.NativeMethod
}

func (r *recordingRegistry) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, method semdriver.NativeMethod) error {
	r.spec, r.method = spec, method
	return nil
}

func TestRetainedRegistersNamespaceSelectsDetachedReplies(t *testing.T) {
	reads := RegisterSweep(nativepoints.DeviceClassController, "controller-700", nil, nil)
	read := findRead(t, reads, RegisterSelector{0xb5, 0x24, 2, 1, 0, 5})
	now := time.Unix(200, 0)
	received := now.Add(-time.Second)
	good := read.Retain([]byte{0, 0, 0x48, 0x42}, received)
	short := read.Retain([]byte{0x42}, received)
	mismatch := good
	mismatch.Selector.Instance = 1
	unexpected := good
	unexpected.DecodeError = errors.New("decoder failed")
	unexpected.Native, unexpected.SI = nil, nil
	snapshot := []RetainedRegister{mismatch, good, short, unexpected}

	registry := &recordingRegistry{}
	if err := DeclareScopedRetainedRegisters(registry, semdriver.NodeRef{}, "device",
		func() ([]RetainedRegister, error) { return snapshot, nil }, func() time.Time { return now }); err != nil {
		t.Fatal(err)
	}
	if err := registry.spec.Validate(); err != nil || registry.spec.Local != "retained_registers" {
		t.Fatalf("method spec = %+v, err = %v", registry.spec, err)
	}
	raw, err := registry.method(context.Background(), []byte(`{"group":1,"instance":0,"name":"dhw_temperature"}`))
	if err != nil {
		t.Fatal(err)
	}
	var got []registerObservation
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Selector != read.Selector || !got[0].ReceivedAt.Equal(received) ||
		got[0].Age != time.Second || !bytes.Equal(got[0].Raw, good.Raw) ||
		got[0].Native == nil || got[0].Native.NativeUnit != "°C" || got[0].SI == nil || got[0].SI.SI != "323.15" {
		t.Fatalf("observations = %s", raw)
	}
	if got[1].DecodeDetail == nil || got[1].DecodeDetail.Failure != nativepoints.DecodeShortReply ||
		!bytes.Equal(got[1].Raw, short.Raw) || got[2].DecodeError != "decoder failed" {
		t.Fatalf("decode metadata = %s", raw)
	}
}
