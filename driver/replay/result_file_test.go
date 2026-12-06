package replay

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type resultFile struct {
	Repository        string             `json:"repository"`
	Kind              string             `json:"kind"`
	Case              string             `json:"case"`
	Commit            string             `json:"commit"`
	DestinationCommit string             `json:"tested_destination_commit"`
	DonorCommit       string             `json:"tested_donor_sha"`
	OldStatus         int                `json:"old_status"`
	NewStatus         int                `json:"new_status"`
	OldOutput         string             `json:"old_output"`
	NewOutput         string             `json:"new_output"`
	Differences       []resultDifference `json:"differences"`
	Compared          []string           `json:"compared"`
}

type resultDifference struct {
	Case       string  `json:"case"`
	Field      string  `json:"field"`
	OldPresent bool    `json:"old_present"`
	Old        *string `json:"old"`
	New        *string `json:"new"`
}

type resultSide struct {
	fields   map[string][]any
	complete bool
}

func (s *resultSide) add(field string, value any) {
	if s.fields != nil {
		s.fields[field] = append(s.fields[field], value)
	}
}

func (s resultSide) status() int {
	if s.complete {
		return 0
	}
	return 1
}

type resultObservation struct {
	old, new resultSide
}

type rowResultWriter struct {
	dir, commit, donor string
}

func newRowResultWriter(t *testing.T) *rowResultWriter {
	t.Helper()
	dir := os.Getenv("EBUS_RESULTS")
	if dir == "" {
		return nil
	}
	root := os.Getenv("QQ01_ROOT")
	if root == "" {
		t.Fatal("EBUS_RESULTS requires QQ01_ROOT for the gateway pin")
	}
	pins := loadJSON[struct {
		References map[string]struct {
			Entries []struct{ ID, Commit string }
		}
	}](t, filepath.Join(root, "acceptance/oracle/references.json"))
	var donor string
	for _, entry := range pins.References["current"].Entries {
		if entry.ID == "gateway" {
			donor = entry.Commit
			break
		}
	}
	if donor == "" {
		t.Fatal("missing current gateway pin")
	}
	raw, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return &rowResultWriter{dir: dir, commit: strings.TrimSpace(string(raw)), donor: donor}
}

func (w *rowResultWriter) record(t *testing.T, name string, compared ...string) *resultObservation {
	t.Helper()
	observation := &resultObservation{
		old: resultSide{fields: make(map[string][]any)},
		new: resultSide{fields: make(map[string][]any)},
	}
	if w == nil {
		return observation
	}
	t.Cleanup(func() {
		record := resultFile{
			Kind: "row", Case: name, Compared: compared,
			OldStatus: observation.old.status(), NewStatus: observation.new.status(),
		}
		w.write(t, record, observation)
	})
	return observation
}

func (w *rowResultWriter) write(t *testing.T, record resultFile, observations *resultObservation) string {
	t.Helper()
	record.Repository = "ebusreg"
	record.Commit, record.DestinationCommit, record.DonorCommit = w.commit, w.commit, w.donor
	record.OldOutput = resultLines(t, observations.old)
	record.NewOutput = resultLines(t, observations.new)
	record.Differences = resultDifferences(record.Case, record.OldOutput, record.NewOutput)
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(w.dir, "EE05."+record.Kind+"."+record.Case+".json")
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func orderedSessionClass(class string) bool {
	return class == "publications" || class == "outcomes" || class == "public_outputs"
}

func sessionResult(t *testing.T, old, destination sessionClasses, record resultFile, oldError, newError string) *resultObservation {
	t.Helper()
	result := &resultObservation{
		old: resultSide{fields: make(map[string][]any)},
		new: resultSide{fields: make(map[string][]any)},
	}
	result.old.add("execution_status", record.OldStatus)
	result.new.add("execution_status", record.NewStatus)
	if oldError != "" {
		result.old.add("execution_error", oldError)
	}
	if newError != "" {
		result.new.add("execution_error", newError)
	}
	for _, class := range outputClasses {
		left, right := groupSessionRecords(old[class]), groupSessionRecords(destination[class])
		if orderedSessionClass(class) {
			result.old.add(class+".step_order", sessionRecordOrder(old[class]))
			result.new.add(class+".step_order", sessionRecordOrder(destination[class]))
		}
		for step := range right {
			if _, ok := left[step]; !ok {
				left[step] = nil
			}
		}
		for step, rows := range left {
			field := class + ".step." + sessionFieldSegment(step)
			switch class {
			case "acquisitions", "sends":
				result.addSessionFrames(field, rows, right[step])
			default:
				a := decodeJSON[any](t, []byte(sessionJSON(rows)))
				b := decodeJSON[any](t, []byte(sessionJSON(right[step])))
				result.addSessionMembers(field, a, b)
			}
		}
	}
	return result
}

func sessionFieldSegment(name string) string {
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsFunc(name, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-')
	}) {
		return "-" + hex.EncodeToString([]byte(name))
	}
	return name
}

func (result *resultObservation) addSessionMembers(field string, old, destination any) {
	switch left := old.(type) {
	case map[string]any:
		if right, ok := destination.(map[string]any); ok && len(left)+len(right) > 0 {
			for key, value := range left {
				member := field + "." + sessionFieldSegment(key)
				if other, ok := right[key]; ok {
					result.addSessionMembers(member, value, other)
				} else {
					result.old.add(member, value)
				}
			}
			for key, value := range right {
				if _, ok := left[key]; !ok {
					result.new.add(field+"."+sessionFieldSegment(key), value)
				}
			}
			return
		}
	case []any:
		if right, ok := destination.([]any); ok && len(left) > 0 && len(left) == len(right) {
			for i, value := range left {
				result.addSessionMembers(fmt.Sprintf("%s.%d", field, i), value, right[i])
			}
			return
		}
	}
	result.old.add(field, old)
	result.new.add(field, destination)
}

func (result *resultObservation) addSessionFrames(field string, old, destination []sessionRecord) {
	oldOrder, oldCount := result.old.addFrames(field, old)
	newOrder, newCount := result.new.addFrames(field, destination)
	sharedOrder := func(order []string) []string {
		left := maps.Clone(oldCount)
		for key, count := range left {
			left[key] = min(count, newCount[key])
		}
		shared := make([]string, 0, len(order))
		for _, key := range order {
			if left[key] > 0 {
				shared = append(shared, key)
				left[key]--
			}
		}
		return shared
	}
	result.old.add(field+".frame_order", sharedOrder(oldOrder))
	result.new.add(field+".frame_order", sharedOrder(newOrder))
}

func (side *resultSide) addFrames(field string, frames []sessionRecord) ([]string, map[string]int) {
	order := make([]string, 0, len(frames))
	counts := make(map[string]int)
	for _, frame := range frames {
		key := fmt.Sprintf("%x", sha256.Sum256([]byte(sessionJSON(frame))))
		order = append(order, key)
		counts[key]++
		side.add(field+".frame."+key, frame)
	}
	return order, counts
}

func assertSessionResultDifferences(t *testing.T, record resultFile) {
	t.Helper()
	lines := make(map[string]int)
	for _, line := range strings.Split(strings.TrimSuffix(record.OldOutput, "\n"), "\n") {
		lines[line]--
	}
	for _, line := range strings.Split(strings.TrimSuffix(record.NewOutput, "\n"), "\n") {
		lines[line]++
	}
	for _, diff := range record.Differences {
		if diff.Case != record.Case || diff.OldPresent != (diff.Old != nil) || diff.Old == nil && diff.New == nil {
			t.Errorf("invalid difference for %q: %+v", record.Case, diff)
		}
		if diff.Old != nil {
			line := diff.Field + "=" + *diff.Old
			if lines[line] >= 0 {
				t.Errorf("difference has no removed occurrence of %q", line)
			}
			lines[line]++
		}
		if diff.New != nil {
			line := diff.Field + "=" + *diff.New
			if lines[line] <= 0 {
				t.Errorf("difference has no added occurrence of %q", line)
			}
			lines[line]--
		}
	}
	for line, count := range lines {
		if count != 0 {
			t.Errorf("missing difference for %q: %d unmatched occurrences", line, count)
		}
	}
}

func resultLines(t *testing.T, side resultSide) string {
	t.Helper()
	var output strings.Builder
	for _, name := range sortedResultFields(side.fields) {
		for _, value := range side.fields[name] {
			data, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			decoder := json.NewDecoder(bytes.NewReader(data))
			decoder.UseNumber()
			var normalized any
			if err := decoder.Decode(&normalized); err != nil {
				t.Fatal(err)
			}
			data, err = json.Marshal(normalized)
			if err != nil {
				t.Fatal(err)
			}
			output.WriteString(name + "=" + string(data) + "\n")
		}
	}
	return output.String()
}

func resultFieldValues(output string) map[string][]string {
	fields := make(map[string][]string)
	for _, line := range strings.Split(output, "\n") {
		if field, value, ok := strings.Cut(line, "="); ok {
			fields[field] = append(fields[field], value)
		}
	}
	return fields
}

func resultDifferences(name, oldOutput, newOutput string) []resultDifference {
	oldFields, newFields := resultFieldValues(oldOutput), resultFieldValues(newOutput)
	fields := maps.Clone(oldFields)
	maps.Copy(fields, newFields)
	differences := []resultDifference{}
	for _, field := range sortedResultFields(fields) {
		oldValues, newValues := oldFields[field], newFields[field]
		shared := min(len(oldValues), len(newValues))
		for i := range shared {
			if oldValues[i] != newValues[i] {
				differences = append(differences, resultDifference{name, field, true, &oldValues[i], &newValues[i]})
			}
		}
		for i := shared; i < len(newValues); i++ {
			differences = append(differences, resultDifference{name, field, false, nil, &newValues[i]})
		}
		for i := shared; i < len(oldValues); i++ {
			differences = append(differences, resultDifference{name, field, true, &oldValues[i], nil})
		}
	}
	return differences
}

func sortedResultFields[V any](fields map[string]V) []string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestResultFileDifferencesCompareOccurrences(t *testing.T) {
	first, second, replaced := `"first=value"`, `2`, `false`
	for _, tc := range []struct {
		name, oldOutput, newOutput string
		want                       []resultDifference
	}{
		{"equal", "field=2\n", "field=2\n", []resultDifference{}},
		{"changed", "field=2\n", "field=false\n", []resultDifference{{"changed", "field", true, &second, &replaced}}},
		{"added", "", "extra=2\n", []resultDifference{{"added", "extra", false, nil, &second}}},
		{"removed", "gone=2\n", "", []resultDifference{{"removed", "gone", true, &second, nil}}},
		{"repeated", "repeat=\"first=value\"\nrepeat=2\n", "repeat=false\nrepeat=2\n",
			[]resultDifference{{"repeated", "repeat", true, &first, &replaced}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resultDifferences(tc.name, tc.oldOutput, tc.newOutput); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("differences = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestResultFileLinesSortFieldsAndObjectKeys(t *testing.T) {
	side := resultSide{fields: make(map[string][]any)}
	side.add("z", json.RawMessage(`{ "z": [null, {"y": 2, "a": 3}], "a": 9007199254740993 }`))
	side.add("a", "first")
	side.add("a", "second")
	const want = "a=\"first\"\na=\"second\"\nz={\"a\":9007199254740993,\"z\":[null,{\"a\":3,\"y\":2}]}\n"
	if got := resultLines(t, side); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestResultFileRecordsConfigurationBoundNullChanges(t *testing.T) {
	const name = "dhw_outdoor_bivalence_temperature_limit_bound"
	const member = "system_config." + name
	null, oldObject, newObject := `null`, `{"MaxC":55}`, `{"max_c":55}`
	fields := map[string]string{name: "DhwBivalenceBound"}
	boundFields := map[string]string{"max_c": "MaxC"}
	for _, tc := range []struct {
		name, old, new, oldLine, newLine string
		differences                      []resultDifference
	}{
		{"null_to_object", null, newObject, member + "=null\n", member + "=" + newObject + "\n",
			[]resultDifference{{"system_config", member, true, &null, &newObject}}},
		{"object_to_null", oldObject, null, member + "=" + oldObject + "\n", member + "=null\n",
			[]resultDifference{{"system_config", member, true, &oldObject, &null}}},
		{"both_null", null, null, member + "=null\n", member + "=null\n", []resultDifference{}},
		{"both_objects", oldObject, newObject, member + ".max_c=55\n", member + ".max_c=55\n", []resultDifference{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writer *rowResultWriter
			result := writer.record(t, "system_config", "retained_members")
			old := map[string]json.RawMessage{"DhwBivalenceBound": json.RawMessage(tc.old)}
			current := map[string]json.RawMessage{name: json.RawMessage(tc.new)}
			recordViewFields(result, "system_config", current, fields, old, boundFields)
			oldOutput, newOutput := resultLines(t, result.old), resultLines(t, result.new)
			if oldOutput != tc.oldLine || newOutput != tc.newLine {
				t.Errorf("output = (%q, %q), want (%q, %q)", oldOutput, newOutput, tc.oldLine, tc.newLine)
			}
			if got := resultDifferences("system_config", oldOutput, newOutput); !reflect.DeepEqual(got, tc.differences) {
				t.Errorf("differences = %+v, want %+v", got, tc.differences)
			}
		})
	}
}

func TestWholeSessionResultRecordsFrameAndExecutionChanges(t *testing.T) {
	first := sessionRecord{"step": "refresh", "value": "first"}
	second := sessionRecord{"step": "refresh", "value": "second"}
	third := sessionRecord{"step": "refresh", "value": "third"}
	old := sessionClasses{"acquisitions": {first, third, second, third}}
	current := sessionClasses{"acquisitions": {second, third, first}}
	const failure = "failed write\nreason=unbound"
	writer := &rowResultWriter{dir: t.TempDir(), commit: "destination", donor: "gateway"}
	record := resultFile{Kind: "whole-session", Case: "partial", OldStatus: 0, NewStatus: 1, Compared: outputClasses}
	path := writer.write(t, record, sessionResult(t, old, current, record, "", failure))
	actual := loadJSON[resultFile](t, path)
	assertSessionResultDifferences(t, actual)
	if actual.OldStatus != 0 || actual.NewStatus != 1 {
		t.Fatalf("got execution statuses %d/%d, want 0/1", actual.OldStatus, actual.NewStatus)
	}
	var removed, reordered, status, message int
	for _, diff := range actual.Differences {
		switch {
		case strings.HasPrefix(diff.Field, "acquisitions.step.refresh.frame."):
			if diff.Old == nil || *diff.Old != sessionJSON(third) || diff.New != nil {
				t.Fatalf("frame difference = %+v, want one removed third frame", diff)
			}
			removed++
		case diff.Field == "acquisitions.step.refresh.frame_order":
			reordered++
		case diff.Field == "execution_status":
			status++
		case diff.Field == "execution_error":
			if diff.Old != nil || diff.New == nil || *diff.New != sessionJSON(failure) {
				t.Fatalf("error difference = %+v, want the failed side's error text", diff)
			}
			message++
		default:
			t.Errorf("unexpected difference %q", diff.Field)
		}
	}
	if removed != 1 || reordered != 1 || status != 1 || message != 1 {
		t.Errorf("got %d removed frames, %d order changes, %d status changes, %d errors, want one each",
			removed, reordered, status, message)
	}
}
