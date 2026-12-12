package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"fmt"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func managedRetainedDevice(t *testing.T, controller bool, suffix string) owner.NativeDevice {
	t.Helper()
	statement := heat.Statement{
		ControllerPresent: true, ControllerSerial: "synthetic-controller" + suffix,
		GeneratorPresent: true, GeneratorSerial: "synthetic-generator" + suffix,
	}
	resource, kind, ok := heat.DeviceResource(statement, controller)
	if !ok {
		t.Fatal("thermal device resource unavailable")
	}
	serial, class := statement.GeneratorSerial, "synthetic-boiler"
	if controller {
		serial, class = statement.ControllerSerial, "synthetic-controller"
	}
	identity := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%q", "VAILLANT", class, serial))))
	return owner.NativeDevice{Resource: resource, Kind: kind, PointIdentity: identity}
}

func checkManagedRetainedMethod(t *testing.T, generic *tree.Tree, transport tree.NodePath, device owner.NativeDevice, want native.RetainedRegister) {
	t.Helper()
	path, err := transport.Child(semdriver.NodeID(device.Resource))
	if err != nil {
		t.Fatal("device path could not be constructed")
	}
	segment, err := tree.NativeSegment("ebusreg", "retained_registers")
	if err != nil {
		t.Fatal("retained method segment could not be constructed")
	}
	method := tree.MethodRef((tree.Key{Node: path, Facet: tree.KeywordMethods, Domain: tree.KeywordNative, Segment: segment}).String())
	ctx := context.Background()
	cut, err := generic.Capture(ctx, tree.CutOptions{})
	if err != nil {
		t.Fatal("capture for retained method failed")
	}
	defer func() {
		if err := cut.Close(); err != nil {
			t.Error("close retained method cut failed")
		}
	}()
	prepared, err := generic.Prepare(ctx, cut.ID(), method, tree.Input{Encoded: []byte("{}")})
	if err != nil {
		t.Fatal("existing retained method key did not resolve")
	}
	receipt, err := generic.Call(ctx, prepared, tree.CallOptions{})
	if err != nil || receipt.Method != method {
		t.Fatal("retained method call failed")
	}
	result, err := generic.Outcome(ctx, receipt.ID)
	var rows []struct {
		Name string
		Raw  []byte
	}
	if err != nil || result.Error != "" || json.Unmarshal(result.Native, &rows) != nil ||
		len(rows) != 1 || rows[0].Name != want.Name || !bytes.Equal(rows[0].Raw, want.Raw) {
		t.Fatal("existing retained method did not read the scoped sample")
	}
}
func managedPointErrorID(err error) semreg.ErrorID {
	if err == nil {
		return ""
	}
	var validationError *semreg.Error
	if errors.As(err, &validationError) {
		return validationError.ID
	}
	return semreg.InvalidValue
}
