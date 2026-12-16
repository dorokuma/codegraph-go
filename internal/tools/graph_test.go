package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/dorokuma/codegraph-go/internal/db"
)

func seedGraph(t *testing.T) (*db.DB, string, func()) {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// foo calls bar; main calls foo
	fooFile := filepath.Join(dir, "foo.go")
	barFile := filepath.Join(dir, "bar.go")
	mainFile := filepath.Join(dir, "main.go")

	barID, _ := database.UpsertNode(&db.Node{Kind: db.KindFunction, Name: "bar", File: barFile, Line: 1, Body: "func bar() {}", Language: "go"})
	fooID, _ := database.UpsertNode(&db.Node{Kind: db.KindFunction, Name: "foo", File: fooFile, Line: 1, Body: "func foo() { bar() }", Language: "go"})
	mainID, _ := database.UpsertNode(&db.Node{Kind: db.KindFunction, Name: "main", File: mainFile, Line: 1, Body: "func main() { foo() }", Language: "go"})
	database.UpsertEdge(&db.Edge{SourceID: fooID, TargetID: barID, Kind: db.EdgeCalls, File: fooFile, Line: 1})
	database.UpsertEdge(&db.Edge{SourceID: mainID, TargetID: fooID, Kind: db.EdgeCalls, File: mainFile, Line: 1})
	database.UpsertFile(fooFile, 10, 1)
	database.UpsertFile(barFile, 10, 1)
	database.UpsertFile(mainFile, 10, 1)

	return database, dir, func() { database.Close() }
}

func TestToolCallersGraph(t *testing.T) {
	database, dir, cleanup := seedGraph(t)
	defer cleanup()

	text, ok, err := ToolCallersGraph(context.Background(), database, dir, GraphQueryArgs{Name: "foo"})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected graph hit")
	}
	if !strings.Contains(text, "main") {
		t.Fatalf("expected main as caller, got:\n%s", text)
	}
}

func TestToolCalleesGraph(t *testing.T) {
	database, dir, cleanup := seedGraph(t)
	defer cleanup()

	text, ok, err := ToolCalleesGraph(context.Background(), database, dir, GraphQueryArgs{Name: "foo"})
	if err != nil {
		t.Fatal(err)
	}
	if !ok || !strings.Contains(text, "bar") {
		t.Fatalf("expected bar callee, ok=%v text=%s", ok, text)
	}
}

func TestToolImpactGraph(t *testing.T) {
	database, dir, cleanup := seedGraph(t)
	defer cleanup()

	text, ok, err := ToolImpactGraph(context.Background(), database, dir, GraphQueryArgs{Name: "bar", Depth: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected impact")
	}
	if !strings.Contains(text, "foo.go") && !strings.Contains(text, "main.go") {
		t.Fatalf("expected affected files, got:\n%s", text)
	}
}

func TestToolExploreQuery(t *testing.T) {
	database, dir, cleanup := seedGraph(t)
	defer cleanup()

	text, err := ToolExplore(context.Background(), database, []string{dir}, dir, ExploreArgs{Query: "foo", Max: 10})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "foo") || !strings.Contains(text, "Source") && !strings.Contains(text, "func foo") {
		// body should appear
		if !strings.Contains(text, "func foo") {
			t.Fatalf("explore missing source:\n%s", text)
		}
	}
}

func TestToolExploreOverview(t *testing.T) {
	database, dir, cleanup := seedGraph(t)
	defer cleanup()
	// create a marker file so overview has something
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o644)

	text, err := ToolExplore(context.Background(), database, []string{dir}, dir, ExploreArgs{Max: 10})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "go.mod") && !strings.Contains(text, "Top-level") {
		t.Fatalf("unexpected overview:\n%s", text)
	}
}

func TestResolveDefs(t *testing.T) {
	database, dir, cleanup := seedGraph(t)
	defer cleanup()

	// Basic lookup
	defs, err := resolveDefs(context.Background(), database, "foo", "", "", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) == 0 {
		t.Fatal("expected foo defs")
	}
	if defs[0].Name != "foo" {
		t.Fatalf("expected foo, got %s", defs[0].Name)
	}

	// Non-existent symbol
	defs, err = resolveDefs(context.Background(), database, "nonexistent", "", "", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 0 {
		t.Fatalf("expected 0 defs, got %d", len(defs))
	}

	// Path filter: only files under foo.go's dir
	defs, err = resolveDefs(context.Background(), database, "foo", dir, "", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range defs {
		if d.Name == "foo" {
			found = true
		}
	}
	if !found {
		t.Fatalf("path filter should include foo, got %v", defs)
	}

	// Path filter: exclude by path
	defs, err = resolveDefs(context.Background(), database, "foo", "/nonexistent", "", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 0 {
		t.Fatalf("path filter should exclude, got %d", len(defs))
	}

	// Glob filter
	defs, err = resolveDefs(context.Background(), database, "foo", "", "", "*.go", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) == 0 {
		t.Fatal("glob *.go should match foo.go")
	}

	defs, err = resolveDefs(context.Background(), database, "foo", "", "", "*.ts", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 0 {
		t.Fatalf("glob *.ts should not match, got %d", len(defs))
	}

	// File hint narrows overloaded names
	defs, err = resolveDefs(context.Background(), database, "foo", "", "foo.go", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 1 || defs[0].Name != "foo" {
		t.Fatalf("file hint should narrow to foo, got %v", defs)
	}
}

func TestTrimExploreBody(t *testing.T) {
	// Short body unchanged
	short := "func foo() {}"
	if got := trimExploreBody(short, 100); got != short {
		t.Fatalf("short body should be unchanged, got %q", got)
	}

	// Empty max returns empty
	if got := trimExploreBody(short, 0); got != "" {
		t.Fatalf("zero max should return empty, got %q", got)
	}

	// Long body gets trimmed
	long := strings.Repeat("x", 200)
	got := trimExploreBody(long, 50)
	if len(got) >= len(long) {
		t.Fatalf("expected trim, got %d chars: %q", len(got), got)
	}
	if !strings.Contains(got, "trimmed") {
		t.Fatalf("trim note missing: %q", got)
	}
}

func TestResolveDefsRelativePathFilter(t *testing.T) {
	dir := t.TempDir()
	database, err := db.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	rel := "internal/server/tools.go"
	if _, err := database.UpsertNode(&db.Node{
		Kind: db.KindFunction, Name: "ToolExplore", File: rel, Line: 2,
		Body: "func ToolExplore() {}", Language: "go",
	}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	defs, err := resolveDefs(ctx, database, "ToolExplore", "internal/server", "", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 1 {
		t.Fatalf("relative path filter: got %d defs", len(defs))
	}
	defs, err = resolveDefs(ctx, database, "ToolExplore", filepath.Join(dir, "internal", "server"), "", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 1 {
		t.Fatalf("abs path filter vs relative key: got %d defs", len(defs))
	}
}

func TestResolveDefsFTSBodyNotDef(t *testing.T) {
	dir := t.TempDir()
	database, err := db.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if _, err := database.UpsertNode(&db.Node{
		Kind: db.KindFunction, Name: "toolSearch", File: "tools.go", Line: 10,
		Body: "func toolSearch() {\n\tSearch()\n}\n", Language: "go",
	}); err != nil {
		t.Fatal(err)
	}
	defs, err := resolveDefs(context.Background(), database, "Search", "", "", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 0 {
		t.Fatalf("body FTS hit must not become a def, got %v", defs)
	}
}

func TestContainerMatches(t *testing.T) {
	database, _, cleanup := seedGraph(t)
	defer cleanup()

	// Get a node to test with
	defs, err := database.GetNodeByName("foo")
	if err != nil || len(defs) == 0 {
		t.Fatal("expected foo node")
	}
	node := defs[0]

	// Should match when name is in pool
	segPool := map[string]bool{"foo": true}
	if !containerMatches(node, segPool) {
		t.Fatal("foo node should match pool with 'foo'")
	}

	// Should not match when name is not in pool
	segPool = map[string]bool{"nonexistent": true}
	if containerMatches(node, segPool) {
		t.Fatal("foo node should not match pool with 'nonexistent'")
	}
}

func TestToolImpactGraphDiamondCycleEquivalence(t *testing.T) {
	dir := t.TempDir()
	database, err := db.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	_ = database.DisableNodesFTSForTest()

	mkNode := func(name, file string) int64 {
		id, err := database.UpsertNode(&db.Node{
			Kind: db.KindFunction, Name: name, File: file, Line: 1,
			Body: "func " + name + "() {}", Language: "go",
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	rootID := mkNode("Root", "root.go")
	mid1ID := mkNode("Mid1", "mid1.go")
	mid2ID := mkNode("Mid2", "mid2.go")
	sharedID := mkNode("Shared", "shared.go")
	topID := mkNode("Top", "top.go")

	// Diamond (Shared -> Mid1 x2 lines, Shared -> Mid2 via bridge) + multi-level cycles
	// (Root -> Shared, Mid1 -> Top -> Shared) + >500 frontier fan-in to cross batch chunking.
	edges := []db.Edge{
		{SourceID: mid1ID, TargetID: rootID, Kind: db.EdgeCalls, File: "mid1.go", Line: 5},
		{SourceID: mid2ID, TargetID: rootID, Kind: db.EdgeReferences, File: "mid2.go", Line: 6},
		{SourceID: sharedID, TargetID: mid1ID, Kind: db.EdgeCalls, File: "shared.go", Line: 10},
		{SourceID: sharedID, TargetID: mid1ID, Kind: db.EdgeCalls, File: "shared.go", Line: 20},
		{SourceID: sharedID, TargetID: mid2ID, Kind: db.EdgeBridge, File: "shared.go", Line: 30},
		{SourceID: topID, TargetID: sharedID, Kind: db.EdgeCalls, File: "top.go", Line: 12},
		{SourceID: rootID, TargetID: sharedID, Kind: db.EdgeCalls, File: "root.go", Line: 15},
		{SourceID: mid1ID, TargetID: topID, Kind: db.EdgeCalls, File: "mid1.go", Line: 40},
	}
	fanNodes := make([]*db.Node, 505)
	for i := range fanNodes {
		fanNodes[i] = &db.Node{
			Kind: db.KindFunction, Name: fmt.Sprintf("Fan_%d", i),
			File: fmt.Sprintf("fan/f_%03d.go", i), Line: 1, Language: "go",
		}
	}
	fanIDs, err := database.UpsertNodes(fanNodes)
	if err != nil {
		t.Fatal(err)
	}
	for i, fid := range fanIDs {
		edges = append(edges, db.Edge{SourceID: fid, TargetID: rootID, Kind: db.EdgeCalls, File: fanNodes[i].File, Line: 3})
	}
	if err := database.ReplaceSynthesizedEdges(edges); err != nil {
		t.Fatal(err)
	}

	legacyImpact := func(depth int) string {
		type hit struct {
			file  string
			count int
		}
		hits := map[string]*hit{}
		visited := map[int64]bool{rootID: true}
		q := []struct {
			id int64
			d  int
		}{{rootID, 0}}
		for len(q) > 0 {
			cur := q[0]
			q = q[1:]
			if cur.d >= depth {
				continue
			}
			callers, err := database.GetCallersWithKindContext(context.Background(), cur.id)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range callers {
				h := hits[c.File]
				if h == nil {
					h = &hit{file: c.File}
					hits[c.File] = h
				}
				h.count++
				if !visited[c.ID] {
					visited[c.ID] = true
					q = append(q, struct {
						id int64
						d  int
					}{c.ID, cur.d + 1})
				}
			}
		}
		list := make([]*hit, 0, len(hits))
		for _, h := range hits {
			list = append(list, h)
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].count != list[j].count {
				return list[i].count > list[j].count
			}
			return list[i].file < list[j].file
		})
		var b strings.Builder
		for i, h := range list {
			if i >= maxGraphResults {
				fmt.Fprintf(&b, "... (max %d)\n", maxGraphResults)
				break
			}
			fmt.Fprintf(&b, "%s\n", db.RelPath(dir, h.file))
		}
		return b.String()
	}

	for _, d := range []int{1, 2, 3, 4} {
		got, ok, err := ToolImpactGraph(context.Background(), database, dir, GraphQueryArgs{
			Name: "Root", Depth: d, MaxResults: maxGraphResults,
		})
		if err != nil || !ok {
			t.Fatalf("depth=%d: ok=%v err=%v", d, ok, err)
		}
		if want := legacyImpact(d); got != want {
			t.Fatalf("depth=%d output mismatch:\ngot:\n%s\nwant:\n%s", d, got, want)
		}
	}
	gotD4, _, _ := ToolImpactGraph(context.Background(), database, dir, GraphQueryArgs{
		Name: "Root", Depth: 4, MaxResults: 5,
	})
	if !strings.HasPrefix(gotD4, "shared.go\nmid1.go\n") {
		t.Fatalf("expected shared.go (count=3) then mid1.go (count=2) at top of depth=4, got:\n%s", gotD4)
	}
}
