package storage

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// backends are the storage implementations that must agree on the not-found
// contract documented on Provider.
var backends = []string{"sql", "mongodb", "arangodb", "cassandradb", "dynamodb", "couchbase", "surrealdb"}

// listReturnsNilNil are the List* methods that legitimately return (nil, nil)
// for an empty result (rule 2 on Provider), plus the one documented
// single-entity exception.
//
// Everything else must report an absent row as an ERROR (rule 1). A method
// added here without a documented reason is how the DynamoDB TOTP/verification
// panics got in.
var allowedNilNil = map[string]string{
	"GetClientByClientID":            "rule 3: callers distinguish absent from unavailable by err alone",
	"ListClients":                    "rule 2: empty list",
	"ListEmailTemplate":              "rule 2: empty list",
	"ListOrgDomainsByOrg":            "rule 2: empty list",
	"ListOrganizations":              "rule 2: empty list",
	"ListSAMLServiceProviders":       "rule 2: empty list",
	"ListTrustedIssuers":             "rule 2: empty list",
	"ListUsers":                      "rule 2: empty list",
	"ListUsersWithUnnormalizedEmail": "rule 2: empty list",
	"ListVerificationRequests":       "rule 2: empty list",
	"ListWebhook":                    "rule 2: empty list",
	"ListWebhookLogs":                "rule 2: empty list",
	"listOrgMemberships":             "rule 2: empty list (shared helper)",
}

// TestNotFoundContractIsUniform enforces the convention documented on Provider.
//
// It is a static check because the failure it prevents is backend-specific and
// silent: a getter that returns (nil, nil) on ONE backend passes every test run
// against SQLite (which CI uses) and only panics in production on the odd
// backend out. Comparing the backends against each other catches it without
// needing all six databases running.
func TestNotFoundContractIsUniform(t *testing.T) {
	// method -> backend -> returns (nil, nil) somewhere in its body
	seen := map[string]map[string]bool{}
	// "file:line: text" of every not-found error IsNotFound cannot recognise.
	var unrecognised []string

	for _, backend := range backends {
		files, err := filepath.Glob(filepath.Join("db", backend, "*.go"))
		if err != nil {
			t.Fatalf("glob %s: %v", backend, err)
		}
		if len(files) == 0 {
			t.Fatalf("no source files found for backend %q — the check would vacuously pass", backend)
		}
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			unrecognised = append(unrecognised, bareNotFoundErrors(fset, f)...)
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv == nil || fn.Body == nil {
					continue
				}
				name := fn.Name.Name
				if seen[name] == nil {
					seen[name] = map[string]bool{}
				}
				seen[name][backend] = seen[name][backend] || returnsNilNil(fn.Body)
			}
		}
	}

	shared := 0
	for name, byBackend := range seen {
		if len(byBackend) != len(backends) {
			// Not implemented by every backend (helpers, backend-specific code).
			continue
		}
		shared++

		nilNil, errs := []string{}, []string{}
		for _, b := range backends {
			if byBackend[b] {
				nilNil = append(nilNil, b)
			} else {
				errs = append(errs, b)
			}
		}

		// Divergence: the same method disagrees across backends.
		if len(nilNil) > 0 && len(errs) > 0 {
			sort.Strings(nilNil)
			sort.Strings(errs)
			t.Errorf("%s: not-found contract diverges across backends — "+
				"(nil,nil) in [%s] but an error in [%s]. Callers branch on err alone and "+
				"dereference the row, so this panics on the odd backend only. "+
				"See the not-found convention on storage.Provider.",
				name, strings.Join(nilNil, ","), strings.Join(errs, ","))
			continue
		}

		// Uniform (nil, nil) is only allowed for documented cases.
		if len(nilNil) == len(backends) {
			if _, ok := allowedNilNil[name]; !ok {
				t.Errorf("%s: returns (nil,nil) on every backend but is not in allowedNilNil. "+
					"Single-entity getters must report an absent row as an error (rule 1 on "+
					"storage.Provider). If this is intentional, document why on the method and "+
					"add it to allowedNilNil.", name)
			}
		}
	}

	// Rule 1 also requires the error to be RECOGNISABLE: storage.IsNotFound
	// only matches each backend's driver sentinel (or the backend's own
	// ErrNotFound). A not-found built from a bare errors.New / fmt.Errorf
	// without %w is an error IsNotFound cannot see, so callers report the
	// absent row as an outage (500) — or, worse, a membership probe tells
	// "absent" from "present" by the status code. Sixteen DynamoDB getters did
	// exactly this.
	for _, u := range unrecognised {
		t.Errorf("%s: not-found error does not wrap the backend's not-found sentinel, so "+
			"storage.IsNotFound cannot recognise it. Wrap it: fmt.Errorf(\"...: %%w\", ErrNotFound) "+
			"(or the driver's sentinel).", u)
	}

	if shared == 0 {
		t.Fatal("found no methods implemented by all backends — the check would vacuously pass")
	}
	t.Logf("checked %d methods implemented by all %d backends", shared, len(backends))
}

// returnsNilNil reports whether the body contains a literal `return nil, nil`.
func returnsNilNil(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		ret, ok := n.(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 2 {
			return true
		}
		for _, r := range ret.Results {
			id, ok := r.(*ast.Ident)
			if !ok || id.Name != "nil" {
				return true
			}
		}
		found = true
		return false
	})
	return found
}

// notFoundText matches error text that announces an absent row ("no document
// found", "user not found", misspellings included).
var notFoundText = regexp.MustCompile(`(?i)(not\s+found|no\s+\w+\s+found)`)

// bareNotFoundErrors returns "file:line: text" for every errors.New(...) or
// fmt.Errorf(...) whose literal message reads as "not found" but which does not
// wrap anything (%w) — an error storage.IsNotFound can never recognise. Only
// function bodies are inspected: a package-level `var ErrNotFound =
// errors.New(...)` IS the sentinel, not a use of one.
func bareNotFoundErrors(fset *token.FileSet, f *ast.File) []string {
	var out []string
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		out = append(out, bareNotFoundErrorsIn(fset, fn.Body)...)
	}
	return out
}

func bareNotFoundErrorsIn(fset *token.FileSet, body *ast.BlockStmt) []string {
	var out []string
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		isErrorsNew := pkg.Name == "errors" && sel.Sel.Name == "New"
		isErrorf := pkg.Name == "fmt" && sel.Sel.Name == "Errorf"
		if !isErrorsNew && !isErrorf {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		text, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		if notFoundText.MatchString(text) && !strings.Contains(text, "%w") {
			out = append(out, fset.Position(lit.Pos()).String()+": "+strconv.Quote(text))
		}
		return true
	})
	return out
}
