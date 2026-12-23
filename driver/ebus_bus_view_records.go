package driver

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type busAdmission struct {
	SourceSelection *busAdmissionSourceSelection `json:"source_selection"`
}

type busAdmissionActiveProbe struct {
	Opcode *string `json:"opcode"`
	Status *string `json:"status"`
	Target *int    `json:"target"`
}

type busAdmissionRejectedCandidate struct {
	EvidenceProvenance *string `json:"evidence_provenance"`
	OccupancyState     *string `json:"occupancy_state"`
	Reason             *string `json:"reason"`
	Source             int     `json:"source"`
}

type busAdmissionSourceSelection struct {
	ActiveProbe             *busAdmissionActiveProbe        `json:"active_probe"`
	AutomaticRetryScheduled bool                            `json:"automatic_retry_scheduled"`
	CompanionTarget         *int                            `json:"companion_target"`
	FailedSource            *int                            `json:"failed_source"`
	LastSuccessfulSource    *int                            `json:"last_successful_source"`
	Mode                    *string                         `json:"mode"`
	NextAction              *string                         `json:"next_action"`
	Outcome                 *string                         `json:"outcome"`
	Reason                  *string                         `json:"reason"`
	RejectedCandidates      []busAdmissionRejectedCandidate `json:"rejected_candidates"`
	Retryable               bool                            `json:"retryable"`
	SelectedSource          *int                            `json:"selected_source"`
	State                   string                          `json:"state"`
}

type busBoundedListSummary struct {
	Capacity int `json:"capacity"`
	Count    int `json:"count"`
}

type busIdentificationEvidence struct {
	Count         int                             `json:"count"`
	Decoded       bool                            `json:"decoded"`
	EvidenceClass string                          `json:"evidence_class"`
	Items         []busIdentificationEvidenceItem `json:"items"`
	Notice        string                          `json:"notice"`
	Qualification string                          `json:"qualification"`
	SessionID     string                          `json:"session_id"`
}

type busIdentificationEvidenceItem struct {
	Address     int    `json:"address"`
	CapturedAt  string `json:"captured_at"`
	RequestHex  string `json:"request_hex"`
	ResponseHex string `json:"response_hex"`
	Sequence    int    `json:"sequence"`
	SessionID   string `json:"session_id"`
}

type busMessage struct {
	Family        string  `json:"family"`
	FrameType     string  `json:"frame_type"`
	ObservedAt    *string `json:"observed_at"`
	Outcome       string  `json:"outcome"`
	RequestLen    int     `json:"request_len"`
	ResponseLen   int     `json:"response_len"`
	Scope         string  `json:"scope"`
	SourceAddress int     `json:"source_address"`
	TargetAddress int     `json:"target_address"`
}

type busMessagesList struct {
	Capacity int                     `json:"capacity"`
	Count    int                     `json:"count"`
	Items    []busMessage            `json:"items"`
	Status   *busObservabilityStatus `json:"status"`
}

type busObservabilityCapability struct {
	ActiveSupported    bool    `json:"active_supported"`
	BroadcastSupported bool    `json:"broadcast_supported"`
	EndpointState      string  `json:"endpoint_state"`
	PassiveAvailable   bool    `json:"passive_available"`
	PassiveReason      *string `json:"passive_reason"`
	PassiveState       string  `json:"passive_state"`
	PassiveSupported   bool    `json:"passive_supported"`
	TapConnected       bool    `json:"tap_connected"`
}

type busObservabilityCounters struct {
	PeriodicityBudgetOverflowTotal string `json:"periodicity_budget_overflow_total"`
	SeriesBudgetOverflowTotal      string `json:"series_budget_overflow_total"`
}

type busObservabilityDegraded struct {
	Active  bool     `json:"active"`
	Reasons []string `json:"reasons"`
}

type busObservabilityStartup struct {
	CacheEpoch    string  `json:"cache_epoch"`
	LastUpdatedAt *string `json:"last_updated_at"`
	LiveEpoch     string  `json:"live_epoch"`
	Phase         string  `json:"phase"`
	Reason        *string `json:"reason"`
}

type busObservabilityStatus struct {
	BusAdmission           *busAdmission                 `json:"bus_admission"`
	Capability             busObservabilityCapability    `json:"capability"`
	Degraded               busObservabilityDegraded      `json:"degraded"`
	FeatureFlags           observeFirstFeatureFlagState  `json:"feature_flags"`
	LastUpdatedAt          *string                       `json:"last_updated_at"`
	PublisherCadenceSec    float64                       `json:"publisher_cadence_sec"`
	PublisherCadenceSource string                        `json:"publisher_cadence_source"`
	Startup                *busObservabilityStartup      `json:"startup"`
	TimingQuality          busObservabilityTimingQuality `json:"timing_quality"`
	TransportClass         string                        `json:"transport_class"`
	Warmup                 busObservabilityWarmup        `json:"warmup"`
}

type busObservabilityTimingQuality struct {
	Active      string `json:"active"`
	Busy        string `json:"busy"`
	Passive     string `json:"passive"`
	Periodicity string `json:"periodicity"`
}

type busObservabilityWarmup struct {
	Blocker               *string  `json:"blocker"`
	CompletedTransactions int      `json:"completed_transactions"`
	CompletionMode        *string  `json:"completion_mode"`
	ElapsedSeconds        *float64 `json:"elapsed_seconds"`
	RequiredTransactions  int      `json:"required_transactions"`
	State                 string   `json:"state"`
}

type busPeriodicityEntry struct {
	Family       string  `json:"family"`
	LastInterval *string `json:"last_interval"`
	LastSeen     *string `json:"last_seen"`
	MaxInterval  *string `json:"max_interval"`
	MeanInterval *string `json:"mean_interval"`
	MinInterval  *string `json:"min_interval"`
	Primary      int     `json:"primary"`
	SampleCount  int     `json:"sample_count"`
	Secondary    int     `json:"secondary"`
	SourceBucket string  `json:"source_bucket"`
	State        string  `json:"state"`
	TargetBucket string  `json:"target_bucket"`
}

type busPeriodicityList struct {
	Capacity int                     `json:"capacity"`
	Count    int                     `json:"count"`
	Items    []busPeriodicityEntry   `json:"items"`
	Status   *busObservabilityStatus `json:"status"`
}

type busSummary struct {
	Counters                                 busObservabilityCounters `json:"counters"`
	LastUpdatedAt                            *string                  `json:"last_updated_at"`
	Messages                                 busBoundedListSummary    `json:"messages"`
	Periodicity                              busBoundedListSummary    `json:"periodicity"`
	ReconstructorInvalidSrcClassSkippedTotal string                   `json:"reconstructor_invalid_src_class_skipped_total"`
	ReconstructorPrefixResyncSkippedTotal    string                   `json:"reconstructor_prefix_resync_skipped_total"`
	Status                                   *busObservabilityStatus  `json:"status"`
}

type observeFirstFeatureFlagState struct {
	ExternalWritePolicy      string   `json:"external_write_policy"`
	LastUpdatedAt            *string  `json:"last_updated_at"`
	Normalizations           []string `json:"normalizations"`
	ObserveFirstEnabled      bool     `json:"observe_first_enabled"`
	PassiveConfigDirectApply bool     `json:"passive_config_direct_apply"`
	PassiveStateDirectApply  bool     `json:"passive_state_direct_apply"`
}

type busViewSource struct {
	acquired  *owner.Acquisition
	cadence   time.Duration
	admission func() busAdmissionTransition
}

type ownedBusViewSnapshot struct {
	summary     *busSummary
	messages    *busMessagesList
	periodicity *busPeriodicityList
}

func (s busViewSource) roots(run context.Context) []output.QueryViewRoot {
	observability, identification := s.acquired.BusViewAvailability()
	readBus := retainedBusCapture(run, observability, func() *ownedBusViewSnapshot {
		snapshot := s.acquired.BusSnapshot()
		status := s.status(snapshot.Summary.Status)
		return &ownedBusViewSnapshot{
			summary:     busSummaryRecord(snapshot, status),
			messages:    busMessagesRecord(snapshot, status),
			periodicity: busPeriodicityRecord(snapshot, status),
		}
	})
	readIdentification := retainedBusCapture(run, identification, s.identification)
	return append(s.sampleRoots(run),
		output.ContextualBusQueryRoot("bus_summary", busCaptureField(readBus, func(s *ownedBusViewSnapshot) *busSummary { return s.summary }), nil, true),
		output.ContextualBusQueryRoot("bus_messages", busCaptureField(readBus, func(s *ownedBusViewSnapshot) *busMessagesList { return s.messages }), projectBusMessages, true),
		output.ContextualBusQueryRoot("bus_periodicity", busCaptureField(readBus, func(s *ownedBusViewSnapshot) *busPeriodicityList { return s.periodicity }), projectBusPeriodicity, true),
		output.ContextualBusQueryRoot("bus_identification_evidence", readIdentification, projectBusIdentification, false),
	)
}

func retainedBusCapture[T any](run context.Context, available bool, read func() *T) func(context.Context) (*T, error) {
	capture := semdriver.OncePerCapture(func(ctx context.Context) (*T, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !available {
			return nil, nil
		}
		return read(), nil
	})
	return func(ctx context.Context) (*T, error) {
		if run.Err() != nil {
			return nil, nil
		}
		return capture(ctx)
	}
}

func busCaptureField[T any](read func(context.Context) (*ownedBusViewSnapshot, error), field func(*ownedBusViewSnapshot) *T) func(context.Context) (*T, error) {
	return func(ctx context.Context) (*T, error) {
		snapshot, err := read(ctx)
		if err != nil || snapshot == nil {
			return nil, err
		}
		return field(snapshot), nil
	}
}

func busSummaryRecord(snapshot engine.BusObservabilitySnapshot, status *busObservabilityStatus) *busSummary {
	native := snapshot.Summary
	result := &busSummary{
		LastUpdatedAt: busViewTimePointer(native.LastUpdatedAt),
		Status:        status,
		Messages:      busBoundedListSummary{Count: native.Messages.Count, Capacity: native.Messages.Capacity},
		Periodicity:   busBoundedListSummary{Count: native.Periodicity.Count, Capacity: native.Periodicity.Capacity},
		Counters: busObservabilityCounters{
			PeriodicityBudgetOverflowTotal: strconv.FormatUint(native.Counters.PeriodicityBudgetOverflowTotal, 10),
			SeriesBudgetOverflowTotal:      strconv.FormatUint(native.Counters.SeriesBudgetOverflowTotal, 10),
		},
		ReconstructorInvalidSrcClassSkippedTotal: "0",
		ReconstructorPrefixResyncSkippedTotal:    "0",
	}
	if reconstructor := native.Reconstructor; reconstructor != nil {
		result.ReconstructorInvalidSrcClassSkippedTotal = strconv.FormatUint(reconstructor.InvalidSrcClassSkippedTotal, 10)
		result.ReconstructorPrefixResyncSkippedTotal = strconv.FormatUint(reconstructor.PrefixResyncSkippedTotal, 10)
	}
	return result
}

func (s busViewSource) status(status engine.BusObservabilityStatus) *busObservabilityStatus {
	if status.TransportClass == "" {
		return nil
	}
	flags := status.FeatureFlags
	phase, reason, cacheEpoch, liveEpoch, updatedAt := s.acquired.BusStartupSnapshot()
	cadence := s.cadence
	if cadence == 0 {
		cadence = time.Minute
	}
	return &busObservabilityStatus{
		LastUpdatedAt:          busViewTimePointer(status.LastUpdatedAt),
		TransportClass:         status.TransportClass,
		PublisherCadenceSec:    cadence.Seconds(),
		PublisherCadenceSource: "config.semantic_state_interval",
		Startup: &busObservabilityStartup{
			Phase: phase, Reason: busViewOptional(reason), LastUpdatedAt: busViewTimePointer(&updatedAt),
			CacheEpoch: strconv.FormatUint(cacheEpoch, 10), LiveEpoch: strconv.FormatUint(liveEpoch, 10),
		},
		BusAdmission: s.admissionStatus(),
		Capability: busObservabilityCapability{
			ActiveSupported:    status.Capability.ActiveSupported,
			PassiveSupported:   status.Capability.PassiveSupported,
			BroadcastSupported: status.Capability.BroadcastSupported,
			PassiveAvailable:   status.Capability.PassiveAvailable,
			PassiveState:       status.Capability.PassiveState,
			PassiveReason:      busViewOptional(status.Capability.PassiveReason),
			EndpointState:      status.Capability.EndpointState,
			TapConnected:       status.Capability.TapConnected,
		},
		Warmup: busObservabilityWarmup{
			State:                 status.Warmup.State,
			Blocker:               busViewOptional(status.Warmup.Blocker),
			ElapsedSeconds:        busViewOptional(max(0, status.Warmup.ElapsedSeconds)),
			CompletedTransactions: status.Warmup.CompletedTransactions,
			RequiredTransactions:  status.Warmup.RequiredTransactions,
			CompletionMode:        busViewOptional(status.Warmup.CompletionMode),
		},
		TimingQuality: busObservabilityTimingQuality{
			Active: status.TimingQuality.Active, Busy: status.TimingQuality.Busy,
			Passive: status.TimingQuality.Passive, Periodicity: status.TimingQuality.Periodicity,
		},
		Degraded: busObservabilityDegraded{
			Active: status.Degraded.Active, Reasons: append([]string{}, status.Degraded.Reasons...),
		},
		FeatureFlags: observeFirstFeatureFlagState{
			ObserveFirstEnabled:      flags.ObserveFirstEnabled,
			PassiveStateDirectApply:  flags.PassiveStateDirectApply,
			PassiveConfigDirectApply: flags.PassiveConfigDirectApply,
			ExternalWritePolicy:      string(flags.ExternalWritePolicy),
			LastUpdatedAt:            busViewTimePointer(flags.LastUpdatedAt),
			Normalizations:           append([]string{}, flags.Normalizations...),
		},
	}
}

func (s busViewSource) admissionStatus() *busAdmission {
	if s.admission == nil {
		return nil
	}
	transition := s.admission()
	if transition.state == "" {
		return nil
	}
	probeStatus := ""
	outcome := "not_started"
	selection := &busAdmissionSourceSelection{
		State: transition.state, Reason: busViewOptional(transition.reason),
		CompanionTarget: busViewOptional(int(transition.companion)),
	}
	source := int(transition.source)
	switch transition.state {
	case "pending":
		selection.SelectedSource = &source
		probeStatus = "active_probe_pending"
	case "active":
		selection.SelectedSource = &source
		selection.LastSuccessfulSource = &source
		if transition.reason == "active_probe_passed" {
			outcome, probeStatus = transition.reason, transition.reason
		}
	case "degraded":
		outcome = "operator_action_required"
		if transition.reason == "active_probe_failed" {
			selection.FailedSource = &source
			probeStatus = transition.reason
		}
	}
	if probeStatus != "" {
		selection.ActiveProbe = &busAdmissionActiveProbe{
			Target: selection.CompanionTarget, Status: busViewOptional(probeStatus),
		}
	}
	selection.Outcome = &outcome
	return &busAdmission{SourceSelection: selection}
}

func busMessagesRecord(snapshot engine.BusObservabilitySnapshot, status *busObservabilityStatus) *busMessagesList {
	items := make([]busMessage, len(snapshot.Messages))
	for i, item := range snapshot.Messages {
		items[i] = busMessage{
			Scope: item.Scope, Family: item.Family, FrameType: item.FrameType, Outcome: item.Outcome,
			ObservedAt: busViewOptional(busViewTimestamp(item.ObservedAt)), SourceAddress: int(item.Source), TargetAddress: int(item.Target),
			RequestLen: item.RequestLen, ResponseLen: item.ResponseLen,
		}
	}
	return &busMessagesList{Count: snapshot.Summary.Messages.Count, Capacity: snapshot.Summary.Messages.Capacity, Status: status, Items: items}
}

func busPeriodicityRecord(snapshot engine.BusObservabilitySnapshot, status *busObservabilityStatus) *busPeriodicityList {
	items := make([]busPeriodicityEntry, len(snapshot.Periodicity))
	for i, entry := range snapshot.Periodicity {
		items[i] = busPeriodicityEntry{
			SourceBucket: entry.SourceBucket, TargetBucket: entry.TargetBucket, Primary: int(entry.Primary), Secondary: int(entry.Secondary),
			Family: entry.Family, State: entry.State, LastSeen: busViewOptional(busViewTimestamp(entry.LastSeen)), SampleCount: entry.SampleCount,
			LastInterval: busViewDuration(entry.LastInterval), MeanInterval: busViewDuration(entry.MeanInterval),
			MinInterval: busViewDuration(entry.MinInterval), MaxInterval: busViewDuration(entry.MaxInterval),
		}
	}
	return &busPeriodicityList{Count: snapshot.Summary.Periodicity.Count, Capacity: snapshot.Summary.Periodicity.Capacity, Status: status, Items: items}
}

func (s busViewSource) identification() *busIdentificationEvidence {
	const notice = "Raw bytes of the directed 07 04 identification exchange as seen by the gateway bus observer. " +
		"request_hex is QQ ZZ PB SB NN [data]; response_hex is NN [data]; CRC and ACK bytes are not retained. " +
		"Nothing is decoded, normalised or qualified."
	snapshot := s.acquired.BusIdentificationEvidence()
	items := make([]busIdentificationEvidenceItem, len(snapshot.Exchanges))
	for i, ex := range snapshot.Exchanges {
		items[i] = busIdentificationEvidenceItem{
			Address: int(ex.Address), Sequence: int(ex.Sequence), SessionID: ex.SessionID,
			CapturedAt: ex.CapturedAt.UTC().Format(time.RFC3339Nano),
			RequestHex: hex.EncodeToString(ex.Request), ResponseHex: hex.EncodeToString(ex.Response),
		}
	}
	return &busIdentificationEvidence{
		EvidenceClass: "raw", Qualification: "none", Notice: notice,
		SessionID: snapshot.SessionID, Count: len(items), Items: items,
	}
}

func busViewTimestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func busViewTimePointer(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return busViewOptional(busViewTimestamp(*t))
}

func busViewDuration(d time.Duration) *string {
	if d <= 0 {
		return nil
	}
	text := d.String()
	return &text
}

func busViewOptional[T comparable](value T) *T {
	var zero T
	if value == zero {
		return nil
	}
	return &value
}

func projectBusMessages(retained []byte, inputs semdriver.ViewInputs) ([]byte, error) {
	return projectBusList(retained, inputs, busViewTail[busMessage])
}

func projectBusPeriodicity(retained []byte, inputs semdriver.ViewInputs) ([]byte, error) {
	return projectBusList(retained, inputs, busViewTail[busPeriodicityEntry])
}

func projectBusIdentification(retained []byte, inputs semdriver.ViewInputs) ([]byte, error) {
	return projectBusList(retained, inputs, selectBusIdentification)
}

func projectBusList[T any](retained []byte, inputs semdriver.ViewInputs, selectItems func([]T, int) []T) ([]byte, error) {
	limit, supplied := inputs["limit"]
	if !supplied {
		return retained, nil
	}
	if limit <= 0 {
		return nil, errors.New("invalid limit: must be positive")
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(retained, &record); err != nil {
		return nil, err
	}
	var items []T
	if err := json.Unmarshal(record["items"], &items); err != nil {
		return nil, err
	}
	projected, err := json.Marshal(selectItems(items, int(limit)))
	if err != nil {
		return nil, err
	}
	record["items"] = projected
	return json.Marshal(record)
}

func busViewTail[T any](items []T, limit int) []T {
	return items[max(0, len(items)-limit):]
}

func selectBusIdentification(items []busIdentificationEvidenceItem, limit int) []busIdentificationEvidenceItem {
	if limit >= len(items) {
		return items
	}
	slices.SortStableFunc(items, func(a, b busIdentificationEvidenceItem) int { return cmp.Compare(b.Sequence, a.Sequence) })
	items = items[:limit]
	slices.SortStableFunc(items, func(a, b busIdentificationEvidenceItem) int {
		if a.Address != b.Address {
			return cmp.Compare(a.Address, b.Address)
		}
		return cmp.Compare(a.Sequence, b.Sequence)
	})
	return items
}
