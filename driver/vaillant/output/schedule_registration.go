package output

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// ScheduleSource writes time programs through the qualified controller route.
type ScheduleSource interface {
	SetZoneTimeProgram(context.Context, int, int, []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error)
	SetDhwTimeProgram(context.Context, int, []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error)
}

// DeclareScheduleMethods exposes zone and DHW time-program writes on the controller node.
func DeclareScheduleMethods(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID, writer ScheduleSource) error {
	for _, field := range viewMethods {
		var zone bool
		switch field.Key.Local {
		case "ebus_v1_semantic_schedules_set_zone_time_program":
			zone = true
		case "ebus_v1_semantic_schedules_set_dhw_time_program":
		default:
			return errors.New("unbound time program method")
		}
		spec := semdriver.MethodSpec{Local: semdriver.MemberID(field.Key.Local), Schema: semdriver.SchemaRef(field.GoType), Scope: scope}
		if err := registry.Method(node, spec, func(ctx context.Context, data []byte) ([]byte, error) {
			return invokeSchedule(ctx, data, writer, zone)
		}); err != nil {
			return err
		}
	}
	return nil
}

func invokeSchedule(ctx context.Context, data []byte, writer ScheduleSource, zone bool) ([]byte, error) {
	var args struct {
		Zone    *int                 `json:"zone"`
		Weekday *int                 `json:"weekday"`
		Slots   []MCPTimeProgramSlot `json:"slots"`
	}
	if err := json.Unmarshal(data, &args); err != nil {
		return nil, err
	}
	if args.Weekday == nil || zone != (args.Zone != nil) || slices.ContainsFunc(args.Slots, func(slot MCPTimeProgramSlot) bool {
		return zone && slot.TemperatureC == nil
	}) {
		return nil, errors.New("incomplete time program arguments")
	}
	var result *MCPTimeProgramWriteResult
	var err error
	if zone {
		result, err = writer.SetZoneTimeProgram(ctx, *args.Zone, *args.Weekday, args.Slots)
	} else {
		result, err = writer.SetDhwTimeProgram(ctx, *args.Weekday, args.Slots)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}
