package driver

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
)

func TestEbusFactoryRegistersIndexed(t *testing.T) {
	var opened int
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		opened++
		return owner.Substrate{}, nil
	})
	tree := make(map[semdriver.MemberKey]semdriver.NativeReader)
	var keys []semdriver.MemberKey
	var addresses []string
	rootFields := map[string]semdriver.ViewType{
		"zones":                         {Name: "ebusreg_zone", Record: true, List: true, Nullable: true},
		"dhw":                           {Name: "ebusreg_dhw_status", Record: true, Nullable: true},
		"circuits":                      {Name: "ebusreg_circuit_status", Record: true, List: true, Nullable: true},
		"radio_devices":                 {Name: "ebusreg_radio_device", Record: true, List: true, Nullable: true},
		"fm5_semantic_mode":             {Name: "String"},
		"fm5_interpretation":            {Name: "ebusreg_fm5_interpretation", Record: true},
		"solar":                         {Name: "ebusreg_solar_status", Record: true, Nullable: true},
		"cylinders":                     {Name: "ebusreg_cylinder_status", Record: true, List: true, Nullable: true},
		"energy_totals":                 {Name: "ebusreg_energy_totals", Record: true, Nullable: true},
		"boiler_status":                 {Name: "ebusreg_boiler_status", Record: true, Nullable: true},
		"system":                        {Name: "ebusreg_system_status", Record: true, Nullable: true},
		"schedules":                     {Name: "ebusreg_schedule_status", Record: true, Nullable: true},
		"adapter_hardware_info":         {Name: "ebusreg_adapter_hardware_info", Record: true, Nullable: true},
		"vaillant_regulator_capability": {Name: "String"},
		"legacy_controller":             {Name: "ebusreg_legacy_controller", Record: true, Nullable: true},
		"bus_summary":                   {Name: "ebusreg_bus_summary", Record: true, Nullable: true},
		"bus_messages":                  {Name: "ebusreg_bus_messages_list", Record: true, Nullable: true},
		"bus_periodicity":               {Name: "ebusreg_bus_periodicity_list", Record: true, Nullable: true},
		"bus_identification_evidence":   {Name: "ebusreg_bus_identification_evidence", Record: true},
		"watch_summary":                 {Name: "ebusreg_watch_summary", Record: true},
		"bus_protocol_specimens":        {Name: "ebusreg_bus_protocol_specimen", Record: true, List: true},
		"devices":                       {Name: "ebusreg_device", Record: true, List: true},
		"device":                        {Name: "ebusreg_device", Record: true, Nullable: true},
	}
	for _, id := range []semdriver.InstanceKey{"bus-a", "bus-b"} {
		bound := &indexedRegistry{
			root:     semdriver.NodeRef{Bridge: "bridge", ID: semreg.ResourceID("installations/" + indexedSegment("site") + "/instances/" + indexedSegment("ebusreg") + "/" + indexedSegment(string(id)))},
			instance: id, members: tree,
		}
		inst := constructHeld(t, factory, planInstance(t, factory, string(id), 17, time.Second))
		if err := inst.Start(context.Background(), indexedSession{registry: bound}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { inst.Stop(context.Background()) })
		if bound.view.Root != "ebusreg_query" || len(bound.view.Records) == 0 {
			t.Fatalf("instance %s registered view %+v", id, bound.view)
		}
		root := bound.view.Records[0]
		if root.Name != bound.view.Root || len(root.Fields) != len(rootFields) {
			t.Fatalf("instance %s registered root %+v", id, root)
		}
		seen := map[string]bool{}
		for _, field := range root.Fields {
			key := semdriver.MemberKey{
				Namespace: "ebusreg", Instance: id, Node: semdriver.NodeID(bound.root.ID),
				Local: semdriver.MemberID("query." + field.Name),
			}
			shape, expected := rootFields[field.Name]
			if !expected || seen[field.Name] || field.Type != shape || field.Member != key || field.Unit != "" {
				t.Fatalf("instance %s registered root field %+v, want member %+v and shape %+v", id, field, key, shape)
			}
			seen[field.Name] = true
			if field.Name == "zones" {
				keys = append(keys, field.Member)
				addresses = append(addresses, indexedAddress(field.Member))
			}
		}
	}
	if len(keys) != 2 || addresses[0] == addresses[1] {
		t.Fatalf("scoped zone bindings = %+v, addresses = %v", keys, addresses)
	}
	if opened != len(keys) {
		t.Fatalf("opened %d configured transports, want %d", opened, len(keys))
	}
	for i, key := range keys {
		read := tree[key]
		if read == nil {
			t.Fatalf("missing reader %+v", key)
		}
		if _, err := read(context.Background()); err != nil {
			t.Fatal(err)
		}
		other := keys[1-i]
		for _, wrong := range []semdriver.MemberKey{
			{Namespace: "other", Instance: key.Instance, Node: key.Node, Local: key.Local},
			{Namespace: key.Namespace, Instance: other.Instance, Node: key.Node, Local: key.Local},
			{Namespace: key.Namespace, Instance: key.Instance, Node: other.Node, Local: key.Local},
			{Namespace: key.Namespace, Instance: key.Instance, Node: key.Node, Local: "query.other"},
		} {
			if tree[wrong] != nil {
				t.Fatalf("unexpected reader for %+v", wrong)
			}
		}
	}
	if want := 2 * len(indexedReadKeys(t)); len(tree) != want {
		t.Fatalf("registered %d readers, want %d", len(tree), want)
	}
	for _, spec := range indexedReadKeys(t) {
		for _, root := range keys {
			root.Local = spec
			if tree[root] == nil {
				t.Errorf("missing readable descriptor %+v", root)
			}
		}
	}
	t.Logf("%d readers across %d instances, distinct scoped addresses", len(tree), len(keys))
	t.Run("retained records", testIndexedRetainedRecords)
	t.Run("device methods", testIndexedDeviceMethods)
}

func TestEbusFactoryRejectsMissingNativeRegistry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session semdriver.Session
		want    string
	}{
		{name: "missing session", want: "ebus factory requires a session"},
		{name: "missing native registry", session: indexedSession{}, want: "ebus factory requires a native registry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := newSimulatedTransport()
			var opened int
			factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
				opened++
				return owner.Substrate{Transport: transport}, nil
			})
			inst := constructHeld(t, factory, planInstance(t, factory, "test-bus", 17, time.Second))
			t.Cleanup(func() { inst.Stop(context.Background()) })
			t.Cleanup(func() { _ = transport.Close() })
			err := inst.Start(context.Background(), tc.session)
			if err == nil || err.Error() != tc.want {
				t.Errorf("start error = %v, want %q", err, tc.want)
			}
			if inst.running() {
				t.Error("instance started without a native registry")
			}
			if opened != 0 {
				t.Fatalf("start acquired the transport %d times without a native registry", opened)
			}
			bound := &indexedRegistry{
				instance: inst.key, root: semdriver.NodeRef{Bridge: "test-bridge", ID: "test-root"},
				members: make(map[semdriver.MemberKey]semdriver.NativeReader),
			}
			if err := inst.Start(context.Background(), indexedSession{registry: bound}); err != nil {
				t.Fatal(err)
			}
			if opened != 1 || !inst.running() || bound.view.Root != "ebusreg_query" {
				t.Fatalf("start with native registry: opens %d, running %t, view root %q", opened, inst.running(), bound.view.Root)
			}
		})
	}
}

func testIndexedDeviceMethods(t *testing.T) {
	bound := &indexedRegistry{
		instance: "test-bus", root: semdriver.NodeRef{Bridge: "test-bridge", ID: "test-root"},
		methods: make(map[semdriver.MemberKey]semdriver.NativeMethod),
	}
	devices := &factoryDevices{registry: bound, nodes: make(map[semreg.ResourceID]*factoryDeviceNode)}
	for _, id := range []semreg.ResourceID{"device-a", "device-b"} {
		device := owner.NativeDevice{
			Resource: id, Kind: "resource.equipment", Now: time.Now,
			Registers: func() ([]native.RetainedRegister, error) { return nil, nil },
		}
		var schedule output.ScheduleSource
		if id == "device-a" {
			schedule = indexedScheduleWriter{t: t}
		}
		for range 2 {
			if err := devices.register(device, schedule); err != nil {
				t.Fatal(err)
			}
		}
		common := []semdriver.MemberID{"retained_registers", "decode_b517_local_guard", "decode_vaillant_catalogue"}
		for _, local := range common {
			key := semdriver.MemberKey{Namespace: "ebusreg", Instance: bound.instance, Node: semdriver.NodeID(devices.nodes[id].ref.ID), Local: local}
			if bound.methods[key] == nil {
				t.Errorf("missing device method %+v", key)
			}
		}
	}
	if len(bound.methods) != 8 {
		t.Fatalf("registered %d device methods, want 8", len(bound.methods))
	}
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: bound.instance, Node: semdriver.NodeID(devices.nodes["device-a"].ref.ID)}
	key.Local = "decode_vaillant_catalogue"
	decoded, err := bound.methods[key](context.Background(), []byte(`{"primary":181,"secondary":85,"operation":164,"logical":"AAECAwQFBgcI"}`))
	if err != nil || !strings.Contains(string(decoded), `"count_24_hour":8`) ||
		!strings.Contains(string(decoded), `"raw":"AAECAwQFBgcI"`) {
		t.Fatalf("registered B555 reply decoder = %s, %v", decoded, err)
	}
	for _, tc := range []struct {
		local             semdriver.MemberID
		input, incomplete string
	}{
		{
			"ebus_v1_semantic_schedules_set_zone_time_program",
			`{"zone":1,"weekday":2,"slots":[{"start_hour":6,"start_minute":0,"end_hour":22,"end_minute":0,"temperature_c":20}]}`,
			`{"zone":1,"weekday":2,"slots":[{"temperature_c":20}]}`,
		},
		{
			"ebus_v1_semantic_schedules_set_dhw_time_program",
			`{"weekday":3,"slots":[{"start_hour":6,"start_minute":0,"end_hour":22,"end_minute":0}]}`,
			`{"weekday":3,"slots":[{}]}`,
		},
	} {
		key.Local = tc.local
		method := bound.methods[key]
		if method == nil {
			t.Fatalf("missing schedule method %+v", key)
		}
		if result, err := method(context.Background(), []byte(tc.incomplete)); err == nil || !strings.Contains(err.Error(), "start_hour") {
			t.Errorf("method %s accepted a slot without times: %s, %v", tc.local, result, err)
		}
		result, err := method(context.Background(), []byte(tc.input))
		if err != nil || !strings.Contains(string(result), `"success":true`) {
			t.Fatalf("method %s returned %s, %v", tc.local, result, err)
		}
		wrong := key
		wrong.Node = semdriver.NodeID(devices.nodes["device-b"].ref.ID)
		if bound.methods[wrong] != nil {
			t.Errorf("schedule is exposed on the second device: %+v", wrong)
		}
	}
}

func TestEbusFactoryNumericBoilerMethodsFollowDeviceRoute(t *testing.T) {
	registry := &indexedRegistry{
		instance: "test-bus", root: semdriver.NodeRef{Bridge: "test-bridge", ID: "test-root"},
		methods: make(map[semdriver.MemberKey]semdriver.NativeMethod),
	}
	devices := &factoryDevices{registry: registry, nodes: make(map[semreg.ResourceID]*factoryDeviceNode)}
	var frames []protocol.Frame
	var ack []byte
	device := owner.NativeDevice{
		Resource: "boiler", Kind: "resource.heat_generator", Now: time.Now,
		Registers: func() ([]native.RetainedRegister, error) { return nil, nil },
		BoilerConfig: func(context.Context) (native.BoilerConfigAccess, error) {
			return native.BoilerConfigAccess{Source: 0x31, Target: 0x08, Send: func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				frames = append(frames, frame)
				if frame.Data[0] == 0x0e {
					return &protocol.Frame{Data: ack}, nil
				}
				return &protocol.Frame{Data: []byte{20}}, nil
			}}, nil
		},
	}
	if err := devices.register(device, nil); err != nil {
		t.Fatal(err)
	}
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: registry.instance,
		Node: semdriver.NodeID(devices.nodes[device.Resource].ref.ID), Local: "heating_partial_load_power"}
	method := registry.methods[key]
	if method == nil {
		t.Fatal("missing boiler write method")
	}
	result, err := method(context.Background(), []byte("20"))
	if err != nil || string(result) != "20" || len(frames) != 2 {
		t.Fatalf("boiler config = %q, %v, frames %v", result, err, frames)
	}
	for i, frame := range frames {
		if frame.Source != 0x31 || frame.Target != 0x08 || frame.Primary != 0xb5 || frame.Secondary != 0x09 ||
			binary.BigEndian.Uint16(frame.Data[1:3]) != 0x0704 || frame.Data[0] != []byte{0x0e, 0x0d}[i] {
			t.Fatalf("frame %d = %+v", i, frame)
		}
	}
	ack = []byte{0}
	result, err = method(context.Background(), []byte("20"))
	if err == nil || result != nil || len(frames) != 3 || !strings.Contains(err.Error(), "write sent, acknowledgement invalid, outcome unverified") {
		t.Fatalf("invalid acknowledgement = %q, %v, frames %v", result, err, frames)
	}
	device.BoilerConfig = nil
	if err := devices.register(device, nil); err != nil {
		t.Fatal(err)
	}
	if result, err := method(context.Background(), []byte("20")); err == nil || result != nil || len(frames) != 3 {
		t.Fatalf("send after withdrawing route: %q, %v, frames %v", result, err, frames)
	}
}

func TestEbusFactoryRefreshesDeviceCallbacks(t *testing.T) {
	bound := &indexedRegistry{
		instance: "test-bus", root: semdriver.NodeRef{Bridge: "test-bridge", ID: "test-root"},
		methods: make(map[semdriver.MemberKey]semdriver.NativeMethod),
	}
	devices := &factoryDevices{registry: bound, nodes: make(map[semreg.ResourceID]*factoryDeviceNode)}
	current := "original"
	register := func(authority string) {
		t.Helper()
		admitted := func() error {
			if authority != current {
				return errors.New("stale device authority")
			}
			return nil
		}
		device := owner.NativeDevice{
			Resource: "same-device", Kind: "resource.equipment", Now: time.Now,
			Registers: func() ([]native.RetainedRegister, error) { return nil, admitted() },
		}
		schedule := indexedScheduleWriter{t: t, admitted: admitted}
		if err := devices.register(device, schedule); err != nil {
			t.Fatal(err)
		}
	}
	register(current)
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: bound.instance, Node: semdriver.NodeID(devices.nodes["same-device"].ref.ID)}
	methods := []struct {
		local semdriver.MemberID
		input string
		want  string
	}{
		{"retained_registers", "{}", "[]"},
		{"ebus_v1_semantic_schedules_set_zone_time_program", `{"zone":1,"weekday":2,"slots":[{"start_hour":6,"start_minute":0,"end_hour":22,"end_minute":0,"temperature_c":20}]}`, `"success":true`},
		{"ebus_v1_semantic_schedules_set_dhw_time_program", `{"weekday":3,"slots":[{"start_hour":6,"start_minute":0,"end_hour":22,"end_minute":0}]}`, `"success":true`},
	}
	callbacks := make([]semdriver.NativeMethod, 0, len(methods))
	for _, tc := range methods {
		key.Local = tc.local
		method := bound.methods[key]
		if method == nil {
			t.Fatalf("missing method %s", tc.local)
		}
		callbacks = append(callbacks, method)
	}
	current = "corrected"
	for i, tc := range methods {
		if _, err := callbacks[i](context.Background(), []byte(tc.input)); err == nil {
			t.Errorf("%s still admitted the stale authority", tc.local)
		}
	}
	register(current)
	for i, tc := range methods {
		value, err := callbacks[i](context.Background(), []byte(tc.input))
		if err != nil || !strings.Contains(string(value), tc.want) {
			t.Errorf("%s after authority correction = %s, %v", tc.local, value, err)
		}
	}
}

type indexedScheduleWriter struct {
	t        *testing.T
	admitted func() error
}

func (s indexedScheduleWriter) SetZoneTimeProgram(_ context.Context, zone, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	if zone != 1 || weekday != 2 || len(slots) != 1 || slots[0].TemperatureC == nil || *slots[0].TemperatureC != 20 {
		s.t.Fatal("zone method changed its arguments")
	}
	return s.result()
}

func (s indexedScheduleWriter) SetDhwTimeProgram(_ context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	if weekday != 3 || len(slots) != 1 || slots[0].TemperatureC != nil {
		s.t.Fatal("DHW method changed its arguments")
	}
	return s.result()
}

func (s indexedScheduleWriter) result() (*output.MCPTimeProgramWriteResult, error) {
	if s.admitted != nil {
		if err := s.admitted(); err != nil {
			return nil, err
		}
	}
	return &output.MCPTimeProgramWriteResult{Success: true}, nil
}

func testIndexedRetainedRecords(t *testing.T) {
	bound := &indexedRegistry{
		root:     semdriver.NodeRef{Bridge: "bridge", ID: "retained"},
		instance: "bus", members: make(map[semdriver.MemberKey]semdriver.NativeReader),
	}
	acquired := owner.NewAcquisition(owner.Config{}, owner.Substrate{})
	source := &indexedViewSource{ViewSource: acquired.RetainedView(), zones: []output.Zone{{ID: "zone-a"}}}
	if err := output.RegisterQueryView(bound, bound.instance, source); err != nil {
		t.Fatal(err)
	}
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: bound.instance, Node: "retained", Local: "zone.id"}
	read := bound.members[key]
	if read == nil {
		t.Fatalf("missing reader %+v", key)
	}
	value, err := read(context.Background())
	if err != nil || string(value) != `"zone-a"` {
		t.Fatalf("unique zone ID = %s, %v", value, err)
	}
	source.zones = append(source.zones, output.Zone{ID: "zone-b"})
	if _, err := read(context.Background()); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous read = %v", err)
	}
	source.zones = nil
	if _, err := read(context.Background()); err == nil || !strings.Contains(err.Error(), "no retained record") {
		t.Fatalf("missing retained read = %v", err)
	}
	source.zones = []output.Zone{{ID: "zone-a"}, {ID: "zone-b"}}
	key.Local = "query.zones"
	value, err = bound.members[key](context.Background())
	if err != nil || !strings.Contains(string(value), `"id":"zone-a"`) || !strings.Contains(string(value), `"id":"zone-b"`) {
		t.Fatalf("zone list = %s, %v", value, err)
	}
}

type indexedViewSource struct {
	output.ViewSource
	zones []output.Zone
}

func (s *indexedViewSource) Zones() []output.Zone { return s.zones }

type indexedSession struct {
	factoryInstallationSession
	registry semdriver.NativeRegistry
}

func newIndexedSession(instance semdriver.InstanceKey) *indexedSession {
	return &indexedSession{registry: &indexedRegistry{
		instance: instance,
		root:     semdriver.NodeRef{Bridge: "test-bridge", ID: semreg.ResourceID("test-root-" + string(instance))},
		members:  make(map[semdriver.MemberKey]semdriver.NativeReader),
	}}
}

func (s indexedSession) Native() semdriver.NativeRegistry { return s.registry }

type indexedRegistry struct {
	semdriver.NativeRegistry
	root     semdriver.NodeRef
	instance semdriver.InstanceKey
	members  map[semdriver.MemberKey]semdriver.NativeReader
	methods  map[semdriver.MemberKey]semdriver.NativeMethod // device methods
	// rootMethods are the methods of the instance itself, which TestInstanceRootNodeListsEachMethodOnce covers.
	rootMethods []semdriver.MemberID
	view        semdriver.ViewSpec
}

func (r *indexedRegistry) Root() semdriver.NodeRef { return r.root }

func (r *indexedRegistry) Node(spec semdriver.NodeSpec) (semdriver.NodeRef, error) {
	if err := spec.Validate(); err != nil {
		return semdriver.NodeRef{}, err
	}
	parent := r.root
	if spec.Parent != nil {
		parent = *spec.Parent
	}
	return semdriver.NodeRef{Bridge: parent.Bridge, ID: parent.ID + "/" + semreg.ResourceID(spec.Local)}, nil
}

func (r *indexedRegistry) Method(node semdriver.NodeRef, spec semdriver.MethodSpec, method semdriver.NativeMethod) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	if node == r.root && spec.Scope == "ebusreg" {
		if slices.Contains(r.rootMethods, spec.Local) {
			return fmt.Errorf("duplicate root method: %s", spec.Local)
		}
		r.rootMethods = append(r.rootMethods, spec.Local)
		return nil
	}
	if spec.Scope != "ebusreg" || !strings.HasPrefix(string(node.ID), string(r.root.ID)+"/"+transportProvider+"/") {
		return fmt.Errorf("unscoped device method: %+v %+v", node, spec)
	}
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: r.instance, Node: semdriver.NodeID(node.ID), Local: spec.Local}
	if r.methods[key] != nil {
		return fmt.Errorf("duplicate method: %+v", key)
	}
	r.methods[key] = method
	return nil
}

func (r *indexedRegistry) ReadMember(node semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	if node != r.root {
		return fmt.Errorf("unregistered node: %+v", node)
	}
	if err := spec.Validate(); err != nil {
		return err
	}
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: r.instance, Node: semdriver.NodeID(node.ID), Local: spec.Local}
	if r.members[key] != nil {
		return fmt.Errorf("duplicate member: %+v", key)
	}
	r.members[key] = read
	return nil
}

func (r *indexedRegistry) View(view semdriver.ViewSpec) error {
	for _, record := range view.Records {
		for _, field := range record.Fields {
			if field.Member.Instance != r.instance || r.members[field.Member] == nil || field.Type.Name == "" {
				return fmt.Errorf("unresolved field: %+v", field)
			}
		}
	}
	r.view = view
	return nil
}

func indexedAddress(key semdriver.MemberKey) string {
	return fmt.Sprintf("/%s/attributes/native/%s", key.Node, indexedSegment(string(key.Namespace), string(key.Local)))
}

func indexedSegment(parts ...string) string {
	var segment []byte
	for _, part := range parts {
		segment = binary.AppendUvarint(segment, uint64(len(part)))
		segment = append(segment, part...)
	}
	return base64.RawURLEncoding.EncodeToString(segment)
}

func indexedReadKeys(t *testing.T) []semdriver.MemberID {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "vaillant/output/descriptors.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	table := file.Scope.Lookup("viewAttributes").Decl.(*ast.ValueSpec).Values[0].(*ast.CompositeLit)
	var keys []semdriver.MemberID
	for _, expr := range table.Elts {
		row := expr.(*ast.CompositeLit)
		record := row.Elts[1].(*ast.BasicLit).Value
		if strings.HasPrefix(record, `"time_program_`) {
			continue
		}
		for _, expr := range row.Elts[0].(*ast.CompositeLit).Elts {
			field := expr.(*ast.KeyValueExpr)
			if field.Key.(*ast.Ident).Name != "Local" {
				continue
			}
			local, err := strconv.Unquote(field.Value.(*ast.BasicLit).Value)
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, semdriver.MemberID(local))
		}
	}
	return keys
}

type controllerConfigRecorder struct {
	surface, field, value string
	instance              byte
	calls                 int
}

func (r *controllerConfigRecorder) SetControllerConfig(_ context.Context, surface string, index *byte, field, value string) ([]byte, error) {
	r.calls++
	r.surface, r.field, r.value = surface, field, value
	if index != nil {
		r.instance = *index
	}
	return nil, nil
}

func TestEbusFactoryControllerConfigFollowsDeviceRoute(t *testing.T) {
	bound := &indexedRegistry{
		instance: "test-bus", root: semdriver.NodeRef{Bridge: "test-bridge", ID: "test-root"},
		methods: make(map[semdriver.MemberKey]semdriver.NativeMethod),
	}
	devices := &factoryDevices{registry: bound, nodes: make(map[semreg.ResourceID]*factoryDeviceNode)}
	writer := &controllerConfigRecorder{}
	device := owner.NativeDevice{Resource: "controller", Kind: "resource.equipment", ControllerConfig: writer.SetControllerConfig}
	if err := devices.register(device, nil); err != nil {
		t.Fatal(err)
	}
	for _, local := range []semdriver.MemberID{"set_zone_config", "set_circuit_config", "set_system_config", "ebus_v1_semantic_system_set_config"} {
		key := semdriver.MemberKey{Namespace: "ebusreg", Instance: bound.instance, Node: semdriver.NodeID(devices.nodes[device.Resource].ref.ID), Local: local}
		if bound.methods[key] == nil {
			t.Fatalf("missing controller method %s", local)
		}
	}
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: bound.instance, Node: semdriver.NodeID(devices.nodes[device.Resource].ref.ID), Local: "set_zone_config"}
	invoke := bound.methods[key]
	payload := []byte(`{"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"20"}`)
	if result, err := invoke(context.Background(), payload); err != nil || string(result) != `{"success":true}` {
		t.Fatalf("controller method returned %q, %v", result, err)
	}
	if writer.calls != 1 || writer.surface != "set_zone_config" || writer.instance != 2 ||
		writer.field != "heating_zone_room_manual_temperature_setpoint" || writer.value != "20" {
		t.Fatalf("controller method changed request: %+v", writer)
	}
	if _, err := invoke(context.Background(), []byte(`{"field":"heating_zone_room_manual_temperature_setpoint","value":"20"}`)); err == nil || writer.calls != 1 {
		t.Fatalf("missing position reached controller writer: %v", err)
	}
	device.ControllerConfig = nil
	if err := devices.register(device, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(context.Background(), payload); err == nil || writer.calls != 1 {
		t.Fatalf("withdrawn writer invoked: %v", err)
	}
}

func TestEbusFactoryRegistersIndexedOperations(t *testing.T) {
	boilerMethods := map[string]semdriver.MemberID{
		"ebusreg.operation.boiler_phone_number":                       "set_installer_phone_number",
		"ebusreg.operation.maximum_heating_flow_temperature_setpoint": "maximum_heating_flow_temperature_setpoint",
		"ebusreg.operation.maximum_dhw_flow_temperature_setpoint":     "maximum_dhw_flow_temperature_setpoint",
		"ebusreg.operation.heating_partial_load_power":                "heating_partial_load_power",
		"ebusreg.operation.dhw_partial_load_power":                    "dhw_partial_load_power",
	}
	schedules := map[string]semdriver.MemberID{
		"ebusreg.operation.zone_heating_time_program": "ebus_v1_semantic_schedules_set_zone_time_program",
		"ebusreg.operation.dhw_time_program":          "ebus_v1_semantic_schedules_set_dhw_time_program",
	}
	unresolved := map[string]string{
		"ebusreg.operation.boiler_installer_menu":         "B509 4904 value semantics",
		"ebusreg.operation.circuit_special_function_mode": "B524 circuit 001D write selector",
		"thermal.operation.set_zone_mode":                 "thermal.mode.zone has no symbol for the manual mode",
		"thermal.operation.set_dhw_temperature":           "the Session admits a caller-selected target only on a route with source-qualified limits, and none is established for the hot water target",
	}
	const controller, boiler = semreg.ResourceID("controller"), semreg.ResourceID("boiler")
	methods := make(map[semdriver.MemberKey]semdriver.NativeMethod)
	for _, instance := range []semdriver.InstanceKey{"first-bus", "second-bus"} {
		bound := &indexedRegistry{instance: instance, root: semdriver.NodeRef{Bridge: "bridge", ID: semreg.ResourceID(instance)}, methods: methods}
		devices := &factoryDevices{registry: bound, nodes: make(map[semreg.ResourceID]*factoryDeviceNode)}
		testIndexedOperationRoutes(t, devices, map[semreg.ResourceID]func(*owner.NativeDevice){
			controller: func(device *owner.NativeDevice) {
				device.ControllerConfig = func(_ context.Context, surface string, position *byte, field, value string) ([]byte, error) {
					if surface == "ebusreg" && position == nil && field == "dhw_temperature_setpoint" && value == "323.15" {
						return nil, nil
					}
					if surface != "set_zone_config" || position == nil || *position != 2 || field != "zone_room_temperature_setpoint_at_holiday" || value != "20.5" {
						t.Fatalf("changed indexed arguments: %q, %v, %q, %q", surface, position, field, value)
					}
					return nil, errors.New("B524 configuration write sent, readback unverified")
				}
			},
			boiler: func(device *owner.NativeDevice) {
				device.BoilerConfig = func(context.Context) (native.BoilerConfigAccess, error) {
					return native.BoilerConfigAccess{}, errors.New("no current boiler route")
				}
			},
		})
		count := 0
		for _, id := range strings.Fields(ebusFactorySourceIndex) {
			if !strings.HasPrefix(id, "ebusreg.operation.") && !strings.HasPrefix(id, "thermal.operation.") {
				continue
			}
			count++
			node, local := controller, semdriver.MemberID(id)
			if method := boilerMethods[id]; method != "" {
				node, local = boiler, method
			}
			if method := schedules[id]; method != "" {
				local = method
			}
			key := semdriver.MemberKey{Namespace: "ebusreg", Instance: instance, Node: semdriver.NodeID(devices.nodes[node].ref.ID), Local: local}
			if gap := unresolved[id]; gap != "" {
				continue
			}
			if methods[key] == nil {
				t.Errorf("source-backed operation %s has no method on %s", id, key.Node)
			}
			other := boiler
			if node == boiler {
				other = controller
			}
			key.Node = semdriver.NodeID(devices.nodes[other].ref.ID)
			if methods[key] != nil {
				t.Errorf("%s registered on the wrong device %s", id, key.Node)
			}
		}
		if count != 38 {
			t.Fatalf("enumerated %d indexed operations, want 38", count)
		}
		t.Logf("enumerated %d indexed operations", count)
		for id, reason := range unresolved {
			for key := range methods {
				if key.Instance == instance && key.Local == semdriver.MemberID(id) {
					t.Errorf("registered %s with unresolved %s", id, reason)
				}
			}
			t.Logf("%s unresolved: %s", id, reason)
		}
		key := semdriver.MemberKey{Namespace: "ebusreg", Instance: instance, Node: semdriver.NodeID(devices.nodes[controller].ref.ID),
			Local: "ebusreg.operation.zone_holiday_setpoint"}
		method := methods[key]
		if method == nil {
			t.Fatal("missing encoded holiday setpoint")
		}
		if _, err := method(context.Background(), []byte(`{"index":2,"value":"20.5"}`)); err == nil ||
			!strings.Contains(err.Error(), "write sent, readback unverified") {
			t.Fatalf("known forward encoding lost its unverified disposition: %v", err)
		}
		if _, err := method(context.Background(), []byte(`{"index":2,"field":"zone_quick_veto_time","value":"20.5"}`)); err == nil {
			t.Fatal("holiday method accepted a neighbouring field")
		}
		key.Local = "ebusreg.operation.dhw_temperature_setpoint"
		target := methods[key]
		if target == nil {
			t.Fatal("missing DHW target operation")
		}
		if result, err := target(context.Background(), []byte(`{"value":"323.15"}`)); err != nil || string(result) != `{"success":true}` {
			t.Fatalf("indexed DHW target = %q, %v", result, err)
		}
		for _, id := range []semdriver.MemberID{
			"ebusreg.operation.zone_holiday_start_date",
			"ebusreg.operation.zone_holiday_end_date",
			"ebusreg.operation.zone_holiday_start_clock_time",
			"ebusreg.operation.zone_holiday_end_clock_time",
			"ebusreg.operation.zone_operating_mode",
		} {
			key.Local = id
			method := methods[key]
			if method == nil {
				t.Fatalf("missing indexed operation %s", id)
			}
			if _, err := method(context.Background(), []byte(`{"index":2,"field":"zone_quick_veto_time","value":"2"}`)); err == nil {
				t.Fatalf("%s accepted a neighbouring field", id)
			}
		}
	}
}

func testIndexedOperationRoutes(t *testing.T, devices *factoryDevices, configure map[semreg.ResourceID]func(*owner.NativeDevice)) {
	t.Helper()
	for id, configureDevice := range configure {
		device := owner.NativeDevice{Resource: id, Kind: "resource.equipment", Now: time.Now,
			Registers: func() ([]native.RetainedRegister, error) { return nil, nil }}
		configureDevice(&device)
		var schedule output.ScheduleSource
		if device.ControllerConfig != nil {
			schedule = indexedScheduleWriter{t: t}
		}
		if err := devices.register(device, schedule); err != nil {
			t.Fatal(err)
		}
	}
}

func TestManagedRetainedPointIdentity(t *testing.T) {
	ctx := context.Background()
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	generic, err := tree.New(tree.Config{
		Registry: tree.RegistryConfig{Installation: "installation.0123456789abcdef", Bridge: "bridge.synthetic", Incarnation: "synthetic", Lifecycle: retainedPointTreeLife{}},
		Cuts:     retainedPointTreeCuts{catalog: catalog}, Operations: struct{ tree.OperationPort }{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(generic.Registry.Close)
	const instance = "primary"
	if err := generic.Registry.Reserve(semdriver.Namespace{Owner: Kind, Key: "ebusreg"}, []semdriver.InstanceKey{instance}); err != nil {
		t.Fatal(err)
	}
	bound, err := generic.Registry.Bind("ebusreg", instance, 1)
	if err != nil {
		t.Fatal(err)
	}
	devices := &factoryDevices{registry: bound, nodes: make(map[semreg.ResourceID]*factoryDeviceNode)}
	root, err := tree.ParseNodePath("/" + string(bound.Root().ID))
	if err != nil {
		t.Fatal("managed instance path could not be parsed")
	}
	transport, err := root.Child(transportProvider)
	if err != nil {
		t.Fatal("managed transport path could not be constructed")
	}
	for _, tc := range []struct {
		class                       nativepoints.DeviceClass
		family, point, index, value string
		raw, otherRaw               []byte
		otherValue                  string
		deviceBytes                 int
		unit                        semreg.DefinitionID
		schema                      semdriver.SchemaRef
	}{
		{nativepoints.DeviceClassBoiler, "", "flow_temperature", "", "37.5", []byte{0x58, 2}, []byte{0x68, 2}, "38.5", 244, "unit.celsius", "ebusreg.retained_point.number"},
		{nativepoints.DeviceClassController, "controller-720", "zone_room_temperature", "0", "20.5", []byte{0, 0, 0xa4, 0x41}, []byte{0, 0, 0xa8, 0x41}, "21", 245, "unit.celsius", "ebusreg.retained_point.number"},
		{nativepoints.DeviceClassController, "controller-720", "cylinder_loading_offset", "", "5", []byte{0, 0, 0xa0, 0x40}, []byte{0, 0, 0xc0, 0x40}, "6", 245, "unit.kelvin", "ebusreg.retained_point.temperature_difference"},
		{nativepoints.DeviceClassController, "controller-700", "heating_circuit_flow_temperature_offset", "3", "2.5", []byte{0, 0, 0x20, 0x40}, []byte{0, 0, 0x40, 0x40}, "3", 245, "unit.kelvin", "ebusreg.retained_point.temperature_difference"},
	} {
		t.Run(string(tc.class)+"/"+tc.point, func(t *testing.T) {
			var member native.RetainedPointMember
			for _, candidate := range native.RetainedPointMembers(tc.class, tc.family, "ebusreg") {
				if string(candidate.Spec.Local) == tc.point && candidate.Spec.Channel == tc.index {
					member = candidate
				}
			}
			if member.Read.Name == "" {
				t.Fatal("missing eligible sweep row")
			}
			received := time.Unix(100, 0)
			now := received
			entry := member.Read.Retain(tc.raw, received)
			configure := func(device owner.NativeDevice, entry *native.RetainedRegister) owner.NativeDevice {
				device.PointClass, device.PointFamily = tc.class, tc.family
				device.Now = func() time.Time { return now }
				device.Registers = func() ([]native.RetainedRegister, error) {
					return []native.RetainedRegister{*entry}, nil
				}
				device.PointSample = func(selector native.RegisterSelector) (native.RetainedRegister, time.Duration) {
					if selector != member.Read.Selector {
						return native.RetainedRegister{}, 0
					}
					return *entry, time.Second
				}
				return device
			}
			controller := tc.class == nativepoints.DeviceClassController
			device := configure(managedRetainedDevice(t, controller, ""), &entry)
			register := func(device owner.NativeDevice) {
				t.Helper()
				if err := devices.register(device, nil); err != nil {
					t.Fatalf("managed registration failed: %s", managedPointErrorID(err))
				}
			}
			register(device)
			node := devices.nodes[device.Resource]
			refFor := func(device owner.NativeDevice) (tree.Ref, tree.Ref) {
				t.Helper()
				point := devices.nodes[device.Resource].points[member.NodeID(pointSet(device))].ref
				if err := point.ID.Validate(); err != nil {
					t.Fatalf("full point resource ID is invalid (%d bytes)", len(point.ID))
				}
				path, err := tree.ParseNodePath("/" + string(point.ID))
				if err != nil {
					t.Fatal("point path could not be parsed")
				}
				parent, ok := path.Parent()
				if !ok || parent.NodeID() != transport.NodeID() {
					t.Fatal("point was not registered under the managed transport")
				}
				segment, err := tree.NativeSegment("ebusreg", member.Spec.Local)
				if err != nil {
					t.Fatal("retained member segment could not be constructed")
				}
				return tree.Ref(path.String()), tree.Ref((tree.Key{Node: path, Facet: tree.KeywordAttributes, Domain: tree.KeywordNative, Segment: segment}).String())
			}
			nodeRef, memberRef := refFor(device)
			if len(node.ref.ID) != tc.deviceBytes {
				t.Fatalf("managed device ancestry measured %d bytes, want %d", len(node.ref.ID), tc.deviceBytes)
			}
			t.Logf("managed device resource ID: %d bytes, point resource ID: %d bytes", len(node.ref.ID), len(nodeRef)-1)
			register(device)
			if againNode, againMember := refFor(device); againNode != nodeRef || againMember != memberRef {
				t.Fatal("re-registration changed the point keys")
			}
			checkManagedRetainedMethod(t, generic, transport, device, entry)
			otherEntry := member.Read.Retain(tc.otherRaw, received)
			other := configure(managedRetainedDevice(t, controller, "-other"), &otherEntry)
			register(other)
			otherNodeRef, otherMemberRef := refFor(other)
			if otherNodeRef == nodeRef || otherMemberRef == memberRef {
				t.Fatal("independent device reused the point keys")
			}
			checkManagedRetainedMethod(t, generic, transport, other, otherEntry)
			read := func(nodeRef, memberRef tree.Ref, want tree.Status, wantValue, wantAge string) {
				t.Helper()
				cut, err := generic.Capture(ctx, tree.CutOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := cut.Close(); err != nil {
						t.Errorf("close tree cut: %v", err)
					}
				}()
				nodeDesc, err := cut.Describe(ctx, nodeRef)
				if err != nil || nodeDesc.NodeKind != semreg.DefinitionID("native.device."+tc.class) || nodeDesc.Contract != "ebusreg.retained_point" {
					t.Fatal("point node descriptor changed")
				}
				desc, err := cut.Describe(ctx, memberRef)
				if err != nil || desc.Local != tc.point || desc.Channel != tc.index || desc.Unit != tc.unit || desc.Schema != tc.schema ||
					desc.Instance.Instance != instance || desc.Namespace != "ebusreg" || desc.Scope != "ebusreg" || desc.Mode != "retained" {
					t.Fatal("retained point member descriptor changed")
				}
				value, err := cut.Read(ctx, memberRef, tree.ReadOptions{})
				if err != nil || value.Status != want || string(value.Encoded) != wantValue {
					t.Fatalf("point status and value = %s/%q, want %s/%q", value.Status, value.Encoded, want, wantValue)
				}
				if wantAge == "" {
					if value.Age != nil || value.ReceivedAt != nil {
						t.Fatal("absent point has metadata")
					}
				} else if value.Age == nil || string(*value.Age) != wantAge ||
					value.ReceivedAt == nil || value.ReceivedAt.UnixNanoseconds != "100000000000" {
					t.Fatal("held point has wrong metadata")
				}
			}
			read(nodeRef, memberRef, tree.StatusLiveOnly, tc.value, "0")
			read(otherNodeRef, otherMemberRef, tree.StatusLiveOnly, tc.otherValue, "0")
			now = received.Add(time.Second)
			read(nodeRef, memberRef, tree.StatusStale, "", "1000000000")
			now = received
			entry = member.Read.Retain([]byte{0xff}, received)
			read(nodeRef, memberRef, tree.StatusStale, "", "0")
			entry = native.RetainedRegister{}
			read(nodeRef, memberRef, tree.StatusAbsent, "", "")
			entry = member.Read.Retain(tc.raw, received)
			replacement := configure(device, &entry)
			replacement.PointIdentity = other.PointIdentity
			register(replacement)
			newNodeRef, newMemberRef := refFor(replacement)
			if newNodeRef == nodeRef || newMemberRef == memberRef ||
				newNodeRef == otherNodeRef || newMemberRef == otherMemberRef {
				t.Fatal("replacement reused an existing point key")
			}
			checkManagedRetainedMethod(t, generic, transport, replacement, entry)
			read(nodeRef, memberRef, tree.StatusAbsent, "", "")
			read(newNodeRef, newMemberRef, tree.StatusLiveOnly, tc.value, "0")
			read(otherNodeRef, otherMemberRef, tree.StatusLiveOnly, tc.otherValue, "0")
		})
	}
}

type retainedPointTreeLife struct{ tree.LifecycleSource }

func (retainedPointTreeLife) OnFence(func(tree.Fence)) func() { return func() {} }
func (retainedPointTreeLife) State(tree.InstanceRef) (tree.InstanceState, error) {
	return tree.InstanceState{Name: "running", Generation: 1}, nil
}

type retainedPointTreeCuts struct {
	tree.CutSource
	catalog *graph.Catalog
}

func (c retainedPointTreeCuts) Capture(context.Context, semdriver.Filter) (tree.CutView, error) {
	cut, err := graph.AssembleCut(nil, c.catalog, graph.CutComplete)
	if err != nil {
		return tree.CutView{}, err
	}
	return tree.CutView{
		Ref: graph.CutRef{CutID: cut.ID(), Completeness: cut.Completeness(), Members: cut.Members()},
		Cut: cut, Catalog: c.catalog,
	}, nil
}

func TestManagedRetainedIntervalAdmission(t *testing.T) {
	declared := []string{
		"cylinder_loading_offset", "cylinder_loading_start_hysteresis", "cylinder_loading_stop_offset",
		"differential_control_start_temperature_difference_limit", "differential_control_stop_temperature_difference_limit",
		"heating_circuit_flow_temperature_offset", "outdoor_temperature_offset",
		"solar_cylinder_start_temperature_difference_limit", "solar_cylinder_stop_temperature_difference_limit",
	}
	withheld := []string{
		"differential_control_temperature_limit_minimum", "solar_collector_temperature_limit_minimum",
		"heating_cylinder_offset_at_pv_surplus",
	}
	for _, family := range []string{"controller-700", "controller-720"} {
		t.Run(family, func(t *testing.T) {
			ctx := context.Background()
			catalog, err := graph.Embedded()
			if err != nil {
				t.Fatal(err)
			}
			generic, err := tree.New(tree.Config{
				Registry: tree.RegistryConfig{Installation: "installation.0123456789abcdef", Bridge: "bridge.synthetic", Incarnation: "synthetic", Lifecycle: retainedPointTreeLife{}},
				Cuts:     retainedPointTreeCuts{catalog: catalog}, Operations: struct{ tree.OperationPort }{},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(generic.Registry.Close)
			if err := generic.Registry.Reserve(semdriver.Namespace{Owner: Kind, Key: "ebusreg"}, []semdriver.InstanceKey{"primary"}); err != nil {
				t.Fatal(err)
			}
			bound, err := generic.Registry.Bind("ebusreg", "primary", 1)
			if err != nil {
				t.Fatal(err)
			}
			devices := &factoryDevices{registry: bound, nodes: make(map[semreg.ResourceID]*factoryDeviceNode)}
			device := managedRetainedDevice(t, true, "")
			device.PointClass, device.PointFamily = nativepoints.DeviceClassController, family
			device.PointSample = func(native.RegisterSelector) (native.RetainedRegister, time.Duration) {
				return native.RetainedRegister{}, 0
			}
			if err := devices.register(device, nil); err != nil {
				t.Fatalf("managed registration failed: %s", managedPointErrorID(err))
			}
			node := devices.nodes[device.Resource]
			set := pointSet(device)

			registered := make(map[semdriver.NodeID]bool)
			for id, point := range node.points {
				if point.registered {
					registered[id] = true
				}
			}
			sweepNames := make(map[string]bool)
			var sweepReads []native.RegisterRead
			instances := make(map[native.RegisterGroup][]byte)
			for _, point := range nativepoints.Points() {
				if point.DeviceClass != set.Class {
					continue
				}
				location := point.Locations[0]
				group := native.RegisterGroup{Opcode: location.Opcode, Group: location.Group}
				for index := int(location.InstanceMin); index <= int(location.InstanceMax); index++ {
					instances[group] = append(instances[group], byte(index))
				}
			}
			for _, read := range native.RegisterSweep(set.Class, set.Family, instances, nil) {
				sweepNames[read.Name] = true
				sweepReads = append(sweepReads, read)
				id := native.RetainedPointMember{Read: read}.NodeID(set)
				for _, name := range withheld {
					if read.Name == name && registered[id] {
						t.Errorf("%s: ambiguous or unestablished kelvin row was registered", name)
					}
				}
			}
			for _, name := range append(append([]string(nil), declared...), withheld...) {
				if !sweepNames[name] {
					t.Errorf("%s: row is not in the register sweep of %s, so its admission is not exercised", name, family)
				}
			}

			cut, err := generic.Capture(ctx, tree.CutOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := cut.Close(); err != nil {
					t.Errorf("close tree cut: %v", err)
				}
			}()
			kelvin := make(map[string]bool)
			kelvinSelectors := make(map[native.RegisterSelector]bool)
			var absolute int
			for _, member := range native.RetainedPointMembers(set.Class, set.Family, "ebusreg") {
				point := node.points[member.NodeID(set)]
				if !point.registered {
					t.Fatalf("%s: eligible member was not registered", member.Spec.Local)
				}
				path, err := tree.ParseNodePath("/" + string(point.ref.ID))
				if err != nil {
					t.Fatal("point path could not be parsed")
				}
				segment, err := tree.NativeSegment("ebusreg", member.Spec.Local)
				if err != nil {
					t.Fatal("retained member segment could not be constructed")
				}
				desc, err := cut.Describe(ctx, tree.Ref((tree.Key{Node: path, Facet: tree.KeywordAttributes, Domain: tree.KeywordNative, Segment: segment}).String()))
				if err != nil {
					t.Fatalf("%s: describe: %v", member.Spec.Local, err)
				}
				switch {
				case desc.Unit == "unit.kelvin":
					kelvin[desc.Local] = true
					kelvinSelectors[member.Read.Selector] = true
					if desc.Schema != "ebusreg.retained_point.temperature_difference" {
						t.Errorf("%s: kelvin member carries schema %s", desc.Local, desc.Schema)
					}
				case desc.Schema == "ebusreg.retained_point.temperature_difference":
					t.Errorf("%s: difference member carries unit %s", desc.Local, desc.Unit)
				case desc.Unit == "unit.celsius":
					absolute++
					if desc.Schema != "ebusreg.retained_point.number" {
						t.Errorf("%s: absolute temperature carries schema %s", desc.Local, desc.Schema)
					}
				}
			}
			if absolute == 0 {
				t.Error("no absolute temperature was registered next to the intervals")
			}
			declaredSet := make(map[string]bool, len(declared))
			for _, name := range declared {
				declaredSet[name] = true
			}
			for _, read := range sweepReads {
				if declaredSet[read.Name] && !kelvinSelectors[read.Selector] {
					t.Errorf("%s: sweep selector %+v has no registered temperature difference member", read.Name, read.Selector)
				}
			}
			for _, name := range declared {
				if !kelvin[name] {
					t.Errorf("%s: declared difference was not registered as a temperature difference", name)
				}
				delete(kelvin, name)
			}
			for name := range kelvin {
				t.Errorf("%s: undeclared kelvin member was registered", name)
			}
		})
	}
}
