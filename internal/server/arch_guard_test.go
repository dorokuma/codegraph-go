package server

import (
	"bufio"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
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
