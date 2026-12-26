package output

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// ScheduleSource writes time programs through the qualified controller route.
// The kind of a zone program is "heating" or "cooling".
type ScheduleSource interface {
	SetZoneTimeProgram(context.Context, string, int, int, []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error)
	SetDhwTimeProgram(context.Context, int, []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error)
	SetCirculationTimeProgram(context.Context, int, []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error)
	SetSilentTimeProgram(context.Context, int, []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error)
}

// dayProgramWrite writes a weekday of a program that belongs to no zone.
type dayProgramWrite func(context.Context, int, []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error)

// DeclareScheduleMethods exposes the time-program writes on the controller node:
// zone heating and cooling, hot water, circulation and silent mode. A zone
// temperature is written in tenths of a degree Celsius; that scale is confirmed
// for heating, and for cooling it is the one the driver reads with.
func DeclareScheduleMethods(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID, writer ScheduleSource) error {
	for _, field := range viewMethods {
		// day stays nil for the zone method, whose request names a zone and a kind.
		var day dayProgramWrite
		switch field.Key.Local {
		case "ebus_v1_semantic_schedules_set_zone_time_program":
		case "ebus_v1_semantic_schedules_set_dhw_time_program":
			day = writer.SetDhwTimeProgram
		case "ebus_v1_semantic_schedules_set_circulation_time_program":
			day = writer.SetCirculationTimeProgram
		case "ebus_v1_semantic_schedules_set_silent_time_program":
			day = writer.SetSilentTimeProgram
		default:
			return errors.New("unbound time program method")
		}
		spec := semdriver.MethodSpec{Local: semdriver.MemberID(field.Key.Local), Schema: semdriver.SchemaRef(field.GoType), Scope: scope}
		if err := registry.Method(node, spec, func(ctx context.Context, data []byte) ([]byte, error) {
			return invokeSchedule(ctx, data, writer, day)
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

func invokeSchedule(ctx context.Context, data []byte, writer ScheduleSource, day dayProgramWrite) ([]byte, error) {
	var args struct {
		Kind    *string                `json:"kind"`
		Zone    *int                   `json:"zone"`
		Weekday *int                   `json:"weekday"`
		Slots   []scheduleSlotArgument `json:"slots"`
	}
	if err := json.Unmarshal(data, &args); err != nil {
		return nil, err
	}
	zoned := day == nil
	if args.Weekday == nil || zoned != (args.Zone != nil) || zoned != (args.Kind != nil) {
		return nil, errors.New("incomplete time program arguments")
	}
	slots, err := scheduleSlots(args.Slots, zoned)
	if err != nil {
		return nil, err
	}
	var result *MCPTimeProgramWriteResult
	if zoned {
		result, err = writer.SetZoneTimeProgram(ctx, *args.Kind, *args.Zone, *args.Weekday, slots)
	} else {
		result, err = day(ctx, *args.Weekday, slots)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

// scheduleSlots refuses a slot without all four times, and a zone slot without a temperature.
func scheduleSlots(args []scheduleSlotArgument, zoned bool) ([]MCPTimeProgramSlot, error) {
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
		if zoned && arg.TemperatureC == nil {
			return nil, errors.New("incomplete time program arguments")
		}
		slots[i].TemperatureC = arg.TemperatureC
	}
	return slots, nil
}
