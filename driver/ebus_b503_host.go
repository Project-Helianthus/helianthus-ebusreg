package driver

import "github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"

type (
	// B503Current contains the current slots and the first occupied slot.
	B503Current = owner.B503Current
	// B503HistoryRecord contains the returned history index and slots.
	B503HistoryRecord = owner.B503HistoryRecord
	// B503HistoryList contains the available records and an optional failure.
	B503HistoryList = owner.B503HistoryList
	// B503HistoryFailure identifies the first index where the list stopped.
	B503HistoryFailure = owner.B503HistoryFailure
	// B503ReadError carries the operation's public error code and message.
	B503ReadError = owner.B503ReadError
	// B503LiveMonitor contains the result of a fixed monitor action.
	B503LiveMonitor = owner.B503LiveMonitor
	// B503LiveMonitorSession reports the state and ownership of the shared session.
	B503LiveMonitorSession = owner.B503LiveMonitorSession
)
