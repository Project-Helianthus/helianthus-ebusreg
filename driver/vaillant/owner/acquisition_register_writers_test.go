package owner

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/types"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	"github.com/Project-Helianthus/helianthus-ebusreg/schema"
)

// registerBus records the requests of a router and fails them.
type registerBus struct{ frames []protocol.Frame }

func (b *registerBus) Send(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	b.frames = append(b.frames, frame)
	return nil, ebuserrors.ErrNACK
}

type registerProvider struct{ planes []registry.Plane }

func (registerProvider) Name() string                                        { return "synthetic" }
func (registerProvider) Match(registry.DeviceInfo) bool                      { return true }
func (p registerProvider) CreatePlanes(registry.DeviceInfo) []registry.Plane { return p.planes }

type listedPlane struct {
	name    string
	methods []registry.Method
}

func (p listedPlane) Name() string               { return p.name }
func (p listedPlane) Methods() []registry.Method { return p.methods }

type routedPlane struct {
	listedPlane
	params []map[string]any
}

func (*routedPlane) Subscriptions() []router.Subscription { return nil }
func (*routedPlane) OnBroadcast(protocol.Frame) error     { return nil }
func (p *routedPlane) BuildRequest(_ registry.Method, params map[string]any) (protocol.Frame, error) {
	p.params = append(p.params, params)
	return protocol.Frame{Source: params["source"].(byte), Target: 0x15}, nil
}
func (*routedPlane) DecodeResponse(registry.Method, protocol.Frame, map[string]any) (any, error) {
	return nil, nil
}

type registerMethod struct {
	name     string
	template registry.FrameTemplate
}

func (m registerMethod) Name() string                        { return m.name }
func (registerMethod) ReadOnly() bool                        { return false }
func (m registerMethod) Template() registry.FrameTemplate    { return m.template }
func (registerMethod) ResponseSchema() schema.SchemaSelector { return schema.SchemaSelector{} }

type plainTemplate struct{}

func (plainTemplate) Primary() byte   { return 0xb5 }
func (plainTemplate) Secondary() byte { return 0x24 }

type schemaTemplate struct{ plainTemplate }

func (schemaTemplate) ParamSchema() schema.Schema {
	return schema.Schema{Fields: []schema.SchemaField{{Name: "count", Type: types.WORD{}}}}
}

func registerSite(a *Acquisition, source byte) context.Context {
	return context.WithValue(context.Background(), admissionDispatchKey{}, &admissionDispatch{owner: a, source: source})
}

func newRegisterSite(planes ...registry.Plane) (*Acquisition, *registerBus) {
	bus := &registerBus{}
	devices := registry.NewDeviceRegistry([]registry.PlaneProvider{registerProvider{planes}})
	devices.Register(registry.DeviceInfo{Address: 0x15})
	return NewAcquisition(Config{}, Substrate{Registry: devices, Router: router.NewBusEventRouter(bus)}), bus
}

func TestRegisterConfigRequiresTheCurrentAdmissionAndARoutableRegulator(t *testing.T) {
	write, read := registerMethod{registerWriteMethod, plainTemplate{}}, registerMethod{registerReadMethod, plainTemplate{}}
	both := []registry.Method{write, read}
	routed := func(name string, methods ...registry.Method) registry.Plane {
		return &routedPlane{listedPlane: listedPlane{name, methods}}
	}
	a, _ := newRegisterSite(routed("system", both...))
	other, _ := newRegisterSite(routed("system", both...))
	for _, tc := range []struct {
		name string
		a    *Acquisition
		ctx  context.Context
		want string
	}{
		{"no acquisition", nil, registerSite(nil, 0x31), "source selection not active"},
		{"no admission", a, context.Background(), "source selection not active"},
		{"admission of another acquisition", a, registerSite(other, 0x31), "source selection not active"},
		{"no registry", NewAcquisition(Config{}, Substrate{}), nil, "config mutation missing dependencies"},
		{"no system plane", registerAcquisition(routed("heating", both...)), nil, "controller missing system plane"},
		{"no write method", registerAcquisition(routed("system", read)), nil, `controller missing method "set_ext_register"`},
		{"no read method", registerAcquisition(routed("system", write)), nil, `controller missing method "get_ext_register"`},
		{"not routable", registerAcquisition(listedPlane{"system", both}), nil, "controller system plane not routable"},
	} {
		ctx := tc.ctx
		if ctx == nil {
			ctx = registerSite(tc.a, 0x31)
		}
		want := ConfigWriteResult{Error: tc.want + ": " + ebuserrors.ErrInvalidPayload.Error()}
		if got := tc.a.SetCircuitConfig(ctx, 0, "circuit_heating_curve_factor", "1.2"); got != want {
			t.Errorf("%s: circuit = %+v, want %+v", tc.name, got, want)
		}
		if got := tc.a.SetZoneConfig(ctx, 0, "zone_quick_veto_time", "2"); got != want {
			t.Errorf("%s: zone = %+v, want %+v", tc.name, got, want)
		}
	}
}

func registerAcquisition(planes ...registry.Plane) *Acquisition {
	a, _ := newRegisterSite(planes...)
	return a
}

// Source address zero is a valid initiator: the admission, not its source byte, permits a send.
func TestRegisterOperationsSendFromAnAdmittedZeroSource(t *testing.T) {
	a, bus := newRegisterSite(&routedPlane{listedPlane: listedPlane{"system", []registry.Method{
		registerMethod{registerWriteMethod, plainTemplate{}}, registerMethod{registerReadMethod, plainTemplate{}},
	}}})
	refused := func(result ConfigWriteResult) error { return errors.New(result.Error) }
	for name, send := range map[string]func(context.Context) error{
		"circuit write": func(ctx context.Context) error {
			return refused(a.SetCircuitConfig(ctx, 0, "circuit_heating_curve_factor", "1.2"))
		},
		"zone write": func(ctx context.Context) error {
			return refused(a.SetZoneConfig(ctx, 0, "zone_quick_veto_time", "2"))
		},
		"generic invocation": func(ctx context.Context) error {
			_, err := a.InvokeMethod(ctx, 0x15, "system", registerReadMethod, nil)
			return err
		},
	} {
		bus.frames = nil
		err := send(registerSite(a, 0))
		if len(bus.frames) != 1 || bus.frames[0].Source != 0 || !strings.Contains(err.Error(), ebuserrors.ErrNACK.Error()) {
			t.Errorf("%s = %v, frames %v, want one refused frame from 0x00", name, err, bus.frames)
		}
	}
}

func TestInvokeMethodChecksParamsAgainstTheMethodTemplate(t *testing.T) {
	plane := &routedPlane{listedPlane: listedPlane{"synthetic", []registry.Method{
		registerMethod{"described", schemaTemplate{}}, registerMethod{"plain", plainTemplate{}}, registerMethod{"none", nil},
	}}}
	a, bus := newRegisterSite(plane)
	for _, tc := range []struct {
		method string
		params any
		want   string
	}{
		{"described", map[string]any{"count": 7.0}, ""},
		{"described", map[string]any{"count": 7.5}, `field "count" invalid value`},
		{"described", map[string]any{}, `field "count" missing value`},
		{"described", nil, `field "count" missing value`},
		{"described", map[string]any{"count": 7.0, "other": 1.0}, `field "other" unexpected`},
		{"plain", nil, ""},
		{"plain", map[string]any{"count": 7.0}, "unexpected params"},
		{"none", nil, "missing template"},
	} {
		plane.params, bus.frames = nil, nil
		_, err := a.InvokeMethod(registerSite(a, 0x31), 0x15, "synthetic", tc.method, tc.params)
		if tc.want != "" {
			if !errors.Is(err, ebuserrors.ErrInvalidPayload) || !strings.Contains(err.Error(), tc.want) || len(bus.frames) != 0 {
				t.Errorf("%s %v = %v after %d frames, want %q", tc.method, tc.params, err, len(bus.frames), tc.want)
			}
			continue
		}
		want := map[string]any{"source": byte(0x31)}
		if tc.params != nil {
			want["count"] = int64(7)
		}
		if !errors.Is(err, ebuserrors.ErrNACK) || len(bus.frames) != 1 || bus.frames[0].Source != 0x31 {
			t.Errorf("%s %v = %v, frames %v, want one refused frame from 0x31", tc.method, tc.params, err, bus.frames)
		} else if !reflect.DeepEqual(plane.params[0], want) {
			t.Errorf("%s params = %#v, want %#v", tc.method, plane.params[0], want)
		}
	}
	if _, err := NewAcquisition(Config{}, Substrate{}).InvokeMethod(context.Background(), 0x15, "synthetic", "plain", nil); err == nil ||
		!strings.Contains(err.Error(), "source selection not active") {
		t.Errorf("invoke without an admission = %v", err)
	}
	bare := NewAcquisition(Config{}, Substrate{})
	if _, err := bare.InvokeMethod(registerSite(bare, 0x31), 0x15, "synthetic", "plain", nil); err == nil ||
		!strings.Contains(err.Error(), "missing dependencies") {
		t.Errorf("invoke without a registry = %v", err)
	}
}

// answeringBus accepts every request.
type answeringBus struct{ sent int }

func (b *answeringBus) Send(context.Context, protocol.Frame) (*protocol.Frame, error) {
	b.sent++
	return &protocol.Frame{}, nil
}

// decodedPlane is a routable plane that decodes every response to the same result.
type decodedPlane struct {
	*routedPlane
	result any
}

func (p decodedPlane) DecodeResponse(registry.Method, protocol.Frame, map[string]any) (any, error) {
	return p.result, nil
}

func TestRegisterConfigAcceptsEveryDecodedFormOfTheReadback(t *testing.T) {
	const missing, noBytes = "read result missing value", "read value missing payload bytes"
	for _, tc := range []struct {
		name   string
		result any
		want   string
	}{
		{"typed bytes", map[string]types.Value{"value": {Value: []byte{2, 0}, Valid: true}}, ""},
		{"typed text", map[string]types.Value{"value": {Value: "0200", Valid: true}}, ""},
		{"plain bytes", map[string]any{"value": []byte{2, 0}}, ""},
		{"plain text", map[string]any{"value": " 0200 "}, ""},
		{"plain list", map[string]any{"value": []any{byte(2), 0.0}}, ""},
		{"plain integers", map[string]any{"value": []int{2, 0}}, ""},
		{"plain wide integers", map[string]any{"value": []int64{2, 0}}, ""},
		{"plain array", map[string]any{"value": [2]byte{2, 0}}, ""},
		{"other bytes", map[string]any{"value": []byte{1, 0}}, "read-back mismatch"},
		{"typed without a value", map[string]types.Value{"value": {}}, missing},
		{"typed empty value", map[string]types.Value{"value": {Valid: true}}, noBytes},
		{"plain without a value", map[string]any{}, missing},
		{"plain null", map[string]any{"value": nil}, missing},
		{"no bytes", map[string]any{"value": []byte{}}, noBytes},
		{"no hexadecimal text", map[string]any{"value": "two"}, noBytes},
		{"fraction", map[string]any{"value": []any{2.5, 0.0}}, noBytes},
		{"out of range", map[string]any{"value": []int{256, 0}}, noBytes},
		{"list of text", map[string]any{"value": []string{"2", "0"}}, noBytes},
		{"number", map[string]any{"value": 2}, noBytes},
		{"no object", []byte{2, 0}, "unexpected read result type []uint8"},
	} {
		plane := decodedPlane{&routedPlane{listedPlane: listedPlane{"system", []registry.Method{
			registerMethod{registerWriteMethod, plainTemplate{}}, registerMethod{registerReadMethod, plainTemplate{}},
		}}}, tc.result}
		devices := registry.NewDeviceRegistry([]registry.PlaneProvider{registerProvider{[]registry.Plane{plane}}})
		devices.Register(registry.DeviceInfo{Address: 0x15})
		bus := &answeringBus{}
		a := NewAcquisition(Config{}, Substrate{Registry: devices, Router: router.NewBusEventRouter(bus)})
		var want ConfigWriteResult
		if want.Success = tc.want == ""; !want.Success {
			want.Error = "write confirm failed: " + tc.want + ": " + ebuserrors.ErrInvalidPayload.Error()
		}
		got := a.SetCircuitConfig(registerSite(a, 0x31), 0, "circuit_room_temperature_influence_mode", "thermostat")
		if got != want || bus.sent != 2 {
			t.Errorf("circuit, %s: %+v after %d requests, want %+v after 2", tc.name, got, bus.sent, want)
		}
		if got := a.SetZoneConfig(registerSite(a, 0x31), 0, "heating_zone_operating_mode", "manual"); got != want {
			t.Errorf("zone, %s: %+v, want %+v", tc.name, got, want)
		}
	}
}

// The stopping signal ends a bound call, what is derived from it and the read-back it leaves running at
// once, while the admission that they share stays in place.
func TestBindStoppingEndsTheCallBeforeTheAdmissionIsWithdrawn(t *testing.T) {
	a := NewAcquisition(Config{}, Substrate{})
	a.Admit(0x31, 0x36)
	sent := 0
	a.poller.sendFrameFn = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
		sent++
		return &protocol.Frame{}, nil
	}
	send := func(ctx context.Context) error {
		_, err := a.poller.sendSemanticFrame(ctx, protocol.Frame{Source: 0x31})
		return err
	}
	dispatch, cancel := a.AdmissionContext(context.Background())
	defer cancel()
	stopping := make(chan struct{})
	call, release := a.BindStopping(dispatch, stopping)
	defer release()
	attempt, cancelAttempt := context.WithCancel(call)
	defer cancelAttempt()
	readback := scheduleReadbackContext(call)
	bound := map[string]context.Context{"call": call, "attempt": attempt, "read-back": readback}
	for name, ctx := range bound {
		if err := send(ctx); err != nil {
			t.Errorf("%s before the signal: %v", name, err)
		}
	}
	sent = 0
	close(stopping)
	for name, ctx := range bound {
		if err := send(ctx); !errors.Is(err, errRawFrameSourceNotAdmitted) {
			t.Errorf("%s after the signal: %v", name, err)
		}
	}
	later, cancelLater := context.WithCancel(call)
	defer cancelLater()
	if call.Err() == nil || later.Err() == nil || !errors.Is(context.Cause(later), b503session.ErrTransportDown) {
		t.Errorf("call = %v, a later attempt = %v because of %v", call.Err(), later.Err(), context.Cause(later))
	}
	if sent != 0 || dispatch.Err() != nil {
		t.Errorf("sent %d frames, admission = %v; want none and a live admission", sent, dispatch.Err())
	}

	unbound, releaseUnbound := a.BindStopping(dispatch, nil)
	defer releaseUnbound()
	if unbound != dispatch {
		t.Error("a call without a signal was changed")
	}
}
