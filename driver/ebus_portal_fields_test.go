package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

func TestPortalHeatingLimitFixtureUsesPublicSemRegContract(t *testing.T) {
	const module = "github.com/Project-Helianthus/helianthus-semreg"
	file, err := parser.ParseFile(token.NewFileSet(), "ebus_portal_fields_test.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		switch path {
		case module + "/semreg/v1", module + "/semreg/v1/driver", module + "/semreg/v1/roweval",
			module + "/semreg/v1/catalog", module + "/semreg/v1/operation", module + "/semreg/v1/packs/thermal":
		default:
			if path == module || strings.HasPrefix(path, module+"/") {
				t.Errorf("Portal fixture imports %q outside the public SemReg contract", path)
			}
		}
	}
}

func TestPortalHeatingLimitUsesAcquiredGenerator(t *testing.T) {
	var generators []semreg.ResourceID
	for _, profile := range []struct {
		key            semdriver.InstanceKey
		withController bool
		wireLimit      uint32
		kelvin         string
	}{
		{"controller-installation", true, 70 * 16, "34315"},
		{"standalone-boiler", false, 65 * 16, "33815"},
	} {
		t.Run(string(profile.key), func(t *testing.T) {
			original, replacement := testPortalHeatingLimit(t, profile.key, profile.withController, profile.wireLimit, profile.kelvin)
			generators = append(generators, original, replacement)
		})
	}
	seen := map[semreg.ResourceID]bool{}
	for _, id := range generators {
		if seen[id] {
			t.Fatalf("generator identity reused across instances or replacements: %s", id)
		}
		seen[id] = true
	}
}

func testPortalHeatingLimit(t *testing.T, key semdriver.InstanceKey, withController bool, wireLimit uint32, kelvin string) (semreg.ResourceID, semreg.ResourceID) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	const boiler, controller = 0x08, 0x15
	var limit atomic.Uint32
	limit.Store(wireLimit)
	wire := portalBoilerWire(boiler, controller, withController, &limit)
	devices := registry.NewDeviceRegistry(nil)
	identity := registry.DeviceInfo{Address: boiler, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic-boiler"}
	devices.Register(identity)
	if withController {
		devices.Register(registry.DeviceInfo{Address: controller, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "synthetic-controller"})
	}
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(wire.observe)}, 0)
	bus.Run(ctx)
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Bus: bus, Transport: wire, Registry: devices}, nil
	})
	plans, err := factory.Plan(semdriver.Config{Instance: string(key), Enabled: true,
		Transport: json.RawMessage(`{"scan_source":49}`), Options: optionsWithoutStartupScan(t, nil)})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan = %v, %v", plans, err)
	}
	built, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	steps := built.(*instance)
	steps.HoldPolling()
	base := time.Now()
	var elapsed atomic.Int64
	now := func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
	steps.SetPollTiming(now, func(context.Context, time.Duration) bool { return true })
	const asset = "asset:synthetic"
	validation, err := semreg.NewRegistry(thermal.New())
	if err != nil {
		t.Fatal(err)
	}
	indexed := newIndexedSession(key)
	native := indexed.registry.(*indexedRegistry)
	native.methods = make(map[semdriver.MemberKey]semdriver.NativeMethod)
	session := &portalPublicationSession{indexedSession: indexed, validation: validation, asset: asset, now: now}
	if err := built.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { built.Stop(context.Background()) })

	contribution := func() []byte {
		t.Helper()
		wire.drainRequests()
		data, err := factory.PortalContribution(key)
		if requests := wire.drainRequests(); err != nil || len(requests) != 0 {
			t.Fatalf("Portal contribution: %v, requests %v", err, requests)
		}
		return data
	}
	initial := contribution()
	var document portalContribution
	if err := json.Unmarshal(initial, &document); err != nil {
		t.Fatal(err)
	}
	if document.Contributor.DriverID != string(key) || len(document.Fields) != 1 {
		t.Fatalf("contribution for %s: %+v", key, document)
	}
	field := document.Fields[0]
	before := session.published()
	if len(before.Resources) != 0 {
		t.Fatalf("resources before discovery: %+v", before.Resources)
	}
	assertPortalHeatingFactAbsent(t, before, field)

	assertSteppedRefresh(t, steps.RunRefreshStep, "discovery")
	for _, service := range session.published().Services {
		if service.Definition == field.ServiceRef {
			t.Fatal("generator service was published without a boiler sample")
		}
	}
	assertSteppedRefresh(t, steps.RunRefreshStep, "boiler_fast")
	discovered := session.published()
	generator := portalFixtureGenerator(t, native, discovered, withController)
	assertPortalServiceCarriesOnlyMeasuredFlow(t, discovered, field, generator)
	assertPortalHeatingFactAbsent(t, discovered, field)

	assertSteppedRefresh(t, steps.RunRefreshStep, "boiler_medium")
	assertPortalHeatingFact(t, session.published(), field, generator, kelvin)

	identity.SerialNumber = "synthetic-replacement"
	devices.Register(identity)
	limit.Store(0x8000)
	elapsed.Add(int64(30 * time.Minute))
	assertSteppedRefresh(t, steps.RunRefreshStep, "boiler_medium")
	unsupported := session.published()
	replacement := portalFixtureGenerator(t, native, unsupported, withController)
	if _, found := unsupported.generatorService(field, replacement, nil); !found ||
		len(unsupported.candidates("thermal.limit.heat_generator_dhw_charging_flow_temperature_maximum")) != 1 {
		t.Fatal("the replacement did not publish its service and other ceiling")
	}
	assertPortalHeatingFactAbsent(t, unsupported, field)

	limit.Store(60 * 16)
	elapsed.Add(int64(30 * time.Minute))
	assertSteppedRefresh(t, steps.RunRefreshStep, "boiler_medium")
	assertPortalHeatingFact(t, session.published(), field, replacement, "33315")
	if !slices.Equal(initial, contribution()) {
		t.Fatal("generator replacement changed the instance descriptor")
	}
	return generator, replacement
}

type portalPublicationSession struct {
	*indexedSession
	validation *semreg.Registry
	asset      semreg.AssetID
	now        func() time.Time
	mu         sync.Mutex
	committed  []semreg.PublicationBatch
}

func (s *portalPublicationSession) Publisher() semdriver.Publisher { return s }

func (s *portalPublicationSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	s.mu.Lock()
	committed := len(s.committed)
	s.mu.Unlock()
	sequence := strconv.Itoa(committed + 1)
	batch := semreg.PublicationBatch{
		Contract: semreg.ContractKernelV1, BatchID: semreg.BatchID("batch:synthetic:" + sequence), AssetID: s.asset,
		SourceID: "source:synthetic", SourceEpochID: "epoch:synthetic", DriverGeneration: "1",
		Sequence: semreg.Uint64(sequence), ExpectedSemanticRevision: semreg.Uint64(strconv.Itoa(committed)),
		ObservedAt:            semreg.TimePoint{UnixNanoseconds: semreg.Int64(strconv.FormatInt(s.now().UnixNano(), 10)), ClockID: "clock.utc", UncertaintyNS: "0"},
		SourceUpserts:         []semreg.SourceDescriptor{},
		SourceRetirements:     []semreg.SourceEpochID{},
		BindingUpserts:        []semreg.NativeBinding{},
		IdentityLinkUpserts:   []semreg.IdentityLink{},
		FactUpserts:           []semreg.FactCandidate{},
		FactWithdrawals:       []semreg.CandidateID{},
		ServiceUpserts:        []semreg.ServiceInstance{},
		ServiceWithdrawals:    []semreg.ServiceInstanceID{},
		CapabilityUpserts:     []semreg.CapabilityInstance{},
		CapabilityWithdrawals: []semreg.CapabilityInstanceID{},
		GenerationFences:      []semreg.GenerationFence{},
	}
	mutate(&batch)
	return batch, nil
}

func (s *portalPublicationSession) Begin(context.Context) (semdriver.PublicationTransaction, error) {
	return &portalPublicationTransaction{session: s}, nil
}

type portalPublicationTransaction struct {
	session *portalPublicationSession
	batch   semreg.PublicationBatch
}

func (*portalPublicationTransaction) OperatorLinks([]semreg.NativeBinding) []semreg.IdentityLink {
	return nil
}
func (*portalPublicationTransaction) AdmitManufacturerSerial(semdriver.ManufacturerSerialClaim) error {
	return nil
}
func (*portalPublicationTransaction) DeclareSource(semdriver.Source) error             { return nil }
func (*portalPublicationTransaction) DeclareSettingRoute(semdriver.SettingRoute) error { return nil }
func (*portalPublicationTransaction) StageSample(semdriver.Sample) error               { return nil }
func (*portalPublicationTransaction) StageLink(semdriver.LinkClaim) error              { return nil }
func (*portalPublicationTransaction) Abort(context.Context) error                      { return nil }

func (tx *portalPublicationTransaction) Stage(batch semreg.PublicationBatch) error {
	if err := batch.Validate(); err != nil {
		return err
	}
	for _, fact := range batch.FactUpserts {
		if err := tx.session.validation.ValidateFactCandidate(fact); err != nil {
			return err
		}
	}
	for _, service := range batch.ServiceUpserts {
		if err := tx.session.validation.ValidateService(service); err != nil {
			return err
		}
	}
	for _, capability := range batch.CapabilityUpserts {
		if err := tx.session.validation.ValidateCapability(capability); err != nil {
			return err
		}
	}
	tx.batch = batch
	return nil
}

func (tx *portalPublicationTransaction) Commit(context.Context) error {
	s := tx.session
	s.mu.Lock()
	defer s.mu.Unlock()
	s.committed = append(s.committed, tx.batch)
	return nil
}

type portalPublication struct {
	Resources    map[semreg.ResourceID]semreg.Resource
	Facts        map[semreg.CandidateID]semreg.FactCandidate
	Services     map[semreg.ServiceInstanceID]semreg.ServiceInstance
	Capabilities map[semreg.CapabilityInstanceID]semreg.CapabilityInstance
}

// Read the records needed by the descriptor assertions from committed batches.
func (s *portalPublicationSession) published() portalPublication {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := portalPublication{
		Resources:    make(map[semreg.ResourceID]semreg.Resource),
		Facts:        make(map[semreg.CandidateID]semreg.FactCandidate),
		Services:     make(map[semreg.ServiceInstanceID]semreg.ServiceInstance),
		Capabilities: make(map[semreg.CapabilityInstanceID]semreg.CapabilityInstance),
	}
	for _, batch := range s.committed {
		applyPortalRecords(state.Resources, batch.ResourceUpserts, nil, func(r semreg.Resource) semreg.ResourceID { return r.ResourceID })
		applyPortalRecords(state.Facts, batch.FactUpserts, batch.FactWithdrawals, func(f semreg.FactCandidate) semreg.CandidateID { return f.CandidateID })
		applyPortalRecords(state.Services, batch.ServiceUpserts, batch.ServiceWithdrawals, func(s semreg.ServiceInstance) semreg.ServiceInstanceID { return s.InstanceID })
		applyPortalRecords(state.Capabilities, batch.CapabilityUpserts, batch.CapabilityWithdrawals, func(c semreg.CapabilityInstance) semreg.CapabilityInstanceID { return c.InstanceID })
	}
	return state
}

func applyPortalRecords[ID comparable, Record any](state map[ID]Record, upserts []Record, withdrawals []ID, id func(Record) ID) {
	for _, key := range withdrawals {
		delete(state, key)
	}
	for _, record := range upserts {
		state[id(record)] = record
	}
}

func portalBoilerWire(boiler, controller byte, withController bool, limit *atomic.Uint32) *steppedPassWire {
	return &steppedPassWire{requested: make(chan struct{}), answer: func(command []byte) ([]byte, bool) {
		switch command[3] {
		case 0x24:
			return []byte{0}, !withController || command[1] != controller
		case 0x09:
			if command[1] == boiler && command[4] == 3 && command[5] == 0x0d {
				var value uint16
				switch binary.BigEndian.Uint16(command[6:8]) {
				case 0x0e04:
					value = uint16(limit.Load())
				case 0x0f04:
					value = 75 * 16
				case 0x1800:
					value = 40 * 16
				default:
					return []byte{0}, true
				}
				return binary.LittleEndian.AppendUint16(slices.Clone(command[5:8]), value), true
			}
			return []byte{0}, true
		}
		return nil, false
	}}
}

func portalFixtureGenerator(t *testing.T, native *indexedRegistry, snapshot portalPublication, withController bool) semreg.ResourceID {
	t.Helper()
	row := readBusQuery[struct {
		ResourceID semreg.ResourceID `json:"resource_id"`
	}](t, native, "boiler_status", nil)
	resource, found := snapshot.Resources[row.ResourceID]
	if !found || resource.Kind != "resource.heat_generator" || (resource.Anchor.Parent != nil) != withController {
		t.Fatalf("generator %q in owner graph: %+v", row.ResourceID, snapshot.Resources)
	}
	return row.ResourceID
}

func assertPortalHeatingFactAbsent(t *testing.T, snapshot portalPublication, field portalField) {
	t.Helper()
	if candidates := snapshot.candidates(field.Ref.ID); len(candidates) != 0 {
		t.Fatalf("unexpected limit candidates: %+v", candidates)
	}
}

// Before a ceiling is read, the generator service belongs to the measured flow
// alone and offers no setting.
func assertPortalServiceCarriesOnlyMeasuredFlow(t *testing.T, snapshot portalPublication, field portalField, generator semreg.ResourceID) {
	t.Helper()
	flows := snapshot.candidates("thermal.measurement.heat_generator_flow_temperature")
	if len(flows) != 1 || flows[0].BindingID == nil {
		t.Fatalf("measured flow candidates = %+v, want one bound to %s", flows, generator)
	}
	dimensions := flows[0].Key.Dimensions
	if len(dimensions) != 1 || dimensions[0].Value.Text == nil || *dimensions[0].Value.Text != string(generator) {
		t.Fatalf("measured flow dimensions = %+v, want %s", dimensions, generator)
	}
	services := 0
	for _, service := range snapshot.Services {
		if service.Definition == field.ServiceRef {
			services++
		}
	}
	service, found := snapshot.generatorService(field, generator, flows[0].BindingID)
	if !found || services != 1 {
		t.Fatalf("generator services without a ceiling sample = %+v, want only that of the measured flow", snapshot.Services)
	}
	for _, capability := range snapshot.Capabilities {
		if capability.Definition == field.CapabilityRef || capability.ServiceInstance == service.InstanceID {
			t.Fatalf("ceiling capability was published without a ceiling sample: %+v", capability)
		}
	}
}

func (p portalPublication) candidates(id semreg.DefinitionID) []semreg.FactCandidate {
	var candidates []semreg.FactCandidate
	for _, fact := range p.Facts {
		if fact.Key.FactID == id {
			candidates = append(candidates, fact)
		}
	}
	return candidates
}

func (p portalPublication) generatorService(field portalField, generator semreg.ResourceID, binding *semreg.NativeBindingID) (semreg.ServiceInstance, bool) {
	for _, service := range p.Services {
		if service.Definition == field.ServiceRef && service.Resource != nil && *service.Resource == generator &&
			(binding == nil || service.BindingID == *binding) {
			return service, true
		}
	}
	return semreg.ServiceInstance{}, false
}

func assertPortalHeatingFact(t *testing.T, snapshot portalPublication, field portalField, generator semreg.ResourceID, kelvin string) {
	t.Helper()
	candidates := snapshot.candidates(field.Ref.ID)
	if len(candidates) != 1 {
		t.Fatalf("limit candidates = %+v, want one for %s", candidates, generator)
	}
	fact := candidates[0]
	dimensions := fact.Key.Dimensions
	if fact.Key.PackID != field.Ref.Pack.ID || fact.Key.PackVersion != field.Ref.Pack.Version ||
		len(dimensions) != 1 || dimensions[0].ID != "thermal.dimension.heat_generator" ||
		dimensions[0].Value.Text == nil || *dimensions[0].Value.Text != string(generator) ||
		fact.Quality.Qualification != semreg.QualificationQualified || fact.Quality.Promotion != semreg.PromotionPromoted ||
		fact.Value == nil || fact.Value.Quantity == nil || fact.Value.Quantity.Unit != field.UnitRef.ID ||
		fact.Value.Quantity.Number != (semreg.Decimal{Coefficient: kelvin, Exponent10: -2}) {
		t.Fatalf("published limit for %s = %+v, want %s × 10⁻² K", generator, fact, kelvin)
	}
	service, found := snapshot.generatorService(field, generator, fact.BindingID)
	if fact.BindingID == nil || !found {
		t.Fatalf("no matching service for %s: %+v", generator, snapshot.Services)
	}
	for _, capability := range snapshot.Capabilities {
		if capability.Definition == field.CapabilityRef && capability.ServiceInstance == service.InstanceID &&
			capability.BindingID == service.BindingID && capability.SourceEpochID == service.SourceEpochID &&
			capability.DriverGeneration == service.DriverGeneration {
			return
		}
	}
	t.Fatalf("no matching capability for %s: %+v", generator, snapshot.Capabilities)
}
