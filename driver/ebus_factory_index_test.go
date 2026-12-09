package driver

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/writes"
)

var updateFactoryIndex = flag.Bool("update-ebus-factory-index", false, "regenerate the eBUS factory source index")

var factorySourceDirs = []string{
	"rows/native", "rows/thermal", "vaillant/heat", "vaillant/input", "vaillant/output", "vaillant/writes",
}

type factoryRegistrations struct {
	views, decoders, snapshots, schedules, boilers, controllers []string
}

func TestEbusFactoryIndexSealed(t *testing.T) {
	sources, registrations := factorySourceDeclarations(t)
	generated := formatFactoryIndex(t, sources, registrations)
	if *updateFactoryIndex {
		if err := os.WriteFile("ebus_factory_index.go", generated, 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if sources != ebusFactorySourceIndex {
		expected := strings.Split(ebusFactorySourceIndex, "\n")
		actual := strings.Split(sources, "\n")
		for _, line := range actual {
			if !slices.Contains(expected, line) {
				t.Logf("added or changed: %s", strings.Fields(line)[0])
			}
		}
		for _, line := range expected {
			if !slices.Contains(actual, line) {
				t.Logf("removed or changed: %s", strings.Fields(line)[0])
			}
		}
		t.Fatal("factory index differs from its declarations")
	}
	committed, err := os.ReadFile("ebus_factory_index.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(committed, generated) {
		t.Fatal("factory registration list differs from its declarations")
	}
	t.Logf("%d source and operation entries match the sealed index", strings.Count(sources, "\n")-1)
}

func factorySourceDeclarations(t *testing.T) (string, factoryRegistrations) {
	t.Helper()
	var index strings.Builder
	var registrations factoryRegistrations
	index.WriteByte('\n')
	for _, directory := range factorySourceDirs {
		files, err := os.ReadDir(directory)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			name := file.Name()
			if file.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(directory, name)
			source, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), path, source, 0)
			if err != nil {
				t.Fatal(err)
			}
			tables := factoryFileDeclarations(parsed, &registrations)
			sum := sha256.Sum256(source)
			fmt.Fprintln(&index, strings.Join(append([]string{path, base64.RawStdEncoding.EncodeToString(sum[:])}, tables...), " "))
		}
	}
	inventory, err := writes.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	operations := make([]string, 0, len(inventory))
	for _, row := range inventory {
		operations = append(operations, row.Operation)
	}
	slices.Sort(operations)
	for _, operation := range slices.Compact(operations) {
		fmt.Fprintln(&index, operation)
	}
	source, err := os.ReadFile("vaillant/writes/testdata/pre_port_writes.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(source)
	fmt.Fprintf(&index, "vaillant/writes/testdata/pre_port_writes.json %s\n", base64.RawStdEncoding.EncodeToString(sum[:]))
	return index.String(), registrations
}

func factoryFileDeclarations(file *ast.File, registrations *factoryRegistrations) []string {
	var entries []string
	for _, declaration := range file.Decls {
		switch decl := declaration.(type) {
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, expr := range value.Values {
					if _, ok := expr.(*ast.CompositeLit); ok {
						entries = append(entries, value.Names[i].Name)
					}
				}
			}
		case *ast.FuncDecl:
			if decl.Recv != nil || !decl.Name.IsExported() {
				continue
			}
			entries = append(entries, decl.Name.Name)
			registrations.add(file.Name.Name, decl)
		}
	}
	return entries
}

func (r *factoryRegistrations) add(pkg string, decl *ast.FuncDecl) {
	qualified := pkg + "." + decl.Name.Name + ",\n"
	switch {
	case pkg == "output" && strings.HasPrefix(decl.Name.Name, "Register"):
		r.views = append(r.views, qualified)
	case pkg == "output" && decl.Name.Name == "DeclareControllerConfigMethods":
		r.controllers = append(r.controllers, qualified)
	case pkg == "output" && decl.Name.Name == "DeclareScheduleMethods":
		r.schedules = append(r.schedules, qualified)
	case pkg == "native" && decl.Name.Name == "DeclareScopedRetainedRegisters":
		r.snapshots = append(r.snapshots, qualified)
	case pkg == "native" && (decl.Name.Name == "DeclareQualifiedBoilerConfigWrites" || decl.Name.Name == "DeclareQualifiedBoilerPhoneWrite"):
		r.boilers = append(r.boilers, qualified)
	case pkg == "native" && strings.HasPrefix(decl.Name.Name, "Declare") && isDeviceDecoder(decl):
		r.decoders = append(r.decoders, qualified)
	}
}

func isDeviceDecoder(decl *ast.FuncDecl) bool {
	parameters := decl.Type.Params.List
	if len(parameters) != 3 {
		return false
	}
	for i, name := range []string{"NativeRegistry", "NodeRef", "ScopeID"} {
		selector, ok := parameters[i].Type.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != name || len(parameters[i].Names) != 1 {
			return false
		}
	}
	return true
}

func formatFactoryIndex(t *testing.T, index string, registrations factoryRegistrations) []byte {
	t.Helper()
	source := fmt.Sprintf(`package driver

import (
	"context"
	"time"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

var ebusFactoryViewRegistrations = [...]func(semdriver.NativeRegistry, semdriver.InstanceKey, output.ViewSource, ...output.QueryViewRoot) error{
	%s
}

var ebusFactoryDeviceDecoders = [...]func(semdriver.NativeRegistry, semdriver.NodeRef, semdriver.ScopeID) error{
	%s
}

var ebusFactoryDeviceSnapshots = [...]func(semdriver.NativeRegistry, semdriver.NodeRef, semdriver.ScopeID, func() ([]native.RetainedRegister, error), func() time.Time) error{
	%s
}

var ebusFactoryScheduleRegistrations = [...]func(semdriver.NativeRegistry, semdriver.NodeRef, semdriver.ScopeID, output.ScheduleSource) error{
	%s
}

var ebusFactoryControllerRegistrations = [...]func(semdriver.NativeRegistry, semdriver.NodeRef, semdriver.ScopeID, output.ControllerConfigSource) error{
`+strings.Join(registrations.controllers, "")+`
}

var ebusFactoryBoilerRegistrations = [...]func(semdriver.NativeRegistry, semdriver.NodeRef, semdriver.ScopeID, func(context.Context) (native.BoilerConfigAccess, error)) error{
	%s
}

const ebusFactorySourceIndex = %s
`, strings.Join(registrations.views, ""), strings.Join(registrations.decoders, ""), strings.Join(registrations.snapshots, ""), strings.Join(registrations.schedules, ""), strings.Join(registrations.boilers, ""), "`"+index+"`")
	formatted, err := format.Source([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	return formatted
}
