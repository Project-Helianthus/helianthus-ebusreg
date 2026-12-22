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
		{"admission without a source", a, registerSite(a, 0), "source selection not active"},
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
