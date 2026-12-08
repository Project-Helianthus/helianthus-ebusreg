package owner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// SuspendForAdmission starts suspended and releases the gate when the instance stops.
func (a *Acquisition) SuspendForAdmission(ctx context.Context) {
	a.Suspend()
	context.AfterFunc(ctx, a.poller.ResumeAcquisition)
}

// Admit binds the addresses at a task boundary before resuming polling.
func (a *Acquisition) Admit(source, companion byte) {
	if a == nil || a.poller == nil {
		return
	}
	poller := a.poller
	poller.pollMu.Lock()
	defer poller.pollMu.Unlock()
	_ = a.WithdrawBoilerThermal()
	poller.SetSourceAndCompanion(source, companion)
	poller.ResumeAcquisition()
}

// AdmitBoilerThermal binds the host's admitted generation and resumes acquisition.
func (a *Acquisition) AdmitBoilerThermal(source, companion byte, hub BoilerThermalHub, handle BoilerThermalHandle, qualification string) error {
	var binding *boilerThermalBinding
	if qualification != "" {
		binding = new(boilerThermalBinding)
		if err := json.Unmarshal([]byte(qualification), binding); err != nil {
			return fmt.Errorf("invalid boiler flow qualification: %w", err)
		}
		if !binding.valid() || !binding.matches(handle) || binding.Identity.Initiator != source {
			return errors.New("boiler flow qualification does not match the admitted identity")
		}
	}

	poller := a.poller
	poller.pollMu.Lock()
	defer poller.pollMu.Unlock()
	withdrawErr := a.WithdrawBoilerThermal()
	current := func() (BoilerThermalHandle, error) { return handle, nil }
	pub := poller.attachBoilerThermal(hub, current)
	lock := poller.boilerPublishLock()
	lock.Lock()
	defer lock.Unlock()
	pub.mu.Lock()
	if withdrawErr != nil && pub.published != nil && pub.published.matches(handle) {
		pub.mu.Unlock()
		return withdrawErr
	}
	pub.published = nil
	pub.hub, pub.handle, pub.binding = hub, current, binding
	pub.onWithheld = poller.clearBoilerThermalScalar
	pub.suspended = func() bool {
		_, suspended := (&semanticPollSchedule{pollMu: &poller.pollMu}).suspension()
		return suspended
	}
	pub.mu.Unlock()
	poller.clearBoilerThermalScalar()
	poller.SetSourceAndCompanion(source, companion)
	poller.ResumeAcquisition()
	return nil
}

// WithdrawBoilerThermal clears the qualified scalar and withdraws its published fact.
func (a *Acquisition) WithdrawBoilerThermal() error {
	poller := a.poller
	poller.mu.Lock()
	pub := poller.boilerThermal
	poller.mu.Unlock()
	if pub == nil {
		return nil
	}
	lock := poller.boilerPublishLock()
	lock.Lock()
	defer lock.Unlock()
	pub.mu.Lock()
	defer pub.mu.Unlock()
	if pub.published != nil {
		wall, mono := pub.now()
		pub.withdrawPublished(pub.currentHandle(), wall, mono)
	}
	pub.clearAdmission()
	poller.clearBoilerThermalScalar()
	if pub.published != nil {
		return pub.lastError
	}
	return nil
}

func (b *boilerThermalBinding) fencedBy(snapshot semreg.Snapshot) bool {
	id := b.Identity
	if snapshot.AssetID != id.Asset {
		return false
	}
	for _, cursor := range snapshot.Cursors {
		if cursor.SourceID == id.Source && cursor.SourceEpochID == id.Epoch && cursor.DriverGeneration == id.Generation && cursor.Fenced {
			return true
		}
	}
	for _, source := range snapshot.Sources {
		if source.SourceID == id.Source && source.SourceEpochID == id.Epoch && source.State == semreg.SourceRetired {
			return true
		}
	}
	return false
}
