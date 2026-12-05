// Package tests — handler layering guard.
//
// Handlers reach the database through repositories and services, never
// through sqlc. In non-test files of internal/api/handlers, the only name a
// handler may take from internal/db is db.ErrNotFound, which it maps to a 404.
// db.Queries, db.New, db.Querier, db.Database and the rest each hand a handler
// the sqlc surface.
package tests

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const dbImportPath = "personal-crm/backend/internal/db"

// handlerDBNamesAllowed is the set of internal/db names any handler may use.
var handlerDBNamesAllowed = map[string]bool{"ErrNotFound": true}

// handlerDBAllowlist holds "file.go:Name" keys for one file's exception.
// test.go: the test-mode handler passes *db.Database to the synthetic
// toolkit's declared-seeding path, which writes through the real services
// and repositories (see the TestHandler comment).
var handlerDBAllowlist = map[string]bool{
	"test.go:Database": true,
}

func TestHandlers_UseNoSQLCSurface(t *testing.T) {
	t.Parallel()
	root, err := backendModuleRoot()
	if err != nil {
		t.Fatalf("locate backend module root: %v", err)
	}
	dir := filepath.Join(root, "internal", "api", "handlers")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	var hits []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		local := dbImportName(f)
		if local == "" {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != local {
				return true
			}
			if handlerDBNamesAllowed[sel.Sel.Name] || handlerDBAllowlist[name+":"+sel.Sel.Name] {
				return true
			}
			hits = append(hits, fmt.Sprintf("internal/api/handlers/%s:%d: db.%s", name, fset.Position(sel.Pos()).Line, sel.Sel.Name))
			return true
		})
	}
	sort.Strings(hits)
	if len(hits) > 0 {
		t.Fatalf("a handler uses the sqlc surface. Call a repository (or a service, when the call needs business logic or a transaction); handlers may name only db.ErrNotFound from internal/db.\n%s", strings.Join(hits, "\n"))
	}
}

// dbImportName returns the local name f gives internal/db, or "" when f does
// not import it.
func dbImportName(f *ast.File) string {
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != dbImportPath {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name
		}
		return "db"
	}
	return ""
}
