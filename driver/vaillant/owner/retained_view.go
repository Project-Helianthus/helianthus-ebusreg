package owner

import "github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"

// RetainedView supplies retained acquisition state to the native query view.
func (a *Acquisition) RetainedView() output.ViewSource {
	return publicationOwner(a.poller).state
}

// RetainedSchedule returns the qualified schedule writer for this device, if available.
func (d NativeDevice) RetainedSchedule() output.ScheduleSource {
	if d.schedule == nil {
		return nil
	}
	return admittedSemanticWriter{
		schedule: d.schedule,
		admitted: func() (byte, bool) {
			_, source, admitted := d.schedule.admitted()
			return source, admitted
		},
	}
}
