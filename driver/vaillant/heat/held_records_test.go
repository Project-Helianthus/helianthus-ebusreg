package heat

import (
	"context"
	"errors"
	"slices"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestHeldResourcesKeepOrAdvanceTheirRevisions(t *testing.T) {
	const asset semreg.AssetID = "asset.thermal.fixed"
	assetSlot := "synthetic-root"
	origin := operatorOrigin("thermal.controller.synthetic", evidenceRef("synthetic-controller"))
	record := semreg.Resource{
		ResourceID: "thermal.controller.synthetic", Kind: "resource.equipment", State: semreg.ResourceCurrent,
		Anchor: semreg.ResourceAnchor{Class: semreg.AnchorEquipment, Basis: semreg.AnchorOperatorSlot, Slot: &assetSlot},
		Origin: origin, Revision: "7",
	}
	foreign := record
	foreign.Revision = "20"
	input := &heldCapture{cut: semdriver.SemanticCut{Snapshots: []semreg.Snapshot{
		{AssetID: asset, Resources: []semreg.Resource{record}},
		{AssetID: "asset.other", Resources: []semreg.Resource{foreign}},
	}}}
	var held heldRecords
	for range 2 {
		if err := held.seed(context.Background(), input, asset); err != nil {
			t.Fatal(err)
		}
	}
	if input.calls != 1 || !slices.Equal(input.filter.Assets, []semreg.AssetID{asset}) {
		t.Fatalf("capture calls=%d filter=%+v", input.calls, input.filter)
	}

	for _, test := range []struct {
		name string
		edit func(*semreg.Resource)
		want semreg.Uint64
	}{
		{"identical", func(*semreg.Resource) {}, "7"},
		{"different id", func(r *semreg.Resource) { r.ResourceID = "thermal.controller.other" }, "1"},
		{"different kind", func(r *semreg.Resource) { r.Kind = "resource.thermal_system" }, "8"},
		{"different anchor", func(r *semreg.Resource) { r.Anchor.Slot = nil }, "8"},
		{"different supersession", func(r *semreg.Resource) { r.Supersedes = &semreg.AnchorSupersession{Previous: r.Anchor} }, "8"},
		{"different state", func(r *semreg.Resource) { r.State = semreg.ResourceWithdrawn }, "8"},
		{"different origin", func(r *semreg.Resource) { r.Origin.Evidence = []semreg.EvidenceRef{evidenceRef("synthetic-other")} }, "8"},
	} {
		t.Run(test.name, func(t *testing.T) {
			next := []semreg.Resource{record}
			next[0].Revision = "1"
			test.edit(&next[0])
			held.assignRevisions(next)
			if next[0].Revision != test.want {
				t.Fatalf("resource revision = %s, want %s", next[0].Revision, test.want)
			}
		})
	}
}

func TestThermalPublisherReturnsHeldResourceReadFailure(t *testing.T) {
	refusal := errors.New("held resource capture refused")
	input := &heldCapture{err: refusal}
	session := &heldCaptureSession{input: input}
	publisher := &Publisher{}
	ctx := context.Background()
	statement := baseStatement()
	for range 2 {
		if err := publisher.Publish(ctx, session, statement); err != refusal {
			t.Fatalf("publish returned %v, want the capture error", err)
		}
	}
	if len(session.staged) != 0 {
		t.Fatalf("staged batches during failed captures = %d, want 0", len(session.staged))
	}

	input.err = nil
	if err := publisher.Publish(ctx, session, statement); err != nil {
		t.Fatalf("publish after capture recovered: %v", err)
	}
	if input.calls != 3 || len(session.staged) != 1 {
		t.Fatalf("capture calls=%d staged batches=%d", input.calls, len(session.staged))
	}

	input.err = refusal
	if err := publisher.Publish(ctx, session, statement); err != nil {
		t.Fatalf("publish after successful capture: %v", err)
	}
	if input.calls != 3 || len(session.staged) != 2 {
		t.Fatalf("capture calls=%d staged batches=%d", input.calls, len(session.staged))
	}
}

type heldCapture struct {
	semdriver.SemanticInput
	calls  int
	filter semdriver.Filter
	cut    semdriver.SemanticCut
	err    error
}

func (in *heldCapture) Capture(_ context.Context, filter semdriver.Filter) (semdriver.SemanticCut, error) {
	in.calls++
	in.filter = filter
	return in.cut, in.err
}

type heldCaptureSession struct {
	recordingSession
	input *heldCapture
}

func (s *heldCaptureSession) SemanticInput() semdriver.SemanticInput {
	return s.input
}
