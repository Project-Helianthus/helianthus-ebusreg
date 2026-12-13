package driver

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// LentBusViewSnapshot holds an immutable set of bus records for a host request.
type LentBusViewSnapshot struct {
	document lentBusViewDocument
}

type lentBusViewDocument struct {
	Summary        *busSummary                `json:"bus_summary"`
	Messages       *busMessagesList           `json:"bus_messages"`
	Periodicity    *busPeriodicityList        `json:"bus_periodicity"`
	Identification *busIdentificationEvidence `json:"bus_identification_evidence"`
}

// NewLentBusViewSnapshot decodes and owns a copy of the four native bus records.
func NewLentBusViewSnapshot(document []byte) (*LentBusViewSnapshot, error) {
	snapshot := &LentBusViewSnapshot{}
	if err := json.Unmarshal(document, &snapshot.document); err != nil {
		return nil, err
	}
	snapshot.document.shareStatus()
	return snapshot, nil
}

func (d lentBusViewDocument) shareStatus() {
	var status *busObservabilityStatus
	if d.Summary != nil {
		status = d.Summary.Status
	}
	if d.Messages != nil {
		d.Messages.Status = status
		d.Messages.Items = emptyBusViewList(d.Messages.Items)
	}
	if d.Periodicity != nil {
		d.Periodicity.Status = status
		d.Periodicity.Items = emptyBusViewList(d.Periodicity.Items)
	}
	if d.Identification != nil {
		d.Identification.Items = emptyBusViewList(d.Identification.Items)
	}
	if status != nil {
		status.Degraded.Reasons = emptyBusViewList(status.Degraded.Reasons)
		status.FeatureFlags.Normalizations = emptyBusViewList(status.FeatureFlags.Normalizations)
	}
}

func emptyBusViewList[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

type lentBusViewProvider func(context.Context) (*LentBusViewSnapshot, error)

type lentBusViewRegistration struct {
	provider lentBusViewProvider
	started  bool
}

// AttachLentBusView binds a retained snapshot provider before the first start of a lent instance key.
// The provider receives the native read context and may be called concurrently.
// Within one tree capture every projection of the four bus roots shares a single provider
// evaluation per running generation; reads outside a capture call the provider directly.
func (f *Factory) AttachLentBusView(key semdriver.InstanceKey, provider func(context.Context) (*LentBusViewSnapshot, error)) error {
	if f == nil || f.lentBusViews == nil {
		return fmt.Errorf("bus view attachment requires a lent factory")
	}
	if err := key.Validate(); err != nil {
		return err
	}
	if provider == nil {
		return fmt.Errorf("nil bus view provider for instance %q", key)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	registration := f.lentBusViews[key]
	if registration.started || (f.instances[key] != nil && f.instances[key].run != nil) {
		return fmt.Errorf("instance %q already started", key)
	}
	if registration.provider != nil {
		return fmt.Errorf("instance %q already has a bus view provider", key)
	}
	f.lentBusViews[key] = lentBusViewRegistration{provider: provider}
	return nil
}

func (f *Factory) lentBusViewProvider(key semdriver.InstanceKey) lentBusViewProvider {
	if f.lentBusViews == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	registration := f.lentBusViews[key]
	registration.started = true
	f.lentBusViews[key] = registration
	return registration.provider
}

func lentBusViewRoots(run context.Context, provider lentBusViewProvider) []output.QueryViewRoot {
	read := lentBusViewProvider(semdriver.OncePerCapture(func(ctx context.Context) (*LentBusViewSnapshot, error) {
		if run.Err() != nil {
			return nil, nil
		}
		return provider(ctx)
	}))
	return []output.QueryViewRoot{
		output.ContextualBusQueryRoot("bus_summary", lentBusViewGetter(read, func(d lentBusViewDocument) *busSummary { return d.Summary }), nil, true),
		output.ContextualBusQueryRoot("bus_messages", lentBusViewGetter(read, func(d lentBusViewDocument) *busMessagesList { return d.Messages }), projectBusMessages, true),
		output.ContextualBusQueryRoot("bus_periodicity", lentBusViewGetter(read, func(d lentBusViewDocument) *busPeriodicityList { return d.Periodicity }), projectBusPeriodicity, true),
		output.ContextualBusQueryRoot("bus_identification_evidence", lentBusViewGetter(read, func(d lentBusViewDocument) *busIdentificationEvidence { return d.Identification }), projectBusIdentification, false),
	}
}

func lentBusViewGetter[T any](read lentBusViewProvider, root func(lentBusViewDocument) *T) func(context.Context) (*T, error) {
	return func(ctx context.Context) (*T, error) {
		snapshot, err := read(ctx)
		if err != nil || snapshot == nil {
			return nil, err
		}
		return root(snapshot.document), nil
	}
}
