package driver

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

func TestFactoryB503ReadsUseSelectedInstanceAndTarget(t *testing.T) {
	var factory *Factory
	factory = retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		key := "first"
		if frame.Source == 0x33 {
			key = "second"
		}
		built, err := factory.admissionInstance(semdriver.InstanceKey(key))
		if err != nil {
			t.Error(err)
		} else if !built.mu.TryLock() {
			t.Errorf("instance %q held its lock during the bus send", key)
		} else {
			built.mu.Unlock()
		}
		slots := []byte{frame.Source, 0, 0xff, 0xff, frame.Target, 0, 0xff, 0xff, frame.Data[1], 0}
		switch len(frame.Data) {
		case 3:
			if frame.Data[2] == 1 {
				return []byte{1}
			}
			return append([]byte{frame.Data[2]}, slots...)
		default:
			if frame.Data[0] == 1 {
				return append([]byte{frame.Target}, slots...)
			}
			return slots
		}
	})
	first := startAdmittedRetainedCalls(t, factory, "first", 0x10, 0x19)
	second := startAdmittedRetainedCalls(t, factory, "second", 0x33, 0x38)
	ctx := context.Background()

	current, readErr := factory.ErrorsGet("first", ctx, 0x08)
	if readErr != nil || len(current.Slots) != 5 || current.Slots[0] == nil || *current.Slots[0] != 0x10 {
		t.Fatalf("current errors = %+v, error = %v", current, readErr)
	}
	current, readErr = factory.ServiceCurrentGet("second", ctx, 0x15)
	if readErr != nil || current.FirstActiveError == nil || *current.FirstActiveError != 0x33 {
		t.Fatalf("current service = %+v, error = %v", current, readErr)
	}
	record, readErr := factory.ErrorHistory("second", ctx, 0x38)
	if readErr != nil || record.Index != 0x38 {
		t.Fatalf("error history = %+v, error = %v", record, readErr)
	}
	record, readErr = factory.ServiceHistory("first", ctx, 0x15)
	if readErr != nil || record.Index != 0x15 {
		t.Fatalf("service history = %+v, error = %v", record, readErr)
	}
	list, readErr := factory.ErrorsHistoryList("second", ctx, 0x08)
	if readErr != nil || len(list.Records) != 1 || list.Records[0].Index != 0 ||
		list.Failure == nil || list.Failure.Index != 1 || list.Failure.Code != "DECODE_FAILED" {
		t.Fatalf("errors history list = %+v, error = %v", list, readErr)
	}

	if got, want := retainedCallsFrames(first), []string{"10>08 b503:0001", "10>15 b503:0102"}; !slices.Equal(got, want) {
		t.Errorf("first instance frames = %v, want %v", got, want)
	}
	if got, want := retainedCallsFrames(second), []string{"33>15 b503:0002", "33>38 b503:0101", "33>08 b503:010100", "33>08 b503:010101"}; !slices.Equal(got, want) {
		t.Errorf("second instance frames = %v, want %v", got, want)
	}
}

func TestFactoryB503ReadsRejectUnknownUnstartedAndStoppedInstances(t *testing.T) {
	factory := retainedCallsFactory(t, func(protocol.Frame) []byte { return nil })
	built := constructRetainedCalls(t, factory, "known", 0)
	ctx := context.Background()
	const target = 0x08
	assertRejected := func(key, want string) {
		t.Helper()
		_, current := factory.ErrorsGet(key, ctx, target)
		_, service := factory.ServiceCurrentGet(key, ctx, target)
		_, history := factory.ErrorHistory(key, ctx, target)
		_, serviceHistory := factory.ServiceHistory(key, ctx, target)
		_, list := factory.ErrorsHistoryList(key, ctx, target)
		var zero byte
		limit := 1
		_, indexedError := factory.ErrorHistoryAt(key, ctx, target, &zero)
		_, indexedService := factory.ServiceHistoryAt(key, ctx, target, &zero)
		_, boundedList := factory.ErrorsHistoryListWithLimit(key, ctx, target, &limit)
		for index, got := range []*owner.B503ReadError{current, service, history, serviceHistory, list, indexedError, indexedService, boundedList} {
			if got == nil || got.Error() != want {
				t.Errorf("read %d for %q error = %v, want %q", index, key, got, want)
			}
		}
	}
	assertRejected("unknown", `instance "unknown" was not constructed by this factory`)
	assertRejected("known", `instance "known" is not running`)
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	_, unadmitted := factory.ErrorsGet("known", ctx, target)
	if unadmitted == nil || unadmitted.Code != "TRANSPORT_DOWN" {
		t.Errorf("read before source admission = %v, want TRANSPORT_DOWN", unadmitted)
	}
	if report := built.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop = %+v", report)
	}
	assertRejected("known", `instance "known" is not running`)
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("stopped calls sent frames: %v", got)
	}
}

func TestFactoryB503ReadsExposeOnlyFixedOperations(t *testing.T) {
	factory := reflect.TypeFor[*Factory]()
	for _, tc := range []struct {
		name   string
		option reflect.Type
	}{
		{name: "ErrorsGet"}, {name: "ServiceCurrentGet"}, {name: "ErrorHistory"},
		{name: "ServiceHistory"}, {name: "ErrorsHistoryList"},
		{name: "ErrorHistoryAt", option: reflect.TypeFor[*byte]()},
		{name: "ServiceHistoryAt", option: reflect.TypeFor[*byte]()},
		{name: "ErrorsHistoryListWithLimit", option: reflect.TypeFor[*int]()},
	} {
		method, ok := factory.MethodByName(tc.name)
		if !ok {
			t.Fatalf("Factory does not expose %s", tc.name)
		}
		wantInputs := []reflect.Type{factory, reflect.TypeFor[string](), reflect.TypeFor[context.Context](), reflect.TypeFor[byte]()}
		if tc.option != nil {
			wantInputs = append(wantInputs, tc.option)
		}
		signature := method.Type
		if signature.NumIn() != len(wantInputs) || signature.IsVariadic() {
			t.Fatalf("%s has unexpected inputs: %v", tc.name, signature)
		}
		for index, want := range wantInputs {
			if got := signature.In(index); got != want {
				t.Errorf("%s input %d = %v, want %v", tc.name, index, got, want)
			}
		}
		if signature.NumOut() != 2 || signature.Out(0).Kind() != reflect.Struct || signature.Out(1).Kind() != reflect.Pointer ||
			signature.Out(1).Elem().Kind() != reflect.Struct || !signature.Out(1).Implements(reflect.TypeFor[error]()) {
			t.Fatalf("%s has unexpected results: %v", tc.name, signature)
		}
		for _, result := range []reflect.Type{signature.Out(0), signature.Out(1).Elem()} {
			if !slices.ContainsFunc(reflect.VisibleFields(result), reflect.StructField.IsExported) {
				t.Errorf("%s result %v has no exported fields", tc.name, result)
			}
		}
	}
	for index := 0; index < factory.NumMethod(); index++ {
		method := factory.Method(index)
		for param := 1; param < method.Type.NumIn(); param++ {
			input := method.Type.In(param)
			if (input.Kind() == reflect.Slice || input.Kind() == reflect.Array) && input.Elem().Kind() == reflect.Uint8 {
				t.Errorf("Factory.%s takes a raw payload in %v", method.Name, method.Type)
			}
			if strings.Contains(input.String(), "protocol.Frame") {
				t.Errorf("Factory.%s takes a frame in %v", method.Name, method.Type)
			}
		}
	}
}

// B503HostFactoryForTest starts a registered instance on a recording wire.
func B503HostFactoryForTest(t *testing.T) (*Factory, func() []string) {
	t.Helper()
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		slots := []byte{0xff, 0xff, frame.Data[1], 0, 0, 0, 0xff, 0xff, frame.Target, 0}
		if frame.Data[0] == 0 {
			if frame.Data[1] == 3 {
				return []byte{0xab, 0x01}
			}
			return slots
		}
		index := byte(6)
		if len(frame.Data) == 3 {
			index = frame.Data[2]
			if frame.Target == 0x38 && index == 1 {
				return []byte{1}
			}
		}
		return append([]byte{index}, slots...)
	})
	built := startAdmittedRetainedCalls(t, factory, "host", 0x10, 0x19)
	releaseB503TestFence(t, built)
	return factory, func() []string { return retainedCallsFrames(built) }
}
