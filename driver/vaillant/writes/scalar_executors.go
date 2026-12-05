package writes

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/big"
	"strings"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/systemconfig"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// Transport sends retries for reads and a single attempt for writes.
type Transport interface {
	Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error)
	SendOnce(ctx context.Context, frame protocol.Frame) (protocol.RequestDelivery, *protocol.Frame, error)
}

// Owner is the live setting owner rechecked immediately before a send.
type Owner struct {
	Admitted   bool
	Generation semreg.Uint64
	Epoch      semreg.SourceEpochID
	Source     semreg.SourceID
	Origin     byte
	Controller byte
	Instances  map[semreg.NativeBindingID]byte
}

// Scalar is the setting-owner executor for one admitted scalar operation.
// Execute is safe for concurrent use when Transport and the owner callback are.
type Scalar struct {
	transport Transport
	owner     func() Owner
	observe   func([]byte)
}

// NewScalar returns an executor that sends through transport.
func NewScalar(transport Transport, owner func() Owner) *Scalar {
	return &Scalar{transport: transport, owner: owner}
}

// NewObservedScalar retains the exact readback for publication by its owner.
func NewObservedScalar(transport Transport, owner func() Owner, observe func([]byte)) *Scalar {
	return &Scalar{transport: transport, owner: owner, observe: observe}
}

// Execute sends one local write of an admitted scalar and reads that selector
// once. A dispatch that is not admitted, not scalar, or not encodable sends
// nothing.
func (s *Scalar) Execute(ctx context.Context, dispatch semdriver.Dispatch) (semdriver.Completion, error) {
	if s == nil || s.transport == nil || s.owner == nil || ctx == nil || ctx.Err() != nil {
		return noContact(), nil
	}
	row, payload, live, instance, ok := s.prepare(dispatch)
	if !ok {
		return noContact(), nil
	}
	return s.exchange(ctx, dispatch, row, payload, live, instance), nil
}

func (s *Scalar) prepare(dispatch semdriver.Dispatch) (Row, []byte, Owner, byte, bool) {
	row, ok := Operation(string(dispatch.Request.Operation.ID))
	if !ok || row.Form != "scalar" || row.Selector.Family != "local" {
		return Row{}, nil, Owner{}, 0, false
	}
	payload, ok := encodeArgument(row, dispatch.Request.Arguments)
	if !ok {
		return Row{}, nil, Owner{}, 0, false
	}
	live := s.owner()
	instance, ok := admittedInstance(row, dispatch, live)
	if !ok {
		return Row{}, nil, Owner{}, 0, false
	}
	checked := s.owner()
	if !sameRoute(row, dispatch, live, checked, instance) {
		return Row{}, nil, Owner{}, 0, false
	}
	return row, payload, checked, instance, true
}

func admittedInstance(row Row, dispatch semdriver.Dispatch, live Owner) (byte, bool) {
	if !live.Admitted || live.Origin == 0 || live.Controller == 0 || !sameFence(live, dispatch) {
		return 0, false
	}
	if row.Selector.Instance == "binding" {
		binding, ok := bindingOf(dispatch)
		if !ok {
			return 0, false
		}
		instance, present := live.Instances[binding]
		return instance, present
	}
	return parseByte(row.Selector.Instance)
}

func sameRoute(row Row, dispatch semdriver.Dispatch, previous, current Owner, instance byte) bool {
	bound, ok := admittedInstance(row, dispatch, current)
	return ok && bound == instance && current.Origin == previous.Origin && current.Controller == previous.Controller
}

func sameFence(live Owner, dispatch semdriver.Dispatch) bool {
	if live.Generation == "" || dispatch.Request.ExpectedDriverGeneration == "" || dispatch.Guard.DriverGeneration == "" {
		return false
	}
	if live.Generation != dispatch.Request.ExpectedDriverGeneration || live.Generation != dispatch.Guard.DriverGeneration {
		return false
	}
	if live.Epoch == "" || dispatch.Request.ExpectedSourceEpochID == "" || dispatch.Guard.SourceEpochID == "" {
		return false
	}
	if live.Epoch != dispatch.Request.ExpectedSourceEpochID || live.Epoch != dispatch.Guard.SourceEpochID {
		return false
	}
	return live.Source != "" && live.Source == dispatch.Guard.SourceID
}

func bindingOf(dispatch semdriver.Dispatch) (semreg.NativeBindingID, bool) {
	guard := dispatch.Guard.BindingID
	request := dispatch.Request.BindingID
	if guard != "" && request != "" && guard != request {
		return "", false
	}
	if guard != "" {
		return guard, true
	}
	return request, request != ""
}

func (s *Scalar) exchange(ctx context.Context, dispatch semdriver.Dispatch, row Row, payload []byte, live Owner, instance byte) semdriver.Completion {
	numbers, ok := parseSelector(row.Selector)
	if !ok || ctx.Err() != nil {
		return noContact()
	}
	write, ok := localFrame(live, numbers, instance, true, payload)
	if !ok {
		return noContact()
	}
	start := time.Now()
	delivery, _, err := s.transport.SendOnce(ctx, write)
	proof := dispatchDelivery(start, deliveryState(delivery))
	var ack operation.AckState
	complete := func(result semdriver.Completion) semdriver.Completion {
		result.Dispatch = proof
		result.Acknowledgement = writeAcknowledgement(proof, ack)
		return result
	}
	switch proof.Delivery {
	case operation.DeliveryNotSent:
		return complete(noContact())
	case operation.DeliveryUnknown:
		return complete(semdriver.Completion{Outcome: operation.OutcomeIndeterminate})
	}
	if errors.Is(err, ebuserrors.ErrNACK) {
		ack = operation.AckRejected
		return complete(semdriver.Completion{Outcome: operation.OutcomeNoEffect})
	}
	// The OP02 application write status values are unqualified. Only the
	// transport NACK is definitive here, and all other sent outcomes need readback.
	if ctx.Err() != nil || !sameRoute(row, dispatch, live, s.owner(), instance) {
		return complete(afterWrite(operation.ReadbackInconclusive, false))
	}
	read, ok := localFrame(live, numbers, instance, false, nil)
	if !ok {
		return complete(afterWrite(operation.ReadbackInconclusive, false))
	}
	readResponse, err := s.transport.Send(ctx, read)
	if err != nil || readResponse == nil || ctx.Err() != nil || !sameRoute(row, dispatch, live, s.owner(), instance) {
		return complete(afterWrite(operation.ReadbackInconclusive, false))
	}
	relation, decisive := compareRead(numbers, instance, payload, readResponse.Data)
	if decisive && s.observe != nil {
		s.observe(readResponse.Data)
	}
	completion := afterWrite(relation, decisive)
	binding, _ := bindingOf(dispatch)
	completion.Readback = &operation.Readback{
		Relation:         relation,
		BindingID:        binding,
		SourceID:         live.Source,
		SourceEpochID:    live.Epoch,
		DriverGeneration: live.Generation,
	}
	return complete(completion)
}

func afterWrite(relation operation.ReadbackRelation, decisive bool) semdriver.Completion {
	switch {
	case decisive && relation == operation.ReadbackConfirms:
		return semdriver.Completion{Outcome: operation.OutcomeApplied}
	case decisive && relation == operation.ReadbackContradicts:
		return semdriver.Completion{Outcome: operation.OutcomeConflict}
	default:
		return semdriver.Completion{Outcome: operation.OutcomeIndeterminate}
	}
}

func noContact() semdriver.Completion {
	return semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}
}

func localFrame(live Owner, numbers selectorNumbers, instance byte, write bool, payload []byte) (protocol.Frame, bool) {
	access := byte(0x00)
	if write {
		access = 0x01
	}
	data := []byte{numbers.opcode, access, numbers.group, instance, byte(numbers.register), byte(numbers.register >> 8)}
	if write {
		data = append(data, payload...)
	}
	return protocol.Frame{
		Source:    live.Origin,
		Target:    live.Controller,
		Primary:   numbers.primary,
		Secondary: numbers.secondary,
		Data:      data,
		FrameType: protocol.FrameTypeInitiatorTarget,
	}, true
}

func compareRead(numbers selectorNumbers, instance byte, payload, reply []byte) (operation.ReadbackRelation, bool) {
	selector := input.B524Selector{Opcode: numbers.opcode, Group: numbers.group, Instance: instance, Register: numbers.register, Operation: input.OperationRead}
	value, _, ok := input.ParseReply(reply, selector)
	if !ok || len(value) < len(payload) {
		return operation.ReadbackInconclusive, false
	}
	// The observation parser supports a one-based alias. An addressed
	// readback of a write must echo this exact native instance instead.
	const addressedHeaderLength = 5
	if len(reply)-len(value) == addressedHeaderLength && reply[1] != instance {
		return operation.ReadbackInconclusive, false
	}
	if bytesEqual(value[:len(payload)], payload) {
		return operation.ReadbackConfirms, true
	}
	return operation.ReadbackContradicts, true
}

func bytesEqual(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func encodeArgument(row Row, arguments []semreg.TypedField) ([]byte, bool) {
	if len(arguments) != 1 || arguments[0].ID != semreg.DefinitionID(row.Argument) {
		return nil, false
	}
	field := arguments[0]
	switch row.Kind {
	case "kelvin_celsius":
		return encodeKelvin(field)
	case "zone_override_temperature":
		return encodeZoneOverrideTemperature(field)
	case "zone_override_duration":
		return encodeZoneOverrideDuration(field)
	case "native_float32":
		return encodeNativeFloat(field)
	case "percent_uint16":
		return encodePercent(field)
	case "native_uint16":
		return encodeNativeUint(field)
	case "bool_byte":
		return encodeBool(field)
	case "system_switch":
		return encodeSystemSwitch(field)
	case "room_control":
		return encodeRoomControl(field)
	case "dhw_mode_codes":
		token, ok := symbolToken(field, "thermal.mode.dhw")
		if !ok {
			return nil, false
		}
		switch strings.TrimPrefix(token, "thermal.mode.dhw.") {
		case "off":
			return []byte{0, 0}, true
		case "auto":
			return []byte{1, 0}, true
		case "manual":
			return []byte{2, 0}, true
		default:
			return nil, false
		}
	case "zone_holiday_date":
		return encodeConfigText(field, systemconfig.ValueHolidayDate)
	case "zone_holiday_clock_time":
		return encodeConfigText(field, systemconfig.ValueHolidayClockTime)
	case "zone_operating_mode":
		token, ok := symbolToken(field, "ebusreg.heating_zone_operating_mode")
		if !ok {
			return nil, false
		}
		payload, err := systemconfig.EncodeValue(systemconfig.ConfigFieldSpec{ValueType: systemconfig.ValueZoneOperatingMode}, token)
		return payload, err == nil
	case "maintenance_date":
		if field.Value.Kind != semreg.ValueText || field.Value.Text == nil {
			return nil, false
		}
		payload, _, err := systemconfig.EncodeSystemConfigValue("maintenance_date", *field.Value.Text)
		return payload, err == nil
	default:
		return nil, false
	}
}

func encodeConfigText(field semreg.TypedField, valueType systemconfig.ValueType) ([]byte, bool) {
	if field.Value.Kind != semreg.ValueText || field.Value.Text == nil {
		return nil, false
	}
	payload, err := systemconfig.EncodeValue(systemconfig.ConfigFieldSpec{ValueType: valueType}, *field.Value.Text)
	return payload, err == nil
}

func encodeKelvin(field semreg.TypedField) ([]byte, bool) {
	number, ok := quantity(field, "unit.kelvin")
	if !ok {
		return nil, false
	}
	celsius := new(big.Rat).Sub(number, big.NewRat(27315, 100))
	return putFloat32(celsius)
}

func encodeZoneOverrideTemperature(field semreg.TypedField) ([]byte, bool) {
	number, ok := quantity(field, "unit.kelvin")
	if !ok || number.Cmp(big.NewRat(27815, 100)) < 0 || number.Cmp(big.NewRat(30315, 100)) > 0 {
		return nil, false
	}
	return putFloat32(number.Sub(number, big.NewRat(27315, 100)))
}

func encodeZoneOverrideDuration(field semreg.TypedField) ([]byte, bool) {
	number, ok := quantity(field, "unit.second")
	if !ok || number.Cmp(big.NewRat(1800, 1)) < 0 || number.Cmp(big.NewRat(43200, 1)) > 0 {
		return nil, false
	}
	return putFloat32(number.Quo(number, big.NewRat(3600, 1)))
}

func encodeNativeFloat(field semreg.TypedField) ([]byte, bool) {
	number, ok := quantity(field, "unit.one")
	if !ok {
		return nil, false
	}
	return putFloat32(number)
}

func encodePercent(field semreg.TypedField) ([]byte, bool) {
	number, ok := quantity(field, "unit.ratio")
	if !ok {
		return nil, false
	}
	return putUint16(new(big.Rat).Mul(number, big.NewRat(100, 1)))
}

func encodeNativeUint(field semreg.TypedField) ([]byte, bool) {
	number, ok := quantity(field, "unit.one")
	if !ok {
		return nil, false
	}
	return putUint16(number)
}

func encodeBool(field semreg.TypedField) ([]byte, bool) {
	if field.Value.Kind != semreg.ValueBoolean || field.Value.Boolean == nil {
		return nil, false
	}
	if *field.Value.Boolean {
		return []byte{1}, true
	}
	return []byte{0}, true
}

func encodeSystemSwitch(field semreg.TypedField) ([]byte, bool) {
	token, ok := symbolToken(field, "thermal.mode.system")
	if !ok {
		return nil, false
	}
	switch token {
	case "off":
		return []byte{1}, true
	case "auto":
		return []byte{0}, true
	default:
		return nil, false
	}
}

func encodeRoomControl(field semreg.TypedField) ([]byte, bool) {
	token, ok := symbolToken(field, "ebusreg.circuit_room_temperature_influence_mode")
	if !ok {
		return nil, false
	}
	switch token {
	case "off":
		return []byte{0, 0}, true
	case "modulating":
		return []byte{1, 0}, true
	case "thermostat":
		return []byte{2, 0}, true
	default:
		return nil, false
	}
}

func symbolToken(field semreg.TypedField, namespace semreg.DefinitionID) (string, bool) {
	if field.Value.Kind != semreg.ValueSymbol || field.Value.Symbol == nil || !field.Value.Symbol.Known {
		return "", false
	}
	if field.Value.Symbol.Namespace != namespace {
		return "", false
	}
	return field.Value.Symbol.Token, true
}

func quantity(field semreg.TypedField, unit semreg.DefinitionID) (*big.Rat, bool) {
	if field.Value.Kind != semreg.ValueQuantity || field.Value.Quantity == nil || field.Value.Quantity.Unit != unit {
		return nil, false
	}
	return decimalRat(field.Value.Quantity.Number)
}

func decimalRat(number semreg.Decimal) (*big.Rat, bool) {
	if number.Exponent10 < -18 || number.Exponent10 > 18 || number.Coefficient == "" {
		return nil, false
	}
	coefficient := new(big.Int)
	if _, ok := coefficient.SetString(number.Coefficient, 10); !ok {
		return nil, false
	}
	rat := new(big.Rat).SetInt(coefficient)
	exponent := int64(number.Exponent10)
	if exponent < 0 {
		exponent = -exponent
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(exponent), nil)
	if number.Exponent10 >= 0 {
		return rat.Mul(rat, new(big.Rat).SetInt(scale)), true
	}
	return rat.Quo(rat, new(big.Rat).SetInt(scale)), true
}

func putFloat32(number *big.Rat) ([]byte, bool) {
	value, _ := new(big.Float).SetPrec(128).SetRat(number).Float32()
	if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
		return nil, false
	}
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], math.Float32bits(value))
	return buf[:], true
}

func putUint16(number *big.Rat) ([]byte, bool) {
	if number == nil || !number.IsInt() || number.Sign() < 0 {
		return nil, false
	}
	width := number.Num()
	if !width.IsUint64() || width.Uint64() > math.MaxUint16 {
		return nil, false
	}
	var buf [2]byte
	binary.LittleEndian.PutUint16(buf[:], uint16(width.Uint64()))
	return buf[:], true
}
