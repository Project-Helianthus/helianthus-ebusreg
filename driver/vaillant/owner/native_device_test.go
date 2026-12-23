package owner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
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

func TestVaillantBoilerConfigRequiresCurrentBoilerWitness(t *testing.T) {
	const target = 0x08
	boiler := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "test-boiler"}
	raw := &acquisitionTransport{done: make(chan struct{})}
	t.Cleanup(func() { _ = raw.Close() })
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(boiler), boilerAddress: target, source: 0x31,
		installationCtx: context.Background(), bus: protocol.NewBus(raw, protocol.BusConfig{}, 1),
	}
	var device NativeDevice
	p.registerNativeDevice = func(current NativeDevice) error { device = current; return nil }
	draft := p.thermalDraftLocked()
	p.registerNativeDevices(draft, p.thermalStatement(draft))
	if device.BoilerConfig == nil {
		t.Fatal("current boiler has no config route")
	}
	access, err := device.BoilerConfig(context.Background())
	if err != nil || access.Source != 0x31 || access.Target != target {
		t.Fatalf("boiler config route = %+v, %v", access, err)
	}
	p.SetSourceAndCompanion(0x33, 0)
	stale := protocol.Frame{Source: 0x31, Target: target, Primary: 0xb5, Secondary: 9, Data: []byte{0x0e, 0x07, 0x04, 20}}
	if _, err := access.Send(context.Background(), stale); !errors.Is(err, errBoilerConfigRoute) {
		t.Fatalf("stale config route refused with %v", err)
	}
	boiler.SerialNumber = "replacement"
	p.reg = newTestRegistry(boiler)
	if _, err := device.BoilerConfig(context.Background()); !errors.Is(err, errBoilerConfigRoute) {
		t.Fatalf("replacement owner refused with %v", err)
	}
	boiler.DeviceID = "EHP00"
	p.reg = newTestRegistry(boiler)
	draft = p.thermalDraftLocked()
	p.registerNativeDevices(draft, p.thermalStatement(draft))
	if device.BoilerConfig != nil {
		t.Fatal("heat pump unexpectedly received a boiler config route")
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

func TestVaillantNativePointOwnerLifecycle(t *testing.T) {
	for _, tc := range []struct {
		class                 nativepoints.DeviceClass
		deviceID              string
		controller            bool
		target                byte
		point, channel, value string
		reply                 []byte
	}{
		{nativepoints.DeviceClassBoiler, "BAI00", false, 8, "flow_temperature", "", "37.5", []byte{0x18, 0, 0x58, 2}},
		{nativepoints.DeviceClassController, "72000", true, 0x15, "zone_room_temperature", "2", "20.5", []byte{0, 2, 3, 0x0f, 0, 0, 0, 0xa4, 0x41}},
	} {
		t.Run(string(tc.class), func(t *testing.T) {
			ctx := context.Background()
			now := time.Unix(100, 0)
			identity := registry.DeviceInfo{Address: tc.target, Manufacturer: "Vaillant", DeviceID: tc.deviceID, SerialNumber: "test-identity"}
			p := &vaillantSemanticPoller{
				reg: newTestRegistry(identity), tasks: newSemanticTaskScheduler(),
				scheduler: engine.NewSemanticReadScheduler(), source: 0x31,
				nowFn: func() time.Time { return now },
			}
			if tc.controller {
				p.controller = tc.target
			} else {
				p.boilerAddress = tc.target
			}
			var device NativeDevice
			p.registerNativeDevice = func(current NativeDevice) error { device = current; return nil }
			publish := func() {
				draft := p.thermalDraftLocked()
				p.registerNativeDevices(draft, p.thermalStatement(draft))
			}
			publish()
			if device.PointClass != tc.class || device.PointIdentity == "" || device.PointSample == nil {
				t.Fatalf("owner did not register the documented class %q", tc.class)
			}
			var member native.RetainedPointMember
			for _, candidate := range native.RetainedPointMembers(device.PointClass, device.PointFamily, "ebusreg") {
				if string(candidate.Spec.Local) == tc.point && candidate.Spec.Channel == tc.channel {
					member = candidate
				}
			}
			if member.Read.Name == "" {
				t.Fatal("eligible row was not selected")
			}
			key := sweepKey{target: tc.target, RegisterSelector: member.Read.Selector}
			sends := 0
			p.sendFrameFn = func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
				sends++
				if request.Target != tc.target || request.Primary != key.Primary || request.Secondary != key.Secondary {
					t.Fatalf("wrong sweep request: %+v", request)
				}
				return &protocol.Frame{Data: tc.reply}, nil
			}
			if !p.sweepRegister(ctx, key, member.Read) || sends != 1 {
				t.Fatalf("idle sweep sent %d requests", sends)
			}
			read := member.Reader(device.PointSample, device.Now)
			for range 2 {
				got, err := read(ctx)
				if err != nil || got.Absent || got.Freshness != semreg.FreshnessFresh || string(got.Encoded) != tc.value {
					t.Fatalf("retained observation = %+v, %v", got, err)
				}
			}
			if sends != 1 || p.tasks.seq != 0 {
				t.Fatalf("retained reads used %d sends and queued %d tasks", sends-1, p.tasks.seq)
			}
			now = now.Add(time.Hour)
			got, err := read(ctx)
			if err != nil || got.Freshness != semreg.FreshnessStale || got.Age == nil || *got.Age != "3600000000000" || got.Encoded != nil {
				t.Fatalf("stale observation = %+v, %v", got, err)
			}
			original := device.PointIdentity
			p.reg.Register(identity)
			publish()
			if device.PointIdentity != original {
				t.Fatal("re-observation changed the device identity")
			}
			identity.SerialNumber = "test-replacement"
			p.reg.Register(identity)
			publish()
			if device.PointIdentity == "" || device.PointIdentity == original {
				t.Fatal("replacement reused the device identity")
			}
			for _, next := range []semdriver.ObservedReader{read, member.Reader(device.PointSample, device.Now)} {
				got, err := next(ctx)
				if err != nil || !got.Absent || got.Age != nil {
					t.Fatalf("replacement inherited an observation: %+v, %v", got, err)
				}
			}
		})
	}
}

func TestNativePointIdentityUsesCompleteAuthority(t *testing.T) {
	baseline := registry.QualifiedIdentityAuthority{Manufacturer: "test-maker", DeviceID: "test-device", SerialNumber: "test-identity"}
	original := nativePointIdentity(baseline)
	for name, vary := range map[string]func(*registry.QualifiedIdentityAuthority){
		"manufacturer": func(a *registry.QualifiedIdentityAuthority) { a.Manufacturer += "-other" },
		"device":       func(a *registry.QualifiedIdentityAuthority) { a.DeviceID += "-other" },
		"serial":       func(a *registry.QualifiedIdentityAuthority) { a.SerialNumber += "-other" },
	} {
		t.Run(name, func(t *testing.T) {
			other := baseline
			vary(&other)
			if nativePointIdentity(other) == original {
				t.Fatal("change of authority reused the identity")
			}
		})
	}
}

// One device keeps one node name. Each step changes one field of the identity.
func TestVaillantBusDeviceNameFollowsIdentity(t *testing.T) {
	p := &vaillantSemanticPoller{}
	name := func(class string, target byte, deviceID, serial string) semreg.ResourceID {
		return p.busDeviceName(class, target, busIdentity{manufacturer: "VAILLANT", deviceID: deviceID, serial: serial})
	}
	const module, other = "function_module_vr_70", "function_module_vr_71"
	first := name(module, 0x52, "VR_70", "test-one")
	if moved := name(module, 0x53, "VR_70", "test-one"); moved != first {
		t.Fatalf("moved device = %s, want %s", moved, first)
	}
	seen := map[semreg.ResourceID]string{first: "first"}
	distinct := func(change string, got semreg.ResourceID) {
		t.Helper()
		if previous, ok := seen[got]; ok {
			t.Fatalf("%s reused the name %s of %s", change, got, previous)
		}
		seen[got] = change
	}
	distinct("another serial", name(module, 0x53, "VR_70", "test-two"))
	distinct("another device", name(module, 0x53, "VR_71", "test-one"))
	distinct("another class", name(other, 0x53, "VR_70", "test-one"))

	positioned := name(module, 0x26, "VR_70", "")
	if positioned != "native.function_module_vr_70.address_26" || name(module, 0x26, "VR_70", "") != positioned {
		t.Fatalf("name without a serial = %s", positioned)
	}
	distinct("no serial", positioned)
	distinct("another position without a serial", name(module, 0x27, "VR_70", ""))
	distinct("another device without a serial", name(module, 0x26, "VR_71", ""))
	distinct("another class without a serial", name(other, 0x26, "VR_70", ""))
	if late := name(module, 0x26, "VR_70", "test-late"); late != positioned {
		t.Fatalf("late serial = %s, want %s", late, positioned)
	}
	if moved := name(module, 0x28, "VR_70", "test-late"); moved != positioned {
		t.Fatalf("moved after a late serial = %s, want %s", moved, positioned)
	}
	// The other device at this position already holds the suffix 2.
	if next := name(module, 0x26, "VR_70", ""); next != positioned+".3" {
		t.Fatalf("new device at the old position = %s", next)
	}
}

func TestVaillantBusDeviceCommandRequiresTheSameIdentity(t *testing.T) {
	const target = 0x52
	module := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "VR_70", SerialNumber: "test-module"}
	raw := &acquisitionTransport{done: make(chan struct{})}
	t.Cleanup(func() { _ = raw.Close() })
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(module), source: 0x31,
		installationCtx: context.Background(), bus: protocol.NewBus(raw, protocol.BusConfig{}, 1),
	}
	var devices []NativeDevice
	p.registerNativeDevice = func(current NativeDevice) error { devices = append(devices, current); return nil }
	p.registerBusDevices()
	if len(devices) != 1 || devices[0].ModuleFamily != 3 || devices[0].HeatPump || devices[0].PointSample != nil {
		t.Fatalf("function module devices = %+v", devices)
	}
	route := devices[0].Command
	access, err := route(context.Background())
	if err != nil || access.Source != 0x31 || access.Target != target {
		t.Fatalf("command route = %+v, %v", access, err)
	}
	// The guard refuses before the bus is asked: a bus failure wraps the same
	// sentinel and adds its own text.
	refusedByRoute := func(access native.DeviceAccess, frame protocol.Frame) {
		t.Helper()
		_, err := access.Send(context.Background(), frame)
		if !errors.Is(err, errDeviceCommandRoute) || err.Error() != errDeviceCommandRoute.Error() {
			t.Fatalf("frame %+v reached the bus or was refused with %v", frame, err)
		}
	}
	refusedByRoute(access, protocol.Frame{Source: 0x33, Target: target, Primary: 0xb5, Secondary: 0x23})
	refusedByRoute(access, protocol.Frame{Source: 0x31, Target: 0x26, Primary: 0xb5, Secondary: 0x23})
	p.SetSourceAndCompanion(0x33, 0)
	refusedByRoute(access, protocol.Frame{Source: 0x31, Target: target, Primary: 0xb5, Secondary: 0x23})
	if access, err = route(context.Background()); err != nil || access.Source != 0x33 {
		t.Fatalf("command route after the source changed = %+v, %v", access, err)
	}
	p.reg = newTestRegistry(module)
	if _, err := route(context.Background()); err != nil {
		t.Fatalf("the same identity was refused: %v", err)
	}
	for field, change := range map[string]func(*registry.DeviceInfo){
		"manufacturer": func(info *registry.DeviceInfo) { info.Manufacturer = "Other" },
		"device":       func(info *registry.DeviceInfo) { info.DeviceID = "VR_71" },
		"serial":       func(info *registry.DeviceInfo) { info.SerialNumber = "replacement" },
		"no serial":    func(info *registry.DeviceInfo) { info.SerialNumber = "" },
		"address":      func(info *registry.DeviceInfo) { info.Address = 0x26 },
	} {
		changed := module
		change(&changed)
		p.reg = newTestRegistry(changed)
		if _, err := route(context.Background()); !errors.Is(err, errDeviceCommandRoute) {
			t.Fatalf("changed %s refused with %v", field, err)
		}
		refusedByRoute(access, protocol.Frame{Source: 0x33, Target: target, Primary: 0xb5, Secondary: 0x23})
	}
}

// The symbolic write is offered on the controller and the boiler nodes as well.
func TestVaillantControllerAndBoilerHaveCommandRoutes(t *testing.T) {
	const controller, boiler = 0x15, 0x08
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(
			registry.DeviceInfo{Address: controller, Manufacturer: "Vaillant", DeviceID: "test-controller", SerialNumber: "test-controller"},
			registry.DeviceInfo{Address: boiler, Manufacturer: "Vaillant", DeviceID: "test-boiler", SerialNumber: "test-boiler"},
		),
		controller: controller, boilerAddress: boiler, source: 0x31, installationCtx: context.Background(),
	}
	var targets []byte
	p.registerNativeDevice = func(device NativeDevice) error {
		access, err := device.Command(context.Background())
		if err != nil || access.Source != 0x31 || device.HeatPump || device.ModuleFamily != 0 {
			t.Fatalf("command route = %+v, %+v, %v", access, device, err)
		}
		targets = append(targets, access.Target)
		return nil
	}
	draft := p.thermalDraftLocked()
	p.registerNativeDevices(draft, p.thermalStatement(draft))
	if string(targets) != string([]byte{controller, boiler}) {
		t.Fatalf("devices with a command route = %x", targets)
	}
}
