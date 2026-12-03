// Package archtest checks a Manifest package's imports from its tests.
package archtest

import (
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

const manifest = "github.com/jackc/manifest"

// CheckImports fails t if a non-test Go file in the current directory imports
// another Manifest package that exceptions does not list.
//
// Manifest packages are independent by default. An exception maps an import
// path to the reason the developer approved it: doing without it would make
// the interface or architecture worse. Every exception needs a reason and must
// be used, so the list stays an accurate record.
func CheckImports(t *testing.T, exceptions map[string]string) {
	t.Helper()
	for path, reason := range exceptions {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("exception for %s has no reason", path)
		}
		if !isManifest(path) {
			t.Errorf("exception for %s is not a Manifest package", path)
		}
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if !isManifest(path) {
				continue
			}
			if _, ok := exceptions[path]; ok {
				used[path] = true
				continue
			}
			t.Errorf("%s imports another Manifest package %s without an approved exception", name, path)
		}
	}
	for path := range exceptions {
		if !used[path] {
			t.Errorf("exception for %s is not used; remove it", path)
		}
	}
}

func isManifest(path string) bool {
	return path == manifest || strings.HasPrefix(path, manifest+"/")
}
