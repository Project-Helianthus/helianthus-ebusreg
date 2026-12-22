package replay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sessionExchange struct {
	rowExchange
	Data string `json:"data_hex"`
	Step string
}

type sessionOutcome struct {
	Step         string
	WriterResult struct {
		Success bool
		Error   string
		Result  *struct {
			Success     bool
			SlotResults []struct {
				Accepted             bool
				SlotIndex, ErrorCode int
			}
		}
	} `json:"writer_result"`
}

type frozenSession struct {
	InputDigest   string `json:"session_sha256"`
	Acquisitions  []sessionExchange
	Sends         []sessionExchange
	Outcomes      []sessionOutcome
	PublicOutputs []struct {
		Step string
		MCP  map[string]json.RawMessage
	} `json:"public_outputs"`
}

func TestEbusRowOldPath(t *testing.T) {
	boiler := loadJSON[struct {
		Reads  []boilerRead
		Writes []boilerWrite
	}](t, "../vaillant/input/testdata/vectors/boiler_register.json")
	frozen := loadFrozenSession(t)
	results := newRowResultWriter(t)
	t.Run("B509_retained_fields", func(t *testing.T) {
		t.Parallel()
		compareBoilerFields(t, boiler.Reads, results)
		compareBoilerFallback(t, boiler.Reads, frozen, results)
	})
	t.Run("controller", func(t *testing.T) {
		t.Parallel()
		compareControllerFields(t, frozen, results)
	})
	t.Run("registered_catalogues", func(t *testing.T) {
		t.Parallel()
		compareCatalogues(t, frozen)
	})
	t.Run("B509_registered_writes", func(t *testing.T) {
		t.Parallel()
		compareBoilerWrites(t, boiler.Writes, frozen, results)
	})
	baseline := slices.IndexFunc(boiler.Reads, func(v boilerRead) bool {
		return v.Row == pressureRow && v.Class == "value_opcode_echo" && v.FinalOK
	})
	if baseline < 0 {
		t.Fatal("compared zero indexed pressure rows: missing successful baseline")
	}
	var count int
	for _, v := range boiler.Reads {
		if v.Row != pressureRow {
			continue
		}
		count++
		t.Run(v.Case, func(t *testing.T) {
			t.Parallel()
			compared := []string{pressureMember}
			if !v.FinalOK {
				compared = append(compared, "retained."+pressureMember)
			}
			record := results.record(t, v.Case, compared...)
			t.Run("cold", func(t *testing.T) { checkPressure(t, frozen, v, nil, record) })
			if !v.FinalOK {
				coldOutput := record.new.complete
				record.new.complete = false
				t.Run("retained", func(t *testing.T) { checkPressure(t, frozen, v, &boiler.Reads[baseline], record) })
				record.new.complete = coldOutput && record.new.complete
			}
			want := pressureMember + "=" + string(v.Final) + "\n"
			if !v.FinalOK {
				want += "retained." + pressureMember + "=" + string(boiler.Reads[baseline].Final) + "\n"
			}
			if got := resultLines(t, record.old); got != want {
				t.Errorf("old pressure output = %q, want %q", got, want)
			}
			if got := resultLines(t, record.new); got != want {
				t.Errorf("new pressure output = %q, want %q", got, want)
			}
		})
	}
	if count == 0 {
		t.Fatal("compared zero indexed rows")
	}
	t.Logf("%s: %d recorded cases", pressureRow, count)
}

func TestStartFactoryStopsAfterWorkContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startFactory(t, ctx, 240, sessionBus(t, frozenSession{}))
}

func loadJSON[T any](t *testing.T, path string) T {
	t.Helper()
	return decodeJSON[T](t, readFile(t, path))
}

func decodeJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func loadFrozenSession(t *testing.T) frozenSession {
	t.Helper()
	root, rootSet := os.LookupEnv("QQ01_ROOT")
	session, sessionSet := os.LookupEnv("QQ01_SESSION")
	if !rootSet && !sessionSet {
		// The package test replays the committed per-selector vectors. A
		// provisioned acceptance run also compares the indexed public fields.
		record := loadJSON[struct {
			Acquisitions []struct {
				rowExchange
				Class, Step string
			}
		}](t, "../vaillant/input/testdata/session/poller-full-site/native.json")
		var result frozenSession
		for _, frame := range record.Acquisitions {
			exchange := sessionExchange{rowExchange: frame.rowExchange, Data: frame.Request, Step: frame.Step}
			switch frame.Class {
			case "acquisition":
				result.Acquisitions = append(result.Acquisitions, exchange)
			case "send":
				result.Sends = append(result.Sends, exchange)
			}
		}
		if len(result.Acquisitions) == 0 {
			t.Fatal("committed native record contains zero acquisitions")
		}
		t.Log("QQ01_ROOT and QQ01_SESSION are unset; running committed vectors without indexed session digest checks")
		return result
	}
	const prefix = "acceptance/vectors/"
	if !filepath.IsAbs(root) || !filepath.IsLocal(session) || !strings.HasPrefix(session, prefix+"current/sessions/vaillant/") {
		t.Fatal("set QQ01_ROOT to the absolute reference root and QQ01_SESSION to the indexed Vaillant session path")
	}
	index := loadJSON[struct {
		Vectors []struct {
			Path, Role, Reference string
			Digest                string `json:"sha256"`
		}
	}](t, filepath.Join(root, prefix, "index.json"))
	verify := func(path, role string) ([]byte, string) {
		t.Helper()
		var digest string
		for _, v := range index.Vectors {
			if v.Path == strings.TrimPrefix(path, prefix) && v.Role == role && v.Reference == "current" {
				if digest != "" {
					t.Fatalf("duplicate current %s entry for %s", role, path)
				}
				digest = v.Digest
			}
		}
		data := readFile(t, filepath.Join(root, path))
		if actual := fmt.Sprintf("%x", sha256.Sum256(data)); actual != digest {
			t.Fatalf("%s differs from its indexed %s digest", path, role)
		}
		return data, digest
	}
	_, digest := verify(session, "input")
	data, _ := verify(filepath.Join(filepath.Dir(session), "output.json"), "expected-output")
	result := decodeJSON[frozenSession](t, data)
	if result.InputDigest != digest || len(result.Acquisitions) == 0 {
		t.Fatal("frozen output is not bound to the indexed input or has zero acquisitions")
	}
	t.Log("verified indexed Vaillant input and frozen output digests")
	return result
}

type replayRegistry struct {
	mu      sync.Mutex
	methods map[semdriver.MemberID]semdriver.NativeMethod
	readers map[semdriver.MemberID]semdriver.NativeReader
	view    semdriver.ViewSpec
}

func (*replayRegistry) Root() semdriver.NodeRef {
	return semdriver.NodeRef{Bridge: "replay", ID: "replay"}
}

func (r *replayRegistry) Node(spec semdriver.NodeSpec) (semdriver.NodeRef, error) {
	return semdriver.NodeRef{Bridge: "replay", ID: semreg.ResourceID(spec.Local)}, nil
}

func (r *replayRegistry) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, invoke semdriver.NativeMethod) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.methods[spec.Local] = invoke
	return nil
}

func (r *replayRegistry) method(id semdriver.MemberID) semdriver.NativeMethod {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.methods[id]
}

func (r *replayRegistry) ReadMember(_ semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	if r.readers[spec.Local] != nil {
		return fmt.Errorf("duplicate member %s", spec.Local)
	}
	r.readers[spec.Local] = read
	return nil
}

func (r *replayRegistry) View(spec semdriver.ViewSpec) error {
	r.view = spec
	return nil
}

type replaySession struct {
	reg *replayRegistry
}

func (s replaySession) Native() semdriver.NativeRegistry           { return s.reg }
func (replaySession) SemanticInput() semdriver.SemanticInput       { return nil }
func (replaySession) ScopedOperations() semdriver.ScopedOperations { return nil }
func (replaySession) Calendar() semdriver.Calendar                 { return nil }
func (replaySession) Publisher() semdriver.Publisher               { return replayPublisher{} }
func (replaySession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	// The registry fixture acknowledges the batch without applying it to a
	// kernel. Give the fixture's batches a stamp so the publisher can hand
	// off its native device registrations.
	batch := semreg.PublicationBatch{
		AssetID: "replay", SourceID: "replay", SourceEpochID: "replay",
		BatchDigest: semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("row replay publication fixture")))),
	}
	mutate(&batch)
	return batch, nil
}
func (replaySession) RegisterExecutor(semdriver.SettingRoute, semdriver.Executor) (func(), error) {
	return func() {}, nil
}

// Acknowledge publications so the owner can register its native methods.
// Scoped operations are exercised by the owner tests.
type replayPublisher struct{}

func (replayPublisher) Begin(context.Context) (semdriver.PublicationTransaction, error) {
	return replayTransaction{}, nil
}

type replayTransaction struct {
	semdriver.PublicationTransaction
}

func (replayTransaction) OperatorLinks([]semreg.NativeBinding) []semreg.IdentityLink { return nil }
func (replayTransaction) Stage(semreg.PublicationBatch) error                        { return nil }
func (replayTransaction) DeclareSource(semdriver.Source) error                       { return nil }
func (replayTransaction) StageSample(semdriver.Sample) error                         { return nil }
func (replayTransaction) DeclareSettingRoute(semdriver.SettingRoute) error           { return nil }
func (replayTransaction) Commit(context.Context) error                               { return nil }
func (replayTransaction) Abort(context.Context) error                                { return nil }

func startFactory(t *testing.T, ctx context.Context, source byte, wire *replayWire, inventory ...registry.DeviceInfo) *replayRegistry {
	t.Helper()
	native, _ := startReplayFactory(t, ctx, source, wire, nil, inventory...)
	return native
}

func startReplayFactory(t *testing.T, ctx context.Context, source byte, wire *replayWire, clock *sessionClock, inventory ...registry.DeviceInfo) (*replayRegistry, sessionControls) {
	t.Helper()
	busCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
	bus.Run(busCtx)
	devices := registry.NewDeviceRegistry(nil)
	for _, device := range inventory {
		devices.Register(device)
	}
	factory := driver.NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Registry: devices, Bus: bus, Transport: wire}, nil
	})
	transport, err := json.Marshal(map[string]byte{"scan_source": source})
	if err != nil {
		t.Fatal(err)
	}
	plans, err := factory.Plan(semdriver.Config{
		Instance: "replay", Enabled: true, Transport: transport,
		// The scripted downstream exchanges exclude a startup inventory scan.
		Options: json.RawMessage(`{"scan":false,"request_timeout":"250ms","read_breaker_failure_budget":10}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("factory plan: %v, %v", plans, err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	var controls sessionControls
	if clock != nil {
		controls = instance.(sessionControls)
		controls.HoldPolling()
		controls.SetPollTiming(clock.Now, clock.pause)
	}
	native := &replayRegistry{readers: make(map[semdriver.MemberID]semdriver.NativeReader), methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	if err := instance.Start(ctx, replaySession{reg: native}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Allow the two 2-second Stop bounds plus scheduling margin.
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelStop()
		if closed := instance.Stop(stopCtx); !closed.Confirmed || closed.Err != nil {
			t.Errorf("stop factory: %+v", closed)
		}
	})
	return native, controls
}

func waitMember(t *testing.T, ctx context.Context, reg *replayRegistry, id semdriver.MemberID, ready func([]byte) bool) {
	t.Helper()
	read := reg.readers[id]
	if read == nil {
		t.Fatalf("missing retained member %s", id)
	}
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		raw, err := read(ctx)
		if err == nil && ready(raw) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s did not publish: %s (%v)", id, raw, err)
		case <-tick.C:
		}
	}
}

func waitMethod(t *testing.T, ctx context.Context, reg *replayRegistry, name semdriver.MemberID) semdriver.NativeMethod {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		if method := reg.method(name); method != nil {
			return method
		}
		select {
		case <-ctx.Done():
			t.Fatalf("factory did not register method %s", name)
		case <-tick.C:
		}
	}
}

func assertRead(t *testing.T, ctx context.Context, reg *replayRegistry, id semdriver.MemberID, want json.RawMessage) json.RawMessage {
	t.Helper()
	read := reg.readers[id]
	if read == nil {
		t.Fatalf("missing retained member %s", id)
	}
	got, err := read(ctx)
	if err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	if !reflect.DeepEqual(decodeJSON[any](t, got), decodeJSON[any](t, want)) {
		t.Errorf("%s emitted %s, recorded %s", id, got, want)
	}
	return got
}
