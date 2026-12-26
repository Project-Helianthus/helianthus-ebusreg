package heat

import (
	"cmp"
	"context"
	"reflect"
	"slices"
	"strconv"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type heldRecords struct {
	seeded    bool
	resources map[semreg.ResourceID]semreg.Resource
	relations map[heldRelationKey]semreg.RelationInstance
}

type heldRelationKey struct {
	definition string
	from, to   semreg.ResourceID
}

func (h *heldRecords) seed(ctx context.Context, input semdriver.SemanticInput, asset semreg.AssetID) error {
	if h.seeded {
		return nil
	}
	var snapshots []semreg.Snapshot
	if input != nil {
		cut, err := input.Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{asset}})
		if err != nil {
			return err
		}
		snapshots = cut.Snapshots
	}
	h.resources = make(map[semreg.ResourceID]semreg.Resource)
	h.relations = make(map[heldRelationKey]semreg.RelationInstance)
	for _, snapshot := range snapshots {
		if snapshot.AssetID == asset {
			h.remember(snapshot.Resources)
			h.rememberRelations(snapshot.Relations)
		}
	}
	h.seeded = true
	return nil
}

func (h *heldRecords) assignRevisions(resources []semreg.Resource) {
	for i := range resources {
		next := &resources[i]
		old, ok := h.resources[next.ResourceID]
		if !ok {
			continue
		}
		next.Revision = old.Revision
		if !reflect.DeepEqual(old, *next) {
			next.Revision = advanceRevision(old.Revision)
		}
	}
}

func (h *heldRecords) remember(resources []semreg.Resource) {
	for _, resource := range resources {
		h.resources[resource.ResourceID] = resource
	}
}

func advanceRevision(revision semreg.Uint64) semreg.Uint64 {
	n, _ := strconv.ParseUint(string(revision), 10, 64)
	return semreg.Uint64(strconv.FormatUint(n+1, 10))
}

func (h *heldRecords) rememberRelations(relations []semreg.RelationInstance) {
	for _, relation := range relations {
		h.relations[heldRelationKey{relation.Definition.String(), relation.From, relation.To}] = relation
	}
}

func (h *heldRecords) forgetRelations(keys []semreg.RelationKey) {
	for _, key := range keys {
		delete(h.relations, heldRelationKey{key.Definition.String(), key.From, key.To})
	}
}

// withdrawPumpTrees withdraws earlier pump-rooted trees from the same source
// in the publication that makes the newly selected tree current, whatever the
// kind of the new root. A withdrawn resource takes the origin of that
// publication: the host stamps every upserted origin with the current epoch, so
// a binding recorded before a restart would no longer resolve. A relation
// recorded in an earlier epoch is removed by the retirement of that epoch.
func (h *heldRecords) withdrawPumpTrees(batch *semreg.PublicationBatch, root semreg.ResourceID, stamp originStamp) error {
	oldBindings := make(map[semreg.NativeBindingID]bool)
	for id, resource := range h.resources {
		if id == root || resource.State != semreg.ResourceCurrent || resource.Kind != "resource.heat_generator" ||
			resource.Anchor.Parent != nil || resource.Anchor.Slot == nil || resource.Origin.SourceID == nil ||
			*resource.Origin.SourceID != batch.SourceID || resource.Origin.BindingID == nil {
			continue
		}
		if slices.Contains(resource.Anchor.Evidence, evidenceRef("heat-pump-serial "+*resource.Anchor.Slot)) {
			oldBindings[*resource.Origin.BindingID] = true
		}
	}
	if len(oldBindings) == 0 {
		return nil
	}

	for _, resource := range h.resources {
		if resource.State == semreg.ResourceCurrent && onPumpTree(resource.Origin, batch.SourceID, oldBindings) {
			resource.State = semreg.ResourceWithdrawn
			resource.Origin.SourceEpochID, resource.Origin.BindingID = stamp.epoch, stamp.binding
			batch.ResourceUpserts = append(batch.ResourceUpserts, resource)
		}
	}
	var oldRelations []semreg.RelationInstance
	for _, relation := range h.relations {
		if onPumpTree(relation.Origin, batch.SourceID, oldBindings) &&
			relation.Origin.SourceEpochID != nil && *relation.Origin.SourceEpochID == batch.SourceEpochID {
			oldRelations = append(oldRelations, relation)
		}
	}
	if err := sortRelations(oldRelations); err != nil {
		return err
	}
	for _, relation := range oldRelations {
		batch.RelationWithdrawals = append(batch.RelationWithdrawals, semreg.RelationKey{
			Definition: relation.Definition, From: relation.From, To: relation.To,
		})
	}
	slices.SortFunc(batch.ResourceUpserts, func(a, b semreg.Resource) int {
		return cmp.Compare(a.ResourceID, b.ResourceID)
	})
	return nil
}

func onPumpTree(origin semreg.OriginRef, source semreg.SourceID, bindings map[semreg.NativeBindingID]bool) bool {
	return origin.SourceID != nil && *origin.SourceID == source &&
		origin.BindingID != nil && bindings[*origin.BindingID]
}

func (p *Publisher) stageThermalGraph(ctx context.Context, session semdriver.Session, statement Statement, stamp originStamp, batch *semreg.PublicationBatch) (graphIndex, error) {
	resources, index, _ := buildResources(statement, stamp)
	relations, err := buildRelations(statement, index, stamp)
	if err != nil {
		return graphIndex{}, err
	}
	if err := p.held.seed(ctx, session.SemanticInput(), batch.AssetID); err != nil {
		return graphIndex{}, err
	}
	batch.ResourceUpserts = resources
	if len(relations) > 0 {
		batch.RelationUpserts = relations
	}
	if err := p.held.withdrawPumpTrees(batch, index.root, stamp); err != nil {
		return graphIndex{}, err
	}
	p.held.assignRevisions(batch.ResourceUpserts)
	return index, nil
}
