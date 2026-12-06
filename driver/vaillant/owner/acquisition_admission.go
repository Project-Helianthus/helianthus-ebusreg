package owner

import "context"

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
	poller.SetSourceAndCompanion(source, companion)
	poller.ResumeAcquisition()
}
