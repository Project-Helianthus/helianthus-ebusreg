package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
)

func TestShouldStopDiscoveryScan(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                  string
		total                 int
		confirmationPending   bool
		confirmationSatisfied bool
		confirmationExhausted bool
		want                  bool
	}{
		{name: "no devices", total: 0, want: false},
		{name: "normal direct inventory stops", total: 1, want: true},
		{name: "imported inventory keeps scanning while confirmation is pending", total: 4, confirmationPending: true, want: false},
		{name: "imported inventory stops once confirmation resolves", total: 4, confirmationPending: true, confirmationSatisfied: true, want: true},
		{name: "bounded root-aware fallback exhaustion stops", total: 4, confirmationPending: true, confirmationExhausted: true, want: true},
	}

	for _, test := range tests {
		if got := shouldStopDiscoveryScan(test.total, test.confirmationPending, test.confirmationSatisfied, test.confirmationExhausted); got != test.want {
			t.Fatalf(
				"shouldStopDiscoveryScan(%d, pending=%v, satisfied=%v, exhausted=%v) = %v; want %v",
				test.total,
				test.confirmationPending,
				test.confirmationSatisfied,
				test.confirmationExhausted,
				got,
				test.want,
			)
		}
	}
}

func TestSourceAdmissionProbeSatisfied(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                  string
		sourceSelectionActive bool
		activeConfirmed       bool
		confirmationSatisfied bool
		want                  bool
	}{
		{
			name:                  "semantic confirmation passes",
			confirmationSatisfied: true,
			want:                  true,
		},
		{
			name:                  "source selection active probe passes independently of semantic root confirmation",
			sourceSelectionActive: true,
			activeConfirmed:       true,
			want:                  true,
		},
		{
			name:            "non admission scan cannot use active probe alone",
			activeConfirmed: true,
			want:            false,
		},
		{
			name:                  "source selection without active evidence fails",
			sourceSelectionActive: true,
			want:                  false,
		},
	}

	for _, test := range tests {
		if got := sourceAdmissionProbeSatisfied(test.sourceSelectionActive, test.activeConfirmed, test.confirmationSatisfied); got != test.want {
			t.Fatalf("sourceAdmissionProbeSatisfied(source_selection_active=%v, active=%v, confirmation=%v) = %v; want %v",
				test.sourceSelectionActive, test.activeConfirmed, test.confirmationSatisfied, got, test.want)
		}
	}
}

func TestShouldStopSourceAdmissionScan(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                          string
		sourceSelectionActive         bool
		activeConfirmed               bool
		total                         int
		confirmationPending           bool
		confirmationSatisfied         bool
		confirmationFallbackExhausted bool
		want                          bool
	}{
		{
			name:                  "source selection active probe stops before semantic confirmation resolves",
			sourceSelectionActive: true,
			activeConfirmed:       true,
			total:                 1,
			confirmationPending:   true,
			want:                  true,
		},
		{
			name:                "semantic-only scan still waits for pending semantic confirmation",
			activeConfirmed:     true,
			total:               1,
			confirmationPending: true,
			want:                false,
		},
		{
			name:                  "semantic confirmation still stops any path",
			total:                 1,
			confirmationPending:   true,
			confirmationSatisfied: true,
			want:                  true,
		},
		{
			name:                          "fallback exhaustion still stops source selection without active evidence",
			sourceSelectionActive:         true,
			total:                         1,
			confirmationPending:           true,
			confirmationFallbackExhausted: true,
			want:                          true,
		},
	}

	for _, test := range tests {
		got := shouldStopSourceAdmissionScan(
			test.sourceSelectionActive,
			test.activeConfirmed,
			test.total,
			test.confirmationPending,
			test.confirmationSatisfied,
			test.confirmationFallbackExhausted,
		)
		if got != test.want {
			t.Fatalf("shouldStopSourceAdmissionScan(source_selection_active=%v, active=%v, total=%d, pending=%v, satisfied=%v, exhausted=%v) = %v; want %v",
				test.sourceSelectionActive,
				test.activeConfirmed,
				test.total,
				test.confirmationPending,
				test.confirmationSatisfied,
				test.confirmationFallbackExhausted,
				got,
				test.want,
			)
		}
	}
}

func TestStartupProbeTargetsFromSelection_SanitizesPromotedTargets(t *testing.T) {
	t.Parallel()

	targets := startupProbeTargetsFromSelection(protocol.SourceAddressSelection{
		Source: 0x7F,
		Metrics: protocol.SourceAddressSelectionMetrics{
			ObservedProbableTargets: []byte{0x15, 0x08, 0x7F, 0xFE, 0xAA, 0x08, 0x02},
		},
	})
	want := []byte{0x08, 0x15}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("startup probe targets = % X; want % X", targets, want)
	}
}

func TestSanitizeStartupProbeTargets_PreservesAllConfiguredTargets(t *testing.T) {
	t.Parallel()

	targets := startupProbeTargets(owner.Config{ScanSource: 0xF0, StartupCompanionTarget: 0xF5}, []byte{0x08, 0x15, 0x26, 0x04})
	want := []byte{0x04, 0x08, 0x15, 0x26}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("startup probe targets = % X; want % X", targets, want)
	}
}

func TestStartupProbeTargetsForSelection_DefaultPolicySeedsStructuralVaillantSet(t *testing.T) {
	t.Parallel()

	targets := startupProbeTargetsForSelection(protocol.SourceAddressSelection{
		Source:    0x7F,
		Companion: 0x84,
	})
	want := []byte{0x08, 0x15, 0x26}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("startup probe targets = % X; want % X", targets, want)
	}
}

func TestStartupProbeTargetsForSelection_StructuralFallbackRespectsSourceAndCompanion(t *testing.T) {
	t.Parallel()

	targets := startupProbeTargetsForSelection(protocol.SourceAddressSelection{
		Source:    0x15,
		Companion: 0x26,
	})
	want := []byte{0x08}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("startup probe targets = % X; want % X", targets, want)
	}
}

func TestStartupProbeTargetsForSelection_PrefersObservedTargetsWhenAvailable(t *testing.T) {
	t.Parallel()

	targets := startupProbeTargetsForSelection(protocol.SourceAddressSelection{
		Source:    0x7F,
		Companion: 0x84,
		Metrics: protocol.SourceAddressSelectionMetrics{
			ObservedProbableTargets: []byte{0x08, 0x15},
		},
	})
	want := []byte{0x08, 0x15}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("startup probe targets = % X; want % X", targets, want)
	}
}

func TestEbusdScanTargetCandidates(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		cfg  engine.TransportConfig
		want bool
	}{
		{
			name: "configured TCP endpoint only",
			cfg: engine.TransportConfig{Protocol: engine.TransportEbusdTCP, Network: "tcp", Address: "synthetic-bridge",
				DialTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second},
			want: true,
		},
		{
			name: "local endpoint preserves config",
			cfg:  engine.TransportConfig{Protocol: engine.TransportEbusdTCP, Network: "TCP", Address: "synthetic-local", DialTimeout: 750 * time.Millisecond},
			want: true,
		},
		{
			name: "other transport",
			cfg:  engine.TransportConfig{Protocol: engine.TransportENS, Network: "tcp", Address: "synthetic-adapter", DialTimeout: 500 * time.Millisecond},
		},
		{
			name: "non-TCP network",
			cfg:  engine.TransportConfig{Protocol: engine.TransportEbusdTCP, Network: "udp", Address: "synthetic-bridge"},
		},
		{
			name: "missing address",
			cfg:  engine.TransportConfig{Protocol: engine.TransportEbusdTCP, Network: "tcp"},
		},
	} {
		var want []engine.TransportConfig
		if test.want {
			want = []engine.TransportConfig{test.cfg}
		}
		if got := ebusdScanTargetCandidates(test.cfg); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: target candidates = %+v, want %+v", test.name, got, want)
		}
	}
}

func TestShouldRetryDiscoveryWithFullRange(t *testing.T) {
	tests := []struct {
		name              string
		devices           []registry.DeviceInfo
		usedRestricted    bool
		retryingFullRange bool
		coherent          map[byte]bool
		canceledCtx       bool
		want              bool
		wantProbeCalls    bool
	}{
		{
			name: "non restricted pass never retries",
			devices: []registry.DeviceInfo{{
				Address:      0x08,
				Manufacturer: "Vaillant",
				DeviceID:     "BAI00",
			}},
			coherent:       map[byte]bool{0x08: false},
			want:           false,
			wantProbeCalls: false,
		},
		{
			name: "bounded full range retry does not recurse",
			devices: []registry.DeviceInfo{{
				Address:      0x08,
				Manufacturer: "Vaillant",
				DeviceID:     "BAI00",
			}},
			usedRestricted:    true,
			retryingFullRange: true,
			coherent:          map[byte]bool{0x08: false},
			want:              false,
			wantProbeCalls:    false,
		},
		{
			name: "non vaillant inventory does not broaden",
			devices: []registry.DeviceInfo{{
				Address:      0x01,
				Manufacturer: "Other",
				DeviceID:     "GENERIC",
			}},
			usedRestricted: true,
			coherent:       map[byte]bool{0x01: false},
			want:           false,
			wantProbeCalls: false,
		},
		{
			name: "mixed inventory broadens when vaillant root is not ready",
			devices: []registry.DeviceInfo{
				{Address: 0x01, Manufacturer: "Other", DeviceID: "GENERIC"},
				{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00"},
			},
			usedRestricted: true,
			coherent:       map[byte]bool{0x01: false, 0x08: false},
			want:           true,
			wantProbeCalls: true,
		},
		{
			name: "mixed inventory stops broadening once root is ready",
			devices: []registry.DeviceInfo{
				{Address: 0x01, Manufacturer: "Other", DeviceID: "GENERIC"},
				{Address: 0x26, Manufacturer: "Vaillant", DeviceID: "VR_71"},
			},
			usedRestricted: true,
			coherent:       map[byte]bool{0x01: false, 0x26: true},
			want:           false,
			wantProbeCalls: true,
		},
		{
			name: "canceled context never broadens or probes",
			devices: []registry.DeviceInfo{{
				Address:      0x08,
				Manufacturer: "Vaillant",
				DeviceID:     "BAI00",
			}},
			usedRestricted: true,
			coherent:       map[byte]bool{0x08: false},
			canceledCtx:    true,
			want:           false,
			wantProbeCalls: false,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			reg := registry.NewDeviceRegistry(nil)
			for _, device := range test.devices {
				reg.Register(device)
			}

			var (
				probeCalls       int
				sawCanceledProbe bool
			)
			confirm := func(ctx context.Context, target byte) bool {
				probeCalls++
				if err := ctx.Err(); err != nil {
					sawCanceledProbe = true
					return false
				}
				return test.coherent[target]
			}

			ctx := context.Background()
			if test.canceledCtx {
				canceledCtx, cancel := context.WithCancel(context.Background())
				cancel()
				ctx = canceledCtx
			}

			cfg := owner.Config{TransportConfig: engine.TransportConfig{Protocol: engine.TransportEbusdTCP}}
			got := shouldRetryDiscoveryWithFullRange(ctx, cfg, reg, confirm, test.usedRestricted, test.retryingFullRange)
			if got != test.want {
				t.Fatalf("shouldRetryDiscoveryWithFullRange(...) = %v; want %v", got, test.want)
			}
			if sawCanceledProbe {
				t.Fatal("shouldRetryDiscoveryWithFullRange probed with a canceled context")
			}
			if test.wantProbeCalls && probeCalls == 0 {
				t.Fatal("shouldRetryDiscoveryWithFullRange did not exercise real readiness probing")
			}
			if !test.wantProbeCalls && probeCalls != 0 {
				t.Fatalf("probe calls = %d; want 0", probeCalls)
			}
		})
	}
}

func TestSourceAdmissionInventoryHasNoRegulatorIdentity(t *testing.T) {
	boiler := registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: scanInventorySerial(t, "Boiler", productids.ControllerNone)}
	module := registry.DeviceInfo{Address: 0xF6, Manufacturer: "Vaillant", DeviceID: "NET00", SerialNumber: scanInventorySerial(t, "Gateway", productids.ControllerNone)}
	regulator := registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTL00", SerialNumber: scanInventorySerial(t, "Regulator", productids.ControllerPresent)}
	unclassified := registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTL00"}
	foreign := registry.DeviceInfo{Address: 0x08, Manufacturer: "Other", DeviceID: "HS000"}
	for _, tc := range []struct {
		name    string
		devices []registry.DeviceInfo
		want    bool
	}{
		{name: "empty registry"},
		{name: "no Vaillant identity", devices: []registry.DeviceInfo{foreign}},
		{name: "heat source", devices: []registry.DeviceInfo{boiler}, want: true},
		{name: "heat source and internet module", devices: []registry.DeviceInfo{boiler, module}, want: true},
		{name: "heat source and regulator identity", devices: []registry.DeviceInfo{boiler, regulator}},
		{name: "heat source and unclassified identity", devices: []registry.DeviceInfo{boiler, unclassified}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := registry.NewDeviceRegistry(nil)
			for _, device := range tc.devices {
				reg.Register(device)
			}
			if got := startupScanInventoryHasNoRegulatorIdentity(reg); got != tc.want {
				t.Fatalf("startupScanInventoryHasNoRegulatorIdentity() = %v; want %v", got, tc.want)
			}
		})
	}
}

type startupScanStubBus struct {
	errors []error
	calls  int
}

func (s *startupScanStubBus) Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	i := s.calls
	s.calls++
	if i < len(s.errors) {
		return nil, s.errors[i]
	}
	return nil, nil
}

var _ registry.ScanBus = (*startupScanStubBus)(nil)

func TestStatsBus_AttemptsBoundedToCap(t *testing.T) {
	errs := make([]error, scanAttemptLogCap+20)
	for i := range errs {
		errs[i] = ebuserrors.ErrTimeout
	}
	sb := &statsBus{
		bus:    &startupScanStubBus{errors: errs},
		source: 0x7F,
	}

	var frames []protocol.Frame
	for i := 0; i < scanAttemptLogCap+20; i++ {
		frames = append(frames, protocol.Frame{Source: 0x7F, Target: byte(0x10 + i)})
	}
	for _, f := range frames {
		_, _ = sb.Send(context.Background(), f)
	}

	if len(sb.attempts) != scanAttemptLogCap {
		t.Fatalf("attempts = %d, want %d (bounded by cap)", len(sb.attempts), scanAttemptLogCap)
	}
	if sb.total != scanAttemptLogCap+20 {
		t.Fatalf("total = %d, want %d", sb.total, scanAttemptLogCap+20)
	}
	if sb.stats.timeouts != scanAttemptLogCap+20 {
		t.Fatalf("timeouts = %d, want %d", sb.stats.timeouts, scanAttemptLogCap+20)
	}
}

func TestStatsBus_AttemptRecordsSourceTargetClass(t *testing.T) {
	sb := &statsBus{
		bus: &startupScanStubBus{errors: []error{
			nil,
			ebuserrors.ErrTimeout,
			ebuserrors.ErrBusCollision,
			ebuserrors.ErrNACK,
			ebuserrors.ErrCRCMismatch,
			errors.New("unknown protocol error"),
		}},
		source: 0x7F,
	}
	targets := []byte{0x08, 0x10, 0x15, 0x26, 0x04, 0x03}
	for _, tgt := range targets {
		_, _ = sb.Send(context.Background(), protocol.Frame{Source: 0x7F, Target: tgt})
	}

	if len(sb.attempts) != 6 {
		t.Fatalf("attempts = %d, want 6", len(sb.attempts))
	}
	wantClasses := []string{"ok", "timeout", "collision", "nack", "crc", "other"}
	for i, a := range sb.attempts {
		if a.source != 0x7F {
			t.Errorf("attempt %d source = 0x%02X, want 0x7F", i, a.source)
		}
		if a.target != targets[i] {
			t.Errorf("attempt %d target = 0x%02X, want 0x%02X", i, a.target, targets[i])
		}
		if a.resClass != wantClasses[i] {
			t.Errorf("attempt %d resClass = %q, want %q", i, a.resClass, wantClasses[i])
		}
	}
	if sb.attempts[0].errStr != "" {
		t.Errorf("ok attempt errStr = %q, want empty", sb.attempts[0].errStr)
	}
	for i := 1; i < 6; i++ {
		if sb.attempts[i].errStr == "" {
			t.Errorf("non-ok attempt %d has empty errStr", i)
		}
	}
}

func TestTruncateErr(t *testing.T) {
	if truncateErr(nil) != "" {
		t.Fatal("truncateErr(nil) must be empty")
	}
	short := errors.New("short")
	if truncateErr(short) != "short" {
		t.Fatal("short error unchanged")
	}
	longMsg := make([]byte, maxErrStrLen*2)
	for i := range longMsg {
		longMsg[i] = 'x'
	}
	long := errors.New(string(longMsg))
	got := truncateErr(long)
	if len(got) != maxErrStrLen+3 {
		t.Fatalf("truncated len = %d, want %d", len(got), maxErrStrLen+3)
	}
	if got[len(got)-3:] != "..." {
		t.Fatalf("truncated suffix = %q, want '...'", got[len(got)-3:])
	}
}

type fakeClassifier struct {
	val string
}

func (f *fakeClassifier) LastTxnClass() string { return f.val }

func TestScanAttemptLog_IncludesTxnClass(t *testing.T) {
	fc := &fakeClassifier{val: "echo_only_timeout"}
	sb := &statsBus{
		bus:        &startupScanStubBus{errors: []error{ebuserrors.ErrTimeout, nil}},
		source:     0x7F,
		classifier: fc,
	}
	_, _ = sb.Send(context.Background(), protocol.Frame{Source: 0x7F, Target: 0x08, Primary: 0x07, Secondary: 0x04})
	fc.val = "success_like"
	_, _ = sb.Send(context.Background(), protocol.Frame{Source: 0x7F, Target: 0x10, Primary: 0x07, Secondary: 0x04})

	if len(sb.attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(sb.attempts))
	}
	if sb.attempts[0].txnClass != "echo_only_timeout" {
		t.Errorf("attempts[0].txnClass = %q, want %q", sb.attempts[0].txnClass, "echo_only_timeout")
	}
	if sb.attempts[1].txnClass != "success_like" {
		t.Errorf("attempts[1].txnClass = %q, want %q", sb.attempts[1].txnClass, "success_like")
	}
	if sb.attempts[0].probeKind != "scan_07_04" {
		t.Errorf("attempts[0].probeKind = %q, want %q", sb.attempts[0].probeKind, "scan_07_04")
	}
}

func TestScanAttemptLog_BoundedWithTxnClass(t *testing.T) {
	fc := &fakeClassifier{val: "echo_only_timeout"}
	errs := make([]error, scanAttemptLogCap+10)
	for i := range errs {
		errs[i] = ebuserrors.ErrTimeout
	}
	sb := &statsBus{
		bus:        &startupScanStubBus{errors: errs},
		source:     0x7F,
		classifier: fc,
	}
	for i := 0; i < scanAttemptLogCap+10; i++ {
		_, _ = sb.Send(context.Background(),
			protocol.Frame{Source: 0x7F, Target: byte(0x10 + i), Primary: 0x07, Secondary: 0x04})
	}
	if len(sb.attempts) != scanAttemptLogCap {
		t.Fatalf("attempts = %d, want %d", len(sb.attempts), scanAttemptLogCap)
	}
	for i, a := range sb.attempts {
		if a.txnClass != "echo_only_timeout" {
			t.Errorf("attempts[%d].txnClass = %q, want %q", i, a.txnClass, "echo_only_timeout")
		}
	}
}

func TestScanAttemptLog_NoClassifier_EmptyTxnClass(t *testing.T) {
	sb := &statsBus{
		bus:    &startupScanStubBus{errors: []error{ebuserrors.ErrTimeout}},
		source: 0x7F,
	}
	_, _ = sb.Send(context.Background(), protocol.Frame{Source: 0x7F, Target: 0x08, Primary: 0x07, Secondary: 0x04})
	if len(sb.attempts) != 1 {
		t.Fatalf("attempts = %d, want 1", len(sb.attempts))
	}
	if sb.attempts[0].txnClass != "" {
		t.Errorf("attempts[0].txnClass = %q, want empty (nil classifier)", sb.attempts[0].txnClass)
	}
}

func TestScanProbeKind_Classification(t *testing.T) {
	tests := []struct {
		name  string
		frame protocol.Frame
		want  string
	}{
		{"07 04 identification", protocol.Frame{Primary: 0x07, Secondary: 0x04}, "scan_07_04"},
		{"B5 09 identity", protocol.Frame{Primary: 0xB5, Secondary: 0x09}, "b509_identity"},
		{"B5 24 register", protocol.Frame{Primary: 0xB5, Secondary: 0x24}, "b524_register"},
		{"unknown", protocol.Frame{Primary: 0x03, Secondary: 0x00}, "other"},
	}
	for _, tc := range tests {
		if got := scanProbeKind(tc.frame); got != tc.want {
			t.Errorf("%s: scanProbeKind = %q, want %q", tc.name, got, tc.want)
		}
	}
}

type shapeCaptureBus struct {
	frames []protocol.Frame
}

func (b *shapeCaptureBus) Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	b.frames = append(b.frames, frame)
	return nil, ebuserrors.ErrTimeout
}

func TestClassifyScanErr(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{nil, "ok"},
		{ebuserrors.ErrTimeout, "timeout"},
		{context.DeadlineExceeded, "timeout"},
		{ebuserrors.ErrBusCollision, "collision"},
		{ebuserrors.ErrNACK, "nack"},
		{ebuserrors.ErrCRCMismatch, "crc"},
		{errors.New("unrelated"), "other"},
	}
	for _, tc := range tests {
		if got := classifyScanErr(tc.err); got != tc.want {
			t.Errorf("classifyScanErr(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}

}

func TestStatsBus_NonOkPrioritizedOverOk(t *testing.T) {
	errs := make([]error, scanAttemptLogCap+5)
	for i := scanAttemptLogCap; i < len(errs); i++ {
		errs[i] = ebuserrors.ErrTimeout
	}
	sb := &statsBus{
		bus:    &startupScanStubBus{errors: errs},
		source: 0x7F,
	}
	for i := 0; i < len(errs); i++ {
		_, _ = sb.Send(context.Background(), protocol.Frame{Source: 0x7F, Target: byte(0x10 + i)})
	}

	if len(sb.attempts) != scanAttemptLogCap {
		t.Fatalf("attempts = %d, want %d", len(sb.attempts), scanAttemptLogCap)
	}

	okCount := 0
	timeoutCount := 0
	for _, a := range sb.attempts {
		switch a.resClass {
		case "ok":
			okCount++
		case "timeout":
			timeoutCount++
		}
	}
	if timeoutCount != 5 {
		t.Fatalf("timeout attempts retained = %d, want 5 (non-ok must displace ok entries)", timeoutCount)
	}
	if okCount != scanAttemptLogCap-5 {
		t.Fatalf("ok attempts retained = %d, want %d (older oks evicted for non-oks)", okCount, scanAttemptLogCap-5)
	}
}

func TestStatsBus_AllNonOk_NoFurtherEvictions(t *testing.T) {
	errs := make([]error, scanAttemptLogCap+10)
	for i := range errs {
		errs[i] = ebuserrors.ErrTimeout
	}
	sb := &statsBus{
		bus:    &startupScanStubBus{errors: errs},
		source: 0x7F,
	}
	for i := 0; i < len(errs); i++ {
		_, _ = sb.Send(context.Background(), protocol.Frame{Source: 0x7F, Target: byte(0x10 + i)})
	}

	if len(sb.attempts) != scanAttemptLogCap {
		t.Fatalf("attempts = %d, want %d", len(sb.attempts), scanAttemptLogCap)
	}
	for i, a := range sb.attempts {
		wantTarget := byte(0x10 + i)
		if a.target != wantTarget {
			t.Fatalf("attempt[%d].target = 0x%02X, want 0x%02X (first-N non-ok must be retained)", i, a.target, wantTarget)
		}
	}
}

type fakeSnapshotter struct {
	id          uint64
	writePrefix []byte
	readPrefix  []byte
	class       string

	stepID uint64

	calls int
}

func (f *fakeSnapshotter) LastTxnClass() string { return f.class }

func (f *fakeSnapshotter) ActiveTxnSnapshotForScan() (uint64, []byte, []byte, string) {
	f.calls++
	wp := make([]byte, len(f.writePrefix))
	copy(wp, f.writePrefix)
	rp := make([]byte, len(f.readPrefix))
	copy(rp, f.readPrefix)
	id := f.id
	if f.stepID > 0 {
		f.id += f.stepID
	}
	return id, wp, rp, f.class
}

func TestScanAttemptLog_TxnIDCorrelation(t *testing.T) {
	fs := &fakeSnapshotter{
		id:          42,
		writePrefix: []byte{0x07, 0x04},
		readPrefix:  []byte{0xFE, 0xAA},
		class:       "success_like",
	}
	sb := &statsBus{
		bus:        &startupScanStubBus{errors: []error{nil}},
		source:     0x7F,
		classifier: fs,
	}
	_, _ = sb.Send(context.Background(), protocol.Frame{Source: 0x7F, Target: 0x08, Primary: 0x07, Secondary: 0x04})

	if len(sb.attempts) != 1 {
		t.Fatalf("attempts len=%d, want 1", len(sb.attempts))
	}
	a := sb.attempts[0]
	if a.txnIDBefore != 42 {
		t.Errorf("txnIDBefore=%d, want 42", a.txnIDBefore)
	}
	if a.txnIDAfter != 42 {
		t.Errorf("txnIDAfter=%d, want 42", a.txnIDAfter)
	}
	if a.writePrefix != "0704" {
		t.Errorf("writePrefix=%q, want %q", a.writePrefix, "0704")
	}
	if a.readPrefix != "FEAA" {
		t.Errorf("readPrefix=%q, want %q", a.readPrefix, "FEAA")
	}
	if a.txnClass != "success_like" {
		t.Errorf("txnClass=%q, want success_like", a.txnClass)
	}
	if a.resultErrMsg != "" {
		t.Errorf("resultErrMsg=%q, want empty (ok attempt)", a.resultErrMsg)
	}
}

func TestScanAttemptLog_TxnIDAdvancesAcrossAttempts(t *testing.T) {
	fs := &fakeSnapshotter{
		id:          100,
		stepID:      1,
		writePrefix: []byte{0x07, 0x04},
		readPrefix:  []byte{0xAA},
		class:       "echo_only_timeout",
	}
	sb := &statsBus{
		bus: &startupScanStubBus{errors: []error{
			ebuserrors.ErrTimeout,
			ebuserrors.ErrTimeout,
			ebuserrors.ErrTimeout,
		}},
		source:     0x7F,
		classifier: fs,
	}
	targets := []byte{0x08, 0x10, 0x15}
	for _, tgt := range targets {
		_, _ = sb.Send(context.Background(), protocol.Frame{Source: 0x7F, Target: tgt, Primary: 0x07, Secondary: 0x04})
	}

	if len(sb.attempts) != 3 {
		t.Fatalf("attempts len=%d, want 3", len(sb.attempts))
	}
	want := [][2]uint64{{100, 101}, {102, 103}, {104, 105}}
	for i, a := range sb.attempts {
		if a.txnIDBefore != want[i][0] || a.txnIDAfter != want[i][1] {
			t.Errorf("attempts[%d]: txnIDs=(%d,%d), want (%d,%d)",
				i, a.txnIDBefore, a.txnIDAfter, want[i][0], want[i][1])
		}
	}
	for i, a := range sb.attempts {
		if a.resultErrMsg == "" {
			t.Errorf("attempts[%d].resultErrMsg empty; want non-empty (ErrTimeout)", i)
		}
	}
}

func TestScanAttemptLog_LegacyClassifierOnly(t *testing.T) {
	fc := &fakeClassifier{val: "schema_error"}
	sb := &statsBus{
		bus:        &startupScanStubBus{errors: []error{ebuserrors.ErrTimeout}},
		source:     0x7F,
		classifier: fc,
	}
	_, _ = sb.Send(context.Background(), protocol.Frame{Source: 0x7F, Target: 0x08, Primary: 0x07, Secondary: 0x04})

	if len(sb.attempts) != 1 {
		t.Fatalf("attempts len=%d, want 1", len(sb.attempts))
	}
	a := sb.attempts[0]
	if a.txnClass != "schema_error" {
		t.Errorf("txnClass=%q, want schema_error", a.txnClass)
	}
	if a.txnIDBefore != 0 || a.txnIDAfter != 0 {
		t.Errorf("txnIDs=(%d,%d), want (0,0) for legacy classifier", a.txnIDBefore, a.txnIDAfter)
	}
	if a.writePrefix != "" || a.readPrefix != "" {
		t.Errorf("prefixes=(%q,%q), want empty for legacy classifier", a.writePrefix, a.readPrefix)
	}
	if a.resultErrMsg == "" {
		t.Errorf("resultErrMsg empty, want ErrTimeout message")
	}
}

func TestHexN(t *testing.T) {
	tests := []struct {
		in   []byte
		n    int
		want string
	}{
		{nil, 8, ""},
		{[]byte{}, 8, ""},
		{[]byte{0x07, 0x04}, 8, "0704"},
		{[]byte{0x07, 0x04, 0xB5, 0x24, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06}, 8, "0704B524" + "01020304"},
		{[]byte{0xAA}, 0, ""},
		{[]byte{0xFF}, 1, "FF"},
	}
	for i, tc := range tests {
		got := hexN(tc.in, tc.n)
		if got != tc.want {
			t.Errorf("hexN(%v,%d) = %q, want %q (case %d)", tc.in, tc.n, got, tc.want, i)
		}
		if len(got) > tc.n*2 {
			t.Errorf("hexN overran cap: len=%d, cap=%d (case %d)", len(got), tc.n*2, i)
		}
	}
}

func TestStartupScanSourceMode(t *testing.T) {
	tests := []struct {
		original byte
		auto     bool
		resolved byte
		want     string
	}{
		{0, true, proxyObserveFirstStartupSource, "auto-proxy"},
		{0x7F, true, 0x7F, "auto"},
		{0x7F, false, 0x7F, "configured"},
		{0, false, 0, "default"},
	}
	for _, test := range tests {
		if got := startupScanSourceMode(test.original, test.auto, test.resolved); got != test.want {
			t.Errorf("startupScanSourceMode(%x, %t, %x) = %q, want %q", test.original, test.auto, test.resolved, got, test.want)
		}
	}
}

type scanBusFunc func(context.Context, protocol.Frame) (*protocol.Frame, error)

func (f scanBusFunc) Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	return f(ctx, frame)
}

func TestTimeoutBusPreservesRequestAndShorterDeadline(t *testing.T) {
	frame := protocol.Frame{Source: 0x31, Target: 0x26, Primary: 7, Secondary: 4, Data: []byte{1}}
	reply := &protocol.Frame{Source: 0x26}
	wantErr := errors.New("synthetic transport result")
	parent, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, test := range []struct {
		name    string
		input   context.Context
		timeout time.Duration
	}{
		{"nil context acquires timeout", nil, time.Second},
		{"disabled timeout preserves parent", parent, 0},
		{"parent deadline already shorter", parent, time.Hour},
		{"child deadline shortens parent", parent, time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			bus := &timeoutBus{timeout: test.timeout, bus: scanBusFunc(func(ctx context.Context, got protocol.Frame) (*protocol.Frame, error) {
				if !reflect.DeepEqual(got, frame) {
					t.Errorf("request = %+v, want %+v", got, frame)
				}
				if test.timeout != time.Second {
					if ctx != parent {
						t.Error("did not preserve the parent context")
					}
				} else if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) <= 0 || time.Until(deadline) > test.timeout {
					t.Errorf("unexpected deadline %v (present %t)", deadline, ok)
				}
				return reply, wantErr
			})}
			if got, err := bus.Send(test.input, frame); got != reply || !errors.Is(err, wantErr) {
				t.Fatalf("Send = %v, %v, want %v, %v", got, err, reply, wantErr)
			}
		})
	}
}

func TestStartupScanWithFullRangeGuard(t *testing.T) {
	ctx := context.Background()
	reg := registry.NewDeviceRegistry(nil)
	for _, diagnostic := range []bool{false, true} {
		for _, evidence := range []bool{false, true} {
			bus := &shapeCaptureBus{}
			devices, err := startupScanWithFullRangeGuard(ctx, bus, reg, 0x7F, nil, engine.TransportSourceSelectionCapable, diagnostic, evidence)
			if len(devices) != 0 || len(bus.frames) != 0 || !isBoundedTargetsRequiredError(err) ||
				err.Error() != "source selection: active probe requires explicit bounded targets" {
				t.Fatalf("diagnostic=%v evidence=%v: full range returned %v, %v and sent %v", diagnostic, evidence, devices, err, bus.frames)
			}
		}
	}

	targets := []byte{0x08, 0x15, 0x26}
	bus := &shapeCaptureBus{}
	scanCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := startupScanWithFullRangeGuard(scanCtx, bus, reg, 0x7F, targets, engine.TransportSourceSelectionCapable, false, false); err != nil {
		t.Fatal(err)
	}
	var sentTargets []byte
	for i, frame := range bus.frames {
		sentTargets = append(sentTargets, frame.Target)
		if frame.Source != 0x7F || frame.Primary != 0x07 || frame.Secondary != 0x04 ||
			len(frame.Data) != 0 || !slices.Contains(targets, frame.Target) {
			t.Errorf("directed scan request %d = %+v", i, frame)
		}
	}
	for _, target := range targets {
		if !slices.Contains(sentTargets, target) {
			t.Errorf("missing directed target %02X", target)
		}
	}

	broadCtx, stop := context.WithCancel(ctx)
	defer stop()
	var firstTarget byte
	broadBus := scanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		firstTarget = frame.Target
		stop()
		return nil, context.Canceled
	})
	_, err := startupScanWithFullRangeGuard(broadCtx, broadBus, reg, 0x7F, nil, engine.TransportSourceSelectionStaticFallback, false, false)
	if !errors.Is(err, context.Canceled) || firstTarget != 0x02 {
		t.Fatalf("static path did not start its default scan: target=%02X err=%v", firstTarget, err)
	}
}

func TestStartupScanConfirmationState(t *testing.T) {
	for _, test := range []struct {
		name                                     string
		total, imported                          int
		pending, recovered, satisfied, rootAware bool
		wantPending, wantRecovered               bool
	}{
		{name: "empty resets both", imported: 1, pending: true, recovered: true, rootAware: true},
		{name: "confirmed resets both", total: 1, imported: 1, pending: true, recovered: true, satisfied: true, rootAware: true},
		{name: "plain inventory retains previous retry", total: 1, recovered: true, wantRecovered: true},
		{name: "preload requires confirmation", total: 1, imported: 1, recovered: true, wantPending: true, wantRecovered: true},
		{name: "pending confirmation stays pending", total: 1, pending: true, wantPending: true},
		{name: "Vaillant inventory requires confirmation", total: 1, rootAware: true, wantPending: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pending, recovered := updateStartupScanConfirmationState(test.total, test.imported, test.pending, test.recovered, test.satisfied, test.rootAware)
			if pending != test.wantPending || recovered != test.wantRecovered {
				t.Fatalf("pending=%t recovered=%t, want %t %t", pending, recovered, test.wantPending, test.wantRecovered)
			}
		})
	}
	if startupScanMaxUnconfirmedPasses != 5 {
		t.Fatalf("startup scan safety net = %d, want 5 passes", startupScanMaxUnconfirmedPasses)
	}
}

func TestStartupScanConfirmationUsesRegistryCoherence(t *testing.T) {
	for _, test := range []struct {
		name             string
		manufacturer     string
		total            int
		active, coherent bool
		want, wantProbe  bool
	}{
		{name: "empty inventory", manufacturer: "Vaillant", active: true, coherent: true},
		{name: "other inventory and no active evidence", manufacturer: "Other", total: 1},
		{name: "other inventory and active evidence", manufacturer: "Other", total: 1, active: true, want: true},
		{name: "Vaillant active evidence alone", manufacturer: "Vaillant", total: 1, active: true, wantProbe: true},
		{name: "Vaillant coherent without active evidence", manufacturer: "vaillant", total: 1, coherent: true, want: true, wantProbe: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			reg := registry.NewDeviceRegistry(nil)
			reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: test.manufacturer})
			called := false
			confirm := func(_ context.Context, addr byte) bool {
				called = true
				if addr != 0x08 {
					t.Errorf("probed address %02X, want 08", addr)
				}
				return test.coherent
			}
			got := startupScanConfirmationSatisfied(context.Background(), owner.Config{}, reg, confirm, test.total, test.active)
			if got != test.want || called != test.wantProbe {
				t.Fatalf("confirmation=%t probed=%t, want %t %t", got, called, test.want, test.wantProbe)
			}
		})
	}
}

func TestCoherentVaillantRootProbeTimeoutScalesWithCandidates(t *testing.T) {
	reg := registry.NewDeviceRegistry(nil)
	for _, address := range []byte{0x04, 0x08, 0x15, 0x26} {
		reg.Register(registry.DeviceInfo{Address: address, Manufacturer: "Vaillant"})
	}
	var calls []byte
	cfg := owner.Config{SemanticRequestTimeout: 200 * time.Millisecond, ScanRequestTimeout: 50 * time.Millisecond}
	confirm := func(ctx context.Context, addr byte) bool {
		calls = append(calls, addr)
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left <= 120*time.Second || left > 125*time.Second {
			t.Errorf("four-device root timeout = %v, expected just under 125s", left)
		}
		return addr == 0x15
	}
	if !startupScanHasCoherentVaillantRoot(context.Background(), cfg, reg, confirm) || !slices.Equal(calls, []byte{0x15}) {
		t.Fatalf("expected preferred coherent registered target, probed % X", calls)
	}
}

func TestCoherentVaillantRootSkipsAdmittedCompanion(t *testing.T) {
	reg := registry.NewDeviceRegistry(nil)
	for _, address := range []byte{0x08, 0x15, 0x26} {
		reg.Register(registry.DeviceInfo{Address: address, Manufacturer: "Vaillant"})
	}
	cfg := owner.Config{ScanSource: 0x15, StartupCompanionTarget: 0x26}
	var calls []byte
	confirm := func(_ context.Context, addr byte) bool {
		calls = append(calls, addr)
		return addr == 0x15 || addr == 0x26
	}
	if startupScanHasCoherentVaillantRoot(context.Background(), cfg, reg, confirm) || !slices.Equal(calls, []byte{0x08}) {
		t.Fatalf("source or companion counted as root, probed % X", calls)
	}
	if shouldRetryDiscoveryWithFullRange(context.Background(), owner.Config{TransportConfig: engine.TransportConfig{Protocol: engine.TransportENS}}, reg,
		func(context.Context, byte) bool { t.Fatal("source-selection retry probed"); return false }, true, false) {
		t.Fatal("source-selection path broadened")
	}
}

func scanInventorySerial(t *testing.T, role string, capability productids.ControllerCapability) string {
	t.Helper()
	catalog, err := productids.LoadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range catalog.All {
		part := strings.TrimSpace(record.PartNumber)
		if strings.EqualFold(strings.TrimSpace(record.Role), role) && len(part) == 10 && isAllDigits(part) &&
			catalog.ControllerCapability(part) == capability {
			return "00-00-00-" + part + "-0000-000000-N0"
		}
	}
	t.Fatalf("no catalog part for role %q and capability %v", role, capability)
	return ""
}

func TestStartupScanStatsAndDiagnosticsLines(t *testing.T) {
	var lines bytes.Buffer
	oldWriter, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&lines)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	bus := &statsBus{source: 0x7F, bus: &startupScanStubBus{errors: []error{
		nil, context.DeadlineExceeded, ebuserrors.ErrBusCollision, ebuserrors.ErrNACK, ebuserrors.ErrCRCMismatch, errors.New("other"),
	}}}
	before := semanticBusCollisionsTotal().Value()
	for i := 0; i < 6; i++ {
		_, _ = bus.Send(context.Background(), protocol.Frame{Target: byte(0x20 + i), Primary: 0x07, Secondary: 0x04})
		bus.attempts[i].duration = time.Millisecond
	}
	bus.logStats()
	bus.logPassDiagnostics("auto", 6, 2*time.Second)
	var nilBus *statsBus
	nilBus.logPassDiagnostics("auto", 6, time.Second)
	log.SetOutput(oldWriter)
	got := strings.Split(strings.TrimSpace(lines.String()), "\n")
	if len(got) != 9 {
		t.Fatalf("expected collision, stats, pass and six attempts, got %q", got)
	}
	want := []string{
		fmt.Sprintf("semantic_bus_collision total=%d", before+1),
		"startup scan stats: ok=1 timeouts=1 collisions=1 nacks=1 crc=1 other=1",
		"startup scan pass: source=0x7F sourceMode=auto targets=6 passTimeout=2s attempts=6",
		"startup scan attempt 1/6: src=0x7F tgt=0x20 probe=scan_07_04 result=ok dur=1ms txnClass= txnIDs=0->0 wp= rp=",
		"startup scan attempt 2/6: src=0x7F tgt=0x21 probe=scan_07_04 result=timeout dur=1ms txnClass= txnIDs=0->0 wp= rp= err=\"context deadline exceeded\"",
	}
	if !slices.Equal(got[:len(want)], want) {
		t.Fatalf("log lines = %q, want %q", got[:len(want)], want)
	}
}

func TestStartupScanAliasesCanonicalCompanions(t *testing.T) {
	reg := registry.NewDeviceRegistry(nil)
	boiler := reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SoftwareVersion: "1", HardwareVersion: "2"})
	regulator := reg.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTL00"})
	standalone := reg.Register(registry.DeviceInfo{Address: 0x26, Manufacturer: "Other", DeviceID: "GENERIC"})
	interfaceTarget := reg.Register(registry.DeviceInfo{Address: 0xF6, Manufacturer: "Other", DeviceID: "INT00"})
	broadcastTarget := reg.Register(registry.DeviceInfo{Address: 0x04, Manufacturer: "Other", DeviceID: "INT01"})
	devices := []registry.DeviceEntry{nil, boiler, regulator, standalone, interfaceTarget, broadcastTarget}
	aliasCanonicalCompanionsForDevices(nil, devices)
	aliasCanonicalCompanionsForDevices(reg, nil)
	for i := 0; i < 2; i++ {
		aliasCanonicalCompanionsForDevices(reg, devices)
		for _, test := range []struct {
			addresses []byte
			entry     registry.DeviceEntry
		}{
			{[]byte{0x03, 0x08}, boiler},
			{[]byte{0x10, 0x15}, regulator},
			{[]byte{0x26}, standalone},
			{[]byte{0xF1, 0xF6}, interfaceTarget},
			{[]byte{0x04, 0xFF}, broadcastTarget},
		} {
			for _, addr := range test.addresses {
				if got, ok := reg.Lookup(addr); !ok || got != test.entry {
					t.Fatalf("address %02X resolved to %v, want %v", addr, got, test.entry)
				}
			}
			if len(test.entry.Addresses()) != len(test.addresses) {
				t.Fatalf("unexpected address aliases for % X: % X", test.addresses, test.entry.Addresses())
			}
		}
	}
	if boiler.Manufacturer() != "Vaillant" || boiler.DeviceID() != "BAI00" || boiler.SoftwareVersion() != "1" || boiler.HardwareVersion() != "2" {
		t.Fatalf("alias changed identity: %+v", boiler)
	}
}

func TestInstancePlantsOptionalStaticSeedAtStart(t *testing.T) {
	tests := []struct {
		name    string
		options string
		want    startupScanOptions
	}{
		{name: "omitted", options: "{}"},
		{name: "disabled", options: `{"enable_static_seed_table":false,"diagnostic_full_range_retry":true}`, want: startupScanOptions{diagnosticFullRangeRetry: true}},
		{name: "enabled", options: `{"enable_static_seed_table":true,"diagnostic_full_range_retry":false}`, want: startupScanOptions{enableStaticSeedTable: true}},
	}
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Registry: registry.NewDeviceRegistry(nil), Lent: true}, nil
	})
	type plannedSeed struct {
		built   *instance
		session *indexedSession
	}
	var planned []plannedSeed
	for _, test := range tests {
		built, session := constructSubstrateFixture(t, factory, test.name, "{}", test.options)
		planned = append(planned, plannedSeed{built, session})
	}
	for i, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			built := planned[i].built
			startSteppedPassFixture(t, built, planned[i].session)
			if got := built.startupScan; got != test.want {
				t.Fatalf("startup options = %+v, want %+v", got, test.want)
			}
			reg, err := factory.Registry(built.key)
			if err != nil {
				t.Fatal(err)
			}
			assertStartupStaticSeed(t, reg, test.want.enableStaticSeedTable)
		})
	}
	if _, err := decodeOwnerConfig(nil, []byte(`{"startup_scan_unknown":true}`)); err == nil {
		t.Fatal("unknown startup option accepted")
	}
}

func assertStartupStaticSeed(t *testing.T, reg *registry.DeviceRegistry, enable bool) {
	t.Helper()
	var gotAddresses []byte
	reg.IterateSnapshots(func(entry registry.DeviceEntrySnapshot) bool {
		gotAddresses = append(gotAddresses, entry.Addresses...)
		return true
	})
	var wantAddresses []byte
	for _, seed := range productids.LoadSeedTable(enable) {
		for _, face := range seed.Addresses {
			wantAddresses = append(wantAddresses, face.Addr)
			entry, found := reg.LookupEntrySnapshot(face.Addr)
			if !found || entry.Manufacturer != seed.Manufacturer || entry.DeviceID != seed.DeviceID ||
				entry.SerialNumber != "" || entry.SoftwareVersion != "" || entry.HardwareVersion != "" {
				t.Fatalf("seeded address %02X has unexpected identity %v (found %t)", face.Addr, entry, found)
			}
			role := registry.SlotRoleSlave
			if face.Role == "initiator" {
				role = registry.SlotRoleMaster
			}
			slot, ok := reg.LookupSlotSnapshot(face.Addr)
			if !ok || slot.Addr != face.Addr || !slot.DeviceAttached || slot.Role != role ||
				slot.DiscoverySource != registry.DiscoverySourceStaticSeed || slot.VerificationState != registry.VerificationStateCandidate {
				t.Fatalf("seeded address %02X has unexpected slot %+v (found %t)", face.Addr, slot, ok)
			}
		}
	}
	slices.Sort(gotAddresses)
	slices.Sort(wantAddresses)
	if !slices.Equal(gotAddresses, wantAddresses) {
		t.Fatalf("seed addresses = % X, want % X", gotAddresses, wantAddresses)
	}
}
