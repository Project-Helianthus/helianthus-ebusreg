package owner

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/types"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/systemconfig"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	"github.com/Project-Helianthus/helianthus-ebusreg/schema"
)

const (
	registerSystemPlane = "system"
	registerWriteMethod = "set_ext_register"
	registerReadMethod  = "get_ext_register"
)

// zoneRegisterFields are the fields SetZoneConfig accepts.
var zoneRegisterFields = map[string]systemconfig.ConfigFieldSpec{
	"heating_zone_operating_mode": {
		RegisterGroup: 3, RegisterAddr: zoneHeatingOpMode, ValueType: systemconfig.ValueEnumUint16,
		Enum: map[string]uint16{"off": 0, "auto": 1, "manual": 2},
	},
	"zone_room_temperature_setpoint_at_quick_veto":  controllerZoneFields["zone_room_temperature_setpoint_at_quick_veto"],
	"zone_quick_veto_time":                          controllerZoneFields["zone_quick_veto_time"],
	"heating_zone_room_manual_temperature_setpoint": controllerZoneFields["heating_zone_room_manual_temperature_setpoint"],
	"zone_room_temperature_setpoint_at_holiday":     controllerZoneFields["zone_room_temperature_setpoint_at_holiday"],
}

// stoppingContext is the context of a call that ends when its instance starts stopping. Done and Err
// read the signal themselves, so neither they nor a context derived afterwards wait for the watcher.
type stoppingContext struct {
	context.Context
	stopping <-chan struct{}
	cancel   context.CancelCauseFunc
}

func (c stoppingContext) settle() {
	select {
	case <-c.stopping:
		c.cancel(b503session.ErrTransportDown)
	default:
	}
}

func (c stoppingContext) Done() <-chan struct{} {
	c.settle()
	return c.Context.Done()
}

func (c stoppingContext) Err() error {
	c.settle()
	return c.Context.Err()
}

// BindStopping ends the call of ctx once stopping closes, which happens before the instance withdraws its
// source admission. An admission that ctx carries ends with it, for the call and for the read-back that a
// schedule write leaves running, so neither begins another bus exchange. The B503 session is reset before
// the call is cancelled, as Stop does itself a moment later: the session manager would otherwise answer a
// cancelled enable with a disable of its own. The caller must run the release.
func (a *Acquisition) BindStopping(ctx context.Context, stopping <-chan struct{}) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if stopping == nil {
		return ctx, func() {}
	}
	if admission := admissionFromContext(ctx); admission != nil {
		bound := *admission
		bound.generation = explorerSendContext{
			Context: context.WithValue(admission.generation, admissionDispatchKey{}, &bound), stopping: stopping,
		}
		ctx = context.WithValue(ctx, admissionDispatchKey{}, &bound)
	}
	derived, cancel := context.WithCancelCause(ctx)
	call := stoppingContext{derived, stopping, cancel}
	go func() {
		select {
		case <-stopping:
			if a.manager != nil {
				a.manager.ResetForRestart()
			}
			call.settle()
		case <-derived.Done():
		}
	}()
	return call, func() { cancel(nil) }
}

// SetCircuitConfig writes one heating circuit field through the system plane of the
// regulator at the first registered canonical address and confirms it by reading it back.
// A nil acquisition or a dispatch without an admission refuses a valid field.
func (a *Acquisition) SetCircuitConfig(ctx context.Context, index int, fieldName, rawValue string) ConfigWriteResult {
	return a.setRegisterConfig(ctx, "circuit", controllerCircuitFields, index, fieldName, rawValue)
}

// SetZoneConfig is SetCircuitConfig for one heating zone field.
func (a *Acquisition) SetZoneConfig(ctx context.Context, index int, fieldName, rawValue string) ConfigWriteResult {
	return a.setRegisterConfig(ctx, "zone", zoneRegisterFields, index, fieldName, rawValue)
}

func (a *Acquisition) setRegisterConfig(ctx context.Context, scope string, fields map[string]systemconfig.ConfigFieldSpec, index int, fieldName, rawValue string) ConfigWriteResult {
	if index < 0 || index > 0xFF {
		return registerWriteRefused(fmt.Errorf("circuit index out of range: %w", ebuserrors.ErrInvalidPayload))
	}
	spec, ok := fields[fieldName]
	if !ok {
		allowed := make([]string, 0, len(fields))
		for name := range fields {
			allowed = append(allowed, name)
		}
		sort.Strings(allowed)
		return registerWriteRefused(fmt.Errorf("unknown %s field %q (allowed: %s): %w", scope, fieldName, strings.Join(allowed, ", "), ebuserrors.ErrInvalidPayload))
	}
	source, err := a.registerSource(ctx)
	if err != nil {
		return registerWriteRefused(err)
	}
	payload, err := systemconfig.EncodeValue(spec, rawValue)
	if err != nil {
		return registerWriteRefused(err)
	}
	if spec.Group() == localCircuits.group && spec.Addr() == circuitFrostProtectionMode && !a.heatingCircuit(byte(index)) {
		return registerWriteRefused(fmt.Errorf("%s is documented for heating circuits only: %w", fieldName, ebuserrors.ErrInvalidPayload))
	}
	if err := a.writeRegister(ctx, source, spec, byte(index), payload); err != nil {
		return registerWriteRefused(err)
	}
	return ConfigWriteResult{Success: true}
}

func (a *Acquisition) heatingCircuit(instance byte) bool {
	a.poller.mu.Lock()
	defer a.poller.mu.Unlock()
	return activeHeatingCircuit(a.poller.circuits[instance])
}

func registerWriteRefused(err error) ConfigWriteResult {
	return ConfigWriteResult{Error: err.Error()}
}

// registerSource returns the source of the dispatch's admission. Source address zero is a valid
// initiator, so the presence of the admission decides, not its source byte.
func (a *Acquisition) registerSource(ctx context.Context) (byte, error) {
	admission := admissionFromContext(ctx)
	if a == nil || admission == nil || admission.owner != a {
		return 0, fmt.Errorf("source selection not active: %w", ebuserrors.ErrInvalidPayload)
	}
	return admission.source, nil
}

func (a *Acquisition) writeRegister(ctx context.Context, source byte, spec systemconfig.ConfigFieldSpec, instance byte, payload []byte) error {
	plane, err := a.regulatorSystemPlane()
	if err != nil {
		return err
	}
	selector := func() map[string]any {
		return map[string]any{
			"source": source, "opcode": systemconfig.OpcodeLocal,
			"group": spec.Group(), "instance": instance, "addr": spec.Addr(),
		}
	}
	write := selector()
	write["data"] = payload
	if _, err := a.substrate.Router.Invoke(ctx, plane, registerWriteMethod, write); err != nil {
		return fmt.Errorf("set_ext_register failed: %w", err)
	}
	result, err := a.substrate.Router.Invoke(ctx, plane, registerReadMethod, selector())
	if err != nil {
		return fmt.Errorf("get_ext_register failed: %w", err)
	}
	readback, err := registerReadback(result)
	if err != nil {
		return fmt.Errorf("write confirm failed: %w", err)
	}
	if err := systemconfig.ConfirmDecodableReadback(spec, readback); err != nil {
		return fmt.Errorf("write confirm failed: %w", err)
	}
	if !systemconfig.ConfigReadbackMatchesWrite(spec, payload, readback) {
		return fmt.Errorf("write confirm failed: read-back mismatch: %w", ebuserrors.ErrInvalidPayload)
	}
	return nil
}

// regulatorSystemPlane selects the regulator by its address alone; the device identity is not examined.
func (a *Acquisition) regulatorSystemPlane() (router.Plane, error) {
	if a.substrate.Registry == nil || a.substrate.Router == nil {
		return nil, fmt.Errorf("config mutation missing dependencies: %w", ebuserrors.ErrInvalidPayload)
	}
	for _, address := range systemconfig.CanonicalRegulatorTargetAddresses() {
		entry, ok := a.substrate.Registry.Lookup(address)
		if !ok || entry == nil {
			continue
		}
		plane, ok := namedPlane(entry.Planes(), registerSystemPlane)
		if !ok {
			return nil, fmt.Errorf("controller missing system plane: %w", ebuserrors.ErrInvalidPayload)
		}
		for _, name := range []string{registerWriteMethod, registerReadMethod} {
			if _, ok := namedMethod(plane.Methods(), name); !ok {
				return nil, fmt.Errorf("controller missing method %q: %w", name, ebuserrors.ErrInvalidPayload)
			}
		}
		routed, ok := plane.(router.Plane)
		if !ok {
			return nil, fmt.Errorf("controller system plane not routable: %w", ebuserrors.ErrInvalidPayload)
		}
		return routed, nil
	}
	return nil, fmt.Errorf("no heating regulator at canonical eBUS target addresses: %w", ebuserrors.ErrInvalidPayload)
}

// registerReadback takes the value bytes from the result of a routable plane, which decodes it in its own form.
func registerReadback(result any) ([]byte, error) {
	var value any
	var found bool
	switch values := result.(type) {
	case map[string]types.Value:
		value, found = values["value"].Value, values["value"].Valid
	case map[string]any:
		value = values["value"]
		found = value != nil
	default:
		return nil, fmt.Errorf("unexpected read result type %T: %w", result, ebuserrors.ErrInvalidPayload)
	}
	if !found {
		return nil, fmt.Errorf("read result missing value: %w", ebuserrors.ErrInvalidPayload)
	}
	payload, ok := registerBytes(value)
	if !ok || len(payload) == 0 {
		return nil, fmt.Errorf("read value missing payload bytes: %w", ebuserrors.ErrInvalidPayload)
	}
	return payload, nil
}

// registerBytes accepts bytes, hexadecimal text, and a slice or an array of whole numbers from 0 to 255.
func registerBytes(value any) ([]byte, bool) {
	if text, ok := value.(string); ok {
		payload, err := hex.DecodeString(strings.TrimSpace(text))
		return payload, err == nil
	}
	list := reflect.ValueOf(value)
	if list.Kind() != reflect.Slice && list.Kind() != reflect.Array {
		return nil, false
	}
	payload := make([]byte, list.Len())
	for i := range payload {
		var number float64
		switch entry := list.Index(i).Interface().(type) {
		case byte:
			number = float64(entry)
		case int:
			number = float64(entry)
		case int64:
			number = float64(entry)
		case float64:
			number = entry
		default:
			return nil, false
		}
		if !(number >= 0 && number <= 0xFF) || math.Trunc(number) != number {
			return nil, false
		}
		payload[i] = byte(number)
	}
	return payload, true
}

// InvokeMethod runs one router method of a registered device on the admitted source.
// It returns the decoded result. Every refusal and bus failure keeps its error for classification.
func (a *Acquisition) InvokeMethod(ctx context.Context, address int, planeName, methodName string, params any) (any, error) {
	source, err := a.registerSource(ctx)
	if err != nil {
		return nil, err
	}
	if a.substrate.Registry == nil || a.substrate.Router == nil {
		return nil, fmt.Errorf("graphql invoke missing dependencies: %w", ebuserrors.ErrInvalidPayload)
	}
	if address < 0 || address > 0xFF {
		return nil, fmt.Errorf("graphql query invalid address: %w", ebuserrors.ErrInvalidPayload)
	}
	arguments, ok := params.(map[string]any)
	if !ok && params != nil {
		return nil, fmt.Errorf("graphql invoke invalid params: %w", ebuserrors.ErrInvalidPayload)
	}
	if _, ok := arguments["source"]; ok {
		return nil, fmt.Errorf("graphql invoke field %q unsupported: %w", "source", ebuserrors.ErrInvalidPayload)
	}
	entry, ok := a.substrate.Registry.Lookup(byte(address))
	if !ok || entry == nil {
		return nil, fmt.Errorf("graphql invoke missing device 0x%02x: %w", address, ebuserrors.ErrInvalidPayload)
	}
	plane, ok := namedPlane(entry.Planes(), planeName)
	if !ok {
		return nil, fmt.Errorf("graphql invoke missing plane %q: %w", planeName, ebuserrors.ErrInvalidPayload)
	}
	routed, ok := plane.(router.Plane)
	if !ok {
		return nil, fmt.Errorf("graphql invoke plane %q not routable: %w", planeName, ebuserrors.ErrInvalidPayload)
	}
	method, ok := namedMethod(plane.Methods(), methodName)
	if !ok {
		return nil, fmt.Errorf("graphql invoke missing method %q: %w", methodName, ebuserrors.ErrInvalidPayload)
	}
	accepted, err := acceptMethodParams(method, arguments)
	if err != nil {
		return nil, err
	}
	accepted["source"] = source
	result, err := a.substrate.Router.Invoke(ctx, routed, methodName, accepted)
	if err != nil {
		return nil, err
	}
	return plainMethodResult(result), nil
}

func acceptMethodParams(method registry.Method, params map[string]any) (map[string]any, error) {
	if params == nil {
		params = map[string]any{}
	}
	template := method.Template()
	if template == nil {
		return nil, fmt.Errorf("graphql invoke missing template: %w", ebuserrors.ErrInvalidPayload)
	}
	if described, ok := template.(interface{ ParamSchema() schema.Schema }); ok {
		return acceptSchemaParams(described.ParamSchema(), params)
	}
	if builder, ok := template.(interface {
		Build(map[string]any) ([]byte, error)
	}); ok {
		if _, err := builder.Build(params); err == nil {
			return params, nil
		}
		whole := make(map[string]any, len(params))
		for name, value := range params {
			whole[name] = wholeNumber(value)
		}
		if _, err := builder.Build(whole); err != nil {
			return nil, fmt.Errorf("graphql invoke params invalid: %w", ebuserrors.ErrInvalidPayload)
		}
		return whole, nil
	}
	if len(params) > 0 {
		return nil, fmt.Errorf("graphql invoke unexpected params: %w", ebuserrors.ErrInvalidPayload)
	}
	return params, nil
}

func acceptSchemaParams(described schema.Schema, params map[string]any) (map[string]any, error) {
	accepted := make(map[string]any, len(described.Fields))
	for _, field := range described.Fields {
		if field.Type == nil {
			return nil, fmt.Errorf("graphql invoke field %q missing type: %w", field.Name, ebuserrors.ErrInvalidPayload)
		}
		value, ok := params[field.Name]
		if !ok {
			return nil, fmt.Errorf("graphql invoke field %q missing value: %w", field.Name, ebuserrors.ErrInvalidPayload)
		}
		if _, err := field.Type.Encode(value); err != nil {
			value = wholeNumber(value)
			if _, err := field.Type.Encode(value); err != nil {
				return nil, fmt.Errorf("graphql invoke field %q invalid value: %w", field.Name, ebuserrors.ErrInvalidPayload)
			}
		}
		accepted[field.Name] = value
	}
	for name := range params {
		if _, ok := accepted[name]; !ok {
			return nil, fmt.Errorf("graphql invoke field %q unexpected: %w", name, ebuserrors.ErrInvalidPayload)
		}
	}
	if _, err := described.Encode(accepted); err != nil {
		return nil, fmt.Errorf("graphql invoke params encode: %w", err)
	}
	return accepted, nil
}

// wholeNumber turns a decoded JSON number without a fraction into an integer.
func wholeNumber(value any) any {
	number, ok := value.(float64)
	if !ok || math.IsNaN(number) || math.Trunc(number) != number ||
		number > float64(math.MaxInt64) || number < float64(math.MinInt64) {
		return value
	}
	return int64(number)
}

func plainMethodResult(result any) any {
	values, ok := result.(map[string]types.Value)
	if !ok {
		return result
	}
	plain := make(map[string]any, len(values))
	for name, value := range values {
		if value.Valid {
			plain[name] = value.Value
		} else {
			plain[name] = nil
		}
	}
	return plain
}

func namedPlane(planes []registry.Plane, name string) (registry.Plane, bool) {
	for _, plane := range planes {
		if plane.Name() == name {
			return plane, true
		}
	}
	return nil, false
}

func namedMethod(methods []registry.Method, name string) (registry.Method, bool) {
	for _, method := range methods {
		if method.Name() == name {
			return method, true
		}
	}
	return nil, false
}
