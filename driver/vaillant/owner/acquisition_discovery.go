package owner

import "context"

// ConfirmB524Coherent checks the target using the poller's fixed capability probes.
func (a *Acquisition) ConfirmB524Coherent(ctx context.Context, target byte) bool {
	return a.poller.ConfirmB524Coherent(ctx, target)
}

// EnqueueDiscoveryRefresh schedules discovery on the acquisition's task queue.
func (a *Acquisition) EnqueueDiscoveryRefresh() {
	a.poller.EnqueueDiscoveryRefresh()
}

// EnqueueAddressIdentityProbe schedules identity discovery for the address.
func (a *Acquisition) EnqueueAddressIdentityProbe(addr byte) {
	a.poller.EnqueueAddressIdentityProbe(addr)
}
