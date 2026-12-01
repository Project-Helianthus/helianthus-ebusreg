package owner

import "github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"

func (a *Acquisition) RetainedView() output.ViewSource {
	return publicationOwner(a.poller).state
}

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
