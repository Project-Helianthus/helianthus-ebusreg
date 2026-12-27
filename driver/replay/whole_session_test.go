package replay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/host"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	vectorPrefix           = "acceptance/vectors/"
	sessionPrefix          = "current/sessions/vaillant/"
	fullSite               = "vaillant-poller-full-site"
	cacheSite              = "vaillant-poller-cache-hydrated-partial-reads"
	sessionSource          = 0xf0
	sessionController      = 0x15
	sessionBoiler          = 0x08
	sessionThermostatClass = 0x3a
)

type sessionRecord map[string]any
type sessionClasses map[string][]sessionRecord

var outputClasses = []string{"acquisitions", "sends", "publications", "withdrawals", "outcomes", "public_outputs"}

type sessionInput struct {
	Session, Scenario string
	Fixtures          []struct {
		Path   string
		Digest string `json:"sha256"`
	}
	Clock struct {
		Start     time.Time
		StepGap   string `json:"step_gap"`
		FrameCost string `json:"frame_cost"`
	}
	State struct {
		Seed string `json:"cache_seed"`
	}
	Input struct{ Steps []string }
}

type indexedSessionVector struct {
	Path, Role, Reference string
	Digest                string `json:"sha256"`
}

func TestEbusWholeSessionReplayRequiresOperands(t *testing.T) {
	const missingOperands = "set QQ01_ROOT to the absolute reference root and QQ01_SESSION to the relative indexed Vaillant session"
	for _, tc := range []struct {
		name     string
		env      []string
		wantExit int
		wantText string
	}{
		{name: "neither", wantText: "--- SKIP: TestEbusWholeSessionReplay"},
		{name: "root only", env: []string{"QQ01_ROOT=" + t.TempDir()}, wantExit: 1, wantText: missingOperands},
		{name: "session only", env: []string{"QQ01_SESSION=" + vectorPrefix + sessionPrefix + "poller-full-site/session.json"}, wantExit: 1, wantText: missingOperands},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestEbusWholeSessionReplay$", "-test.v")
			cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
				name, _, _ := strings.Cut(entry, "=")
				return name == "QQ01_ROOT" || name == "QQ01_SESSION"
			})
			cmd.Env = append(cmd.Env, tc.env...)
			output, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.wantExit || !bytes.Contains(output, []byte(tc.wantText)) {
				t.Fatalf("expected replay exit %d and %q, got %v\n%s", tc.wantExit, tc.wantText, err, output)
			}
			if tc.wantExit == 0 && !bytes.Contains(output, []byte("QQ01_ROOT and QQ01_SESSION are unset")) {
				t.Fatalf("expected skip to name both operands\n%s", output)
			}
		})
	}
}

func TestEbusWholeSessionReplay(t *testing.T) {
	root, rootSet := os.LookupEnv("QQ01_ROOT")
	selected, sessionSet := os.LookupEnv("QQ01_SESSION")
	if !rootSet && !sessionSet {
		t.Skip("QQ01_ROOT and QQ01_SESSION are unset; whole-session replay requires the reference checkout")
	}
	if !filepath.IsAbs(root) || !filepath.IsLocal(selected) || !strings.HasPrefix(selected, vectorPrefix+sessionPrefix) {
		t.Fatal("set QQ01_ROOT to the absolute reference root and QQ01_SESSION to the relative indexed Vaillant session")
	}
	work := t.TempDir()
	if outputDir := os.Getenv("QQ01_REPLAY_OUTPUT"); outputDir != "" {
		var err error
		work, err = os.MkdirTemp(outputDir, "session-")
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if status, _ := replayCommand(t, ctx, root, "acceptance/oracle/check.py", "--index"); status != 0 {
		t.Fatalf("acceptance index exit %d", status)
	}
	index := loadJSON[struct{ Vectors []indexedSessionVector }](t, filepath.Join(root, vectorPrefix, "index.json"))
	assertEarlierThermalGraph(t, root, index.Vectors)
	sessions := make(map[string]string)
	for _, entry := range index.Vectors {
		if entry.Role != "input" || entry.Reference != "current" || !strings.HasPrefix(entry.Path, sessionPrefix) || filepath.Base(entry.Path) != "session.json" {
			continue
		}
		input := loadJSON[sessionInput](t, filepath.Join(root, vectorPrefix, entry.Path))
		if sessions[input.Session] != "" {
			t.Fatalf("duplicate indexed session %s", input.Session)
		}
		sessions[input.Session] = entry.Path
	}
	selected = strings.TrimPrefix(selected, vectorPrefix)
	if selected != sessions[fullSite] && selected != sessions[cacheSite] {
		t.Fatalf("session %s is outside the required indexed pair", selected)
	}
	approval := sessionApproval(t)
	writer := newRowResultWriter(t)
	for _, name := range []string{fullSite, cacheSite} {
		t.Run(name, func(t *testing.T) {
			runWholeSession(t, ctx, root, work, name, sessions[name], index.Vectors, approval, writer)
		})
	}
}

func runWholeSession(t *testing.T, ctx context.Context, root, work, name, vector string, index []indexedSessionVector, approval sessionExpectations, writer *rowResultWriter) {
	if vector == "" {
		t.Fatal("missing indexed session")
	}
	inputPath := filepath.Join(root, vectorPrefix, vector)
	inputBytes := readFile(t, inputPath)
	inputDigest := verifySessionDigest(t, index, "input", vector, inputBytes)
	input := decodeJSON[sessionInput](t, inputBytes)
	oldPath := filepath.Join(work, name+"-old.json")
	oldStatus, oldError := replayCommand(t, ctx, root, "acceptance/oracle/replay_session.py", "--reference", "current", "--session", inputPath, "--output", oldPath)
	var old, actual sessionClasses
	if oldStatus == 0 {
		oldBytes := readFile(t, oldPath)
		expected := filepath.Join(filepath.Dir(vector), "output.json")
		verifySessionDigest(t, index, "expected-output", expected, oldBytes)
		frozen, err := os.ReadFile(filepath.Join(root, vectorPrefix, expected))
		if err == nil && !bytes.Equal(oldBytes, frozen) {
			t.Fatal("old execution differs from the committed output")
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if decodeJSON[frozenSession](t, oldBytes).InputDigest != inputDigest {
			t.Fatal("old output names a different input digest")
		}
		old = decodeJSONClasses(t, oldBytes)
	}
	t.Logf("destination execution: independent host, factory instance, %s", name)
	comparison := sessionComparison{t: t, name: name, entries: approval.Paired, used: map[int]int{}}
	actual, beforeSend, newErr := runDestinationSession(t, ctx, root, input, approval)
	newStatus := 0
	newError := ""
	if newErr != nil {
		newStatus = 1
		newError = newErr.Error()
	}
	t.Logf("execution statuses old=%d destination=%d", oldStatus, newStatus)
	oldExecution := map[string]any{"status": oldStatus, "error": ""}
	newExecution := map[string]any{"status": newStatus, "error": newError}
	comparison.compareValue("<session>", "execution_status", "", oldExecution, newExecution)
	writeSessionArtifact(t, filepath.Join(work, name+"-execution.json"), map[string]any{"old": oldExecution, "destination": newExecution})
	writeSessionArtifact(t, filepath.Join(work, name+"-destination.json"), actual)
	if oldStatus != 0 {
		t.Fatal("the indexed old replay did not produce actual output")
	}
	members := approval.AbsentWhenEmpty.Members
	old = projectSessionClasses(t, old, members)
	actual = projectSessionClasses(t, decodeJSON[sessionClasses](t, []byte(sessionJSON(actual))), members)
	comparison.identity = expectedSessionIdentities(t, name, old, sessionInventory(t)[0].SerialNumber)
	comparison.identityMatches = make(map[sessionIdentityPath]bool)
	comparison.compareClasses(old, actual, beforeSend)
	comparison.requireObserved()
	if writer != nil && !t.Failed() {
		result := resultFile{Kind: "whole-session", Case: name, Compared: outputClasses, OldStatus: oldStatus, NewStatus: newStatus}
		path := writer.write(t, result, sessionResult(t, old, actual, result, oldError, newError))
		assertSessionResultDifferences(t, loadJSON[resultFile](t, path))
	}
}

func replayCommand(t *testing.T, ctx context.Context, root string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "python3", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	log, err := cmd.CombinedOutput()
	var status int
	var message string
	if err != nil {
		status = -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			status = exit.ExitCode()
		}
		message = strings.TrimSpace(string(log))
		if message == "" {
			message = err.Error()
		}
	}
	t.Logf("%s -> exit %d (%v)\n%s", cmd, status, err, log)
	return status, message
}

func verifySessionDigest(t *testing.T, index []indexedSessionVector, role, path string, data []byte) string {
	t.Helper()
	var digests []string
	for _, entry := range index {
		if entry.Path == path && entry.Role == role && entry.Reference == "current" {
			digests = append(digests, entry.Digest)
		}
	}
	actual := fmt.Sprintf("%x", sha256.Sum256(data))
	if !slices.Equal(digests, []string{actual}) {
		t.Fatalf("%s %s digest=%s, indexed=%v", role, path, actual, digests)
	}
	t.Logf("verified indexed %s %s digest %s", role, path, actual)
	return actual
}

func decodeJSONClasses(t *testing.T, data []byte) sessionClasses {
	t.Helper()
	record := decodeJSON[map[string]json.RawMessage](t, data)
	classes := make(sessionClasses, len(outputClasses))
	for _, class := range outputClasses {
		raw, found := record[class]
		if !found {
			t.Fatalf("missing output class %s", class)
		}
		classes[class] = decodeJSON[[]sessionRecord](t, raw)
	}
	return classes
}

func writeSessionArtifact(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Logf("destination classes: %s", path)
}

func sessionSteps(input sessionInput) ([]string, error) {
	refreshes := []string{"regulator_capability", "discovery", "state", "config", "circuits", "system", "energy", "schedules", "boiler_fast", "boiler_medium", "boiler_slow", "radio_devices", "fm5"}
	var steps []string
	for _, name := range input.Input.Steps {
		switch name {
		case "refresh pass (13 refresh tasks)", "refresh pass", "failing refresh pass":
			prefix := ""
			if strings.HasPrefix(name, "failing") {
				prefix = "failing_"
			}
			for _, refresh := range refreshes {
				steps = append(steps, prefix+"refresh_"+refresh)
			}
		case "cache_hydrated", "startup_discovery", "failing_startup_discovery", "write_boiler_config", "write_system_config", "write_zone_time_program", "write_dhw_time_program":
			steps = append(steps, name)
		default:
			return nil, fmt.Errorf("unknown session step %q", name)
		}
	}
	if len(steps) == 0 {
		return nil, errors.New("empty session step list")
	}
	return steps, nil
}

func writeSessionSeed(t *testing.T, root, path string, input sessionInput) error {
	if input.State.Seed == "" {
		return nil
	}
	references := loadJSON[struct {
		References map[string]struct {
			Entries []struct {
				ID, Commit string
				Slug       string `json:"slug_at_pin"`
			}
		}
	}](t, filepath.Join(root, "acceptance/oracle/references.json"))
	for _, ref := range references.References["current"].Entries {
		if ref.ID != "gateway" {
			continue
		}
		cmd := exec.Command("git", "-C", filepath.Join(os.Getenv("ORACLE_DONOR_ROOT"), ref.Slug), "show", ref.Commit+":"+input.State.Seed)
		seed, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("read indexed seed fixture: %w", err)
		}
		for _, fixture := range input.Fixtures {
			if fixture.Path == input.State.Seed && fixture.Digest == fmt.Sprintf("%x", sha256.Sum256(seed)) {
				return os.WriteFile(path, seed, 0600)
			}
		}
		return errors.New("cache seed differs from the indexed fixture")
	}
	return errors.New("missing gateway pin for cache seed")
}

func runDestinationSession(t *testing.T, ctx context.Context, root string, input sessionInput, expectations sessionExpectations) (sessionClasses, []sessionRecord, error) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache.json")
	if err := writeSessionSeed(t, root, cache, input); err != nil {
		return nil, nil, err
	}
	gap, err := time.ParseDuration(input.Clock.StepGap)
	if err != nil {
		return nil, nil, err
	}
	cost, err := time.ParseDuration(input.Clock.FrameCost)
	if err != nil {
		return nil, nil, err
	}
	steps, err := sessionSteps(input)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	observer := &sessionObserver{frameCost: cost, session: input.Session, addedFrames: expectations.Paired, noCharge: map[int]bool{}}
	wire := newSessionWire(newSessionSite(input.Clock.Start))
	wire.observer = observer
	site, control, err := openSessionHost(ctx, dir, cache, wire, sessionInventory(t))
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err := site.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	classes := make(sessionClasses, len(outputClasses))
	for _, class := range outputClasses {
		classes[class] = []sessionRecord{}
	}
	previousProvider, previousMCP := map[string]any{}, map[string]any{}
	var failures []error
	for _, step := range steps {
		observer.begin(step)
		wire.site.clock.Advance(gap)
		if step == "failing_startup_discovery" {
			wire.site.failReads(sessionFailingB524, sessionFailingB509)
		}
		outcome, err := executeSessionStep(ctx, site, control, step)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", step, err))
		}
		p, m, err := control.SteppedPublicViews()
		if err != nil {
			failures = append(failures, fmt.Errorf("%s public views: %w", step, err))
		}
		p, m = canonicalSessionViews(p), canonicalSessionViews(m)
		for _, name := range sortedKeys(p) {
			if gone := withdrawnSessionLeaves(previousProvider[name], p[name]); len(gone) > 0 {
				classes["withdrawals"] = append(classes["withdrawals"], sessionRecord{"step": step, "view": name, "paths": gone})
			}
		}
		classes["public_outputs"] = append(classes["public_outputs"], sessionRecord{
			"step": step, "provider": sessionDelta(previousProvider, p), "mcp": sessionDelta(previousMCP, m),
		})
		classes["outcomes"] = append(classes["outcomes"], sessionRecord{"step": step, "writer_result": outcome})
		observer.drain(classes, wire.site.clock.Now())
		previousProvider, previousMCP = p, m
	}
	return classes, observer.systemBeforeSend, errors.Join(failures...)
}

func executeSessionStep(ctx context.Context, site *host.Site, controls sessionControls, step string) (any, error) {
	switch step {
	case "cache_hydrated":
		data, err := readSessionView(ctx, site, "dhw_state.dhw_temperature")
		if err != nil {
			return nil, err
		}
		if string(data) != "45.5" {
			return nil, fmt.Errorf("seeded hot-water view got %s, expected 45.5", data)
		}
		return nil, nil
	case "write_boiler_config":
		return invokeSessionMethod(ctx, site, "set_boiler_config", `{"field":"maximum_heating_flow_temperature_setpoint","value":"70"}`, false)
	case "write_system_config":
		return invokeSessionMethod(ctx, site, "ebusreg.operation.room_humidity_limit_maximum", `{"value":"55"}`, false)
	case "write_zone_time_program", "write_dhw_time_program":
		method, args := "zone", `{"kind":"heating","zone":0,"weekday":2,"slots":[{"start_hour":5,"start_minute":30,"end_hour":21,"end_minute":0,"temperature_c":20.5}]}`
		expected := replayProgram{zone: 0, day: 2, hc: "heating", slot: replayProgramSlot{5, 30, 21, 0}}
		if step == "write_dhw_time_program" {
			method, args = "dhw", `{"weekday":6,"slots":[{"start_hour":7,"start_minute":0,"end_hour":9,"end_minute":30}]}`
			expected = replayProgram{zone: 255, day: 6, hc: "dhw", slot: replayProgramSlot{7, 0, 9, 30}}
		}
		result, err := invokeSessionMethod(ctx, site, "ebus_v1_semantic_schedules_set_"+method+"_time_program", args, true)
		if err != nil {
			return result, err
		}
		wait, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return result, waitSessionProgram(wait, site, expected)
	}
	name := strings.TrimPrefix(step, "failing_")
	name = strings.TrimPrefix(strings.TrimPrefix(name, "startup_"), "refresh_")
	if name == "fm5" {
		name = "function_module"
	}
	if err := controls.RunRefreshStep(ctx, name); err != nil {
		return nil, err
	}
	return nil, controls.DrainSteppedTasks(ctx)
}

func invokeSessionMethod(ctx context.Context, site *host.Site, local, args string, program bool) (_ any, err error) {
	cut, err := site.Cut(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := cut.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	var method tree.MethodRef
	_, err = cut.Walk(ctx, host.WalkFilter{Filter: tree.Filter{Kind: tree.EntryMethod}, PageSize: 100}, func(entry host.WalkEntry) error {
		if entry.Descriptor.Local != local {
			return nil
		}
		if method != "" {
			return fmt.Errorf("ambiguous factory method %s", local)
		}
		method = entry.Descriptor.Ref
		return nil
	})
	if err != nil {
		return nil, err
	}
	if method == "" {
		return nil, fmt.Errorf("factory method absent: %s", local)
	}
	prepared, err := cut.Prepare(ctx, host.MethodSelection{Method: method, Input: tree.Input{Encoded: []byte(args)}})
	if err != nil {
		return nil, err
	}
	receipt, err := site.Invoke(ctx, prepared)
	if err != nil {
		return nil, err
	}
	outcome, err := site.WaitOutcome(ctx, receipt.ID)
	if err != nil {
		return nil, err
	}
	if !program {
		success, message := outcome.Error == "", outcome.Error
		if success && local == "set_boiler_config" {
			var reply struct {
				Success bool   `json:"success"`
				Error   string `json:"error"`
			}
			if err := json.Unmarshal(outcome.Native, &reply); err != nil {
				return nil, err
			}
			success, message = reply.Success, reply.Error
		}
		return map[string]any{"Success": success, "Error": message}, nil
	}
	result := output.MCPTimeProgramWriteResult{}
	if outcome.Error != "" {
		return map[string]any{"Result": nil, "Error": outcome.Error}, nil
	}
	if err := json.Unmarshal(outcome.Native, &result); err != nil {
		return nil, err
	}
	return map[string]any{"Result": sessionValue(reflect.ValueOf(result)), "Error": nil}, nil
}

func readSessionView(ctx context.Context, site *host.Site, member semdriver.MemberID) (_ []byte, err error) {
	segment, err := tree.NativeSegment("ebusreg", member)
	if err != nil {
		return nil, err
	}
	node := tree.NodePath{Installation: site.Runtime().Plan().Installation, Driver: driver.Kind, Instance: "replay"}
	ref := tree.Key{Node: node, Facet: tree.KeywordAttributes, Domain: tree.KeywordNative, Segment: segment}
	cut, err := site.Cut(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := cut.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	value, err := cut.Tree().Read(ctx, tree.AttrRef(ref.String()), tree.ReadOptions{})
	return value.Encoded, err
}

type replayProgram struct {
	zone, day int
	hc        string
	slot      replayProgramSlot
}

type replayProgramSlot struct {
	StartHour   int `json:"start_hour"`
	StartMinute int `json:"start_minute"`
	EndHour     int `json:"end_hour"`
	EndMinute   int `json:"end_minute"`
}

func waitSessionProgram(ctx context.Context, site *host.Site, expected replayProgram) error {
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		data, err := readSessionView(ctx, site, "query.schedules")
		if err != nil {
			return err
		}
		var result struct {
			Programs []struct {
				Zone int
				HC   string
				Days []struct{ Slots []replayProgramSlot }
			}
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return err
		}
		for _, programme := range result.Programs {
			if programme.Zone == expected.zone && programme.HC == expected.hc && expected.day < len(programme.Days) &&
				slices.Equal(programme.Days[expected.day].Slots, []replayProgramSlot{expected.slot}) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("refreshed programme zone %d day %d: %w", expected.zone, expected.day, ctx.Err())
		case <-tick.C:
		}
	}
}

type sessionObserver struct {
	mu                  sync.Mutex
	session             string
	step                string
	frameCost           time.Duration
	addedFrames         []pairedSessionDifference
	noCharge            map[int]bool
	acquisitions, sends []sessionRecord
	systemBeforeSend    []sessionRecord
	hub                 map[string][]any
	saves               []any
}

func (o *sessionObserver) begin(step string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.step = step
	o.acquisitions, o.sends, o.saves = nil, nil, []any{}
	o.hub = map[string][]any{"Zones": {}, "DHW": {}, "Energy": {}, "Boiler": {}, "RadioDevices": {}}
}

func (o *sessionObserver) ObservePublication(kind string, value any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	key := map[string]string{"zone": "Zones", "dhw": "DHW", "energy": "Energy", "boiler": "Boiler", "radio_devices": "RadioDevices"}[kind]
	v := sessionValue(reflect.ValueOf(value))
	if v == nil && key != "RadioDevices" {
		return
	}
	if key == "RadioDevices" && v == nil {
		v = []any{}
	}
	o.hub[key] = append(o.hub[key], v)
}

func (o *sessionObserver) Save(snapshot output.SemanticCacheSnapshot) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.saves = append(o.saves, sessionValue(reflect.ValueOf(snapshot)))
	return nil
}

func sessionFrame(frame protocol.Frame) sessionRecord {
	return sessionRecord{"source": frame.Source, "target": frame.Target, "primary": frame.Primary, "secondary": frame.Secondary, "data_hex": hex.EncodeToString(frame.Data)}
}

func (o *sessionObserver) wireFrameCost(frame protocol.Frame, reply []byte, answered bool) time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i, entry := range o.addedFrames {
		if !answered || o.noCharge[i] || entry.Field != "acquisitions" || entry.Old != "absent" || entry.Case != o.session+"/"+o.step {
			continue
		}
		record := sessionFrame(frame)
		record["step"], record["via"], record["reply_hex"] = o.step, "poller-send", hex.EncodeToString(reply)
		if sessionJSON(record) == sessionJSON(entry.New) {
			o.noCharge[i] = true
			return 0
		}
	}
	return o.frameCost
}

func (o *sessionObserver) observeExchange(event protocol.BusEvent) error {
	if event.Kind != protocol.BusEventRequestComplete || !event.HasRequest || event.Request.Secondary == 0x55 {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	record := sessionFrame(event.Request)
	record["via"] = "poller-send"
	switch event.Outcome {
	case protocol.BusOutcomeSuccess:
		if event.HasResponse {
			record["reply_hex"] = hex.EncodeToString(event.Response.Data)
		}
	case protocol.BusOutcomeTimeout:
		record["timeout"] = true
		record["error"] = fmt.Sprintf("synthetic site: no answer from 0x%02X: %s", event.Request.Target, ebuserrors.ErrTimeout)
	default:
		record["timeout"] = false
		record["error"] = fmt.Sprintf("protocol outcome %d", event.Outcome)
	}
	o.addFrame(event.Request, record)
	return nil
}

func (o *sessionObserver) observeWire(frame protocol.Frame, raw []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	record := sessionFrame(frame)
	record["via"], record["payload_length"], record["wire_hex"] = "gateway-bus", len(frame.Data), hex.EncodeToString(raw)
	o.addFrame(frame, record)
}

func (o *sessionObserver) addFrame(frame protocol.Frame, record sessionRecord) {
	record["step"] = o.step
	if frame.Primary == 0xb5 && len(frame.Data) > 0 &&
		(frame.Secondary == 0x09 && frame.Data[0] == 0x0e ||
			frame.Secondary == 0x24 && len(frame.Data) >= 6 && frame.Data[1] == 0x01 ||
			frame.Secondary == 0x55 && frame.Data[0] == 0xa6) {
		o.sends = append(o.sends, record)
	} else {
		o.acquisitions = append(o.acquisitions, record)
		if o.step == "write_system_config" && len(o.sends) == 0 {
			o.systemBeforeSend = append(o.systemBeforeSend, record)
		}
	}
}

func (o *sessionObserver) drain(classes sessionClasses, at time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, exchange := range []struct {
		class  string
		frames []sessionRecord
	}{
		{"acquisitions", o.acquisitions}, {"sends", o.sends},
	} {
		slices.SortFunc(exchange.frames, func(a, b sessionRecord) int { return strings.Compare(sessionJSON(a), sessionJSON(b)) })
		classes[exchange.class] = append(classes[exchange.class], exchange.frames...)
	}
	classes["publications"] = append(classes["publications"], sessionRecord{"step": o.step, "at": at.UTC().Format(time.RFC3339Nano), "hub": o.hub, "cache_saves": o.saves})
}

func canonicalSessionViews(views map[string]any) map[string]any {
	canonical := make(map[string]any, len(views))
	for key, value := range views {
		canonical[key] = sessionValue(reflect.ValueOf(value))
	}
	return canonical
}

func sessionValue(value reflect.Value) any {
	if !value.IsValid() {
		return nil
	}
	if value.Type() == reflect.TypeOf(time.Time{}) {
		return value.Interface().(time.Time).UTC().Format(time.RFC3339Nano)
	}
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface:
		if value.IsNil() {
			return nil
		}
		return sessionValue(value.Elem())
	case reflect.Struct:
		fields := make(map[string]any, value.NumField())
		for i := 0; i < value.NumField(); i++ {
			if field := value.Type().Field(i); field.IsExported() {
				fields[field.Name] = sessionValue(value.Field(i))
			}
		}
		return fields
	case reflect.Map:
		if value.IsNil() {
			return nil
		}
		fields := make(map[string]any, value.Len())
		for iter := value.MapRange(); iter.Next(); {
			fields[fmt.Sprint(iter.Key().Interface())] = sessionValue(iter.Value())
		}
		return fields
	case reflect.Array, reflect.Slice:
		if value.Kind() == reflect.Slice && value.IsNil() {
			return nil
		}
		items := make([]any, value.Len())
		for i := range items {
			items[i] = sessionValue(value.Index(i))
		}
		return items
	default:
		return value.Interface()
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sessionDelta(previous, current map[string]any) map[string]any {
	changes := make(map[string]any, len(current))
	for key, value := range current {
		if before, exists := previous[key]; exists && sessionJSON(before) == sessionJSON(value) {
			changes[key] = "<unchanged>"
		} else {
			changes[key] = value
		}
	}
	return changes
}

func sessionLeaves(path string, value any, out map[string]struct{}) {
	switch value := value.(type) {
	case nil:
	case map[string]any:
		for key, child := range value {
			sessionLeaves(path+"/"+key, child, out)
		}
	case []any:
		for i, child := range value {
			sessionLeaves(fmt.Sprintf("%s/%d", path, i), child, out)
		}
	default:
		out[path] = struct{}{}
	}
}

func withdrawnSessionLeaves(before, after any) []string {
	old, current := make(map[string]struct{}), make(map[string]struct{})
	sessionLeaves("", before, old)
	sessionLeaves("", after, current)
	var gone []string
	for _, path := range sortedKeys(old) {
		if _, exists := current[path]; !exists {
			gone = append(gone, path)
		}
	}
	return gone
}

type pairedSessionDifference struct {
	Row, Case, Field, Basis string
	Old, New                any
	Matches                 int
}

type sessionExpectations struct {
	Format          string
	Paired          []pairedSessionDifference `json:"paired_differences"`
	AbsentWhenEmpty struct {
		Members []string
		Basis   string
	} `json:"absent_when_empty"`
}

func sessionApproval(t *testing.T) sessionExpectations {
	t.Helper()
	report := loadJSON[sessionExpectations](t, "expected_differences.json")
	if report.Format != "ebusreg-row-replay-expected-differences/1" || len(report.Paired) == 0 {
		t.Fatal("expected signed whole-session differences")
	}
	seen := map[string]bool{}
	for _, entry := range report.Paired {
		session, step, ok := strings.Cut(entry.Case, "/")
		if !ok || (session != fullSite && session != cacheSite) || step == "" || entry.Row == "" || entry.Field == "" || entry.Basis == "" ||
			sessionJSON(entry.Old) == sessionJSON(entry.New) || seen[sessionJSON(entry)] {
			t.Fatalf("invalid signed whole-session difference: %+v", entry)
		}
		seen[sessionJSON(entry)] = true
	}
	if len(report.AbsentWhenEmpty.Members) == 0 || report.AbsentWhenEmpty.Basis == "" {
		t.Fatal("missing recorded empty-member comparison rules")
	}
	return report
}

// These are the replay spellings retained by ebusreg#589.
func oldSessionField(name string) string {
	switch name {
	case "OutdoorTemperatureDailyAverage":
		return "OutdoorTemperatureAvg24h"
	case "FunctionModuleConfigurationCode":
		return "ModuleConfigurationVR71"
	default:
		return name
	}
}

func emptySessionValue(value any) bool {
	switch value := value.(type) {
	case nil:
		return true
	case []any:
		return len(value) == 0
	case map[string]any:
		return len(value) == 0
	default:
		return false
	}
}

func projectSessionValue(t *testing.T, parent string, value any, members []string) any {
	switch value := value.(type) {
	case []any:
		items := make([]any, len(value))
		for i, item := range value {
			items[i] = projectSessionValue(t, parent, item, members)
		}
		return items
	case map[string]any:
		fields := make(map[string]any, len(value))
		for key, child := range value {
			systemMember := key == "Catalogue" || key == "Ventilation"
			if (!systemMember || parent == "System") && slices.Contains(members, key) && emptySessionValue(child) {
				continue
			}
			name := oldSessionField(key)
			if _, exists := fields[name]; exists {
				t.Errorf("duplicate replay member %q after mapping field names", name)
			}
			childParent := name
			if (parent == "SemanticRegistryState" && name == "Snapshot") || (parent == "M8SemanticRegistryState" && name == "State") {
				childParent = "registry leaves"
			}
			fields[name] = projectSessionValue(t, childParent, child, members)
		}
		if leaves, ok := fields["Leaves"].([]any); ok && parent == "registry leaves" {
			byPath := make(map[string]any, len(leaves))
			for _, leaf := range leaves {
				record, ok := leaf.(map[string]any)
				if !ok {
					t.Fatalf("registry leaf is not a record: %v", leaf)
				}
				path, ok := record["Path"].(string)
				if !ok || path == "" {
					t.Fatalf("registry leaf has no path: %v", leaf)
				}
				parts := strings.Split(path, "/")
				for i, name := range parts {
					parts[i] = oldSessionField(name)
				}
				path = strings.Join(parts, "/")
				record["Path"] = path
				key := strings.NewReplacer("~", "~0", "/", "~1").Replace(path)
				if _, exists := byPath[key]; exists {
					t.Errorf("duplicate registry leaf %s", path)
				}
				byPath[key] = record
			}
			fields["Leaves"] = byPath
		}
		return fields
	default:
		return value
	}
}

func projectSessionClasses(t *testing.T, classes sessionClasses, members []string) sessionClasses {
	projected := make(sessionClasses, len(classes))
	for class, rows := range classes {
		projected[class] = slices.Clone(rows)
	}
	projected["publications"] = nil
	for _, row := range classes["publications"] {
		projected["publications"] = append(projected["publications"], projectSessionValue(t, "", map[string]any(row), members).(map[string]any))
	}
	projected["public_outputs"] = nil
	projected["withdrawals"] = nil
	rawPrevious, previous := map[string]any{}, map[string]any{}
	mcp := map[string]any{}
	var rawWithdrawals []sessionRecord
	for _, row := range classes["public_outputs"] {
		rawProvider := expandSessionViews(rawPrevious, row["provider"].(map[string]any))
		mcp = expandSessionViews(mcp, row["mcp"].(map[string]any))
		provider := projectSessionValue(t, "", rawProvider, members).(map[string]any)
		projected["public_outputs"] = append(projected["public_outputs"], sessionRecord{
			"step": row["step"], "provider": provider, "mcp": projectSessionValue(t, "", mcp, members),
		})
		for _, name := range sortedKeys(rawProvider) {
			if gone := withdrawnSessionLeaves(rawPrevious[name], rawProvider[name]); len(gone) > 0 {
				rawWithdrawals = append(rawWithdrawals, sessionRecord{"step": row["step"], "view": name, "paths": gone})
			}
			if gone := withdrawnSessionLeaves(previous[name], provider[name]); len(gone) > 0 {
				projected["withdrawals"] = append(projected["withdrawals"], sessionRecord{"step": row["step"], "view": name, "paths": gone})
			}
		}
		rawPrevious, previous = rawProvider, provider
	}
	recordText := func(rows []sessionRecord) []string {
		result := make([]string, len(rows))
		for i, row := range rows {
			result[i] = sessionJSON(row)
		}
		slices.Sort(result)
		return result
	}
	if !slices.Equal(recordText(rawWithdrawals), recordText(classes["withdrawals"])) {
		t.Error("recorded withdrawals disagree with the unprojected provider views")
	}
	return projected
}

func expandSessionViews(previous, delta map[string]any) map[string]any {
	current := make(map[string]any, len(delta))
	for name, value := range delta {
		if value == "<unchanged>" {
			value = previous[name]
		}
		current[name] = value
	}
	return current
}

func sessionJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(data)
}

type sessionIdentityPath struct{ step, field string }

type sessionIdentityWant map[sessionIdentityPath]any

// #787 joins retained provider and cache records to the committed fixture graph.
// The stepped hub observer runs before the hub adds those identities for subscribers.
func expectedSessionIdentities(t *testing.T, name string, old sessionClasses, controllerSerial string) sessionIdentityWant {
	t.Helper()
	graph := loadJSON[expectedSessionGraph](t, "testdata/expected_graph.json")
	controller := "thermal.controller." + graphDigest("controller", "", controllerSerial)
	nodes := make(map[string]string)
	for _, node := range graph.Nodes {
		parent, slot := controller, node.Slot
		switch {
		case node.Name == "controller":
			parent, slot = "", controllerSerial
		case node.Parent != "":
			parent = nodes[node.Parent]
		}
		nodes[node.Name] = "thermal." + node.Role + "." + graphDigest(node.Role, parent, slot)
	}
	want := make(sessionIdentityWant)
	add := func(step, path string, record any, node string) {
		row, ok := record.(map[string]any)
		if !ok {
			return
		}
		if _, exists := row["ResourceID"]; exists {
			t.Fatalf("unexpected identity in earlier record %s %s", step, path)
		}
		key := sessionIdentityPath{step, path + "/ResourceID"}
		if node == "" {
			want[key] = nil
			return
		}
		id := nodes[node]
		if id == "" {
			t.Fatalf("fixture graph has no node %s for %s %s", node, step, path)
		}
		want[key] = id
	}
	addMany := func(step, path string, records any, node func(map[string]any) string) {
		rows, _ := records.([]any)
		for index, row := range rows {
			record := row.(map[string]any)
			add(step, fmt.Sprintf("%s/%d", path, index), record, node(record))
		}
	}
	zoneNode := func(row map[string]any) string {
		switch row["ID"] {
		case "zone-1":
			return "heating-zone-0"
		case "zone-2":
			return "heating-zone-1"
		default:
			t.Fatalf("unknown zone in fixture: %v", row["ID"])
			return ""
		}
	}
	unjoined := func(map[string]any) string { return "" }

	for _, row := range old["public_outputs"] {
		step := row["step"].(string)
		provider := row["provider"].(map[string]any)
		const path = "public_outputs/0/provider/"
		dhw, zone := "hot-water", zoneNode
		if step == "cache_hydrated" {
			dhw, zone = "", unjoined
		}
		add(step, path+"BoilerStatus", provider["BoilerStatus"], "") // The boiler has no serial.
		add(step, path+"DHW", provider["DHW"], dhw)
		add(step, path+"System", provider["System"], "system")
		addMany(step, path+"Zones", provider["Zones"], zone)
		addMany(step, path+"Circuits", provider["Circuits"], func(row map[string]any) string {
			return fmt.Sprintf("circuit-%.0f", row["Index"])
		})
		addMany(step, path+"Cylinders", provider["Cylinders"], func(row map[string]any) string {
			return fmt.Sprintf("store-%.0f", row["Index"])
		})
	}
	for _, row := range old["publications"] {
		step := row["step"].(string)
		hub, _ := row["hub"].(map[string]any)
		for _, kind := range []string{"Boiler", "DHW", "Zones"} {
			addMany(step, "publications/0/hub/"+kind, hub[kind], unjoined)
		}
		saves, _ := row["cache_saves"].([]any)
		for i, value := range saves {
			save := value.(map[string]any)
			path := fmt.Sprintf("publications/0/cache_saves/%d/", i)
			dhw, zone := "hot-water", zoneNode
			if step == "startup_discovery" {
				// Saves precede their graph refresh. The cold start publishes DHW
				// first and zones after the DHW, system and boiler priming saves.
				if i == 0 {
					dhw = ""
				}
				if name == fullSite && i <= 3 {
					zone = unjoined
				}
				// For the seeded start, the first live zone save still
				// precedes the join of the hydrated DHW and zone rows.
				if name == cacheSite && i < 2 {
					dhw, zone = "", unjoined
				}
			}
			add(step, path+"Boiler", save["Boiler"], "")
			add(step, path+"DHW", save["DHW"], dhw)
			addMany(step, path+"Zones", save["Zones"], zone)
		}
	}
	return want
}

type sessionComparison struct {
	t               *testing.T
	name            string
	entries         []pairedSessionDifference
	used            map[int]int
	identity        sessionIdentityWant
	identityMatches map[sessionIdentityPath]bool
}

func (c sessionComparison) recordMatch(i int, entry pairedSessionDifference) {
	c.used[i]++
	if c.used[i] != 1 {
		return
	}
	c.t.Logf("signed difference %s %s %s", entry.Row, entry.Case, entry.Field)
}

func (c sessionComparison) unverifiedIdentities() []sessionIdentityPath {
	var missing []sessionIdentityPath
	for path := range c.identity {
		if !c.identityMatches[path] {
			missing = append(missing, path)
		}
	}
	slices.SortFunc(missing, func(a, b sessionIdentityPath) int {
		if a.step != b.step {
			return strings.Compare(a.step, b.step)
		}
		return strings.Compare(a.field, b.field)
	})
	return missing
}

func (c sessionComparison) requireObserved() {
	for _, path := range c.unverifiedIdentities() {
		c.t.Errorf("missing verified identity at %s %s (want %s)", path.step, path.field, sessionJSON(c.identity[path]))
	}
	c.t.Logf("verified %d of %d #787 ResourceID fields", len(c.identityMatches), len(c.identity))
	for i, entry := range c.entries {
		if !strings.HasPrefix(entry.Case, c.name+"/") {
			continue
		}
		want := max(entry.Matches, 1)
		if c.used[i] != want {
			c.t.Errorf("recorded difference matched %d field(s), want %d: %s %s %s", c.used[i], want, entry.Row, entry.Case, entry.Field)
		} else {
			c.t.Logf("%s %s %s matched %d field(s)", entry.Row, entry.Case, entry.Field, c.used[i])
		}
	}
}

func (c sessionComparison) compareClasses(old, destination sessionClasses, beforeSend []sessionRecord) {
	t := c.t
	t.Helper()
	for _, class := range outputClasses {
		t.Logf("%s records old=%d destination=%d", class, len(old[class]), len(destination[class]))
		if order := sessionRecordOrder(old[class]); orderedSessionClass(class) && !slices.Equal(order, sessionRecordOrder(destination[class])) {
			t.Errorf("DIFF\t%s\t%s\tsteps\t%s\t%s", "<session>", class, sessionJSON(order), sessionJSON(sessionRecordOrder(destination[class])))
		}
		a, b := groupSessionRecords(old[class]), groupSessionRecords(destination[class])
		all := make(map[string]bool, len(a)+len(b))
		for step := range a {
			all[step] = true
		}
		for step := range b {
			all[step] = true
		}
		for _, step := range sortedKeys(all) {
			left, right := a[step], b[step]
			switch class {
			case "acquisitions", "sends":
				c.compareFrames(step, class, left, right, beforeSend)
			default:
				c.compareValue(step, class, "", decodeJSON[any](t, []byte(sessionJSON(left))), decodeJSON[any](t, []byte(sessionJSON(right))))
			}
		}
	}
}

func sessionRecordOrder(records []sessionRecord) []string {
	var order []string
	for _, record := range records {
		step, _ := record["step"].(string)
		if len(order) == 0 || order[len(order)-1] != step {
			order = append(order, step)
		}
	}
	return order
}

func groupSessionRecords(records []sessionRecord) map[string][]sessionRecord {
	grouped := make(map[string][]sessionRecord)
	for _, record := range records {
		step, _ := record["step"].(string)
		grouped[step] = append(grouped[step], record)
	}
	return grouped
}

func (c sessionComparison) compareFrames(step, class string, old, destination, beforeSend []sessionRecord) {
	c.t.Helper()
	left, right := make(map[string]int), make(map[string]int)
	var oldOrder, destinationOrder []string
	for _, frame := range old {
		key := sessionJSON(frame)
		left[key]++
		oldOrder = append(oldOrder, key)
	}
	for _, frame := range destination {
		key := sessionJSON(frame)
		right[key]++
		destinationOrder = append(destinationOrder, key)
	}
	for i, entry := range c.entries {
		if class != entry.Field || c.name+"/"+step != entry.Case {
			continue
		}
		a, b := sessionJSON(entry.Old), sessionJSON(entry.New)
		switch {
		case entry.Old == "absent" && left[b] == 0 && right[b] == 1:
			if step == "write_system_config" && !slices.ContainsFunc(beforeSend, func(frame sessionRecord) bool { return sessionJSON(frame) == b }) {
				continue
			}
			right[b]--
			at := slices.Index(destinationOrder, b)
			destinationOrder = slices.Delete(destinationOrder, at, at+1)
			c.recordMatch(i, entry)
		case entry.New == "absent" && left[a] == 1 && right[a] == 0:
			left[a]--
			at := slices.Index(oldOrder, a)
			oldOrder = slices.Delete(oldOrder, at, at+1)
			c.recordMatch(i, entry)
		}
	}
	for frame, count := range left {
		right[frame] -= count
	}
	sameFrames := true
	for _, frame := range sortedKeys(right) {
		n := right[frame]
		sameFrames = sameFrames && n == 0
		if n < 0 {
			c.diff(step, class, "frame", fmt.Sprintf("%d × %s", -n, frame), "absent")
		}
		if n > 0 {
			c.diff(step, class, "frame", "absent", fmt.Sprintf("%d × %s", n, frame))
		}
	}
	if sameFrames {
		for i, frame := range oldOrder {
			if destinationOrder[i] != frame {
				c.diff(step, class, fmt.Sprintf("frame order/%d", i), frame, destinationOrder[i])
				break
			}
		}
	}
}

func matchesSessionField(pattern, field string) bool {
	want, got := strings.Split(pattern, "/"), strings.Split(field, "/")
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if want[i] == got[i] {
			continue
		}
		if want[i] != "*" || got[i] == "" || strings.Trim(got[i], "0123456789") != "" {
			return false
		}
	}
	return true
}

func (c sessionComparison) acceptValue(step, field string, old, destination any) bool {
	path := sessionIdentityPath{step, field}
	if want, ok := c.identity[path]; ok && old == "absent" && reflect.DeepEqual(want, destination) && !c.identityMatches[path] {
		c.identityMatches[path] = true
		return true
	}
	for i, entry := range c.entries {
		if (entry.Case != c.name+"/"+step && entry.Case != c.name+"/*") || !matchesSessionField(entry.Field, field) {
			continue
		}
		if sessionJSON(old) == sessionJSON(entry.Old) && sessionJSON(destination) == sessionJSON(entry.New) {
			c.recordMatch(i, entry)
			return true
		}
	}
	return false
}

func TestEbusWholeSessionReplayRejectsResourceIdentityChanges(t *testing.T) {
	const step = "startup_discovery"
	const dhwField = "public_outputs/0/provider/DHW/ResourceID"
	const boilerField = "public_outputs/0/provider/BoilerStatus/ResourceID"
	old := sessionClasses{"public_outputs": {{
		"step":     step,
		"provider": map[string]any{"DHW": map[string]any{}, "BoilerStatus": map[string]any{}},
	}}}
	const serial = "synthetic-controller"
	root := "thermal.controller." + graphDigest("controller", "", serial)
	dhw := "thermal.hot-water." + graphDigest("hot-water", root, "02/01/00")
	want := expectedSessionIdentities(t, fullSite, old, serial)
	for _, test := range []struct {
		name, step, field string
		old, new          any
		accepted          bool
	}{
		{"exact hot water", step, dhwField, "absent", dhw, true},
		{"explicit null boiler", step, boilerField, "absent", nil, true},
		{"wrong identity", step, dhwField, "absent", root, false},
		{"null in place of joined identity", step, dhwField, "absent", nil, false},
		{"missing joined identity", step, dhwField, "absent", "absent", false},
		{"missing null member", step, boilerField, "absent", "absent", false},
		{"extra identity in place of null", step, boilerField, "absent", root, false},
		{"wrong step", "refresh_discovery", dhwField, "absent", dhw, false},
		{"wrong class", step, "publications/0/provider/DHW/ResourceID", "absent", dhw, false},
		{"wrong record", step, "public_outputs/1/provider/DHW/ResourceID", "absent", dhw, false},
		{"extra identity in MCP", step, "public_outputs/0/mcp/DHW/ResourceID", "absent", dhw, false},
		{"wrong record kind", step, boilerField, "absent", dhw, false},
		{"wrong member", step, "public_outputs/0/provider/DHW/OtherID", "absent", dhw, false},
		{"old identity already present", step, dhwField, nil, dhw, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := sessionComparison{identity: want, identityMatches: make(map[sessionIdentityPath]bool)}
			if got := c.acceptValue(test.step, test.field, test.old, test.new); got != test.accepted {
				t.Fatalf("identity accepted = %t, want %t", got, test.accepted)
			}
			if test.accepted && c.acceptValue(test.step, test.field, test.old, test.new) {
				t.Fatal("accepted duplicate identity difference")
			}
			missing := len(want)
			if test.accepted {
				missing--
			}
			if got := len(c.unverifiedIdentities()); got != missing {
				t.Errorf("unverified identities = %d, want %d", got, missing)
			}
		})
	}
}

func TestEbusWholeSessionReplayRejectsUnsignedHumidityDifferences(t *testing.T) {
	approval := sessionApproval(t)
	signed := sessionComparison{
		t: t, name: fullSite,
		entries: approval.Paired,
		used:    map[int]int{},
	}
	unsigned := sessionComparison{
		t: t, name: fullSite,
		entries: slices.Clone(approval.Paired),
		used:    map[int]int{},
	}
	for _, step := range []string{"write_system_config", "write_zone_time_program", "write_dhw_time_program"} {
		for _, view := range []string{"provider", "mcp"} {
			field := "public_outputs/0/" + view + "/System/Config/MaxRoomHumidity"
			if !signed.acceptValue(step, field, 60, 55) {
				t.Errorf("missing signed difference in %s at %s: old=60 destination=55", step, field)
			}
			unsigned.entries = slices.DeleteFunc(unsigned.entries, func(entry pairedSessionDifference) bool {
				return entry.Case == fullSite+"/"+step && entry.Field == field && entry.Old == float64(60) && entry.New == float64(55)
			})
			if unsigned.acceptValue(step, field, 60, 55) {
				t.Errorf("accepted unsigned difference in %s at %s: old=60 destination=55", step, field)
			}
		}
	}
}

func (c sessionComparison) compareValue(step, class, path string, old, destination any) {
	c.t.Helper()
	if reflect.DeepEqual(old, destination) || c.acceptValue(step, class+path, old, destination) {
		return
	}
	if a, ok := old.(map[string]any); ok {
		if b, ok := destination.(map[string]any); ok {
			all := make(map[string]bool, len(a)+len(b))
			for key := range a {
				all[key] = true
			}
			for key := range b {
				all[key] = true
			}
			for _, key := range sortedKeys(all) {
				l, lok := a[key]
				r, rok := b[key]
				field := path + "/" + key
				if lok && rok {
					c.compareValue(step, class, field, l, r)
					continue
				}
				if !lok {
					l = "absent"
				}
				if !rok {
					r = "absent"
				}
				if !c.acceptValue(step, class+field, l, r) {
					c.diff(step, class, field, sessionJSON(l), sessionJSON(r))
				}
			}
			return
		}
	}
	if a, ok := old.([]any); ok {
		if b, ok := destination.([]any); ok && len(a) == len(b) {
			for i := range a {
				c.compareValue(step, class, fmt.Sprintf("%s/%d", path, i), a[i], b[i])
			}
			return
		}
	}
	c.diff(step, class, path, sessionJSON(old), sessionJSON(destination))
}

func (c sessionComparison) diff(step, class, path, old, destination string) {
	c.t.Helper()
	c.t.Errorf("DIFF\t%s\t%s\t%s\t%s\t%s", step, class, path, old, destination)
}
