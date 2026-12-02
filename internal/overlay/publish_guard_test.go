package overlay

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"
)

// publishSeamFile is the one non-test file allowed to reach the publication
// carrier. Every other file must go through publish.
const publishSeamFile = "publish.go"

// directWriteNames are the os identifiers that write a destination in place,
// or open one for writing.
var directWriteNames = map[string]bool{
	"WriteFile":  true,
	"Create":     true,
	"CreateTemp": true,
	"O_TRUNC":    true,
	"O_WRONLY":   true,
	"O_RDWR":     true,
	"O_APPEND":   true,
	"O_CREATE":   true,
}

// findDirectWrites reports every place where file bypasses the publication
// seam: a direct os or io/ioutil write, a write-mode open flag, or — outside
// publishSeamFile — a reach for the carrier that publish wraps.
func findDirectWrites(fset *token.FileSet, name string, file *ast.File) []string {
	pkgs := map[string]string{}
	var found []string
	for _, imp := range file.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		if path != "os" && path != "io/ioutil" && !strings.HasSuffix(path, "/internal/fsys") {
			continue
		}
		local := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			local = imp.Name.Name
		}
		if local == "." || local == "_" {
			found = append(found, fmt.Sprintf("%s: import of %q must be named so its writes can be checked", fset.Position(imp.Pos()), path))
			continue
		}
		pkgs[local] = path
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			pkg, ok := node.X.(*ast.Ident)
			if !ok {
				return true
			}
			path, imported := pkgs[pkg.Name]
			switch {
			case !imported:
			case path == "os" && directWriteNames[node.Sel.Name],
				path == "io/ioutil" && node.Sel.Name == "WriteFile":
				found = append(found, fmt.Sprintf("%s: %s.%s writes a destination in place", fset.Position(node.Pos()), pkg.Name, node.Sel.Name))
			case strings.HasSuffix(path, "/internal/fsys") && strings.HasPrefix(node.Sel.Name, "WriteFile") && name != publishSeamFile:
				found = append(found, fmt.Sprintf("%s: %s.%s bypasses publish", fset.Position(node.Pos()), pkg.Name, node.Sel.Name))
			}
		case *ast.Ident:
			if node.Name == "publishFS" && name != publishSeamFile {
				found = append(found, fmt.Sprintf("%s: publishFS used outside %s", fset.Position(node.Pos()), publishSeamFile))
			}
		}
		return true
	})
	sort.Strings(found)
	return found
}

// TestOverlaySinksPublishOnlyThroughSeam is the mechanical guard for
// MEAL-ADR-100017: no non-test file of this package may write a final
// destination except through publish.
func TestOverlaySinksPublishOnlyThroughSeam(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading package directory: %v", err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		checked++
		for _, finding := range findDirectWrites(fset, name, file) {
			t.Errorf("direct destination write: %s", finding)
		}
	}
	if checked == 0 {
		t.Fatal("no non-test source files were checked")
	}
}

// TestFindDirectWritesFlagsPlantedWriters proves the guard can fail: each
// planted writer restores one way of writing a destination in place.
func TestFindDirectWritesFlagsPlantedWriters(t *testing.T) {
	tests := []struct {
		name string
		file string
		src  string
		want int
	}{
		{
			name: "merge sink writes in place",
			file: "overlay.go",
			src:  `package overlay; import "os"; func f(dst string, b []byte) error { return os.WriteFile(dst, b, 0o644) }`,
			want: 1,
		},
		{
			name: "plain copy opens with truncation",
			file: "overlay.go",
			src:  `package overlay; import "os"; func f(dst string) (*os.File, error) { return os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644) }`,
			want: 3,
		},
		{
			name: "create",
			file: "overlay.go",
			src:  `package overlay; import "os"; func f(dst string) (*os.File, error) { return os.Create(dst) }`,
			want: 1,
		},
		{
			name: "ioutil",
			file: "overlay.go",
			src:  `package overlay; import "io/ioutil"; func f(dst string, b []byte) error { return ioutil.WriteFile(dst, b, 0o644) }`,
			want: 1,
		},
		{
			name: "renamed os import",
			file: "overlay.go",
			src:  `package overlay; import stdos "os"; func f(dst string, b []byte) error { return stdos.WriteFile(dst, b, 0o644) }`,
			want: 1,
		},
		{
			name: "dot import hides the writer",
			file: "overlay.go",
			src:  `package overlay; import . "os"; func f(dst string, b []byte) error { return WriteFile(dst, b, 0o644) }`,
			want: 1,
		},
		{
			name: "carrier reached outside the seam",
			file: "overlay.go",
			src:  `package overlay; import "github.com/gastownhall/gascity/internal/fsys"; func f(dst string, b []byte) error { return fsys.WriteFileAtomic(publishFS, dst, b, 0o644) }`,
			want: 2,
		},
		{
			name: "carrier reached inside the seam",
			file: publishSeamFile,
			src:  `package overlay; import "github.com/gastownhall/gascity/internal/fsys"; func f(dst string, b []byte) error { return fsys.WriteFileIfChangedAtomic(publishFS, dst, b, 0o644) }`,
			want: 0,
		},
		{
			name: "reads and directory creation are allowed",
			file: "overlay.go",
			src:  `package overlay; import "os"; func f(dst string) error { if _, err := os.ReadFile(dst); err != nil { return err }; _, err := os.Open(dst); if err != nil { return err }; return os.MkdirAll(dst, 0o755) }`,
			want: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, tt.file, tt.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parsing planted source: %v", err)
			}
			if got := findDirectWrites(fset, tt.file, file); len(got) != tt.want {
				t.Fatalf("findings = %d %v, want %d", len(got), got, tt.want)
			}
		})
	}
}
