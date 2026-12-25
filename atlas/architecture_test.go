package atlas_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

const modulePath = "github.com/shiliu-ai/go-atlas"

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot determine current file path")
	}
	root := filepath.Dir(filepath.Dir(file))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at repo root %q: %v", root, err)
	}
	return root
}

type parsedFile struct {
	relPath string // slash-separated path relative to repo root
	pkgDir  string // slash-separated directory relative to repo root
	file    *ast.File
}

// walkProdGoFiles parses every non-test .go file under the repo's library
// domains (atlas, aether, pillar, artifact, internal).
func walkProdGoFiles(t *testing.T, root string) []parsedFile {
	t.Helper()
	fset := token.NewFileSet()
	var out []parsedFile

	domains := []string{"atlas", "aether", "pillar", "artifact", "internal"}
	for _, domain := range domains {
		domainPath := filepath.Join(root, domain)
		err := filepath.WalkDir(domainPath, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			out = append(out, parsedFile{
				relPath: relSlash,
				pkgDir:  path.Dir(relSlash),
				file:    f,
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", domain, err)
		}
	}
	return out
}

func importPathOf(spec *ast.ImportSpec) string {
	s, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		return strings.Trim(spec.Path.Value, `"`)
	}
	return s
}

func importHasPrefix(imp, prefix string) bool {
	return imp == prefix || strings.HasPrefix(imp, prefix+"/")
}

func TestArchitecture_DomainBoundaries(t *testing.T) {
	root := repoRoot(t)
	files := walkProdGoFiles(t, root)
	if len(files) == 0 {
		t.Fatal("expected production Go files, found none")
	}

	type rule struct {
		pkgPrefix     string
		forbiddenImps []string
		reason        string
	}
	rules := []rule{
		{
			pkgPrefix: "artifact",
			forbiddenImps: []string{
				modulePath + "/atlas",
				modulePath + "/aether",
				modulePath + "/pillar",
				modulePath + "/internal",
			},
			reason: "artifact packages must remain standalone utilities with zero framework dependency",
		},
		{
			pkgPrefix: "aether",
			forbiddenImps: []string{
				modulePath + "/atlas",
				modulePath + "/pillar",
				modulePath + "/internal",
			},
			reason: "aether is the built-in core layer and must not depend on atlas, pillar, or internal",
		},
		{
			pkgPrefix: "atlas",
			forbiddenImps: []string{
				modulePath + "/pillar",
			},
			reason: "atlas core must not import pillars; pillars register into atlas via interfaces",
		},
		{
			pkgPrefix: "internal",
			forbiddenImps: []string{
				modulePath + "/atlas",
				modulePath + "/pillar",
			},
			reason: "internal packages must not depend on atlas core or pillars",
		},
	}

	for _, pf := range files {
		for _, r := range rules {
			if !importHasPrefix(pf.pkgDir, r.pkgPrefix) {
				continue
			}
			for _, spec := range pf.file.Imports {
				imp := importPathOf(spec)
				for _, bad := range r.forbiddenImps {
					if importHasPrefix(imp, bad) {
						t.Errorf("%s imports %q, violating boundary (%s)", pf.relPath, imp, r.reason)
					}
				}
			}
		}
	}
}

func TestArchitecture_RootModuleLightDependencies(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read root go.mod: %v", err)
	}
	content := string(raw)

	// Heavy cloud vendor SDKs must stay isolated in their dedicated sub-modules
	// (pillar/storage, pillar/sms, pillar/email) so core consumers stay light.
	forbiddenCloudSDKs := []string{
		"github.com/aws/aws-sdk-go-v2",
		"github.com/aliyun/",
		"github.com/tencentyun/",
		"github.com/tencentcloud/",
		"github.com/volcengine/",
	}
	for _, sdk := range forbiddenCloudSDKs {
		if strings.Contains(content, sdk) {
			t.Errorf("root go.mod must not depend on heavy cloud SDK %q; isolate it in a pillar sub-module", sdk)
		}
	}

	// Guard that dedicated heavy sub-modules keep their own go.mod.
	for _, submod := range []string{"pillar/storage", "pillar/sms", "pillar/email"} {
		modFile := filepath.Join(root, submod, "go.mod")
		if _, err := os.Stat(modFile); err != nil {
			t.Errorf("expected dedicated sub-module %s/go.mod: %v", submod, err)
		}
	}
}

func TestArchitecture_NoInternalTypesInExportedAPI(t *testing.T) {
	root := repoRoot(t)
	files := walkProdGoFiles(t, root)

	for _, pf := range files {
		if importHasPrefix(pf.pkgDir, "internal") {
			continue
		}

		internalIdents := make(map[string]string)
		for _, spec := range pf.file.Imports {
			imp := importPathOf(spec)
			if !strings.Contains(imp, "/internal/") && !strings.HasSuffix(imp, "/internal") {
				continue
			}
			var ident string
			if spec.Name != nil {
				if spec.Name.Name == "_" || spec.Name.Name == "." {
					continue
				}
				ident = spec.Name.Name
			} else {
				ident = path.Base(imp)
			}
			internalIdents[ident] = imp
		}
		if len(internalIdents) == 0 {
			continue
		}

		checkExpr := func(node ast.Node, context string) {
			if node == nil {
				return
			}
			ast.Inspect(node, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				id, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				if imp, leaked := internalIdents[id.Name]; leaked {
					t.Errorf("%s: exported %s references internal package %q via %s.%s",
						pf.relPath, context, imp, id.Name, sel.Sel.Name)
				}
				return true
			})
		}

		for _, decl := range pf.file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				checkExpr(d.Type, "function "+d.Name.Name)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if !s.Name.IsExported() {
							continue
						}
						checkExpr(s.Type, "type "+s.Name.Name)
					case *ast.ValueSpec:
						for _, name := range s.Names {
							if name.IsExported() {
								checkExpr(s.Type, "value "+name.Name)
							}
						}
					}
				}
			}
		}
	}
}
