package output

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	zoneProgramMethod = semdriver.MemberID("ebus_v1_semantic_schedules_set_zone_time_program")
	dhwProgramMethod  = semdriver.MemberID("ebus_v1_semantic_schedules_set_dhw_time_program")
)

type scheduleMethodRegistry struct {
	semdriver.NativeRegistry
	methods map[semdriver.MemberID]semdriver.NativeMethod
}

func (r scheduleMethodRegistry) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, method semdriver.NativeMethod) error {
	r.methods[spec.Local] = method
	return nil
}

type scheduleCall struct {
	zone, weekday int
	slots         []MCPTimeProgramSlot
}

type recordingScheduleWriter struct{ calls []scheduleCall }

func (w *recordingScheduleWriter) SetZoneTimeProgram(_ context.Context, zone, weekday int, slots []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error) {
	w.calls = append(w.calls, scheduleCall{zone, weekday, slots})
	return &MCPTimeProgramWriteResult{Success: true}, nil
}

func (w *recordingScheduleWriter) SetDhwTimeProgram(_ context.Context, weekday int, slots []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error) {
	w.calls = append(w.calls, scheduleCall{-1, weekday, slots})
	return &MCPTimeProgramWriteResult{Success: true}, nil
}

func scheduleMethods(t *testing.T) (map[semdriver.MemberID]semdriver.NativeMethod, *recordingScheduleWriter) {
	t.Helper()
	registry := scheduleMethodRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	writer := &recordingScheduleWriter{}
	if err := DeclareScheduleMethods(registry, semdriver.NodeRef{}, "", writer); err != nil {
		t.Fatal(err)
	}
	return registry.methods, writer
}

func scheduleRequest(t *testing.T, method semdriver.MemberID, slots ...any) []byte {
	t.Helper()
	request := map[string]any{"weekday": 2, "slots": slots}
	if method == zoneProgramMethod {
		request["zone"] = 1
	}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func completeSlot(method semdriver.MemberID) map[string]any {
	slot := map[string]any{"start_hour": 5, "start_minute": 10, "end_hour": 21, "end_minute": 40}
	if method == zoneProgramMethod {
		slot["temperature_c"] = 20.5
	}
	return slot
}

func TestScheduleMethodsRefuseASlotWithoutATime(t *testing.T) {
	for _, method := range []semdriver.MemberID{zoneProgramMethod, dhwProgramMethod} {
		for _, field := range []string{"start_hour", "start_minute", "end_hour", "end_minute"} {
			missing, null := completeSlot(method), completeSlot(method)
			delete(missing, field)
			null[field] = nil
			for _, tc := range []struct {
				name  string
				slots []any
				want  string
			}{
				{"missing", []any{missing}, "slot 0: " + field + " is required"},
				{"null", []any{null}, "slot 0: " + field + " is required"},
				{"second slot missing", []any{completeSlot(method), missing}, "slot 1: " + field + " is required"},
				{"second slot null", []any{completeSlot(method), null}, "slot 1: " + field + " is required"},
			} {
				t.Run(string(method)+"/"+field+"/"+tc.name, func(t *testing.T) {
					methods, writer := scheduleMethods(t)
					result, err := methods[method](context.Background(), scheduleRequest(t, method, tc.slots...))
					if err == nil || err.Error() != tc.want || result != nil {
						t.Errorf("returned %s, %v, want error %q", result, err, tc.want)
					}
					if len(writer.calls) != 0 {
						t.Errorf("writer received %+v", writer.calls)
					}
				})
			}
		}
		t.Run(string(method)+"/null slot", func(t *testing.T) {
			methods, writer := scheduleMethods(t)
			result, err := methods[method](context.Background(), scheduleRequest(t, method, completeSlot(method), nil))
			if err == nil || !strings.Contains(err.Error(), "slot 1: start_hour is required") || len(writer.calls) != 0 {
				t.Errorf("returned %s, %v after %+v", result, err, writer.calls)
			}
		})
	}
	t.Run("zone slot without a temperature", func(t *testing.T) {
		methods, writer := scheduleMethods(t)
		slot := completeSlot(zoneProgramMethod)
		delete(slot, "temperature_c")
		result, err := methods[zoneProgramMethod](context.Background(), scheduleRequest(t, zoneProgramMethod, slot))
		if err == nil || len(writer.calls) != 0 {
			t.Errorf("returned %s, %v after %+v", result, err, writer.calls)
		}
	})
}

func TestScheduleMethodsPassCompleteSlots(t *testing.T) {
	temperature := 20.5
	for _, method := range []semdriver.MemberID{zoneProgramMethod, dhwProgramMethod} {
		zone, degrees := -1, (*float64)(nil)
		if method == zoneProgramMethod {
			zone, degrees = 1, &temperature
		}
		midnight := completeSlot(method)
		for _, field := range []string{"start_hour", "start_minute", "end_hour", "end_minute"} {
			midnight[field] = 0
		}
		for _, tc := range []struct {
			name  string
			slots []any
			want  []MCPTimeProgramSlot
		}{
			{"distinct times", []any{completeSlot(method)}, []MCPTimeProgramSlot{{5, 10, 21, 40, degrees}}},
			{"explicit midnight", []any{midnight}, []MCPTimeProgramSlot{{0, 0, 0, 0, degrees}}},
			{"no slots", []any{}, []MCPTimeProgramSlot{}},
			{"null slots", nil, nil},
		} {
			t.Run(string(method)+"/"+tc.name, func(t *testing.T) {
				methods, writer := scheduleMethods(t)
				result, err := methods[method](context.Background(), scheduleRequest(t, method, tc.slots...))
				if err != nil || string(result) != `{"success":true,"slot_results":null}` {
					t.Fatalf("returned %s, %v", result, err)
				}
				if want := []scheduleCall{{zone, 2, tc.want}}; !reflect.DeepEqual(writer.calls, want) {
					t.Errorf("writer received %+v, want %+v", writer.calls, want)
				}
			})
		}
	}
}
