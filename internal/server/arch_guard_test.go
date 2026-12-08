package server

import (
	"bufio"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root containing go.mod")
		}
		dir = parent
	}
}

// TestArchGuardGoModSQLite enforces pure-Go modernc.org/sqlite and forbids CGO
// SQLite drivers in the repository root go.mod.
func TestArchGuardGoModSQLite(t *testing.T) {
	root := findRepoRoot(t)
	f, err := os.Open(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("open go.mod: %v", err)
	}
	defer f.Close()

	requires := make(map[string]bool)
	inRequireBlock := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if inRequireBlock {
			if line == ")" {
				inRequireBlock = false
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 1 {
				requires[fields[0]] = true
			}
			continue
		}
		if strings.HasPrefix(line, "require") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "require"))
			if rest == "(" {
				inRequireBlock = true
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) >= 1 {
				requires[fields[0]] = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan go.mod: %v", err)
	}

	if !requires["modernc.org/sqlite"] {
		t.Fatal("go.mod must require modernc.org/sqlite")
	}
	forbidden := []string{
		"github.com/mattn/go-sqlite3",
		"crawshaw.io/sqlite",
		"ncruces/go-sqlite3",
	}
	for _, mod := range forbidden {
		if requires[mod] {
			t.Fatalf("go.mod must not require CGO SQLite driver %q", mod)
		}
	}
}

// TestArchGuardCmdLayering enforces that cmd/codegraph-go/*.go entrypoints do
// not directly import DB/SQLite, tree-sitter, or MCP SDK internals.
// Scope boundary: this guard only checks the four forbidden import prefixes/paths
// inside cmd/codegraph-go/*.go and does not represent full layering enforcement
// across the repository.
func TestArchGuardCmdLayering(t *testing.T) {
	root := findRepoRoot(t)
	cmdDir := filepath.Join(root, "cmd", "codegraph-go")
	entries, err := os.ReadDir(cmdDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", cmdDir, err)
	}

	forbiddenExact := map[string]bool{
		"database/sql":                               true,
		"modernc.org/sqlite":                         true,
		"github.com/smacker/go-tree-sitter":          true,
		"github.com/modelcontextprotocol/go-sdk/mcp": true,
	}

	fset := token.NewFileSet()
	scanned := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		scanned++
		path := filepath.Join(cmdDir, name)
		af, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, imp := range af.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, path, err)
			}
			if forbiddenExact[impPath] || strings.HasPrefix(impPath, "github.com/smacker/go-tree-sitter/") {
				t.Fatalf("cmd/codegraph-go/%s must not import %q (keep business logic under internal/)", name, impPath)
			}
		}
	}
	if scanned == 0 {
		t.Fatalf("no non-test Go files found in %s", cmdDir)
	}
}

var cgoDisabledDefaultRe = regexp.MustCompile(`\bCGO_ENABLED\s*(?:\?=|:=|=|:)\s*["']?0["']?(?:[^0-9A-Za-z_]|$)`)

// TestArchGuardCGOPolicy enforces AGENTS.md's CGO redline:
//   - Makefile, scripts/, and .github/ must not set CGO_ENABLED=0 as default.
//   - Only internal/extraction (Tree-sitter extractor) may use CGO / go-tree-sitter;
//     no other package may import "C" or github.com/smacker/go-tree-sitter.
func TestArchGuardCGOPolicy(t *testing.T) {
	root := findRepoRoot(t)

	checkBuildFile := func(path string) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		rel, _ := filepath.Rel(root, path)
		for i, line := range strings.Split(string(data), "\n") {
			if idx := strings.Index(line, "#"); idx >= 0 {
				line = line[:idx]
			}
			if cgoDisabledDefaultRe.MatchString(line) {
				t.Fatalf("%s:%d must not set CGO_ENABLED=0 (AGENTS.md CGO policy)", filepath.ToSlash(rel), i+1)
			}
		}
	}

	checkedFiles := 0
	checkBuildFile(filepath.Join(root, "Makefile"))
	checkedFiles++
	for _, sub := range []string{"scripts", ".github"} {
		err := filepath.WalkDir(filepath.Join(root, sub), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			checkBuildFile(path)
			checkedFiles++
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", sub, err)
		}
	}
	if checkedFiles < 3 {
		t.Fatalf("expected >=3 build/CI files checked, got %d", checkedFiles)
	}

	fset := token.NewFileSet()
	scannedGo := 0
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") {
				return nil
			}
			scannedGo++
			rel, _ := filepath.Rel(root, path)
			relSlash := filepath.ToSlash(rel)
			pkgDir := filepath.ToSlash(filepath.Dir(rel))
			af, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse %s: %v", relSlash, err)
			}
			for _, imp := range af.Imports {
				impPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Fatalf("unquote import in %s: %v", relSlash, err)
				}
				if pkgDir == "internal/extraction" {
					continue
				}
				if impPath == "C" || impPath == "github.com/smacker/go-tree-sitter" || strings.HasPrefix(impPath, "github.com/smacker/go-tree-sitter/") {
					t.Fatalf("%s must not import %q outside internal/extraction (AGENTS.md CGO policy)", relSlash, impPath)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}
	if scannedGo == 0 {
		t.Fatal("no Go files scanned under cmd/ and internal/")
	}
}
