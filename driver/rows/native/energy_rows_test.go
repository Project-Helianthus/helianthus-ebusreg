package native

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestVaillantEnergyCatalogues(t *testing.T) {
	if caseID := os.Getenv("MANIFEST_CASE"); caseID != "" {
		checkCatalogueProjection(t, caseID)
		return
	}
	rows, err := EnergyDirections()
	if err != nil {
		t.Fatal(err)
	}
	statistics, err := catalogvaillant.B516StatisticsDirectionEntries()
	if err != nil || len(statistics) == 0 || len(rows) <= len(statistics) {
		t.Fatalf("missing energy directions: %d rows, %d statistics, %v", len(rows), len(statistics), err)
	}
	for i, entry := range statistics {
		key := entry.B516StatisticsDirectionKey
		row := rows[i]
		if row.Family != key.B516StatisticsDirectionFamily || row.Variant != key.B516StatisticsDirectionVariant ||
			row.Field != key.B516StatisticsDirectionField || row.Direction != key.B516StatisticsDirection ||
			row.Freshness != entry.B516StatisticsDirectionFreshness || row.Level != entry.B516StatisticsDirectionGrade {
			t.Errorf("B516 row %d = %+v", i, row)
		}
	}
	reads := EnergySweepReads("controller-700")
	if len(reads) != 2 {
		t.Fatalf("yield reads = %v", reads)
	}
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for i, source := range []string{"solar", "environment"} {
		read := reads[i]
		valid := EnergySweepDirection(read.Retain([]byte{42, 0, 0, 0}, now), "test")
		if valid.Period != "all" || valid.Source != source || valid.Usage != "yield" || valid.Freshness != "test" ||
			valid.ValueKWh == nil || *valid.ValueKWh != 42 || valid.ObservedAt != now.Format(time.RFC3339Nano) {
			t.Errorf("yield = %+v", valid)
		}
		raw := []byte{0xff, 0xff, 0xff, 0xff}
		entry := read.Retain(raw, now)
		var detail *nativepoints.DecodeError
		if !errors.As(entry.DecodeError, &detail) || detail.Failure != nativepoints.DecodeSentinel || entry.Native != nil || entry.SI != nil {
			t.Errorf("yield sentinel = %+v", entry)
		}
		direction := EnergySweepDirection(entry, "test")
		if direction.ValueKWh != nil || direction.Label == "" || !bytes.Equal(direction.Raw, raw) {
			t.Errorf("yield sentinel projection = %+v", direction)
		}
	}
}

func checkCatalogueProjection(t *testing.T, caseID string) {
	t.Helper()
	switch {
	case strings.HasPrefix(caseID, "b507_energy_candidates:"):
		checkCandidateProjection(t, caseID)
	case strings.HasPrefix(caseID, "b516_statistics_directions:"):
		checkStatisticsProjection(t, caseID)
	case strings.HasPrefix(caseID, "ab20-"):
		checkDirectionalTypeProjection(t, caseID)
	default:
		t.Fatalf("unknown energy catalogue case %q", caseID)
	}
}

func checkCandidateProjection(t *testing.T, caseID string) {
	t.Helper()
	keys, err := catalogvaillant.B507EnergyCandidateEntries()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := EnergyCandidates()
	if err != nil || len(rows) != len(keys) {
		t.Fatalf("candidate rows = %d, keys = %d, error = %v", len(rows), len(keys), err)
	}
	for i, entry := range keys {
		key := canonicalCatalogueKey(t, entry.B507EnergyCandidateKey)
		if caseID != "b507_energy_candidates:"+key {
			continue
		}
		row := rows[i]
		reportCatalogueProjection(t, caseID, key, map[string]any{
			"name": row.Name, "family": row.Family, "variant": row.Variant, "field": row.Field,
			"level": row.Level, "raw": row.Raw, "register": row.Register, "note": row.Note,
		})
		return
	}
	t.Fatalf("no candidate for %q", caseID)
}

func checkStatisticsProjection(t *testing.T, caseID string) {
	t.Helper()
	keys, err := catalogvaillant.B516StatisticsDirectionEntries()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := EnergyDirections()
	if err != nil || len(rows) < len(keys) {
		t.Fatalf("direction rows = %d, statistics keys = %d, error = %v", len(rows), len(keys), err)
	}
	for i, entry := range keys {
		selector := entry.B516StatisticsDirectionKey
		fields := map[string]any{
			"family": selector.B516StatisticsDirectionFamily, "variant": selector.B516StatisticsDirectionVariant,
			"operation": selector.B516StatisticsDirectionOperation, "direction": selector.B516StatisticsDirection,
			"field": selector.B516StatisticsDirectionField,
		}
		if selector.B516StatisticsDirectionSelector != nil {
			fields["selector"] = selector.B516StatisticsDirectionSelector
		}
		key := canonicalCatalogueKey(t, fields)
		if caseID == "b516_statistics_directions:"+key {
			reportCatalogueProjection(t, caseID, key, energyDirectionFields(rows[i]))
			return
		}
	}
	t.Fatalf("no statistics direction for %q", caseID)
}

func checkDirectionalTypeProjection(t *testing.T, caseID string) {
	t.Helper()
	statistics, err := catalogvaillant.B516StatisticsDirectionEntries()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := catalogvaillant.B516DirectionalTypeEntries()
	if err != nil {
		t.Fatal(err)
	}
	var types []struct {
		ID  string                                 `json:"id"`
		Key catalogvaillant.B516DirectionalTypeKey `json:"key"`
	}
	if err := json.Unmarshal(raw, &types); err != nil {
		t.Fatal(err)
	}
	rows, err := EnergyDirections()
	if err != nil || len(rows) != len(statistics)+len(types) {
		t.Fatalf("direction rows = %d, statistics keys = %d, type keys = %d, error = %v", len(rows), len(statistics), len(types), err)
	}
	for i, entry := range types {
		if caseID == entry.ID {
			key := canonicalCatalogueKey(t, entry.Key)
			reportCatalogueProjection(t, caseID, key, energyDirectionFields(rows[len(statistics)+i]))
			return
		}
	}
	t.Fatalf("no directional type for %q", caseID)
}

func energyDirectionFields(row output.EnergyDirection) map[string]any {
	return map[string]any{
		"name": row.Name, "family": row.Family, "variant": row.Variant, "field": row.Field,
		"direction": row.Direction, "period": row.Period, "source": row.Source, "usage": row.Usage,
		"freshness": row.Freshness, "level": row.Level, "label": row.Label, "value_kwh": row.ValueKWh,
		"raw": row.Raw, "scope_year": row.ScopeYear, "scope_month": row.ScopeMonth, "observed_at": row.ObservedAt,
	}
}

func canonicalCatalogueKey(t *testing.T, value any) string {
	t.Helper()
	var key map[string]json.RawMessage
	if err := json.Unmarshal(witnessJSON(t, value), &key); err != nil || key == nil {
		t.Fatalf("invalid catalogue key: %v", err)
	}
	return string(witnessJSON(t, key))
}

func reportCatalogueProjection(t *testing.T, caseID, key string, fields map[string]any) {
	t.Helper()
	if key != canonicalCatalogueKey(t, json.RawMessage(os.Getenv("MANIFEST_RAW"))) {
		t.Fatalf("case %q used a different catalogue key: %s", caseID, key)
	}
	pins := witnessPins(t)
	reportWitnessInput(t, caseID, key, "", "")
	if len(pins) != len(fields) {
		t.Errorf("case has %d pinned fields, compared %d", len(pins), len(fields))
	}
	for _, field := range witnessFieldNames(fields) {
		observed := json.RawMessage(witnessJSON(t, fields[field]))
		expected := json.RawMessage(pins[field])
		if !json.Valid(expected) {
			t.Errorf("%s has no JSON pin", field)
			continue
		}
		t.Logf("MANIFEST_FIELD %s", witnessJSON(t, map[string]any{
			"field": field, "expected": expected, "observed": observed,
		}))
		if !bytes.Equal(expected, observed) {
			t.Errorf("%s = %s, want %s", field, observed, expected)
		}
	}
}

func witnessJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func witnessPins(t *testing.T) map[string]string {
	t.Helper()
	var pins map[string]string
	if err := json.Unmarshal([]byte(os.Getenv("MANIFEST_PINNED_FIELDS")), &pins); err != nil || len(pins) == 0 {
		t.Fatalf("missing manifest field pins: %v", err)
	}
	return pins
}

func witnessFieldNames[V any](fields map[string]V) []string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func reportWitnessInput(t *testing.T, caseID, raw, qualifiers, state string) {
	t.Helper()
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=%s", caseID, os.Getenv("MANIFEST_ROW"), os.Getenv("MANIFEST_ASSERTION"))
	t.Logf("MANIFEST_INPUT raw=%s qualifiers=%s clock= state=%s", raw, qualifiers, state)
}

func reportSpecificationWitness(t *testing.T, caseID string, raw []byte, qualifiers, state string, fields map[string]string) {
	t.Helper()
	reportWitnessInput(t, caseID, hex.EncodeToString(raw), qualifiers, state)
	pins := witnessPins(t)
	if len(fields) != len(pins) {
		t.Errorf("case has %d pinned fields, compared %d", len(pins), len(fields))
	}
	for _, field := range witnessFieldNames(fields) {
		expected, pinned := pins[field]
		observed := fields[field]
		t.Logf("MANIFEST_FIELD field=%s expected=%s observed=%s", field, expected, observed)
		if !pinned || expected != observed {
			t.Errorf("%s = %q, want pinned %q", field, observed, expected)
		}
	}
}

// QQ06ROW {"id":"b501-positive-status","signature":{"family":"ebus","inverse":"none","selector_fields":["command","direction"]}}
// QQ06ROW {"id":"b502-return-data","signature":{"family":"ebus","inverse":"none","selector_fields":["command","direction"]}}
func TestVaillantLegacyServiceSeparatesStatusFromReturnData(t *testing.T) {
	caseID := os.Getenv("MANIFEST_CASE")
	if caseID == "" {
		return
	}
	secondary, ok := map[string]byte{"b501-positive-status": 1, "b502-return-data": 2}[caseID]
	if !ok {
		t.Fatalf("unknown legacy reply case %q", caseID)
	}
	input := []byte{0xff, 0}
	got, err := DecodeVaillantCatalogue(0xb5, secondary, 0, input)
	if err != nil || !got.Found {
		t.Fatalf("legacy reply: %v, found %t", err, got.Found)
	}
	var decoded struct {
		Role  string `json:"service_role"`
		Grade string `json:"candidate_grade"`
	}
	if err := json.Unmarshal(got.Decode, &decoded); err != nil {
		t.Fatal(err)
	}
	reportSpecificationWitness(t, caseID, input, fmt.Sprintf("B5%02X", secondary), "", map[string]string{
		"service_role": decoded.Role, "candidate_grade": decoded.Grade, "raw": hex.EncodeToString(got.Raw),
	})
}

// QQ06ROW {"id":"b501-symbolic-write","signature":{"family":"ebus","inverse":"none","selector_fields":["command","direction","address_mode"]}}
// QQ06ROW {"id":"b512-op0f-explicit-output","signature":{"family":"ebus","inverse":"none","selector_fields":["command","operation","direction","variant"]}}
func TestVaillantExplicitOutputWritesSendOnlyWhenInvoked(t *testing.T) {
	caseID := os.Getenv("MANIFEST_CASE")
	if caseID == "" {
		return
	}
	reg := &writeRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	var sent []protocol.Frame
	send := func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		sent = append(sent, frame)
		return &protocol.Frame{Data: []byte{0xb5, 2, 0}}, nil
	}
	switch caseID {
	case "b501-symbolic-write":
		raw := []byte{0x42}
		const address = uint16(4660)
		if err := DeclareLegacySymbolicWrite(reg, semdriver.NodeRef{}, "device", fixedRoute(1, 2, send)); err != nil {
			t.Fatal(err)
		}
		input := witnessJSON(t, map[string]any{"address": address, "data": raw})
		callExplicitWrite(t, caseID, reg.methods["write_legacy_symbolic"], input, raw, fmt.Sprintf("address=%d,explicit-write", address), &sent, 1)
	case "b512-op0f-explicit-output":
		raw := []byte{3, 2}
		if err := DeclareHeatPumpWrites(reg, semdriver.NodeRef{}, "device", fixedRoute(1, 2, send)); err != nil {
			t.Fatal(err)
		}
		callExplicitWrite(t, caseID, reg.methods["set_io_expander"], witnessJSON(t, raw), raw, "explicit-write", &sent, 0x12)
	default:
		t.Fatalf("unknown explicit write case %q", caseID)
	}
}

func callExplicitWrite(t *testing.T, caseID string, method semdriver.NativeMethod, input, raw []byte, qualifiers string, sent *[]protocol.Frame, secondary byte) {
	t.Helper()
	declarationSends := len(*sent)
	if method == nil {
		t.Fatal("explicit write method is absent")
	}
	if _, err := method(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != declarationSends+1 {
		t.Fatalf("invocation sent %d frames, want one", len(*sent)-declarationSends)
	}
	frame := (*sent)[declarationSends]
	if frame.Primary != 0xb5 || frame.Secondary != secondary || frame.Source != 1 || frame.Target != 2 ||
		frame.FrameType != protocol.FrameTypeInitiatorTarget {
		t.Fatalf("unexpected explicit write frame: %+v", frame)
	}
	reportSpecificationWitness(t, caseID, raw, qualifiers, "", map[string]string{
		"request": hex.EncodeToString(frame.Data), "declaration_sends": fmt.Sprint(declarationSends),
	})
}

func TestVaillantStatisticsReplyRequiresMatchingSelectors(t *testing.T) {
	clock := time.Date(2024, time.March, 15, 8, 0, 0, 0, time.UTC)
	for _, read := range EnergyStatisticsReads(clock) {
		request := read.serviceData
		if !bytes.Equal(request, []byte{0x10, 2, 0xff, 0xff, 4, 3, 0x60, 0x30}) {
			continue
		}
		raw := []byte{2, 0, 0, 4, 3, 0x60, 0x30, 0, 0x50, 0xc3, 0x47, 0xaa}
		if entry := read.Retain(raw, clock); entry.DecodeError != nil {
			t.Fatalf("matching reply: %v", entry.DecodeError)
		}
		for _, selector := range []struct {
			name   string
			offset int
			value  byte
		}{{"period", 0, 1}, {"source", 3, 3}, {"usage", 4, 4}, {"date-low", 5, 0x40}, {"date-high", 6, 0x32}} {
			t.Run(selector.name, func(t *testing.T) {
				mismatch := bytes.Clone(raw)
				mismatch[selector.offset] = selector.value
				entry := read.Retain(mismatch, clock)
				got := EnergyStatisticsDirection(entry, "test")
				if entry.DecodeError == nil || got.ValueKWh != nil || !bytes.Equal(got.Raw, mismatch) {
					t.Fatalf("mismatched reply %x: decode error %v, direction %+v", mismatch, entry.DecodeError, got)
				}
			})
		}
		return
	}
	t.Fatal("missing monthly gas climate request for 2024-03")
}
