package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"

	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

// sourceNotAdmitted is the refusal of a configuration or schedule write without an admitted source.
const sourceNotAdmitted = "source selection not active"

// instanceMethods serves the root-node methods of the instance that registered them.
//
// The factory holds that instance alone. A call that is still in flight when the instance is replaced
// under the same key therefore finds its own stopped instance and never reaches the replacement.
//
// Every method takes one JSON object and returns one JSON object. A refused or failed operation is
// reported in the result: success and error for the writes, ok and error for invoke, error with code
// and message for the B503 operations. A Go error means the arguments could not be decoded.
type instanceMethods struct {
	factory *Factory
	key     semdriver.InstanceKey
}

type instanceMethod struct {
	local  semdriver.MemberID
	invoke semdriver.NativeMethod
}

func registerInstanceMethods(registry semdriver.NativeRegistry, built *instance, acquired *owner.Acquisition) error {
	methods := instanceMethods{
		factory: &Factory{instances: map[semdriver.InstanceKey]*instance{built.key: built}}, key: built.key,
	}
	if err := methods.registerInvoke(registry); err != nil {
		return fmt.Errorf("register invoke: %w", err)
	}
	served := methods.writes()
	served = append(served, standardMethods(built)...)
	stopping := built.stopSignal()
	for _, method := range methods.b503() {
		served = append(served, instanceMethod{method.local, untilStopping(acquired, stopping, method.invoke)})
	}
	for _, method := range served {
		spec := semdriver.MethodSpec{
			Local: method.local, Schema: semdriver.SchemaRef("ebusreg." + string(method.local)), Scope: semdriver.ScopeID(Kind),
		}
		if err := registry.Method(registry.Root(), spec, method.invoke); err != nil {
			return fmt.Errorf("register %s: %w", method.local, err)
		}
	}
	return nil
}

// untilStopping ends a call when the instance starts stopping. The writes bind themselves, together with
// their source admission, in writeAcquisition.
func untilStopping(acquired *owner.Acquisition, stopping <-chan struct{}, invoke semdriver.NativeMethod) semdriver.NativeMethod {
	return func(ctx context.Context, data []byte) ([]byte, error) {
		call, release := acquired.BindStopping(ctx, stopping)
		defer release()
		return invoke(call, data)
	}
}

func (m instanceMethods) writes() []instanceMethod {
	return []instanceMethod{
		{"set_boiler_config", m.fieldWrite(m.factory.SetBoilerConfig)},
		{"set_system_config", m.fieldWrite(m.factory.SetSystemConfig)},
		{"set_circuit_config", m.indexedWrite((*owner.Acquisition).SetCircuitConfig)},
		{"set_zone_config", m.indexedWrite((*owner.Acquisition).SetZoneConfig)},
		{"set_zone_time_program", m.setZoneTimeProgram},
		{"set_dhw_time_program", m.dayTimeProgram(m.factory.SetDhwTimeProgram)},
		{"set_circulation_time_program", m.dayTimeProgram(m.factory.SetCirculationTimeProgram)},
		{"set_silent_time_program", m.dayTimeProgram(m.factory.SetSilentTimeProgram)},
	}
}

// decodeMethodArguments decodes the argument object and names the first missing required argument.
// Only the exact declared names are arguments; encoding/json alone would also match another letter case.
func decodeMethodArguments(data []byte, arguments any, required ...string) error {
	given := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(data)) != 0 {
		if err := json.Unmarshal(data, &given); err != nil {
			return fmt.Errorf("decode arguments: %w", err)
		}
	}
	declared := map[string]bool{}
	for _, field := range reflect.VisibleFields(reflect.TypeOf(arguments).Elem()) {
		if !field.Anonymous {
			declared[field.Tag.Get("json")] = true
		}
	}
	for name := range given {
		if !declared[name] {
			return fmt.Errorf("decode arguments: unknown argument %q", name)
		}
	}
	checked, err := json.Marshal(given)
	if err != nil {
		return fmt.Errorf("decode arguments: %w", err)
	}
	if err := json.Unmarshal(checked, arguments); err != nil {
		return fmt.Errorf("decode arguments: %w", err)
	}
	for _, name := range required {
		if value := given[name]; value == nil || string(value) == "null" {
			return fmt.Errorf("argument %q is required", name)
		}
	}
	return nil
}

// integerArgument accepts the JSON values that a GraphQL Int variable accepted: a number or numeric text,
// whose fraction is dropped, and a boolean as 1 or 0. The value must fit 32 bits.
type integerArgument int

func (a *integerArgument) UnmarshalJSON(raw []byte) error {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	number := math.NaN()
	switch typed := value.(type) {
	case nil:
		return nil
	case bool:
		number = 0
		if typed {
			number = 1
		}
	case float64:
		number = typed
	case string:
		if parsed, err := strconv.ParseFloat(typed, 64); err == nil {
			number = parsed
		}
	}
	if !(number >= math.MinInt32 && number <= math.MaxInt32) {
		return fmt.Errorf("%s is not a 32-bit integer", raw)
	}
	*a = integerArgument(number)
	return nil
}

// textArgument accepts the JSON values that a GraphQL String variable accepted: text, or the text form of another value.
type textArgument string

func (a *textArgument) UnmarshalJSON(raw []byte) error {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	if value != nil {
		*a = textArgument(fmt.Sprint(value))
	}
	return nil
}

type configWriteReply struct {
	Success bool    `json:"success"`
	Error   *string `json:"error"`
}

func encodeConfigWrite(result owner.ConfigWriteResult) ([]byte, error) {
	return json.Marshal(configWriteReply{Success: result.Success, Error: optionalText(result.Error)})
}

func optionalText(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

// sourceAdmitted reports whether the instance runs with an admitted source. Source address zero is
// a valid initiator, so the presence of the admission decides, not its source byte.
func (m instanceMethods) sourceAdmitted() bool {
	_, _, cancel, err := m.factory.writeAcquisition(m.key, context.Background())
	if err != nil {
		return false
	}
	cancel()
	return true
}

func (m instanceMethods) fieldWrite(write func(semdriver.InstanceKey, context.Context, string, string) (owner.ConfigWriteResult, error)) semdriver.NativeMethod {
	return func(ctx context.Context, data []byte) ([]byte, error) {
		var args struct {
			Field textArgument `json:"field"`
			Value textArgument `json:"value"`
		}
		if err := decodeMethodArguments(data, &args, "field", "value"); err != nil {
			return nil, err
		}
		if !m.sourceAdmitted() {
			return encodeConfigWrite(owner.ConfigWriteResult{Error: sourceNotAdmitted})
		}
		result, err := write(m.key, ctx, string(args.Field), string(args.Value))
		if err != nil {
			result = owner.ConfigWriteResult{Error: err.Error()}
		}
		return encodeConfigWrite(result)
	}
}

func (m instanceMethods) indexedWrite(write func(*owner.Acquisition, context.Context, int, string, string) owner.ConfigWriteResult) semdriver.NativeMethod {
	return func(ctx context.Context, data []byte) ([]byte, error) {
		var args struct {
			Index integerArgument `json:"index"`
			Field textArgument    `json:"field"`
			Value textArgument    `json:"value"`
		}
		if err := decodeMethodArguments(data, &args, "index", "field", "value"); err != nil {
			return nil, err
		}
		acquired, dispatch, release := m.dispatch(ctx)
		defer release()
		return encodeConfigWrite(write(acquired, dispatch, int(args.Index), string(args.Field), string(args.Value)))
	}
}

// dispatch binds a call to the current source admission until the instance starts stopping. Without an
// admission the acquisition is nil, which the owner's register operations refuse after they checked the
// arguments.
func (m instanceMethods) dispatch(ctx context.Context) (*owner.Acquisition, context.Context, context.CancelFunc) {
	acquired, dispatch, cancel, err := m.factory.writeAcquisition(m.key, ctx)
	if err != nil {
		return nil, ctx, func() {}
	}
	return acquired, dispatch, cancel
}

type timeProgramReply struct {
	Success     bool                   `json:"success"`
	SlotResults []timeProgramSlotReply `json:"slot_results"`
	Error       *string                `json:"error"`
}

type timeProgramSlotReply struct {
	SlotIndex   int     `json:"slot_index"`
	Accepted    bool    `json:"accepted"`
	ErrorCode   int     `json:"error_code"`
	Description *string `json:"error_description"`
}

// setZoneTimeProgram writes a weekday of a zone. kind is "heating" or "cooling".
// Both temperatures are written in tenths of a degree Celsius; that scale is
// confirmed for heating, and for cooling it is the one the driver reads with.
func (m instanceMethods) setZoneTimeProgram(ctx context.Context, data []byte) ([]byte, error) {
	var args struct {
		Kind    textArgument    `json:"kind"`
		Zone    integerArgument `json:"zone"`
		Weekday integerArgument `json:"weekday"`
		Slots   textArgument    `json:"slots"`
	}
	if err := decodeMethodArguments(data, &args, "kind", "zone", "weekday", "slots"); err != nil {
		return nil, err
	}
	return m.timeProgram(string(args.Slots), true, func(slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
		return m.factory.SetZoneTimeProgram(m.key, ctx, string(args.Kind), int(args.Zone), int(args.Weekday), slots)
	})
}

// dayTimeProgram writes a weekday of a program that belongs to no zone.
func (m instanceMethods) dayTimeProgram(write func(semdriver.InstanceKey, context.Context, int, []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error)) semdriver.NativeMethod {
	return func(ctx context.Context, data []byte) ([]byte, error) {
		var args struct {
			Weekday integerArgument `json:"weekday"`
			Slots   textArgument    `json:"slots"`
		}
		if err := decodeMethodArguments(data, &args, "weekday", "slots"); err != nil {
			return nil, err
		}
		return m.timeProgram(string(args.Slots), false, func(slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
			return write(m.key, ctx, int(args.Weekday), slots)
		})
	}
}

func (m instanceMethods) timeProgram(rawSlots string, zoned bool, write func([]output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error)) ([]byte, error) {
	slots, err := parseTimeProgramSlots(rawSlots, zoned)
	var result *output.MCPTimeProgramWriteResult
	if err == nil {
		if m.sourceAdmitted() {
			result, err = write(slots)
		} else {
			err = errors.New(sourceNotAdmitted)
		}
	}
	if err == nil && result == nil {
		err = fmt.Errorf("schedule writer returned nil result: %w", buserrors.ErrInvalidPayload)
	}
	if err != nil {
		result = &output.MCPTimeProgramWriteResult{Error: err.Error()}
	}
	reply := timeProgramReply{
		Success: result.Success, Error: optionalText(result.Error), SlotResults: make([]timeProgramSlotReply, len(result.SlotResults)),
	}
	for i, slot := range result.SlotResults {
		reply.SlotResults[i] = timeProgramSlotReply{
			SlotIndex: slot.SlotIndex, Accepted: slot.Accepted, ErrorCode: slot.ErrorCode, Description: optionalText(slot.ErrorDesc),
		}
	}
	return json.Marshal(reply)
}

// parseTimeProgramSlots decodes the JSON text of the slots argument. A zone slot needs a temperature.
func parseTimeProgramSlots(raw string, zoned bool) ([]output.MCPTimeProgramSlot, error) {
	var documents []map[string]any
	if err := json.Unmarshal([]byte(raw), &documents); err != nil {
		return nil, fmt.Errorf("invalid slots JSON: %w", err)
	}
	slots := make([]output.MCPTimeProgramSlot, len(documents))
	for i, document := range documents {
		if err := parseTimeProgramSlot(document, zoned, &slots[i]); err != nil {
			return nil, fmt.Errorf("slot %d: %w", i, err)
		}
	}
	return slots, nil
}

func parseTimeProgramSlot(document map[string]any, zoned bool, slot *output.MCPTimeProgramSlot) error {
	for _, field := range []struct {
		name string
		dest *int
	}{
		{"start_hour", &slot.StartHour}, {"start_minute", &slot.StartMinute},
		{"end_hour", &slot.EndHour}, {"end_minute", &slot.EndMinute},
	} {
		value := document[field.name]
		if value == nil {
			return fmt.Errorf("%s is required", field.name)
		}
		number, ok := value.(float64)
		if !ok || number != float64(int64(number)) {
			return fmt.Errorf("%s must be an integer, got %v", field.name, value)
		}
		*field.dest = int(number)
	}
	temperature := document["temperature_c"]
	if temperature == nil {
		if zoned {
			return errors.New("temperature_c is required")
		}
		return nil
	}
	celsius, ok := temperature.(float64)
	if !ok {
		return errors.New("temperature_c must be a number")
	}
	slot.TemperatureC = &celsius
	return nil
}

type invokeReply struct {
	OK     bool         `json:"ok"`
	Error  *invokeError `json:"error"`
	Result any          `json:"result"`
}

type invokeError struct {
	Message  string `json:"message"`
	Code     string `json:"code"`
	Category string `json:"category"`
}

func (m instanceMethods) invokeTyped(ctx context.Context, data []byte) ([]byte, error) {
	var args struct {
		Address integerArgument `json:"address"`
		Plane   textArgument    `json:"plane"`
		Method  textArgument    `json:"method"`
		Params  any             `json:"params"`
	}
	if err := decodeMethodArguments(data, &args, "address", "plane", "method"); err != nil {
		return nil, err
	}
	acquired, dispatch, release := m.dispatch(ctx)
	defer release()
	result, err := acquired.InvokeMethod(dispatch, int(args.Address), string(args.Plane), string(args.Method), args.Params)
	if err != nil {
		return json.Marshal(invokeReply{Error: classifyInvokeError(err)})
	}
	return json.Marshal(invokeReply{OK: true, Result: result})
}

func classifyInvokeError(err error) *invokeError {
	reply := &invokeError{Message: err.Error(), Code: "UNKNOWN", Category: "UNKNOWN"}
	for _, class := range []struct {
		err            error
		code, category string
	}{
		{buserrors.ErrInvalidPayload, "INVALID_PAYLOAD", "INVALID"},
		{buserrors.ErrNoSuchDevice, "NO_SUCH_DEVICE", "DEFINITIVE"},
		{buserrors.ErrNACK, "NACK", "DEFINITIVE"},
		{buserrors.ErrTimeout, "TIMEOUT", "TRANSIENT"},
		{buserrors.ErrBusCollision, "BUS_COLLISION", "TRANSIENT"},
		{buserrors.ErrRetryExhausted, "RETRY_EXHAUSTED", "TRANSIENT"},
		{buserrors.ErrCRCMismatch, "CRC_MISMATCH", "TRANSIENT"},
		{buserrors.ErrTransportClosed, "TRANSPORT_CLOSED", "FATAL"},
	} {
		if errors.Is(err, class.err) {
			reply.Code, reply.Category = class.code, class.category
			return reply
		}
	}
	switch {
	case buserrors.IsTransient(err):
		reply.Category = "TRANSIENT"
	case buserrors.IsDefinitive(err):
		reply.Category = "DEFINITIVE"
	case buserrors.IsFatal(err):
		reply.Category = "FATAL"
	}
	return reply
}

type b503Failure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// b503FailureReply is the whole result of a B503 operation that failed.
type b503FailureReply struct {
	Error *b503Failure `json:"error"`
}

// b503SlotsReply carries the raw slots and, for an error or history entry, what the entry holds.
type b503SlotsReply struct {
	FirstActiveError *int   `json:"first_active_error"`
	Slots            []*int `json:"slots"`
	*native.B503Entry
}

type b503RecordReply struct {
	Index int `json:"index"`
	b503SlotsReply
}

type b503HistoryReply struct {
	Records []b503RecordReply   `json:"records"`
	Failure *b503HistoryStopped `json:"failure"`
}

type b503HistoryStopped struct {
	Index int `json:"index"`
	b503Failure
}

type b503MonitorReply struct {
	IssuerToken *string `json:"issuer_token"`
	RawHex      *string `json:"raw_hex"`
	Disabled    bool    `json:"disabled"`
}

type b503SessionReply struct {
	State string `json:"state"`
	Owned bool   `json:"owned"`
}

type b503CapabilitiesReply struct {
	B503 b503CapabilityReply `json:"vaillant_b503"`
}

type b503CapabilityReply struct {
	Reason    string `json:"reason"`
	Available bool   `json:"available"`
}

type b503Target struct {
	Address *integerArgument `json:"target_address"`
}

func (t b503Target) address() *int { return (*int)(t.Address) }

type b503RecordArguments struct {
	b503Target
	Index *integerArgument `json:"index"`
}

type b503HistoryArguments struct {
	b503Target
	Limit *integerArgument `json:"limit"`
}

type b503MonitorArguments struct {
	b503Target
	Action      textArgument `json:"action"`
	IssuerToken textArgument `json:"issuer_token"`
}

func (m instanceMethods) b503() []instanceMethod {
	return []instanceMethod{
		{"vaillant_capabilities", b503Method(m.b503Capabilities)},
		{"vaillant_errors", b503Method(m.b503Slots(m.factory.ErrorsGet))},
		{"vaillant_errors_history", b503Method(m.b503ErrorsHistory)},
		{"vaillant_error_history", b503Method(m.b503Record(m.factory.ErrorHistoryAt))},
		{"vaillant_service_current", b503Method(m.b503Slots(m.factory.ServiceCurrentGet))},
		{"vaillant_service_history", b503Method(m.b503Record(m.factory.ServiceHistoryAt))},
		{"vaillant_live_monitor", b503Method(m.b503LiveMonitor, "action")},
		{"vaillant_live_monitor_session", b503Method(m.b503LiveMonitorSession)},
	}
}

// b503Method runs one B503 operation at target_address or, without one, at the configured monitor target.
func b503Method[A interface{ address() *int }](run func(context.Context, byte, A) (any, *b503Failure), required ...string) semdriver.NativeMethod {
	return func(ctx context.Context, data []byte) ([]byte, error) {
		var args A
		if err := decodeMethodArguments(data, &args, required...); err != nil {
			return nil, err
		}
		target, failure := b503Byte("target_address", args.address())
		var value any
		if failure == nil {
			address := owner.ConfiguredMonitorTarget
			if target != nil {
				address = *target
			}
			value, failure = run(ctx, address, args)
		}
		if failure != nil {
			return json.Marshal(b503FailureReply{failure})
		}
		return json.Marshal(value)
	}
}

func b503Byte(name string, value *int) (*byte, *b503Failure) {
	if value == nil {
		return nil, nil
	}
	if *value < 0 || *value > 0xFF {
		return nil, b503InvalidArgument(fmt.Sprintf("INVALID_ARGUMENT: %s must be 0-255, got %d", name, *value))
	}
	selected := byte(*value)
	return &selected, nil
}

func b503InvalidArgument(message string) *b503Failure {
	return &b503Failure{Code: "INVALID_ARGUMENT", Message: message}
}

// b503ReadFailure names a failed read. An error without a code means the instance is not running.
func b503ReadFailure(err *B503ReadError, unavailable string) *b503Failure {
	switch {
	case err == nil:
		return nil
	case err.Code == "":
		return &b503Failure{Code: unavailable, Message: "b503mcp: " + unavailable}
	default:
		return &b503Failure{Code: err.Code, Message: err.Message}
	}
}

func (m instanceMethods) b503Slots(read func(string, context.Context, byte) (B503Current, *B503ReadError)) func(context.Context, byte, b503Target) (any, *b503Failure) {
	return func(ctx context.Context, target byte, _ b503Target) (any, *b503Failure) {
		value, err := read(string(m.key), ctx, target)
		return b503SlotsReply{value.FirstActiveError, value.Slots, value.Entry}, b503ReadFailure(err, "TRANSPORT_DOWN")
	}
}

func (m instanceMethods) b503Record(read func(string, context.Context, byte, *byte) (B503HistoryRecord, *B503ReadError)) func(context.Context, byte, b503RecordArguments) (any, *b503Failure) {
	return func(ctx context.Context, target byte, args b503RecordArguments) (any, *b503Failure) {
		index, failure := b503Byte("index", (*int)(args.Index))
		if failure != nil {
			return nil, failure
		}
		value, err := read(string(m.key), ctx, target, index)
		return newB503RecordReply(value), b503ReadFailure(err, "TRANSPORT_DOWN")
	}
}

func newB503RecordReply(record B503HistoryRecord) b503RecordReply {
	return b503RecordReply{record.Index, b503SlotsReply{record.FirstActiveError, record.Slots, record.Entry}}
}

func (m instanceMethods) b503ErrorsHistory(ctx context.Context, target byte, args b503HistoryArguments) (any, *b503Failure) {
	limit := 5
	if args.Limit != nil {
		limit = int(*args.Limit)
	}
	if limit < 1 || limit > 16 {
		return nil, b503InvalidArgument("INVALID_ARGUMENT: limit must be between 1 and 16")
	}
	list, err := m.factory.ErrorsHistoryListWithLimit(string(m.key), ctx, target, &limit)
	reply := b503HistoryReply{Records: make([]b503RecordReply, len(list.Records))}
	if failure := b503ReadFailure(err, "TRANSPORT_DOWN"); failure != nil {
		if err.Code != "" {
			return nil, failure
		}
		// A list keeps an unavailable instance inside the history result.
		reply.Failure = &b503HistoryStopped{b503Failure: *failure}
		return reply, nil
	}
	for i, record := range list.Records {
		reply.Records[i] = newB503RecordReply(record)
	}
	if stop := list.Failure; stop != nil {
		reply.Failure = &b503HistoryStopped{stop.Index, b503Failure{stop.Code, stop.Message}}
	}
	return reply, nil
}

func (m instanceMethods) b503LiveMonitor(ctx context.Context, target byte, args b503MonitorArguments) (any, *b503Failure) {
	unavailable, token := "SESSION_BUSY", ""
	switch args.Action {
	case "enable":
		unavailable = "UNKNOWN"
	case "read":
	case "disable":
		if token = string(args.IssuerToken); token == "" {
			return nil, b503InvalidArgument("issuer_token required for disable")
		}
	default:
		return nil, b503InvalidArgument("invalid action (must be enable|read|disable)")
	}
	value, err := m.factory.LiveMonitor(string(m.key), ctx, string(args.Action), token, target)
	return b503MonitorReply{optionalText(value.IssuerToken), optionalText(value.RawHex), value.Disabled}, b503ReadFailure(err, unavailable)
}

func (m instanceMethods) b503LiveMonitorSession(_ context.Context, target byte, _ b503Target) (any, *b503Failure) {
	session, err := m.factory.LiveMonitorSession(string(m.key), target)
	if err != nil {
		return b503SessionReply{State: "Idle"}, nil
	}
	return b503SessionReply(session), nil
}

func (m instanceMethods) b503Capabilities(ctx context.Context, target byte, _ b503Target) (any, *b503Failure) {
	reason, err := m.factory.AvailabilityAt(string(m.key), ctx, target)
	if err != nil {
		reason = string(owner.AvailabilityUnknown)
	}
	return b503CapabilitiesReply{b503CapabilityReply{reason, reason == string(owner.AvailabilityAvailable)}}, nil
}
