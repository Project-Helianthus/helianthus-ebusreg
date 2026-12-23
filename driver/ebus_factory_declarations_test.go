package driver

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// openDeclarations are written and not yet connected. An entry leaves the list
// with the change that connects it.
var openDeclarations = []string{
	"driver/rows/native.DeclareVendorObservations",
	"driver/rows/native.DeclareVendorWrites",
	"driver/rows/native.EbusVendorProfile",
	"driver/rows/native.PublishVendorBinding",
	"driver/rows/thermal.B524CircuitRawStatus",
	"driver/rows/thermal.B524FrostWrites",
	"driver/rows/thermal.B524SystemQuickMode",
	"driver/rows/thermal.B509Table",
	"driver/rows/thermal.RefrigerantReads",
	"driver/vaillant/heat.PumpFeeds",
}

// pollerInventories list what the poller already reads and writes. They record
// that traffic for its tests and are not registered as tables.
var pollerInventories = []string{
	"driver/vaillant/input.BoilerRegisterRows",
	"driver/vaillant/input.BoilerWriteRows",
	"driver/vaillant/input.DiagnosticRows",
	"driver/vaillant/input.FailureAnchors",
	"driver/vaillant/input.ScheduleRows",
}

// TestEbusDeclarationsAreUsed fails for a Declare function, a row table or a
// feed table that no production code uses. A use inside the declaring file
// counts only from code that is itself used. A row package does not use its own
// rows: they count once code outside the row packages reaches them. A package
// variable is no use either until code reads it, so a registration list that
// nothing walks connects nothing.
func TestEbusDeclarationsAreUsed(t *testing.T) {
	declarations, roots := productionDeclarations(t)
	used := reachedDeclarations(declarations, roots)
	listed := slices.Concat(openDeclarations, pollerInventories)
	for _, name := range listed {
		switch declaration := declarations[name]; {
		case declaration == nil || !declaration.checked:
			t.Errorf("%s is listed and is not a declaration of the sources", name)
		case used[name]:
			t.Errorf("%s is used by production code: remove it from the list", name)
		}
	}
	used = reachedDeclarations(declarations, slices.Concat(roots, listed))
	checked := 0
	for name, declaration := range declarations {
		if !declaration.checked {
			continue
		}
		checked++
		if !used[name] {
			t.Errorf("%s has no use in production code", name)
		}
	}
	if checked == 0 {
		t.Fatal("no declaration was checked")
	}
	t.Logf("%d declarations checked, %d open, %d poller inventories", checked, len(openDeclarations), len(pollerInventories))
}

type sourceDeclaration struct {
	checked    bool
	references []string
}

func reachedDeclarations(declarations map[string]*sourceDeclaration, roots []string) map[string]bool {
	reached := make(map[string]bool)
	pending := slices.Clone(roots)
	for len(pending) != 0 {
		name := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		declaration := declarations[name]
		if declaration == nil || reached[name] {
			continue
		}
		reached[name] = true
		pending = append(pending, declaration.references...)
	}
	return reached
}

// productionDeclarations indexes the top-level declarations of every production
// file of the module by package directory and name. A method belongs to its
// receiver type.
func productionDeclarations(t *testing.T) (map[string]*sourceDeclaration, []string) {
	t.Helper()
	const module = "github.com/Project-Helianthus/helianthus-ebusreg/"
	declarations := make(map[string]*sourceDeclaration)
	var roots []string
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if path != ".." && (strings.HasPrefix(name, ".") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		directory := filepath.ToSlash(strings.TrimPrefix(filepath.Dir(path), ".."+string(filepath.Separator)))
		imports := make(map[string]string)
		for _, spec := range file.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			local := imported[strings.LastIndex(imported, "/")+1:]
			if spec.Name != nil {
				local = spec.Name.Name
			}
			// An import from outside the module resolves to no declaration.
			imports[local], _ = strings.CutPrefix(imported, module)
		}
		add := func(local string, checked, variable bool, node ast.Node) {
			key := directory + "." + local
			declaration := declarations[key]
			if declaration == nil {
				declaration = &sourceDeclaration{}
				declarations[key] = declaration
			}
			declaration.checked = declaration.checked || checked
			declaration.references = append(declaration.references, sourceReferences(node, directory, imports)...)
			if !checked && !variable && !strings.HasPrefix(directory, "driver/rows/") || local == "init" {
				roots = append(roots, key)
			}
		}
		for _, declaration := range file.Decls {
			switch decl := declaration.(type) {
			case *ast.FuncDecl:
				if decl.Recv != nil {
					add(receiverName(decl.Recv.List[0].Type), false, false, decl)
					continue
				}
				add(decl.Name.Name, checkedFunction(directory, decl), false, decl)
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					switch spec := spec.(type) {
					case *ast.TypeSpec:
						add(spec.Name.Name, false, false, spec)
					case *ast.ValueSpec:
						for i, local := range spec.Names {
							variable := decl.Tok == token.VAR
							add(local.Name, variable && i < len(spec.Values) &&
								checkedTable(directory, local.Name, spec.Values[i]), variable, spec)
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return declarations, roots
}

func checkedFunction(directory string, decl *ast.FuncDecl) bool {
	name := decl.Name.Name
	source, found := strings.CutPrefix(directory, "driver/")
	if !found || !slices.Contains(factorySourceDirs, source) {
		return false
	}
	switch {
	case strings.HasPrefix(name, "Declare"):
		return true
	case strings.HasPrefix(source, "rows/"):
		// Evaluate and Decode functions read a table; they declare no rows.
		return decl.Name.IsExported() && !strings.HasPrefix(name, "Evaluate") && !strings.HasPrefix(name, "Decode")
	default:
		return source == "vaillant/heat" && strings.HasSuffix(name, "Feeds")
	}
}

func checkedTable(directory, name string, value ast.Expr) bool {
	literal, ok := value.(*ast.CompositeLit)
	if !ok {
		return false
	}
	_, list := literal.Type.(*ast.ArrayType)
	_, keyed := literal.Type.(*ast.MapType)
	switch directory {
	case "driver/rows/native", "driver/rows/thermal":
		return list || keyed
	case "driver/vaillant/input":
		return list
	case "driver/vaillant/heat":
		return strings.HasSuffix(name, "Feeds")
	default:
		return false
	}
}

func receiverName(expr ast.Expr) string {
	for {
		switch typed := expr.(type) {
		case *ast.StarExpr:
			expr = typed.X
		case *ast.IndexExpr:
			expr = typed.X
		case *ast.IndexListExpr:
			expr = typed.X
		case *ast.Ident:
			return typed.Name
		default:
			return ""
		}
	}
}

// sourceReferences lists what a declaration names in its own package or in an
// imported one. Selected fields and composite keys name no declaration.
func sourceReferences(node ast.Node, directory string, imports map[string]string) []string {
	var references []string
	var visit func(ast.Node) bool
	visit = func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.SelectorExpr:
			if qualifier, ok := typed.X.(*ast.Ident); ok {
				if imported, ok := imports[qualifier.Name]; ok {
					references = append(references, imported+"."+typed.Sel.Name)
					return false
				}
			}
			ast.Inspect(typed.X, visit)
			return false
		case *ast.KeyValueExpr:
			if _, ok := typed.Key.(*ast.Ident); ok {
				ast.Inspect(typed.Value, visit)
				return false
			}
		case *ast.FuncDecl:
			// The declared name is no use of itself.
			if typed.Recv != nil {
				ast.Inspect(typed.Recv, visit)
			}
			ast.Inspect(typed.Type, visit)
			if typed.Body != nil {
				ast.Inspect(typed.Body, visit)
			}
			return false
		case *ast.Ident:
			references = append(references, directory+"."+typed.Name)
		}
		return true
	}
	ast.Inspect(node, visit)
	return references
}
