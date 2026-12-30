// Package heat publishes one thermal graph for a controller, or for a heat
// generator when no controller is present, or for a heat pump when neither is
// present. The graph is resources and
// relations. Feeds and writes belong to later slices.
package heat

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sort"
	"strconv"
	"sync"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// Publisher owns one thermal batch sequence and the bindings whose committed
// link is an operator link. Publish is safe for concurrent use.
type Publisher struct {
	publishMu         sync.Mutex
	held              heldRecords
	dhw               map[semreg.CandidateID]publishedDHW
	dhwMode           dhwSettingPublication
	dhwSetpoint       dhwSettingPublication
	dhwSources        []semdriver.SourceRef
	controllerFacts   map[semreg.CandidateID]publishedDHW
	programFacts      map[semreg.CandidateID]publishedDHW
	zoneExecutors     map[semreg.CapabilityInstanceID]settingExecutorRegistration
	zoneCapabilities  map[zoneSettingRef]semreg.CapabilityInstance
	qualifiedSettings map[semreg.NativeBindingID]semreg.Uint64
	zoneSources       map[zoneSettingRef]bool
	boiler            boilerSettingState
	generatorFault    publishedGeneratorFault
	generatorFlow     publishedGeneratorFlow
	mu                sync.Mutex
	next              uint64
	operator          map[semreg.NativeBindingID]semreg.ResourceID
	unqualified       map[semreg.NativeBindingID]bool
	published         PublishedResources
}

// operatorLinkRefusal is the commit error when a batch link replaces a
// published operator link that the pending set does not carry.
const operatorLinkRefusal = "identity: operator identity links differ from the pending declarations"

func operatorLinkRejected(err error) bool {
	return err != nil && err.Error() == operatorLinkRefusal
}

// Publish stages the statement's resources, relations and identity links on
// the session's owner batch. Pending operator links replace only the link of
// their binding. An empty pending set leaves that batch unchanged, except a
// binding whose committed link is already the operator link: its candidate is
// left off the batch so the operator link stays. A statement with no root
// identity publishes nothing.
func (p *Publisher) Publish(ctx context.Context, session semdriver.Session, statement Statement) error {
	return p.publishStatement(ctx, session, statement, false)
}

func (p *Publisher) publishStatement(ctx context.Context, session semdriver.Session, statement Statement, faultOnly bool) error {
	if p == nil {
		return errors.New("heat: nil publisher")
	}
	p.publishMu.Lock()
	defer p.publishMu.Unlock()
	if ctx == nil {
		return errors.New("heat: nil context")
	}
	if session == nil || session.Publisher() == nil {
		return errors.New("heat: nil session publisher")
	}
	replaced, err := p.publish(ctx, session, statement, faultOnly)
	if err == nil || !operatorLinkRejected(err) || !replaced {
		return err
	}
	_, err = p.publish(ctx, session, statement, faultOnly)
	return err
}

func (p *Publisher) publish(ctx context.Context, session semdriver.Session, statement Statement, faultOnly bool) (bool, error) {
	if faultOnly && statement.GeneratorFault == nil && p.generatorFault.id == "" {
		return false, nil
	}
	if !chooseRoot(statement).ok && len(p.dhw) == 0 && len(p.controllerFacts) == 0 && len(p.programFacts) == 0 && len(p.boiler.facts) == 0 && p.generatorFault.id == "" && p.generatorFlow.id == "" {
		p.notePublishedResources(PublishedResources{})
		return false, nil
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		return false, err
	}
	committed := false
	var boiler boilerSettingBatch
	var dhwWrites dhwSettings
	defer func() {
		if !committed {
			boiler.abort()
			dhwWrites.abort()
			_ = tx.Abort(ctx)
		}
	}()
	var buildErr error
	var pending []semreg.IdentityLink
	var upserts []semreg.IdentityLink
	var dhw, controllerFacts, programFacts map[semreg.CandidateID]publishedDHW
	var settings map[zoneSettingKey]managedSetting
	var capabilities map[zoneSettingRef]semreg.CapabilityInstance
	var published PublishedResources
	var generatorFault publishedGeneratorFault
	generatorFlow, flowUpsert := p.generatorFlow, false
	qualified := make(map[semreg.NativeBindingID]semreg.Uint64, len(p.qualifiedSettings))
	maps.Copy(qualified, p.qualifiedSettings)
	batch, err := session.Prepare(func(batch *semreg.PublicationBatch) {
		if batch.Sequence == "" {
			batch.Sequence = p.nextSequence()
		}
		source := batch.SourceID
		epoch := batch.SourceEpochID
		_, index, ok := buildResources(statement, originStamp{source: &source, epoch: &epoch})
		if !ok {
			p.generatorFault.withdraw(batch)
			generatorFlow.withdraw(batch)
			generatorFlow = publishedGeneratorFlow{}
			if faultOnly {
				return
			}
			dhw, dhwWrites = p.stageDHW(batch, index, "", nil, dhwSources{}, semdriver.NodeRef{}, semreg.PromotionUnpromoted)
			controllerFacts = p.stageControllerFacts(batch, index, nil, nil, nil, nil)
			programFacts = p.stageProgramFacts(batch, index, nil, nil, nil)
			capabilities = p.stageZoneCapabilities(batch, nil)
			boiler = p.boiler.stage(batch, nil, nil, "", "")
			sortSettingChanges(batch)
			return
		}
		binding := rootBinding(index.root)
		stamp := originStamp{source: &source, epoch: &epoch, binding: &binding}
		index, buildErr = p.stageThermalGraph(ctx, session, statement, stamp, batch)
		if buildErr != nil {
			return
		}
		links := stageThermalRoot(batch, index, binding)
		observed := statementDHWSources(statement)
		var dhwBinding semreg.NativeBindingID
		if !faultOnly {
			dhwBinding = appendDHWBinding(batch, &links, index, statement.DHWReadings, observed)
			appendControllerBindings(batch, &links, index, statement.ControllerReadings, statement.ZoneBindings, statement.CircuitBindings)
			appendPumpBindings(batch, &links, index, statement.PumpReadings)
			appendProgramBindings(batch, &links, index, statement.Programs)
		}
		qualifyPositionLinks(statement, links[1:])
		generatorBinding, generator := appendGeneratorBinding(batch, &links, statement)
		sortThermalBindings(batch.BindingUpserts, links)
		pending = append([]semreg.IdentityLink(nil), tx.OperatorLinks(batch.BindingUpserts)...)
		committedLinks := p.committedOperatorLinks()
		var dhwProducer semdriver.NodeRef
		if !faultOnly {
			settings = p.zoneSettings(batch, session.Native(), index, statement, links, pending, committedLinks, qualified)
			dhwProducer = qualifyDHWSettings(session.Native(), dhwBinding, index.hotWater, statement.DHWReadings, links, pending, committedLinks, qualified)
		}
		boilerBinding := generatorBinding
		if boilerBinding != "" && !qualifySettingBinding(links, pending, committedLinks, boilerBinding, generator, qualified) {
			boilerBinding = ""
		}
		carried := omitCommittedOperatorLinks(carryOperatorLinks(links, pending), pending, committedLinks)
		batch.IdentityLinkUpserts = carried
		upserts = append([]semreg.IdentityLink(nil), carried...)
		published = publishedResources(statement, index, batch.ResourceUpserts, carried, pending, committedLinks)
		generatorFault = p.stageGeneratorFault(batch, statement.GeneratorFault, published.Boiler, generator, generatorBinding, carried, committedLinks)
		if !faultOnly || statement.GeneratorFlow != nil || published.Boiler != p.PublishedResources().Boiler {
			generatorFlow, flowUpsert = p.stageGeneratorFlow(batch, statement.GeneratorFlow, published.Boiler, generator, generatorBinding, carried, committedLinks)
		}
		if faultOnly {
			return
		}
		var readings []DHWReading
		var sources dhwSources
		if dhwBinding != "" && effectiveResource(dhwBinding, carried, committedLinks) == index.hotWater {
			readings, sources = statement.DHWReadings, observed
		}
		dhw, dhwWrites = p.stageDHW(batch, index, dhwBinding, readings, sources, dhwProducer, p.promotion(dhwBinding, index.hotWater, carried, committedLinks))
		facts := slices.Concat(statement.ControllerReadings, statement.PumpReadings)
		controllerFacts = p.stageControllerFacts(batch, index, facts, carried, committedLinks, settings)
		programFacts = p.stageProgramFacts(batch, index, statement.Programs, carried, committedLinks)
		capabilities = p.stageZoneCapabilities(batch, settings)
		boiler = p.boiler.stage(batch, session.Native(), statement.BoilerCeilings, generator, boilerBinding)
		sortSettingChanges(batch)
	})
	if err != nil {
		return false, err
	}
	if buildErr != nil {
		return false, buildErr
	}
	if err := stageThermalBatch(tx, batch); err != nil {
		return false, err
	}
	if !faultOnly {
		if err := p.declareThermalSettings(session, tx, batch.FactUpserts, settings, &dhwWrites, boiler); err != nil {
			return false, err
		}
	}
	if flowUpsert && !statement.GeneratorFlow.Current() {
		return false, context.Canceled
	}
	if err := tx.Commit(ctx); err != nil {
		if operatorLinkRejected(err) {
			return p.noteReplacements(upserts, pending), err
		}
		return false, err
	}
	p.noteThermalGraph(batch, pending, published)
	p.generatorFault = generatorFault
	p.generatorFlow = generatorFlow
	if !faultOnly {
		p.dhw = dhw
		p.commitDHWSettings(dhwWrites)
		p.controllerFacts = controllerFacts
		p.programFacts = programFacts
		p.commitZoneSettings(settings, capabilities)
		boiler.commit(&p.boiler)
	}
	p.qualifiedSettings = qualified
	committed = true
	return false, nil
}

func (p *Publisher) noteThermalGraph(batch semreg.PublicationBatch, pending []semreg.IdentityLink, published PublishedResources) {
	p.held.remember(batch.ResourceUpserts)
	p.held.forgetRelations(batch.RelationWithdrawals)
	p.held.rememberRelations(batch.RelationUpserts)
	p.noteOperatorLinks(pending)
	p.notePublishedResources(published)
}

func stageThermalBatch(tx semdriver.PublicationTransaction, batch semreg.PublicationBatch) error {
	if batch.BatchDigest == "" {
		digest, err := batch.ComputedDigest()
		if err != nil {
			return err
		}
		batch.BatchDigest = digest
	}
	return tx.Stage(batch)
}

func sortThermalBindings(bindings []semreg.NativeBinding, links []semreg.IdentityLink) {
	sort.Slice(bindings, func(i, j int) bool { return bindings[i].BindingID < bindings[j].BindingID })
	sort.Slice(links, func(i, j int) bool { return links[i].BindingID < links[j].BindingID })
}

func stageThermalRoot(batch *semreg.PublicationBatch, index graphIndex, binding semreg.NativeBindingID) []semreg.IdentityLink {
	evidence := evidenceRef(index.rootEvidence)
	if batch.Sequence == "1" {
		batch.SourceUpserts = []semreg.SourceDescriptor{thermalSource(batch, evidence)}
	}
	batch.BindingUpserts = []semreg.NativeBinding{thermalRootBinding(batch, binding, evidence)}
	return []semreg.IdentityLink{{
		AssetID: batch.AssetID, BindingID: binding, State: semreg.LinkCandidate,
		Basis: []semreg.EvidenceRef{evidence}, Revision: "1", Resource: &index.root,
	}}
}

func (p *Publisher) declareThermalSettings(session semdriver.Session, tx semdriver.PublicationTransaction, facts []semreg.FactCandidate, settings map[zoneSettingKey]managedSetting, dhw *dhwSettings, boiler boilerSettingBatch) error {
	if err := p.declareZoneSettings(session, tx, facts, settings); err != nil {
		return err
	}
	if err := p.declareDHWSettings(session, tx, facts, dhw); err != nil {
		return err
	}
	return boiler.declare(p.boiler, session, tx, facts)
}

// thermalSource describes the source of a batch, which its first batch declares.
func thermalSource(batch *semreg.PublicationBatch, evidence semreg.EvidenceRef) semreg.SourceDescriptor {
	return semreg.SourceDescriptor{
		SourceID: batch.SourceID, SourceEpochID: batch.SourceEpochID, ProtocolID: "ebus.native",
		ProfileID: "ebusreg.vaillant.thermal", ProfileVersion: "1",
		RegistryEvidence: evidence, StartedAt: batch.ObservedAt,
		State: semreg.SourceCurrent, Revision: "1",
	}
}

// thermalRootBinding is the current binding of the root resource.
func thermalRootBinding(batch *semreg.PublicationBatch, binding semreg.NativeBindingID, evidence semreg.EvidenceRef) semreg.NativeBinding {
	return semreg.NativeBinding{
		BindingID: binding, AssetID: batch.AssetID, SourceID: batch.SourceID,
		SourceEpochID: batch.SourceEpochID, DriverGeneration: batch.DriverGeneration,
		NativeResource: evidence, State: semreg.BindingCurrent, Revision: "1",
	}
}

func (p *Publisher) commitZoneSettings(settings map[zoneSettingKey]managedSetting, capabilities map[zoneSettingRef]semreg.CapabilityInstance) {
	p.removeZoneExecutors(settings)
	p.zoneCapabilities = capabilities
	if len(capabilities) > 0 && p.zoneSources == nil {
		p.zoneSources = make(map[zoneSettingRef]bool)
	}
	for ref := range capabilities {
		p.zoneSources[ref] = true
	}
}

func (p *Publisher) nextSequence() semreg.Uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next++
	return semreg.Uint64(strconv.FormatUint(p.next, 10))
}

// carryOperatorLinks replaces the built link of each pending binding and
// keeps every other link. An empty pending set returns the built slice.
func carryOperatorLinks(built, pending []semreg.IdentityLink) []semreg.IdentityLink {
	if len(pending) == 0 {
		return built
	}
	replaced := make(map[semreg.NativeBindingID]bool, len(pending))
	for _, link := range pending {
		replaced[link.BindingID] = true
	}
	out := make([]semreg.IdentityLink, 0, len(built)+len(pending))
	for _, link := range built {
		if !replaced[link.BindingID] {
			out = append(out, link)
		}
	}
	out = append(out, pending...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].BindingID < out[j].BindingID })
	return out
}

// omitCommittedOperatorLinks drops a built link whose binding already has a
// committed operator link. A pending link for that binding, including a
// withdrawal, stays. An empty committed set returns links unchanged.
func omitCommittedOperatorLinks(links, pending []semreg.IdentityLink, committed map[semreg.NativeBindingID]semreg.ResourceID) []semreg.IdentityLink {
	if len(committed) == 0 {
		return links
	}
	pendingID := make(map[semreg.NativeBindingID]bool, len(pending))
	for _, link := range pending {
		pendingID[link.BindingID] = true
	}
	out := make([]semreg.IdentityLink, 0, len(links))
	for _, link := range links {
		if _, held := committed[link.BindingID]; held && !pendingID[link.BindingID] {
			continue
		}
		out = append(out, link)
	}
	return out
}

func effectiveResource(binding semreg.NativeBindingID, carried []semreg.IdentityLink, committed map[semreg.NativeBindingID]semreg.ResourceID) semreg.ResourceID {
	for _, link := range carried {
		if link.BindingID == binding {
			return linkedResource(link)
		}
	}
	return committed[binding]
}

func linkedResource(link semreg.IdentityLink) semreg.ResourceID {
	if link.State == semreg.LinkWithdrawn || link.Resource == nil {
		return ""
	}
	return *link.Resource
}

func (p *Publisher) committedOperatorLinks() map[semreg.NativeBindingID]semreg.ResourceID {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.operator)
}

func (p *Publisher) noteOperatorLinks(pending []semreg.IdentityLink) {
	if len(pending) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.operator == nil {
		p.operator = make(map[semreg.NativeBindingID]semreg.ResourceID)
	}
	if p.unqualified == nil {
		p.unqualified = make(map[semreg.NativeBindingID]bool)
	}
	for _, link := range pending {
		if link.State == semreg.LinkWithdrawn {
			delete(p.operator, link.BindingID)
			delete(p.unqualified, link.BindingID)
			continue
		}
		p.operator[link.BindingID] = linkedResource(link)
		p.unqualified[link.BindingID] = link.State != semreg.LinkQualified
	}
}

func (p *Publisher) noteReplacements(upserts, pending []semreg.IdentityLink) bool {
	pendingID := make(map[semreg.NativeBindingID]bool, len(pending))
	for _, link := range pending {
		pendingID[link.BindingID] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.operator == nil {
		p.operator = make(map[semreg.NativeBindingID]semreg.ResourceID)
	}
	noted := false
	for _, link := range upserts {
		if pendingID[link.BindingID] {
			continue
		}
		// The refusal protects an existing link but does not identify its target.
		p.operator[link.BindingID] = ""
		noted = true
	}
	return noted
}
