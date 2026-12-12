package native

import (
	"context"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestRetainedPointMembersUseCatalogAdmission(t *testing.T) {
	for _, tc := range []struct {
		class                 nativepoints.DeviceClass
		family                string
		point, channel, value string
		raw                   []byte
	}{
		{nativepoints.DeviceClassBoiler, "", "flow_temperature", "", "37.5", []byte{0x58, 0x02}},
		{nativepoints.DeviceClassController, "controller-720", "zone_room_temperature", "2", "20.5", []byte{0, 0, 0xa4, 0x41}},
	} {
		t.Run(string(tc.class), func(t *testing.T) {
			var got RetainedPointMember
			for _, member := range RetainedPointMembers(tc.class, tc.family, "ebusreg") {
				if member.Spec.Local == "water_pressure" || member.Spec.Local == "zone_operating_mode" || member.Spec.Local == "device_class_address" {
					t.Fatalf("withheld point registered: %+v", member.Spec)
				}
				if string(member.Spec.Local) == tc.point && member.Spec.Channel == tc.channel {
					got = member
				}
			}
			if got.Spec.Units != "unit.celsius" || got.Spec.Mode != "retained" || got.Spec.Scope != "ebusreg" {
				t.Fatalf("member spec = %+v", got.Spec)
			}
			received := time.Unix(100, 0)
			now := received
			entry := got.Read.Retain(tc.raw, received)
			read := got.Reader(func(selector RegisterSelector) (RetainedRegister, time.Duration) {
				if selector != got.Read.Selector {
					t.Fatalf("unexpected selector %+v", selector)
				}
				return entry, time.Second
			}, func() time.Time { return now })
			observe := func() semreg.Freshness {
				t.Helper()
				sample, err := read(context.Background())
				if err != nil || sample.Absent || sample.ReceivedAt == nil || sample.ReceivedAt.UnixNanoseconds != "100000000000" || sample.Age == nil {
					t.Fatalf("observation = %+v, %v", sample, err)
				}
				if sample.Freshness == semreg.FreshnessFresh {
					if string(sample.Encoded) != tc.value || *sample.Age != "0" {
						t.Fatalf("fresh value = %q, age = %s", sample.Encoded, *sample.Age)
					}
				} else if sample.Encoded != nil || (now != received && *sample.Age != "1000000000") {
					t.Fatalf("noncurrent value = %q, age = %s", sample.Encoded, *sample.Age)
				}
				return sample.Freshness
			}
			if got := observe(); got != semreg.FreshnessFresh {
				t.Fatal(got)
			}
			now = received.Add(time.Second)
			if got := observe(); got != semreg.FreshnessStale {
				t.Fatal(got)
			}
			now = received
			entry = got.Read.Retain([]byte{0xff}, received)
			if got := observe(); got != semreg.FreshnessStale {
				t.Fatal(got)
			}
			entry = RetainedRegister{}
			sample, err := read(context.Background())
			if err != nil || !sample.Absent || sample.Age != nil || sample.ReceivedAt != nil {
				t.Fatalf("absent observation = %+v, %v", sample, err)
			}
		})
	}
	if got := RetainedPointMembers(nativepoints.DeviceClassController, "unknown", "ebusreg"); len(got) != 0 {
		t.Fatalf("unknown family has %d metric members", len(got))
	}
}

func TestRetainedPointIdentityIncludesScopeAndFullSelector(t *testing.T) {
	base := RetainedPointMember{Read: RegisterRead{Selector: RegisterSelector{0xb5, 0x24, 2, 3, 1, 15}}}
	source := RetainedPointSource{Resource: "device-a", Authority: "authority-a", Class: nativepoints.DeviceClassBoiler, Family: "family-a"}
	id := base.NodeID(source)
	if id != base.NodeID(source) {
		t.Fatal("point identity was unstable")
	}
	for name, vary := range map[string]func(*RetainedPointSource){
		"resource":  func(source *RetainedPointSource) { source.Resource = "device-b" },
		"authority": func(source *RetainedPointSource) { source.Authority = "authority-b" },
		"class":     func(source *RetainedPointSource) { source.Class = nativepoints.DeviceClassController },
		"family":    func(source *RetainedPointSource) { source.Family = "family-b" },
	} {
		t.Run(name, func(t *testing.T) {
			other := source
			vary(&other)
			if base.NodeID(other) == id {
				t.Fatal("different source reused the point identity")
			}
		})
	}
	left, right := source, source
	left.Resource, left.Authority = "a/b", "c"
	right.Resource, right.Authority = "a", "b/c"
	if base.NodeID(left) == base.NodeID(right) {
		t.Fatal("ambiguous field boundary reused the point identity")
	}
	for name, vary := range map[string]func(*RegisterSelector){
		"primary":            func(key *RegisterSelector) { key.Primary++ },
		"secondary":          func(key *RegisterSelector) { key.Secondary++ },
		"opcode":             func(key *RegisterSelector) { key.Opcode++ },
		"group":              func(key *RegisterSelector) { key.Group++ },
		"instance":           func(key *RegisterSelector) { key.Instance++ },
		"register low byte":  func(key *RegisterSelector) { key.Register++ },
		"register high byte": func(key *RegisterSelector) { key.Register += 0x100 },
	} {
		t.Run(name, func(t *testing.T) {
			other := base
			vary(&other.Read.Selector)
			if other.NodeID(source) == id {
				t.Fatal("different selector reused the point identity")
			}
			received := time.Unix(100, 0)
			entry := RetainedRegister{Selector: other.Read.Selector, ReceivedAt: received}
			read := base.Reader(func(RegisterSelector) (RetainedRegister, time.Duration) {
				return entry, time.Second
			}, func() time.Time { return received })
			sample, err := read(context.Background())
			if err != nil || !sample.Absent {
				t.Fatalf("read a different selector: %+v, %v", sample, err)
			}
		})
	}
}
