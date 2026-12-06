package heat

import (
	"context"
	"reflect"
	"strconv"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type heldRecords struct {
	seeded    bool
	resources map[semreg.ResourceID]semreg.Resource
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
	for _, snapshot := range snapshots {
		if snapshot.AssetID == asset {
			h.remember(snapshot.Resources)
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
			n, _ := strconv.ParseUint(string(old.Revision), 10, 64)
			next.Revision = semreg.Uint64(strconv.FormatUint(n+1, 10))
		}
	}
}

func (h *heldRecords) remember(resources []semreg.Resource) {
	for _, resource := range resources {
		h.resources[resource.ResourceID] = resource
	}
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
	p.held.assignRevisions(resources)
	batch.ResourceUpserts = resources
	if len(relations) > 0 {
		batch.RelationUpserts = relations
	}
	return index, nil
}
