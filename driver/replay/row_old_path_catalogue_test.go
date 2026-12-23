package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func compareCatalogues(t *testing.T, frozen frozenSession) {
	t.Helper()
	const source, target = 113, 8
	wire := boilerBus(t, frozen, source)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	reg := startFactory(t, ctx, source, wire,
		registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: t.Name()})
	guard := waitMethod(t, ctx, reg, "decode_b517_local_guard")
	vectors := loadJSON[[]struct {
		ID, State         string
		Input             json.RawMessage
		Eligible          *bool
		False, Incomplete []string
	}](t, "../../catalog/vaillant/testdata/ab11aq11_b517_local_guard.json")
	if len(vectors) == 0 {
		t.Fatal("no local guard specification vectors")
	}
	for _, v := range vectors {
		t.Run(v.ID, func(t *testing.T) {
			raw, err := guard(ctx, v.Input)
			if err != nil {
				t.Fatal(err)
			}
			actual := decodeJSON[map[string]json.RawMessage](t, raw)
			if string(actual["state"]) != fmt.Sprintf("%q", v.State) {
				t.Errorf("guard state %s, expected %s", actual["state"], v.State)
			}
			checkGuardPredicates(t, actual["results"], v.Eligible, v.False, v.Incomplete)
			for key, before := range decodeJSON[map[string]any](t, v.Input) {
				if after, present := actual[key]; !present || !reflect.DeepEqual(before, decodeJSON[any](t, after)) {
					t.Errorf("guard did not retain %s", key)
				}
			}
			if string(actual["physical"]) != `"Unknown"` || string(actual["qualified"]) != "false" {
				t.Errorf("guard changed its physical or qualification disposition: %s", raw)
			}
		})
	}
	decode := waitMethod(t, ctx, reg, "decode_vaillant_catalogue")
	// The specification cases assert selection, byte retention and the
	// projection field at the registered method boundary.
	for _, v := range []struct {
		name, logical string
		subselector   *byte
		field, value  string
	}{
		{"B503_history_empty", "b5030100ffffffffffffff", bytePtr(2), "state", `"no-item"`},
		{"B503_history_short", "b5030100", bytePtr(2), "state", `"unknown-branch"`},
		{"B507_load", "b5070980", bytePtr(0x31), "percent", "-64"},
		{"B507_neighbour", "b5070980", bytePtr(0), "", ""},
		{"B516_statistics", "b51610020000030400000050c347aa", nil, "value_kwh", "100"},
		{"B516_unknown_period", "b516100a0000030400000050c347", nil, "grade", `"Hypothesis"`},
		{"B505_feedback", "b5053001", nil, "fields",
			`{"feedback":{"logical_position":3,"raw":"AQ==","number":1,"label":"accepted","grade":"Hypothesis"}}`},
	} {
		t.Run(v.name, func(t *testing.T) {
			logical := hexBytes(t, v.logical)
			args, err := json.Marshal(map[string]any{
				"primary": logical[0], "secondary": logical[1], "operation": logical[2],
				"logical": logical, "subselector": v.subselector,
			})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := decode(ctx, args)
			if err != nil {
				t.Fatal(err)
			}
			result := decodeJSON[struct {
				Found  bool
				Raw    []byte
				Decode map[string]json.RawMessage
			}](t, raw)
			if !bytes.Equal(result.Raw, logical) || result.Found != (v.field != "") ||
				string(result.Decode[v.field]) != v.value {
				t.Errorf("catalogue result %s", raw)
			}
		})
	}
	if len(wire.writes()) != 0 {
		t.Fatal("catalogue methods sent writes")
	}
}

func checkGuardPredicates(t *testing.T, data json.RawMessage, eligible *bool, falseFlags, incomplete []string) {
	t.Helper()
	predicates := decodeJSON[map[string]struct {
		State, Grade string
		Raw          json.RawMessage
		Flags        struct{ Value bool }
	}](t, data)
	if len(predicates) != 8 {
		t.Fatalf("guard returned %d predicates, want 8", len(predicates))
	}
	for name, p := range predicates {
		state := "complete"
		if slices.Contains(incomplete, name) {
			state = "incomplete"
		}
		value := !slices.Contains(falseFlags, name)
		if name == "eligible" && eligible != nil {
			value = *eligible
		}
		if p.State != state || p.Flags.Value != value || p.Grade != "Hypothesis" || p.Raw == nil {
			t.Errorf("guard predicate %s: %+v, want %s and %t", name, p, state, value)
		}
	}
}

func bytePtr(b byte) *byte { return &b }
