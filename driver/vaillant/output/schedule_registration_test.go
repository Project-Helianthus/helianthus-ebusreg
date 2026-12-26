package output

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	zoneProgramMethod = semdriver.MemberID("ebus_v1_semantic_schedules_set_zone_time_program")
	dhwProgramMethod  = semdriver.MemberID("ebus_v1_semantic_schedules_set_dhw_time_program")

	circulationProgramMethod = semdriver.MemberID("ebus_v1_semantic_schedules_set_circulation_time_program")
	silentProgramMethod      = semdriver.MemberID("ebus_v1_semantic_schedules_set_silent_time_program")
)

var programMethods = []semdriver.MemberID{zoneProgramMethod, dhwProgramMethod, circulationProgramMethod, silentProgramMethod}

type scheduleMethodRegistry struct {
	semdriver.NativeRegistry
	methods map[semdriver.MemberID]semdriver.NativeMethod
}

func (r scheduleMethodRegistry) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, method semdriver.NativeMethod) error {
	r.methods[spec.Local] = method
	return nil
}

type scheduleCall struct {
	program       string
	zone, weekday int
	slots         []MCPTimeProgramSlot
}

type recordingScheduleWriter struct{ calls []scheduleCall }

func (w *recordingScheduleWriter) record(program string, zone, weekday int, slots []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error) {
	w.calls = append(w.calls, scheduleCall{program, zone, weekday, slots})
	return &MCPTimeProgramWriteResult{Success: true}, nil
}

func (w *recordingScheduleWriter) SetZoneTimeProgram(_ context.Context, kind string, zone, weekday int, slots []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error) {
	return w.record(kind, zone, weekday, slots)
}

func (w *recordingScheduleWriter) SetDhwTimeProgram(_ context.Context, weekday int, slots []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error) {
	return w.record("dhw", -1, weekday, slots)
}

func (w *recordingScheduleWriter) SetCirculationTimeProgram(_ context.Context, weekday int, slots []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error) {
	return w.record("circulation", -1, weekday, slots)
}

func (w *recordingScheduleWriter) SetSilentTimeProgram(_ context.Context, weekday int, slots []MCPTimeProgramSlot) (*MCPTimeProgramWriteResult, error) {
	return w.record("silent", -1, weekday, slots)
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
		request["kind"] = "cooling"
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
	for _, method := range programMethods {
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
	for _, method := range programMethods {
		program, zone, degrees := "", -1, (*float64)(nil)
		switch method {
		case zoneProgramMethod:
			program, zone, degrees = "cooling", 1, &temperature
		case dhwProgramMethod:
			program = "dhw"
		case circulationProgramMethod:
			program = "circulation"
		case silentProgramMethod:
			program = "silent"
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
				if want := []scheduleCall{{program, zone, 2, tc.want}}; !reflect.DeepEqual(writer.calls, want) {
					t.Errorf("writer received %+v, want %+v", writer.calls, want)
				}
			})
		}
	}
}

// The zone method alone names a zone and a kind.
func TestScheduleMethodsRefuseArgumentsOfAnotherMethod(t *testing.T) {
	for _, method := range programMethods {
		var request map[string]any
		if err := json.Unmarshal(scheduleRequest(t, method, completeSlot(method)), &request); err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]any{"zone": 1, "kind": "heating", "weekday": 2} {
			changed := maps.Clone(request)
			if _, present := changed[name]; present {
				delete(changed, name)
			} else {
				changed[name] = value
			}
			data, err := json.Marshal(changed)
			if err != nil {
				t.Fatal(err)
			}
			methods, writer := scheduleMethods(t)
			if result, err := methods[method](context.Background(), data); err == nil || len(writer.calls) != 0 {
				t.Errorf("%s %s returned %s, %v after %+v", method, data, result, err, writer.calls)
			}
		}
	}
}
