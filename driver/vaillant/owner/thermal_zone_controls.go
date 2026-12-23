package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log"
	"math"
	"math/big"
	"slices"
	"strconv"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/systemconfig"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/writes"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

const (
	// zoneSpecialFunctionState reports the running special function of a zone.
	zoneSpecialFunctionState = uint16(0x001B)

	// The quick veto state codes of zoneSpecialFunctionState.
	zoneStateNone      = byte(0)
	zoneStateQuickVeto = byte(4)

	// The mode commands written to zoneSpecialFunction.
	zoneCommandEndVeto   = byte(0)
	zoneCommandQuickVeto = byte(3)
)

// zoneControl is what the mode and hold owners of one zone share.
type zoneControl struct {
	route   controllerConfigRoute
	session semdriver.Session
	zone    byte
}

type zoneModeOwner struct{ zoneControl }

// zoneHoldOwner writes the quick veto. hasDuration selects the controller
// family whose quick veto takes a duration.
type zoneHoldOwner struct {
	zoneControl
	hasDuration bool
}

func (z zoneControl) selector(register uint16) input.B524Selector {
	return input.B524Selector{Opcode: localZones.opcode, Group: localZones.group, Instance: z.zone, Register: register, Operation: input.OperationRead}
}

func (z zoneControl) current(ctx context.Context, writable bool, registers ...uint16) bool {
	for _, register := range registers {
		if !z.route.current(ctx, z.selector(register), writable) {
			return false
		}
	}
	p := z.route.poller
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.installationSession == z.session &&
		p.thermalBindingWitnesses[thermalBindingPosition{group: localZones.group, instance: z.zone}] == z.route.witness
}

// thermalZoneControls returns the mode and quick veto owners of the zones whose
// registers the controller reported as writable. It sends nothing.
func (p *vaillantSemanticPoller) thermalZoneControls(ctx context.Context, session semdriver.Session, target byte, statement heat.Statement) (modes, holds map[byte]semdriver.Executor) {
	if p.bus == nil || len(statement.ZoneBindings) == 0 {
		return nil, nil
	}
	witness := p.nativeDeviceWitness(target)
	route := (boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}).route()
	if route.witness != witness || route.installation == nil {
		return nil, nil
	}
	device, ok := p.reg.LookupEntrySnapshot(target)
	if !ok {
		return nil, nil
	}
	family := controllerCodebookFamily(device)
	modes, holds = make(map[byte]semdriver.Executor), make(map[byte]semdriver.Executor)
	for _, zone := range statement.ZoneBindings {
		control := zoneControl{route: route, session: session, zone: zone}
		if control.current(ctx, true, zoneHeatingOpMode) {
			modes[zone] = zoneModeOwner{control}
		}
		if (family == "controller-700" || family == "controller-720") && control.current(ctx, true, zoneQuickVetoTemp) {
			holds[zone] = zoneHoldOwner{zoneControl: control, hasDuration: family == "controller-720"}
		}
	}
	return modes, holds
}

// refreshZoneHoldState reads the quick veto state of a zone that can be offered
// a hold. The register sweep alone does not renew the reading in time.
func (p *vaillantSemanticPoller) refreshZoneHoldState(ctx context.Context, zone byte) {
	p.mu.Lock()
	session, target := p.installationSession, p.controller
	p.mu.Unlock()
	if p.bus == nil || p.reg == nil || session == nil || target == 0 {
		return
	}
	witness := p.nativeDeviceWitness(target)
	control := zoneControl{route: (boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}).route(), session: session, zone: zone}
	if control.route.witness != witness || !control.route.current(ctx, control.selector(zoneQuickVetoTemp), true) {
		return
	}
	p.readMu.Lock()
	defer p.readMu.Unlock()
	control.route.readSetting(ctx, p.bus, control.selector(zoneSpecialFunctionState))
}

// zoneHoldFreshnessLocked keeps the quick veto state of a zone with a writable
// quick veto fresh from one state poll to the next, with one interval to spare.
func (p *vaillantSemanticPoller) zoneHoldFreshnessLocked(selector input.B524Selector, witness registry.QualifiedIdentityWitness, fresh time.Duration) time.Duration {
	if selector.Opcode != localZones.opcode || selector.Group != localZones.group || selector.Register != zoneSpecialFunctionState {
		return fresh
	}
	setpoint := zoneControl{zone: selector.Instance}.selector(zoneQuickVetoTemp)
	if p.controllerWriteWitnesses[setpoint].witness != witness {
		return fresh
	}
	return max(fresh, 2*p.stateInterval)
}

// refuseSetting ends a request before anything is written. The operation
// result carries no driver text, so the reason is also logged.
func refuseSetting(reason string) (semdriver.Completion, error) {
	log.Printf("thermal setting refused: %s", reason)
	return semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}, errors.New(reason)
}

func symbolArgumentToken(value semreg.Value) string {
	if value.Kind != semreg.ValueSymbol || value.Symbol == nil {
		return ""
	}
	return value.Symbol.Token
}

// Execute writes the zone mode. Only off and auto have a code with the same
// meaning on the controller; every other mode is refused.
func (z zoneModeOwner) Execute(ctx context.Context, dispatch semdriver.Dispatch) (semdriver.Completion, error) {
	request := dispatch.Request
	if request.Operation.ID != "thermal.operation.set_zone_mode" || len(request.Arguments) != 1 || request.Arguments[0].ID != "thermal.mode.zone" {
		return refuseSetting("not a zone mode request")
	}
	token := symbolArgumentToken(request.Arguments[0].Value)
	if token != "off" && token != "auto" {
		return refuseSetting("the controller has no counterpart of zone mode " + strconv.Quote(token))
	}
	p := z.route.poller
	return p.runThermalSetting(ctx, z.route.installation, z.session, dispatch,
		func(ctx context.Context) bool { return z.current(ctx, false, zoneHeatingOpMode) },
		func(ctx context.Context) (semdriver.Completion, time.Time) { return z.exchange(ctx, dispatch, token) })
}

func (z zoneModeOwner) exchange(ctx context.Context, dispatch semdriver.Dispatch, token string) (semdriver.Completion, time.Time) {
	p := z.route.poller
	p.readMu.Lock()
	defer p.readMu.Unlock()
	refused := semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}
	selector := z.selector(zoneHeatingOpMode)
	// The frame is the one the native method of this setting sends.
	encoded, err := p.encodeControllerConfig("set_zone_config", &z.zone, "heating_zone_operating_mode", token)
	if err != nil || len(encoded) != 1 {
		return refused, time.Time{}
	}
	if !settingDispatchCurrent(ctx, z.session, dispatch) || !z.route.refreshWriteWitness(ctx, p.bus, selector) {
		return refused, time.Time{}
	}
	var at time.Time
	completion := writes.ExecuteSetting(ctx, p.bus, dispatch, func() writes.Owner {
		return z.route.settingOwner(z.current(ctx, true, zoneHeatingOpMode), dispatch)
	}, []protocol.Frame{z.route.writeFrame(encoded[0])}, func(ctx context.Context) (operation.ReadbackRelation, bool) {
		value, readAt, ok := z.route.readSetting(ctx, p.bus, selector)
		if !ok {
			return operation.ReadbackInconclusive, false
		}
		at = readAt
		if !bytes.Equal(value, encoded[0].payload) {
			return operation.ReadbackContradicts, true
		}
		return operation.ReadbackConfirms, true
	})
	return completion, at
}

// holdRequest is the requested quick veto. duration is in seconds and setpoint
// in kelvin; nil leaves the value the controller reports.
type holdRequest struct {
	on                 bool
	duration, setpoint *big.Rat
}

func parseHoldRequest(request semdriver.OperationRequest) (holdRequest, bool) {
	var hold holdRequest
	stated := false
	if request.Operation.ID != "thermal.operation.set_hold" {
		return hold, false
	}
	for _, argument := range request.Arguments {
		switch argument.ID {
		case "thermal.hold.state":
			token := symbolArgumentToken(argument.Value)
			if token != "on" && token != "off" {
				return hold, false
			}
			hold.on, stated = token == "on", true
		case "thermal.hold.duration", "thermal.hold.setpoint":
			unit := semreg.DefinitionID("unit.second")
			target := &hold.duration
			if argument.ID == "thermal.hold.setpoint" {
				unit, target = "unit.kelvin", &hold.setpoint
			}
			quantity := argument.Value.Quantity
			if quantity == nil || quantity.Unit != unit {
				return hold, false
			}
			number, ok := new(big.Rat).SetString(string(quantity.Number.Coefficient) + "e" + strconv.FormatInt(int64(quantity.Number.Exponent10), 10))
			if !ok {
				return hold, false
			}
			*target = number
		default:
			return hold, false
		}
	}
	return hold, stated
}

// Execute starts or ends the quick veto of the zone. The write sequences come
// from published sources and are candidates: no bus confirms them. The read of
// the special function state decides whether a request took effect.
func (z zoneHoldOwner) Execute(ctx context.Context, dispatch semdriver.Dispatch) (semdriver.Completion, error) {
	hold, ok := parseHoldRequest(dispatch.Request)
	switch {
	case !ok:
		return refuseSetting("not a hold request")
	case !hold.on && (hold.duration != nil || hold.setpoint != nil):
		return refuseSetting("ending a hold takes no duration and no setpoint")
	case hold.duration != nil && !z.hasDuration:
		return refuseSetting("the quick veto of this controller family has no duration")
	}
	var reason error
	p := z.route.poller
	completion, err := p.runThermalSetting(ctx, z.route.installation, z.session, dispatch,
		func(ctx context.Context) bool { return z.current(ctx, false, zoneQuickVetoTemp) },
		func(ctx context.Context) (semdriver.Completion, time.Time) {
			completion, at, err := z.exchange(ctx, dispatch, hold)
			reason = err
			return completion, at
		})
	if reason != nil {
		return refuseSetting(reason.Error())
	}
	return completion, err
}

// holdWrites returns the registers of the sequence in bus order. An error
// names why nothing may be written.
func (z zoneHoldOwner) holdWrites(ctx context.Context, hold holdRequest) ([]controllerConfigWrite, error) {
	command := func(value byte) controllerConfigWrite {
		spec := systemconfig.ConfigFieldSpec{RegisterGroup: localZones.group, RegisterAddr: zoneSpecialFunction}
		return newControllerConfigWrite(spec, z.zone, []byte{value})
	}
	if !hold.on {
		return []controllerConfigWrite{command(zoneCommandEndVeto)}, nil
	}
	p := z.route.poller
	live := writes.Owner{Origin: z.route.source, Controller: z.route.target}
	var kelvinOffset = big.NewRat(27315, 100)
	setpoint, err := z.holdValue(ctx, "zone_room_temperature_setpoint_at_quick_veto", hold.setpoint,
		func(number *big.Rat) *big.Rat { return new(big.Rat).Sub(number, kelvinOffset) },
		func(ctx context.Context) (*semdriver.ValueLimits, *big.Rat, error) {
			limits, _, err := writes.QueryQuickVetoSetpointLimits(ctx, p.bus, live, z.zone)
			return limits, hold.setpoint, err
		})
	if err != nil {
		return nil, err
	}
	if !z.hasDuration {
		return []controllerConfigWrite{setpoint, command(zoneCommandQuickVeto)}, nil
	}
	hours := func(seconds *big.Rat) *big.Rat { return new(big.Rat).Quo(seconds, big.NewRat(3600, 1)) }
	duration, err := z.holdValue(ctx, "zone_quick_veto_time", hold.duration, hours,
		func(ctx context.Context) (*semdriver.ValueLimits, *big.Rat, error) {
			limits, _, err := writes.QueryQuickVetoDurationLimits(ctx, p.bus, live, z.zone)
			return limits, hours(hold.duration), err
		})
	if err != nil {
		return nil, err
	}
	return []controllerConfigWrite{setpoint, duration}, nil
}

// holdValue encodes one float32 register of the quick veto. A requested value
// is converted once and checked against the description of the register. A
// request without one repeats the value the controller reports.
func (z zoneHoldOwner) holdValue(ctx context.Context, field string, requested *big.Rat, convert func(*big.Rat) *big.Rat,
	describe func(context.Context) (*semdriver.ValueLimits, *big.Rat, error),
) (controllerConfigWrite, error) {
	p := z.route.poller
	spec := controllerZoneFields[field]
	if requested == nil {
		value, _, ok := z.route.readSetting(ctx, p.bus, z.selector(spec.Addr()))
		if !ok || len(value) != 4 || !finiteFloat32(value) {
			return controllerConfigWrite{}, errors.New(field + " is unknown")
		}
		return newControllerConfigWrite(spec, z.zone, slices.Clone(value)), nil
	}
	reqCtx, cancel := context.WithTimeout(ctx, z.route.timeout())
	defer cancel()
	// An unanswered description states no range.
	limits, compared, _ := describe(reqCtx)
	if outsideStatedRange(compared, limits) {
		return controllerConfigWrite{}, errors.New(field + " is outside the range the controller states")
	}
	native, _ := convert(requested).Float32()
	payload := binary.LittleEndian.AppendUint32(nil, math.Float32bits(native))
	if !finiteFloat32(payload) {
		return controllerConfigWrite{}, errors.New(field + " has no register value")
	}
	return newControllerConfigWrite(spec, z.zone, payload), nil
}

func finiteFloat32(payload []byte) bool {
	value := float64(math.Float32frombits(binary.LittleEndian.Uint32(payload)))
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func outsideStatedRange(value *big.Rat, limits *semdriver.ValueLimits) bool {
	if limits == nil {
		return false
	}
	compare := func(bound *semreg.Quantity) (int, bool) {
		if bound == nil {
			return 0, false
		}
		number, ok := new(big.Rat).SetString(string(bound.Number.Coefficient) + "e" + strconv.FormatInt(int64(bound.Number.Exponent10), 10))
		if !ok {
			return 0, false
		}
		return value.Cmp(number), true
	}
	if sign, ok := compare(limits.Min); ok && sign < 0 {
		return true
	}
	sign, ok := compare(limits.Max)
	return ok && sign > 0
}

func (z zoneHoldOwner) exchange(ctx context.Context, dispatch semdriver.Dispatch, hold holdRequest) (semdriver.Completion, time.Time, error) {
	p := z.route.poller
	p.readMu.Lock()
	defer p.readMu.Unlock()
	refused := semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}
	if !settingDispatchCurrent(ctx, z.session, dispatch) {
		return refused, time.Time{}, nil
	}
	sequence, err := z.holdWrites(ctx, hold)
	if err != nil {
		return refused, time.Time{}, err
	}
	frames := make([]protocol.Frame, 0, len(sequence))
	registers := make([]uint16, 0, len(sequence))
	for _, write := range sequence {
		if !z.route.refreshWriteWitness(ctx, p.bus, write.selector) {
			return refused, time.Time{}, nil
		}
		frames = append(frames, z.route.writeFrame(write))
		registers = append(registers, write.selector.Register)
	}
	want := zoneStateNone
	if hold.on {
		want = zoneStateQuickVeto
	}
	var at time.Time
	completion := writes.ExecuteSetting(ctx, p.bus, dispatch, func() writes.Owner {
		return z.route.settingOwner(z.current(ctx, true, registers...), dispatch)
	}, frames, func(ctx context.Context) (operation.ReadbackRelation, bool) {
		// The written values are read first, so their facts show the reply.
		held := true
		for _, write := range sequence {
			if write.selector.Register == zoneSpecialFunction {
				continue
			}
			value, _, ok := z.route.readSetting(ctx, p.bus, write.selector)
			held = held && ok && bytes.Equal(value, write.payload)
		}
		value, readAt, ok := z.route.readSetting(ctx, p.bus, z.selector(zoneSpecialFunctionState))
		if !ok {
			return operation.ReadbackInconclusive, false
		}
		at = readAt
		if value[0] != want {
			return operation.ReadbackContradicts, true
		}
		return operation.ReadbackConfirms, held
	})
	return completion, at, nil
}
