package owner

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/Project-Helianthus/helianthus-ebusgo/types"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/dhw"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/heating"
)

const (
	legacyNamespace       = "ebusreg"
	legacyGradeUnknown    = "Unknown"
	legacyGradeHypothesis = "Hypothesis"
	legacyAmbiguity       = "unknown"
	legacyUnresolvedBody  = "unresolved"
	legacyEnergyMethod    = "get_energy_stats"
	legacyHeatingPlane    = "heating"
	legacyHotWaterPlane   = "dhw"

	legacyStatusOperation    = byte(0x0D)
	legacyParameterOperation = byte(0x09)
	// The parameter schema of the heating provider names the controller layout
	// under the initiator address of a controller.
	legacyControllerSchemaTarget = byte(0x10)
)

var errLegacyLayout = errors.New("legacy plane reply layout is unresolved")

// legacyAdmission states what the controller answers, as seen in its replies.
type legacyAdmission struct {
	AnswersHeating  bool
	AnswersHotWater bool
}

// legacyIdentity is the device the retained replies came from.
type legacyIdentity struct {
	target byte
	busIdentity
}

type legacyBuilder interface {
	Build(map[string]any) ([]byte, error)
}

// legacyReply is the outcome of one request of a pass. Both providers name the
// same requests, so each request is sent once.
type legacyReply struct {
	raw []byte
	err error
}

// legacyCandidateField is one field of a documented candidate reply layout.
// Its offset counts from the first data byte of the reply.
type legacyCandidateField struct {
	name          string
	offset, width int
	shift, bits   uint
	signed        bool
	multiplier    float64
	divisor       float64
	unit          string
	// roleField names the field in the circuit role catalogue.
	roleField string
	hotWater  bool
}

// The five-byte reply of the status operation.
var legacyDemandFields = []legacyCandidateField{
	{name: "desired_flow_temp", offset: 0, width: 1, unit: "°C"},
	{name: "dhw_request", offset: 1, width: 1, roleField: "dhw-request", hotWater: true},
	{name: "circuit_temperature", offset: 2, width: 2, signed: true, divisor: 256, unit: "°C", roleField: "circuit-temperature"},
	{name: "desired_temperature", offset: 4, width: 1, unit: "°C", roleField: "desired-temperature"},
}

// The eleven-byte reply of the parameter operation.
var legacyConfigurationFields = []legacyCandidateField{
	{name: "desired_day_temp", offset: 0, width: 1, unit: "°C"},
	{name: "desired_night_temp", offset: 1, width: 1, unit: "°C"},
	{name: "heating_curve", offset: 2, width: 2, divisor: 100},
	{name: "heat_sink_type", offset: 4, width: 1, bits: 7},
	{name: "circuit_config", offset: 4, width: 1, shift: 7, bits: 1},
	{name: "outside_temp_cutoff", offset: 5, width: 1, unit: "°C"},
	{name: "pump_disable_time", offset: 6, width: 1, unit: "min"},
	{name: "min_flow_temp", offset: 7, width: 1, unit: "°C"},
	{name: "max_flow_temp", offset: 8, width: 1, unit: "°C"},
	{name: "preheating_time", offset: 9, width: 1, unit: "h"},
	{name: "preheating_time_2", offset: 10, width: 1, multiplier: 5, unit: "min"},
}

// fillLegacyPlanes reads the plane methods of the heating and hot water
// providers from an identified controller. A plane is present only when the
// replies hold something for it. A failed read does not end the pass.
func fillLegacyPlanes(ctx context.Context, poller *vaillantSemanticPoller, target byte, energyParams map[string]any) (output.LegacyPlaneRecord, error) {
	record := output.LegacyPlaneRecord{Catalogues: legacyCataloguesLoaded(), Ambiguity: legacyAmbiguity}
	if poller == nil || poller.reg == nil {
		return record, nil
	}
	device, found := poller.reg.LookupEntrySnapshot(target)
	if !found || device.DeviceID == "" {
		return record, nil
	}
	info := registry.DeviceInfo{Manufacturer: device.Manufacturer, HardwareVersion: device.HardwareVersion}
	replies := map[string]legacyReply{}
	var errs []error
	read := func(planes []registry.Plane) (output.LegacyPlane, []output.LegacyOperation) {
		return readLegacyProvider(ctx, poller, planes, target, info.HardwareVersion, energyParams, replies, &errs)
	}
	heatingPlane, heatingOperations := read(heating.NewProvider().CreatePlanes(info))
	hotWaterPlane, hotWaterOperations := read(dhw.NewProvider().CreatePlanes(info))
	admission := admitLegacyPlanes(heatingPlane, hotWaterPlane)
	if admission.AnswersHeating {
		record.Planes = append(record.Planes, heatingPlane)
		record.Operations = append(record.Operations, heatingOperations...)
	}
	if admission.AnswersHotWater {
		record.Planes = append(record.Planes, hotWaterPlane)
		record.Operations = append(record.Operations, hotWaterOperations...)
	}
	return record, errors.Join(errs...)
}

// admitLegacyPlanes takes the admission from the replies: any reply is kept
// under heating, and hot water needs a reply that holds a hot water value.
func admitLegacyPlanes(heatingPlane, hotWaterPlane output.LegacyPlane) legacyAdmission {
	return legacyAdmission{
		AnswersHeating: slices.ContainsFunc(heatingPlane.Reads, func(read output.LegacyRead) bool { return len(read.Raw) != 0 }),
		AnswersHotWater: slices.ContainsFunc(hotWaterPlane.Reads, func(read output.LegacyRead) bool {
			return len(read.Fields) != 0
		}),
	}
}

func readLegacyProvider(ctx context.Context, poller *vaillantSemanticPoller, planes []registry.Plane, target byte, hardware string, energyParams map[string]any, replies map[string]legacyReply, errs *[]error) (output.LegacyPlane, []output.LegacyOperation) {
	plane := output.LegacyPlane{}
	var operations []output.LegacyOperation
	if len(planes) == 0 {
		return plane, nil
	}
	plane.Name = planes[0].Name()
	for _, method := range planes[0].Methods() {
		if !method.ReadOnly() {
			operations = append(operations, output.LegacyOperation{
				Namespace:  legacyNamespace,
				Plane:      plane.Name,
				Name:       method.Name(),
				Unresolved: legacyUnresolvedBody,
			})
			continue
		}
		read, err := readLegacyMethod(ctx, poller, plane.Name, method, target, hardware, energyParams, replies)
		plane.Reads = append(plane.Reads, read)
		if err != nil {
			*errs = append(*errs, fmt.Errorf("%s %s: %w", plane.Name, method.Name(), err))
		}
	}
	return plane, operations
}

// readLegacyMethod returns an error for a request that could not be built or
// sent. A reply without a documented layout is unresolved and keeps its bytes.
func readLegacyMethod(ctx context.Context, poller *vaillantSemanticPoller, plane string, method registry.Method, target byte, hardware string, energyParams map[string]any, replies map[string]legacyReply) (output.LegacyRead, error) {
	read := output.LegacyRead{Method: method.Name()}
	builder, ok := method.Template().(legacyBuilder)
	var params map[string]any
	if method.Name() == legacyEnergyMethod {
		params = energyParams
		ok = ok && len(energyParams) != 0
	}
	if !ok {
		read.Unresolved = legacyUnresolvedBody
		return read, nil
	}
	payload, err := builder.Build(params)
	if err != nil {
		read.Unresolved = legacyUnresolvedBody
		return read, err
	}
	request := fmt.Sprintf("%02x:%x", method.Template().Secondary(), payload)
	reply, sent := replies[request]
	if !sent {
		reply.raw, reply.err = poller.sendLegacyRead(ctx, target, method.Template(), payload)
		replies[request] = reply
	}
	if reply.err != nil {
		read.Unresolved = legacyUnresolvedBody
		return read, reply.err
	}
	read.Sent = true
	read.Raw = append([]byte(nil), reply.raw...)
	read.RawHex = hex.EncodeToString(read.Raw)
	read.Fields, err = decodeLegacyFields(plane, method, hardware, read.Raw)
	if err != nil {
		read.Unresolved = legacyUnresolvedBody
	}
	return read, nil
}

// decodeLegacyFields decodes a reply by the documented layout of its operation
// and length. The documentation names no hot water layout for the short
// replies, so the names of the hot water provider are graded unknown.
func decodeLegacyFields(plane string, method registry.Method, hardware string, raw []byte) ([]output.LegacyField, error) {
	if method.Name() == legacyEnergyMethod {
		return decodeLegacySchema(method, hardware, raw, legacyGradeUnknown)
	}
	payload, err := legacyOperationOf(method)
	if err != nil {
		return nil, err
	}
	grade := legacyGradeHypothesis
	if plane == legacyHotWaterPlane {
		grade = legacyGradeUnknown
	}
	switch {
	case payload == legacyStatusOperation && len(raw) == 1, payload == legacyParameterOperation && len(raw) == 5:
		return decodeLegacySchema(method, hardware, raw, grade)
	case payload == legacyStatusOperation && len(raw) == 5:
		return decodeLegacyCandidates(plane, legacyDemandFields, raw)
	case payload == legacyParameterOperation && len(raw) == 11:
		return decodeLegacyCandidates(plane, legacyConfigurationFields, raw)
	default:
		return nil, errLegacyLayout
	}
}

func legacyOperationOf(method registry.Method) (byte, error) {
	builder, ok := method.Template().(legacyBuilder)
	if !ok {
		return 0, errLegacyLayout
	}
	payload, err := builder.Build(nil)
	if err != nil || len(payload) != 1 {
		return 0, errLegacyLayout
	}
	return payload[0], nil
}

// decodeLegacySchema decodes the reply with the controller layout of the provider schema.
func decodeLegacySchema(method registry.Method, hardware string, raw []byte, grade string) ([]output.LegacyField, error) {
	selected := method.ResponseSchema().Select(legacyControllerSchemaTarget, hardware)
	if len(selected.Fields) == 0 {
		return nil, errLegacyLayout
	}
	values, err := selected.Decode(raw)
	if err != nil {
		return nil, err
	}
	fields := make([]output.LegacyField, 0, len(selected.Fields))
	offset := 0
	for _, field := range selected.Fields {
		size := 0
		if field.Type != nil {
			size = field.Type.Size()
		}
		item := output.LegacyField{Name: field.Name, Grade: grade}
		if size > 0 && offset+size <= len(raw) {
			item.Raw = append([]byte(nil), raw[offset:offset+size]...)
			item.RawHex = hex.EncodeToString(item.Raw)
		}
		offset += size
		if value, ok := values[field.Name]; ok {
			item.Valid = value.Valid
			if number, ok := legacyNumber(value); ok && value.Valid {
				item.Value = &number
			}
		}
		fields = append(fields, item)
	}
	return fields, nil
}

// decodeLegacyCandidates decodes a candidate layout. The hot water plane holds
// the hot water fields and the heating plane the others.
func decodeLegacyCandidates(plane string, layout []legacyCandidateField, raw []byte) ([]output.LegacyField, error) {
	var fields []output.LegacyField
	for _, candidate := range layout {
		if candidate.hotWater != (plane == legacyHotWaterPlane) {
			continue
		}
		octets := raw[candidate.offset : candidate.offset+candidate.width]
		number := int(octets[0])
		if candidate.width == 2 {
			number |= int(octets[1]) << 8
			if candidate.signed {
				number = int(int16(uint16(number)))
			}
		}
		if candidate.bits != 0 {
			number = number >> candidate.shift & (1<<candidate.bits - 1)
		}
		value := float64(number)
		if candidate.multiplier != 0 {
			value *= candidate.multiplier
		}
		if candidate.divisor != 0 {
			value /= candidate.divisor
		}
		roles, err := legacyCircuitRoles(candidate.roleField)
		if err != nil {
			return nil, err
		}
		fields = append(fields, output.LegacyField{
			Name: candidate.name, Raw: append([]byte(nil), octets...), RawHex: hex.EncodeToString(octets),
			Value: &value, Valid: true, Grade: legacyGradeHypothesis, Unit: candidate.unit, CircuitRoles: roles,
		})
	}
	if len(fields) == 0 {
		return nil, errLegacyLayout
	}
	return fields, nil
}

// legacyCircuitRoles lists, per circuit, the role the circuit role catalogue
// gives a field of the status reply.
func legacyCircuitRoles(field string) ([]string, error) {
	if field == "" {
		return nil, nil
	}
	raw, err := catalogvaillant.B504CircuitRoleEntries()
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Key       catalogvaillant.B504CircuitRoleKey `json:"key"`
		Role      string                             `json:"role"`
		AppliesTo []string                           `json:"applies_to"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	var roles []string
	for _, row := range rows {
		operation := row.Key.B504CircuitRoleOperation
		if operation == nil || *operation != legacyStatusOperation || row.Key.B504CircuitRoleField != field {
			continue
		}
		for _, circuit := range row.AppliesTo {
			roles = append(roles, circuit+": "+row.Role)
		}
	}
	return roles, nil
}

func legacyNumber(value types.Value) (float64, bool) {
	switch typed := value.Value.(type) {
	case float64:
		return typed, true
	case int8:
		return float64(typed), true
	case uint16:
		return float64(typed), true
	case int:
		return float64(typed), true
	default:
		return 0, false
	}
}

func legacyCataloguesLoaded() []string {
	var names []string
	if len(catalogvaillant.HolidayCatalog()) > 0 {
		names = append(names, "holiday")
	}
	if len(catalogvaillant.ProgramBlocks()) > 0 {
		names = append(names, "program_blocks")
	}
	if len(catalogvaillant.OpaqueProgramming()) > 0 {
		names = append(names, "opaque_programming")
	}
	if len(catalogvaillant.LegacyTimerCatalog()) > 0 {
		names = append(names, "legacy_timer")
	}
	return names
}

func gradeHeatingCandidate(key catalogvaillant.B504CandidateKey) (string, bool, error) {
	entry, found, err := catalogvaillant.B504LookupCandidate(key)
	if err != nil || !found {
		return "", found, err
	}
	return string(entry.B504CandidateGrade), true, nil
}

func gradeOperatingCandidate(key catalogvaillant.B505CandidateKey) (string, bool) {
	entry, found := catalogvaillant.B505CandidateLookup(key)
	if !found {
		return "", false
	}
	return entry.B505CandidateGrade, true
}

func lookupCircuitRole(key catalogvaillant.B504CircuitRoleKey) (bool, error) {
	_, found, err := catalogvaillant.B504CircuitRoleLookup(key)
	return found, err
}

func lookupOperatingRole(key catalogvaillant.B505OperatingRoleKey) (bool, error) {
	_, found, err := catalogvaillant.B505OperatingRoleLookup(key)
	return found, err
}

func lookupLegacySequence(key catalogvaillant.B501LegacySequenceKey) (bool, error) {
	_, found, err := catalogvaillant.B501LegacySequenceLookup(key)
	return found, err
}

func annotateLegacyFields(fields []output.LegacyField, name, grade, unit string, found bool) []output.LegacyField {
	if !found || name == "" {
		return fields
	}
	out := make([]output.LegacyField, len(fields))
	copy(out, fields)
	for i := range out {
		out[i].Raw = append([]byte(nil), fields[i].Raw...)
		if fields[i].Value != nil {
			value := *fields[i].Value
			out[i].Value = &value
		}
		if out[i].Name == name {
			out[i].Grade = grade
			if unit != "" {
				out[i].Unit = unit
			}
		}
	}
	return out
}

// LegacyController returns the status and parameters of a controller without
// extended registers, or nil when there are none.
func (provider *retainedSemanticState) LegacyController() *output.LegacyPlaneRecord {
	if provider == nil {
		return nil
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	if provider.legacyController == nil {
		return nil
	}
	record := provider.legacyController.GraphQL()
	return &record
}

// retainLegacyController stores the replies of a pass. A read without a reply
// keeps the last reply of the same device; another device starts empty.
func (provider *retainedSemanticState) retainLegacyController(identity legacyIdentity, record output.LegacyPlaneRecord) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	record = record.GraphQL()
	if provider.legacyController != nil && provider.legacyIdentity == identity {
		record = mergeLegacyRecords(*provider.legacyController, record)
	}
	provider.legacyIdentity = identity
	provider.legacyController = nil
	if len(record.Planes) != 0 {
		provider.legacyController = &record
	}
}

func (provider *retainedSemanticState) dropLegacyController() {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.legacyController, provider.legacyIdentity = nil, legacyIdentity{}
}

func mergeLegacyRecords(previous, current output.LegacyPlaneRecord) output.LegacyPlaneRecord {
	previous = previous.GraphQL()
	for _, kept := range previous.Planes {
		index := slices.IndexFunc(current.Planes, func(plane output.LegacyPlane) bool { return plane.Name == kept.Name })
		if index < 0 {
			current.Planes = append(current.Planes, kept)
			for _, operation := range previous.Operations {
				if operation.Plane == kept.Name {
					current.Operations = append(current.Operations, operation)
				}
			}
			continue
		}
		for i, read := range current.Planes[index].Reads {
			if len(read.Raw) != 0 {
				continue
			}
			for _, last := range kept.Reads {
				if last.Method == read.Method && len(last.Raw) != 0 {
					current.Planes[index].Reads[i] = last
				}
			}
		}
	}
	return current
}
