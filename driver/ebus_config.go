package driver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	"github.com/Project-Helianthus/helianthus-ebusgo/engine"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

type durationText time.Duration

func (d *durationText) UnmarshalJSON(raw []byte) error {
	if string(raw) == "null" {
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	if text == "" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return err
	}
	*d = durationText(parsed)
	return nil
}

type transportDocument struct {
	ScanSource      byte         `json:"scan_source"`
	ScanSourceAuto  bool         `json:"scan_source_auto"`
	CompanionTarget byte         `json:"companion_target"`
	Protocol        string       `json:"protocol"`
	Network         string       `json:"network"`
	Address         string       `json:"address"`
	ReadTimeout     durationText `json:"read_timeout"`
	WriteTimeout    durationText `json:"write_timeout"`
	DialTimeout     durationText `json:"dial_timeout"`
}

type optionsDocument struct {
	StateInterval     durationText `json:"state_interval"`
	DiscoveryInterval durationText `json:"discovery_interval"`
	ConfigInterval    durationText `json:"config_interval"`
	EnergyInterval    durationText `json:"energy_interval"`
	RequestTimeout    durationText `json:"request_timeout"`
	HotWaterStale     durationText `json:"dhw_stale_ttl"`
	RegulatorRecheck  durationText `json:"regulator_recheck_interval"`
	RegulatorAbsence  durationText `json:"regulator_absence_grace"`
	BreakerCooldown   durationText `json:"read_breaker_open_cooldown"`
	ZoneMissThreshold int          `json:"zone_presence_miss_threshold"`
	ZoneHitThreshold  int          `json:"zone_presence_hit_threshold"`
	BreakerBudget     int          `json:"read_breaker_failure_budget"`
	BreakerProbes     int          `json:"read_breaker_half_open_probe_limit"`
	ObserveFirst      bool         `json:"observe_first"`
	PassiveState      bool         `json:"passive_state_direct_apply"`
	PassiveConfig     bool         `json:"passive_config_direct_apply"`
	ExternalWrite     string       `json:"external_write_policy"`
	BroadcastListen   bool         `json:"broadcast_listen"`
	SemanticCachePath string       `json:"semantic_cache_path"`

	StartupSourceOverride         *byte  `json:"startup_source_override"`
	StartupSourceOverrideValidate bool   `json:"startup_source_override_validate"`
	StartupProbeTargets           []byte `json:"startup_probe_targets"`

	DiagnosticFullRangeRetry bool         `json:"diagnostic_full_range_retry"`
	EnableStaticSeedTable    bool         `json:"enable_static_seed_table"`
	Scan                     *bool        `json:"scan"`
	ScanTimeout              durationText `json:"scan_timeout"`
	ScanInterval             durationText `json:"scan_interval"`

	// Bus queue capacity (0 uses protocol default).
	QueueCapacity int `json:"queue_capacity"`
	// Startup scan per-request timeout.
	ScanRequestTimeout durationText `json:"scan_request_timeout"`
	// TCP listen address for ENH proxy clients (empty disables).
	ProxyListen string `json:"proxy_listen"`
	// Comma-separated hex bytes treated as phantom AND-collision artifacts (empty disables filtering).
	PhantomInitiatorRejectBytes string `json:"phantom_initiator_reject_bytes"`
	// Adapter mux idle release grace.
	AdapterMuxIdleReleaseGrace durationText `json:"adapter_mux_idle_release_grace"`
	// Adapter mux maximum continuous ownership duration.
	AdapterMuxMaxOwnership durationText `json:"adapter_mux_max_ownership_duration"`
	// Adapter mux read timeout.
	AdapterMuxReadTimeout durationText `json:"adapter_mux_read_timeout"`
}

type instanceConfig struct {
	owner.Config
	startupSource startupSourceOptions
	startupScan   startupScanOptions
	discoveryScan discoveryScanOptions
}

type startupScanOptions struct {
	diagnosticFullRangeRetry bool
	enableStaticSeedTable    bool
}

type discoveryScanOptions struct {
	enabled                  bool
	explicit                 bool
	timeout                  time.Duration
	interval                 time.Duration
	diagnosticFullRangeRetry bool
}

func decodeOwnerConfig(transportJSON, optionsJSON json.RawMessage) (instanceConfig, error) {
	var transportDoc transportDocument
	if err := decodeObject(transportJSON, &transportDoc); err != nil {
		return instanceConfig{}, err
	}
	optionsDoc := optionsDocument{
		ScanTimeout:                 durationText(defaultStartupScanTimeout),
		ScanInterval:                durationText(defaultStartupScanInterval),
		ScanRequestTimeout:          durationText(400 * time.Millisecond),
		PhantomInitiatorRejectBytes: "0x71",
		AdapterMuxIdleReleaseGrace:  durationText(200 * time.Millisecond),
		AdapterMuxMaxOwnership:      durationText(10 * time.Second),
		AdapterMuxReadTimeout:       durationText(50 * time.Millisecond),
	}
	if err := decodeObject(optionsJSON, &optionsDoc); err != nil {
		return instanceConfig{}, err
	}
	if optionsDoc.StartupSourceOverride != nil && *optionsDoc.StartupSourceOverride == 0 {
		return instanceConfig{}, errors.New("startup source override must be non-zero")
	}
	for _, target := range optionsDoc.StartupProbeTargets {
		if !startupProbeTargetCapable(target) {
			return instanceConfig{}, fmt.Errorf("startup-probe-targets address 0x%02X outside target-capable range", target)
		}
	}
	if optionsDoc.AdapterMuxIdleReleaseGrace <= 0 || optionsDoc.AdapterMuxMaxOwnership <= 0 || optionsDoc.AdapterMuxReadTimeout <= 0 {
		return instanceConfig{}, errors.New("adapter mux timing durations must be positive")
	}
	if optionsDoc.ScanRequestTimeout == 0 {
		optionsDoc.ScanRequestTimeout = durationText(150 * time.Millisecond)
	}
	return instanceConfig{
		Config: ownerConfig(transportDoc, optionsDoc),
		startupSource: startupSourceOptions{
			auto: transportDoc.ScanSourceAuto, override: optionsDoc.StartupSourceOverride,
			validateOverride: optionsDoc.StartupSourceOverrideValidate, probeTargets: optionsDoc.StartupProbeTargets,
		},
		startupScan: startupScanOptions{
			diagnosticFullRangeRetry: optionsDoc.DiagnosticFullRangeRetry,
			enableStaticSeedTable:    optionsDoc.EnableStaticSeedTable,
		},
		discoveryScan: discoveryScanOptions{
			diagnosticFullRangeRetry: optionsDoc.DiagnosticFullRangeRetry,
			enabled:                  optionsDoc.Scan == nil || *optionsDoc.Scan,
			explicit:                 optionsDoc.Scan != nil,
			timeout:                  time.Duration(optionsDoc.ScanTimeout),
			interval:                 time.Duration(optionsDoc.ScanInterval),
		},
	}, nil
}

func decodeObject(raw json.RawMessage, dest any) error {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dest); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("ebus config has trailing json")
	}
	return nil
}

func ownerConfig(transportDoc transportDocument, optionsDoc optionsDocument) owner.Config {
	cfg := owner.Config{
		ScanSource:             transportDoc.ScanSource,
		StartupCompanionTarget: transportDoc.CompanionTarget,
		TransportConfig: engine.TransportConfig{
			Protocol:     engine.TransportProtocol(transportDoc.Protocol),
			Network:      transportDoc.Network,
			Address:      transportDoc.Address,
			ReadTimeout:  time.Duration(transportDoc.ReadTimeout),
			WriteTimeout: time.Duration(transportDoc.WriteTimeout),
			DialTimeout:  time.Duration(transportDoc.DialTimeout),
		},
		SemanticStateInterval:                 time.Duration(optionsDoc.StateInterval),
		SemanticDiscoveryInterval:             time.Duration(optionsDoc.DiscoveryInterval),
		SemanticConfigInterval:                time.Duration(optionsDoc.ConfigInterval),
		SemanticEnergyInterval:                time.Duration(optionsDoc.EnergyInterval),
		SemanticRequestTimeout:                time.Duration(optionsDoc.RequestTimeout),
		SemanticDHWStaleTTL:                   time.Duration(optionsDoc.HotWaterStale),
		SemanticRegulatorRecheckInterval:      time.Duration(optionsDoc.RegulatorRecheck),
		SemanticRegulatorAbsenceGrace:         time.Duration(optionsDoc.RegulatorAbsence),
		SemanticReadBreakerOpenCooldown:       time.Duration(optionsDoc.BreakerCooldown),
		SemanticZonePresenceMissThreshold:     optionsDoc.ZoneMissThreshold,
		SemanticZonePresenceHitThreshold:      optionsDoc.ZoneHitThreshold,
		SemanticReadBreakerFailureBudget:      optionsDoc.BreakerBudget,
		SemanticReadBreakerHalfOpenProbeLimit: optionsDoc.BreakerProbes,
		ObserveFirstEnabled:                   optionsDoc.ObserveFirst,
		PassiveStateDirectApply:               optionsDoc.PassiveState,
		PassiveConfigDirectApply:              optionsDoc.PassiveConfig,
		ExternalWritePolicy:                   engine.ObserveFirstExternalWritePolicy(optionsDoc.ExternalWrite),
		BroadcastListen:                       optionsDoc.BroadcastListen,
		SemanticCachePath:                     optionsDoc.SemanticCachePath,
		QueueCapacity:                         optionsDoc.QueueCapacity,
		ScanRequestTimeout:                    time.Duration(optionsDoc.ScanRequestTimeout),
		ProxyListen:                           optionsDoc.ProxyListen,
		PhantomInitiatorRejectBytes:           optionsDoc.PhantomInitiatorRejectBytes,
		AdapterMuxTiming: adaptermux.AdapterMuxTiming{
			IdleReleaseGrace:     time.Duration(optionsDoc.AdapterMuxIdleReleaseGrace),
			MaxOwnershipDuration: time.Duration(optionsDoc.AdapterMuxMaxOwnership),
			ReadTimeout:          time.Duration(optionsDoc.AdapterMuxReadTimeout),
		},
	}
	return cfg
}
