package replay

import (
	"encoding/json"
	"reflect"
	"testing"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestRetainedReplayPairsQualifiedRecordsWithLocalMembers(t *testing.T) {
	root := semdriver.ViewType{Name: "ebusreg_zone", Record: true, List: true}
	types := map[semdriver.MemberID]semdriver.ViewType{
		"zone.id":           {Name: "String"},
		"zone.state":        {Name: "ebusreg_zone_state", Record: true},
		"zone_state.active": {Name: "Boolean"},
		"zone_state.count":  {Name: "Int"},
		"zone_state.target": {Name: "Float", Nullable: true},
	}
	fields := map[string]map[string]string{
		"zone":       {"id": "ID", "state": "State"},
		"zone_state": {"active": "Active", "count": "Count", "target": "Target"},
	}
	got := json.RawMessage(`[
		{"id":"first","state":{"active":false,"count":9007199254740993,"target":null}},
		{"id":"second","state":{"active":true,"count":0,"target":1.5}}
	]`)
	want := json.RawMessage(`[
		{"ID":"first","State":{"Active":false,"Count":9007199254740993,"Target":null}},
		{"ID":"second","State":{"Active":true,"Count":0,"Target":1.5}}
	]`)
	result := resultObservation{
		old: resultSide{fields: map[string][]any{}},
		new: resultSide{fields: map[string][]any{}},
	}
	compareViewShape(t, "query.zones", root, got, want, types, fields, &result)

	expected := map[string][]any{
		"query.zones.count":          {2},
		"query.zones.0.id":           {json.RawMessage(`"first"`)},
		"query.zones.0.state.active": {json.RawMessage(`false`)},
		"query.zones.0.state.count":  {json.RawMessage(`9007199254740993`)},
		"query.zones.0.state.target": {json.RawMessage(`null`)},
		"query.zones.1.id":           {json.RawMessage(`"second"`)},
		"query.zones.1.state.active": {json.RawMessage(`true`)},
		"query.zones.1.state.count":  {json.RawMessage(`0`)},
		"query.zones.1.state.target": {json.RawMessage(`1.5`)},
	}
	for _, side := range []resultSide{result.old, result.new} {
		if !reflect.DeepEqual(side.fields, expected) {
			t.Errorf("observed %s, want %s", resultLines(t, side), resultLines(t, resultSide{fields: expected}))
		}
	}
}
