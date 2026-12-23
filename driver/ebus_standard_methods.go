package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

// standardFailureReply is the whole result of a standard service operation that the catalogue refused.
type standardFailureReply struct {
	Error standardFailure `json:"error"`
}

type standardFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// standardCapabilityReply holds a null capability for a transport without a responder capability.
type standardCapabilityReply struct {
	Capability json.RawMessage `json:"capability"`
}

type standardCommandsArguments struct {
	PB *uint8 `json:"pb"`
}

type standardCommandArguments struct {
	ID string `json:"id"`
}

type standardDecodeArguments struct {
	PB         uint8  `json:"pb"`
	SB         uint8  `json:"sb"`
	Direction  string `json:"direction"`
	FrameType  string `json:"frame_type"`
	PayloadHex string `json:"payload_hex"`
}

// standardMethods serves the standard services on the instance root node. Each method answers with what the
// Factory function behind it returns, and none of them sends on the bus.
func standardMethods(built *instance) []instanceMethod {
	// Like the other root methods, these keep the instance that registered them: a replacement planned
	// under the same key does not change their answers.
	own := &Factory{planned: map[semdriver.InstanceKey]instanceConfig{built.key: {Config: built.cfg}}}
	return []instanceMethod{
		{"standard_services", standardMethod(own, func(struct{}) (any, error) {
			return own.StandardServicesList(), nil
		})},
		{"standard_commands", standardMethod(own, func(args standardCommandsArguments) (any, error) {
			return own.StandardCommandsList(args.PB)
		})},
		{"standard_command", standardMethod(own, func(args standardCommandArguments) (any, error) {
			return own.StandardCommandGet(args.ID)
		}, "id")},
		// An absent direction or frame type reaches the catalogue, which refuses it with its own error kind.
		{"standard_decode", standardMethod(own, func(args standardDecodeArguments) (any, error) {
			return own.StandardDecode(args.PB, args.SB, args.Direction, args.FrameType, args.PayloadHex)
		}, "pb", "sb", "payload_hex")},
		{"standard_responder_capability", standardMethod(own, func(struct{}) (any, error) {
			document, _, err := own.StandardResponderCapability(built.key)
			return standardCapabilityReply{document}, err
		})},
	}
}

func standardMethod[A any](own *Factory, run func(A) (any, error), required ...string) semdriver.NativeMethod {
	return func(_ context.Context, data []byte) ([]byte, error) {
		var args A
		if err := decodeMethodArguments(data, &args, required...); err != nil {
			return nil, err
		}
		value, err := run(args)
		if kind := own.StandardErrorKind(err); kind != "" {
			return json.Marshal(standardFailureReply{standardFailure{kind, err.Error()}})
		}
		if err != nil {
			return nil, err
		}
		return json.Marshal(value)
	}
}

type watchSummary struct {
	ActivationCounts              watchSummaryActivationCounts `json:"activation_counts"`
	Degraded                      watchSummaryDegraded         `json:"degraded"`
	DirectApplyEligibilityClasses []watchSummaryClassCount     `json:"direct_apply_eligibility_classes"`
	FreshnessClasses              []watchSummaryClassCount     `json:"freshness_classes"`
	Inventory                     watchSummaryInventory        `json:"inventory"`
	LastUpdatedAt                 *time.Time                   `json:"last_updated_at"`
}

type watchSummaryActivationCounts struct {
	ActiveKeys         int                      `json:"active_keys"`
	CatalogDescriptors int                      `json:"catalog_descriptors"`
	SourceClasses      []watchSummaryClassCount `json:"source_classes"`
}

type watchSummaryClassCount struct {
	Class string `json:"class"`
	Count int    `json:"count"`
}

type watchSummaryDegraded struct {
	Active               bool     `json:"active"`
	CompactorDegraded    bool     `json:"compactor_degraded"`
	PinnedBudgetDegraded bool     `json:"pinned_budget_degraded"`
	Reasons              []string `json:"reasons"`
	ShadowingEnabled     bool     `json:"shadowing_enabled"`
}

type watchSummaryInventory struct {
	EvictableEntries         int                      `json:"evictable_entries"`
	PinClasses               []watchSummaryClassCount `json:"pin_classes"`
	PinnedEntries            int                      `json:"pinned_entries"`
	StateClasses             []watchSummaryClassCount `json:"state_classes"`
	StaticPinnedFootprint    int                      `json:"static_pinned_footprint"`
	TotalEntries             int                      `json:"total_entries"`
	WriteConfirmPinnedActive int                      `json:"write_confirm_pinned_active"`
}

type busProtocolSpecimen struct {
	// Count is a float in the view because the view's integers hold 32 bits and the engine counts in 64.
	Count       float64   `json:"count"`
	Family      string    `json:"family"`
	FirstSeenAt time.Time `json:"first_seen_at"`
	FrameType   string    `json:"frame_type"`
	LastSeenAt  time.Time `json:"last_seen_at"`
	Outcome     string    `json:"outcome"`
	RequestHex  string    `json:"request_hex"`
	RequestLen  int       `json:"request_len"`
	ResponseHex *string   `json:"response_hex"`
	ResponseLen int       `json:"response_len"`
	Source      int       `json:"source"`
	Target      int       `json:"target"`
}

// sampleRoots binds the watch summary and the protocol specimens to their query fields. Without watched
// registers or samples, or without a specimen store, the fields hold empty records.
func (s busViewSource) sampleRoots(run context.Context) []output.QueryViewRoot {
	readWatch := retainedBusCapture(run, true, func() *watchSummary {
		return watchSummaryRecord(s.acquired.WatchSummary())
	})
	readSpecimens := retainedBusCapture(run, true, func() *[]busProtocolSpecimen {
		records := busProtocolSpecimenRecords(s.acquired.BusProtocolSpecimens(""))
		return &records
	})
	return []output.QueryViewRoot{
		output.ContextualBusQueryRoot("watch_summary", readWatch, nil, false),
		output.ContextualBusQueryRoot("bus_protocol_specimens", readSpecimens, projectBusProtocolSpecimens, false).WithInput("family"),
	}
}

func watchSummaryRecord(native engine.WatchSummary) *watchSummary {
	return &watchSummary{
		LastUpdatedAt: native.LastUpdatedAt,
		Inventory: watchSummaryInventory{
			TotalEntries:             native.Inventory.TotalEntries,
			PinnedEntries:            native.Inventory.PinnedEntries,
			EvictableEntries:         native.Inventory.EvictableEntries,
			StaticPinnedFootprint:    native.Inventory.StaticPinnedFootprint,
			WriteConfirmPinnedActive: native.Inventory.WriteConfirmPinnedActive,
			StateClasses:             watchSummaryClassCounts(native.Inventory.StateClasses),
			PinClasses:               watchSummaryClassCounts(native.Inventory.PinClasses),
		},
		ActivationCounts: watchSummaryActivationCounts{
			CatalogDescriptors: native.ActivationCounts.CatalogDescriptors,
			ActiveKeys:         native.ActivationCounts.ActiveKeys,
			SourceClasses:      watchSummaryClassCounts(native.ActivationCounts.SourceClasses),
		},
		FreshnessClasses:              watchSummaryClassCounts(native.FreshnessClasses),
		DirectApplyEligibilityClasses: watchSummaryClassCounts(native.DirectApplyEligibilityClasses),
		Degraded: watchSummaryDegraded{
			Active:               native.Degraded.Active,
			ShadowingEnabled:     native.Degraded.ShadowingEnabled,
			PinnedBudgetDegraded: native.Degraded.PinnedBudgetDegraded,
			CompactorDegraded:    native.Degraded.CompactorDegraded,
			Reasons:              append([]string{}, native.Degraded.Reasons...),
		},
	}
}

func watchSummaryClassCounts(native []engine.WatchSummaryClassCount) []watchSummaryClassCount {
	counts := make([]watchSummaryClassCount, len(native))
	for i, count := range native {
		counts[i] = watchSummaryClassCount{Class: count.Class, Count: count.Count}
	}
	return counts
}

func busProtocolSpecimenRecords(native []engine.ProtocolSpecimenExport) []busProtocolSpecimen {
	records := make([]busProtocolSpecimen, len(native))
	for i, item := range native {
		records[i] = busProtocolSpecimen{
			Family: item.Family, Source: int(item.Source), Target: int(item.Target), FrameType: item.FrameType,
			RequestHex: item.RequestHex, ResponseHex: busViewOptional(item.ResponseHex),
			RequestLen: item.RequestLen, ResponseLen: item.ResponseLen, Outcome: item.Outcome,
			FirstSeenAt: item.FirstSeenAt, LastSeenAt: item.LastSeenAt, Count: float64(item.Count),
		}
	}
	return records
}

// projectBusProtocolSpecimens keeps the specimens of one family, in their retained order. The input is the
// number that the family's four hex digits, primary byte then secondary byte, spell.
func projectBusProtocolSpecimens(retained []byte, inputs semdriver.ViewInputs) ([]byte, error) {
	family, supplied := inputs["family"]
	if !supplied {
		return retained, nil
	}
	var items []busProtocolSpecimen
	if err := json.Unmarshal(retained, &items); err != nil {
		return nil, err
	}
	wanted := fmt.Sprintf("%04X", family)
	return json.Marshal(slices.DeleteFunc(items, func(item busProtocolSpecimen) bool { return item.Family != wanted }))
}
