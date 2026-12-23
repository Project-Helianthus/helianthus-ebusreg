package output

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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

// scheduleSlotArgument decodes one requested slot. Pointers tell an omitted or
// null time from an explicit zero.
type scheduleSlotArgument struct {
	StartHour    *int     `json:"start_hour"`
	StartMinute  *int     `json:"start_minute"`
	EndHour      *int     `json:"end_hour"`
	EndMinute    *int     `json:"end_minute"`
	TemperatureC *float64 `json:"temperature_c"`
}

func invokeSchedule(ctx context.Context, data []byte, writer ScheduleSource, zone bool) ([]byte, error) {
	var args struct {
		Zone    *int                   `json:"zone"`
		Weekday *int                   `json:"weekday"`
		Slots   []scheduleSlotArgument `json:"slots"`
	}
	if err := json.Unmarshal(data, &args); err != nil {
		return nil, err
	}
	if args.Weekday == nil || zone != (args.Zone != nil) {
		return nil, errors.New("incomplete time program arguments")
	}
	slots, err := scheduleSlots(args.Slots, zone)
	if err != nil {
		return nil, err
	}
	var result *MCPTimeProgramWriteResult
	if zone {
		result, err = writer.SetZoneTimeProgram(ctx, *args.Zone, *args.Weekday, slots)
	} else {
		result, err = writer.SetDhwTimeProgram(ctx, *args.Weekday, slots)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

// scheduleSlots refuses a slot without all four times, and a zone slot without a temperature.
func scheduleSlots(args []scheduleSlotArgument, zone bool) ([]MCPTimeProgramSlot, error) {
	if args == nil {
		return nil, nil
	}
	slots := make([]MCPTimeProgramSlot, len(args))
	for i, arg := range args {
		for _, field := range []struct {
			name        string
			value, dest *int
		}{
			{"start_hour", arg.StartHour, &slots[i].StartHour},
			{"start_minute", arg.StartMinute, &slots[i].StartMinute},
			{"end_hour", arg.EndHour, &slots[i].EndHour},
			{"end_minute", arg.EndMinute, &slots[i].EndMinute},
		} {
			if field.value == nil {
				return nil, fmt.Errorf("slot %d: %s is required", i, field.name)
			}
			*field.dest = *field.value
		}
		if zone && arg.TemperatureC == nil {
			return nil, errors.New("incomplete time program arguments")
		}
		slots[i].TemperatureC = arg.TemperatureC
	}
	return slots, nil
}
