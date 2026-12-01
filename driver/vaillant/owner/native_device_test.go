package owner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestVaillantNativeRegistrationReportsRefusedDevice(t *testing.T) {
	const controller, boiler = 0x15, 0x08
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(
			registry.DeviceInfo{Address: controller, Manufacturer: "Vaillant", DeviceID: "test-controller", SerialNumber: "test-controller"},
			registry.DeviceInfo{Address: boiler, Manufacturer: "Vaillant", DeviceID: "test-boiler", SerialNumber: "test-boiler"},
		),
		controller: controller, boilerAddress: boiler,
	}
	var mu sync.Mutex
	var out strings.Builder
	previous := log.Writer()
	log.SetOutput(fallbackLogWriter{mu: &mu, out: &out})
	t.Cleanup(func() { log.SetOutput(previous) })
	refused := errors.New("native registry refused the controller node")
	boilerRegistered := false
	p.registerNativeDevice = func(device NativeDevice) error {
		if device.RetainedSchedule() != nil {
			return refused
		}
		boilerRegistered = true
		return nil
	}
	draft := p.thermalDraftLocked()
	p.registerNativeDevices(draft, p.thermalStatement(draft))
	if !boilerRegistered {
		t.Fatal("controller registration failure prevented boiler registration")
	}
	mu.Lock()
	logs := out.String()
	mu.Unlock()
	if !strings.Contains(logs, fmt.Sprintf("native device registration failed address=0x%02x: %v", controller, refused)) {
		t.Fatalf("registration diagnostic missing the device address or refusal: %q", logs)
	}
}

func TestVaillantRetainedDeviceUsesQualifiedSweepReply(t *testing.T) {
	read := native.HeatPumpStatusRead()
	target := byte(8)
	identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "test-device", SerialNumber: fmt.Sprint(t.Name(), 1)}
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(identity), tasks: newSemanticTaskScheduler(),
		scheduler: engine.NewSemanticReadScheduler(), boilerAddress: target, source: 0x31,
	}
	var device NativeDevice
	p.registerNativeDevice = func(current NativeDevice) error {
		device = current
		return nil
	}
	draft := p.thermalDraftLocked()
	statement := p.thermalStatement(draft)
	p.registerNativeDevices(draft, statement)
	if device.Registers == nil || device.RetainedSchedule() != nil {
		t.Fatal("only the retained reader belongs to the generator")
	}
	if id, _, _ := heat.DeviceResource(statement, false); device.Resource != id {
		t.Fatal("device reader does not use the published thermal identity")
	}
	p.sendFrameFn = func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
		if request.Target != target {
			t.Fatal("sweep addressed the wrong device")
		}
		return &protocol.Frame{Data: []byte{0x42}}, nil
	}
	key := sweepKey{target: target, RegisterSelector: read.Selector}
	if !p.sweepRegister(context.Background(), key, read) {
		t.Fatal("sweep did not acquire the target reply")
	}
	got, err := device.Registers()
	if err != nil || len(got) != 1 || string(got[0].Raw) != "\x42" {
		t.Fatalf("retained records = %+v, %v", got, err)
	}
	next := native.HeatPumpLoadRead()
	p.sendFrameFn = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
		return nil, errors.New("synthetic read failure")
	}
	p.sweepRegister(context.Background(), sweepKey{target: target, RegisterSelector: next.Selector}, next)
	if got, err := device.Registers(); err != nil || len(got) != 1 || got[0].Selector != read.Selector {
		t.Fatalf("partial failure lost the previous reply: %+v, %v", got, err)
	}
	original := device
	p.sendFrameFn = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
		identity.SerialNumber = fmt.Sprint(t.Name(), 2)
		p.reg.Register(identity)
		return &protocol.Frame{Data: []byte{0x43}}, nil
	}
	p.sweepRegister(context.Background(), sweepKey{target: target, RegisterSelector: next.Selector}, next)
	if _, err := original.Registers(); err == nil {
		t.Fatal("old device route resolved after address reuse")
	}
	p.registerNativeDevices(draft, p.thermalStatement(draft))
	if original.Resource == device.Resource {
		t.Fatal("replacement inherited the original device node")
	}
	if got, err := device.Registers(); err != nil || len(got) != 0 {
		t.Fatalf("replacement inherited a reply from the earlier route: %+v, %v", got, err)
	}
}

func TestVaillantBoundScheduleFencesDeviceAndSource(t *testing.T) {
	target, source := byte(0x15), byte(0x31)
	identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "test-device", SerialNumber: t.Name()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &vaillantSemanticPoller{reg: newTestRegistry(identity), controller: target, source: source, installationCtx: ctx}
	scope := boundSchedule{poller: p, target: target, authority: p.nativeDeviceWitness(target).IdentityAuthority}
	request, err := scope.dispatch(context.Background())
	if err != nil || !p.scheduleDispatchCurrent(request, source, target) {
		t.Fatalf("admitted device route rejected: %v", err)
	}
	if p.scheduleDispatchCurrent(request, source+1, target) || p.scheduleDispatchCurrent(request, source, target+1) {
		t.Fatal("schedule request admitted a different source or target")
	}
	p.SetSourceAndCompanion(source+1, 0)
	if p.scheduleDispatchCurrent(request, source, target) {
		t.Fatal("schedule request survived a source rebind")
	}
	p.SetSourceAndCompanion(source, 0)
	p.SuspendAcquisition()
	if p.scheduleDispatchCurrent(request, source, target) {
		t.Fatal("schedule request survived owner suspension")
	}
	p.ResumeAcquisition()
	p.reg.Register(identity)
	if p.scheduleDispatchCurrent(request, source, target) {
		t.Fatal("schedule request survived an observation generation change")
	}
	request, err = scope.dispatch(context.Background())
	if err != nil || !p.scheduleDispatchCurrent(request, source, target) {
		t.Fatalf("refreshed identity route rejected: %v", err)
	}
	cancel()
	if p.scheduleDispatchCurrent(request, source, target) {
		t.Fatal("schedule request survived instance cancellation")
	}
}
