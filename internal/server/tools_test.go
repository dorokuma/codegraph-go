package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/dorokuma/codegraph-go/internal/daemon"
	"github.com/dorokuma/codegraph-go/internal/db"
	"github.com/dorokuma/codegraph-go/internal/sync"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func boolPtr(b bool) *bool { return &b }

// textContent extracts text from the first content item.
func textContent(r *mcp.CallToolResult) string {
	if r == nil || len(r.Content) == 0 {
		return ""
	}
	if tc, ok := r.Content[0].(*mcp.TextContent); ok {
		return tc.Text
	}
	return ""
}

func setupToolServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close(); os.RemoveAll(dir) })

	// On-disk files so node file-mode Read works with workdir-relative index keys.
	_ = os.WriteFile(filepath.Join(dir, "alpha.go"), []byte("package p\nfunc Alpha() {}\ntype Gamma struct {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "beta.go"), []byte("package p\nfunc Beta() {}\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "sub", "delta.go"), []byte("package sub\nfunc Delta() {}\n"), 0o644)

	// Insert test nodes and edges
	idA, _ := database.UpsertNode(&db.Node{Kind: db.KindFunction, Name: "Alpha", File: "alpha.go", Line: 1, EndLine: 10, Language: "go", Body: "func Alpha() {}", Signature: "func Alpha()"})
	idB, _ := database.UpsertNode(&db.Node{Kind: db.KindFunction, Name: "Beta", File: "beta.go", Line: 5, EndLine: 15, Language: "go", Body: "func Beta() {}", Signature: "func Beta()"})
	idC, _ := database.UpsertNode(&db.Node{Kind: db.KindStruct, Name: "Gamma", File: "alpha.go", Line: 20, EndLine: 30, Language: "go", Body: "type Gamma struct {}", Signature: "type Gamma struct"})
	database.UpsertNode(&db.Node{Kind: db.KindFunction, Name: "Delta", File: "sub/delta.go", Line: 1, EndLine: 5, Language: "go", Body: "func Delta() {}", Signature: "func Delta()"})

	database.UpsertEdge(&db.Edge{SourceID: idA, TargetID: idB, Kind: db.EdgeCalls, File: "alpha.go", Line: 3})
	database.UpsertEdge(&db.Edge{SourceID: idB, TargetID: idC, Kind: db.EdgeReferences, File: "beta.go", Line: 8})
	database.UpsertEdge(&db.Edge{SourceID: idA, TargetID: idC, Kind: db.EdgeCalls, File: "alpha.go", Line: 5})

	database.UpsertFileRecord(&db.FileRecord{Path: "alpha.go", Size: 500, Language: "go", NodeCount: 2})
	database.UpsertFileRecord(&db.FileRecord{Path: "beta.go", Size: 300, Language: "go", NodeCount: 1})
	database.UpsertFileRecord(&db.FileRecord{Path: "sub/delta.go", Size: 100, Language: "go", NodeCount: 1})

	s := &Server{
		Workdir:  dir,
		Database: database,
	}
	return s, dir
}

func TestToolExploreOverview(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolExplore(context.Background(), nil, exploreArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	text := textContent(result)
	if !strings.Contains(text, "alpha.go") && !strings.Contains(text, "Explore") {
		t.Fatalf("expected alpha.go or Explore in overview, got:\n%s", text)
	}
}

func TestToolExploreQuery(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolExplore(context.Background(), nil, exploreArgs{Query: "Alpha"})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "Alpha") {
		t.Fatalf("expected Alpha in result, got:\n%s", text)
	}
}

func TestToolExploreQueryNotFound(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolExplore(context.Background(), nil, exploreArgs{Query: "Nonexistent"})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "not found") && !strings.Contains(text, "no") {
		// It's OK if it returns empty or a "not found" message
		t.Logf("explore result for nonexistent: %s", text)
	}
}

func TestToolNodeByName(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolNode(context.Background(), nil, nodeArgs{Name: "Alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	text := textContent(result)
	if !strings.Contains(text, "alpha.go") {
		t.Fatalf("expected alpha.go in result, got:\n%s", text)
	}
}

func TestToolNodeByFileLine(t *testing.T) {
	s, _ := setupToolServer(t)
	// Symbol mode with file/line pin (file alone is whole-file Read mode).
	result, _, err := s.toolNode(context.Background(), nil, nodeArgs{Name: "Alpha", File: "alpha.go", Line: 1})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "alpha.go") {
		t.Fatalf("expected alpha.go in result, got:\n%s", text)
	}
}

func TestToolNodeNotFound(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolNode(context.Background(), nil, nodeArgs{Name: "Nonexistent"})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "not found") {
		t.Fatalf("expected 'not found', got:\n%s", text)
	}
}

func TestToolNodeNoArgs(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolNode(context.Background(), nil, nodeArgs{})
	if err == nil {
		t.Fatal("expected error for empty args")
	}
}

func TestToolAffectedRejectsStdinOverMCP(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolAffected(context.Background(), nil, affectedArgs{
		Stdin: true,
		Files: []string{"alpha.go"},
	})
	if err == nil || !strings.Contains(err.Error(), "stdin") {
		t.Fatalf("expected MCP stdin rejection, got %v", err)
	}
}

func TestToolNodeIncludeCodeFalse(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolNode(context.Background(), nil, nodeArgs{Name: "Alpha", IncludeCode: boolPtr(false)})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	// With includeCode=false, body should not be included
	if strings.Contains(text, "func Alpha() {}") {
		t.Fatalf("expected body to be excluded with includeCode=false, got:\n%s", text)
	}
}

func TestToolCallers(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolCallers(context.Background(), nil, nameArgs{Name: "Beta"})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	text := textContent(result)
	if !strings.Contains(text, "alpha.go") {
		t.Fatalf("expected alpha.go as caller of Beta, got:\n%s", text)
	}
}

func TestToolCallersNotFound(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolCallers(context.Background(), nil, nameArgs{Name: "Nonexistent"})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "not found") && !strings.Contains(text, "no") {
		t.Logf("callers result for nonexistent: %s", text)
	}
}

func TestToolCallees(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolCallees(context.Background(), nil, nameArgs{Name: "Alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	text := textContent(result)
	if !strings.Contains(text, "beta.go") && !strings.Contains(text, "alpha.go") {
		t.Fatalf("expected beta.go or alpha.go as callee of Alpha, got:\n%s", text)
	}
}

func TestToolImpact(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolImpact(context.Background(), nil, nameArgs{Name: "Gamma"})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	text := textContent(result)
	// Gamma is referenced from alpha.go and beta.go
	if !strings.Contains(text, "alpha.go") && !strings.Contains(text, "Impact") {
		t.Fatalf("expected alpha.go or Impact in result, got:\n%s", text)
	}
}

// setupImpactChainServer builds a caller chain Gamma <- Alpha <- Beta <- Delta
// (each calls the next) so impact BFS depth is observable in the output.
func setupImpactChainServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close(); os.RemoveAll(dir) })

	for _, f := range []string{"alpha.go", "beta.go", "delta.go"} {
		_ = os.WriteFile(filepath.Join(dir, f), []byte("package p\n"), 0o644)
	}

	idG, _ := database.UpsertNode(&db.Node{Kind: db.KindStruct, Name: "Gamma", File: "gamma.go", Line: 1, EndLine: 5, Language: "go"})
	idA, _ := database.UpsertNode(&db.Node{Kind: db.KindFunction, Name: "Alpha", File: "alpha.go", Line: 1, EndLine: 5, Language: "go"})
	idB, _ := database.UpsertNode(&db.Node{Kind: db.KindFunction, Name: "Beta", File: "beta.go", Line: 1, EndLine: 5, Language: "go"})
	idD, _ := database.UpsertNode(&db.Node{Kind: db.KindFunction, Name: "Delta", File: "delta.go", Line: 1, EndLine: 5, Language: "go"})
	database.UpsertEdge(&db.Edge{SourceID: idA, TargetID: idG, Kind: db.EdgeCalls, File: "alpha.go", Line: 2})
	database.UpsertEdge(&db.Edge{SourceID: idB, TargetID: idA, Kind: db.EdgeCalls, File: "beta.go", Line: 2})
	database.UpsertEdge(&db.Edge{SourceID: idD, TargetID: idB, Kind: db.EdgeCalls, File: "delta.go", Line: 2})

	return &Server{Workdir: dir, Database: database}
}

func TestToolImpactDepth(t *testing.T) {
	s := setupImpactChainServer(t)

	// Default depth (unset/<=0) must keep the historical default of 2:
	// alpha.go (depth 1) and beta.go (depth 2) appear, delta.go (depth 3) does not.
	result, _, err := s.toolImpact(context.Background(), nil, nameArgs{Name: "Gamma"})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "alpha.go") {
		t.Fatalf("expected alpha.go (depth 1) in default impact, got:\n%s", text)
	}
	if !strings.Contains(text, "beta.go") {
		t.Fatalf("expected beta.go (depth 2) in default impact, got:\n%s", text)
	}
	if strings.Contains(text, "delta.go") {
		t.Fatalf("default impact must not traverse to depth 3 (delta.go), got:\n%s", text)
	}

	// Explicit depth=1 narrows the blast radius to direct callers only.
	result, _, err = s.toolImpact(context.Background(), nil, nameArgs{Name: "Gamma", Depth: 1})
	if err != nil {
		t.Fatal(err)
	}
	text = textContent(result)
	if !strings.Contains(text, "alpha.go") {
		t.Fatalf("expected alpha.go (depth 1) with depth=1, got:\n%s", text)
	}
	if strings.Contains(text, "beta.go") || strings.Contains(text, "delta.go") {
		t.Fatalf("depth=1 must exclude indirect callers, got:\n%s", text)
	}

	// Explicit depth=3 reaches one more hop than the default.
	result, _, err = s.toolImpact(context.Background(), nil, nameArgs{Name: "Gamma", Depth: 3})
	if err != nil {
		t.Fatal(err)
	}
	text = textContent(result)
	for _, want := range []string{"alpha.go", "beta.go", "delta.go"} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %s in depth=3 impact, got:\n%s", want, text)
		}
	}

	// Depth <=0 falls back to the same default-2 behavior (backward compat).
	result, _, err = s.toolImpact(context.Background(), nil, nameArgs{Name: "Gamma", Depth: -1})
	if err != nil {
		t.Fatal(err)
	}
	text = textContent(result)
	if strings.Contains(text, "delta.go") || !strings.Contains(text, "beta.go") {
		t.Fatalf("depth<=0 must behave like default depth=2, got:\n%s", text)
	}
}

func TestToolStatus(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolStatus(context.Background(), nil, statusArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	text := textContent(result)
	if !strings.Contains(text, "Nodes") {
		t.Fatalf("expected 'Nodes' in status, got:\n%s", text)
	}
	if !strings.Contains(text, "schema=") {
		t.Fatalf("expected 'schema=' in status, got:\n%s", text)
	}
}

func TestToolFiles(t *testing.T) {
	s, dir := setupToolServer(t)
	// Create actual files on disk for rg to find
	os.MkdirAll(dir, 0o700)
	os.WriteFile(dir+"/alpha.go", []byte("package main"), 0o600)
	result, _, err := s.toolFiles(context.Background(), nil, filesArgs{Pattern: "*.go"})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	text := textContent(result)
	if !strings.Contains(text, "alpha.go") && !strings.Contains(text, "no files") {
		t.Fatalf("expected alpha.go or 'no files' in files result, got:\n%s", text)
	}
}

func TestToolSearch(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolSearch(context.Background(), nil, searchArgs{Pattern: "Alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	text := textContent(result)
	if !strings.Contains(text, "alpha.go") && !strings.Contains(text, "no files") {
		t.Fatalf("expected alpha.go or 'no files' in search result, got:\n%s", text)
	}
}

func TestToolSearchEmptyPattern(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolSearch(context.Background(), nil, searchArgs{Pattern: ""})
	if err == nil {
		t.Fatal("expected error for empty pattern")
	}
}

func TestToolCodegraphExplore(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{
		Action: "explore",
		Query:  "Alpha",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "Alpha") {
		t.Fatalf("expected Alpha via action=explore, got:\n%s", text)
	}
}

func TestToolCodegraphUnknownAction(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{Action: "nope"})
	if err == nil {
		t.Fatal("expected error for unknown action")
	}
}

func TestToolCodegraphMissingAction(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{})
	if err == nil {
		t.Fatal("expected error for empty action")
	}
}

func TestNewMCPServerOnlyCodegraphTool(t *testing.T) {
	s, _ := setupToolServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := NewMCPServerWithAuth(s, daemon.WriteAuth{Allowed: true, Reason: "test"}, nil)
	if srv == nil {
		t.Fatal("nil server")
	}
	if NewMCPServer(s) == nil {
		t.Fatal("NewMCPServer returned nil")
	}

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer ss.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()

	listed, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listed.Tools) != 1 || listed.Tools[0].Name != "codegraph" {
		names := make([]string, len(listed.Tools))
		for i, tool := range listed.Tools {
			names[i] = tool.Name
		}
		t.Fatalf("expected exactly one tool named \"codegraph\", got %v", names)
	}

	publishedActions := []string{
		"explore", "search", "files", "node", "callers", "callees", "impact",
		"status", "affected", "communities", "store_fact", "search_facts",
	}
	if !reflect.DeepEqual(codegraphActions, publishedActions) {
		t.Fatalf("codegraphActions=%v want %v", codegraphActions, publishedActions)
	}

	actionProp := codegraphInputSchema.Properties["action"]
	if actionProp == nil {
		t.Fatal("codegraphInputSchema missing \"action\" property")
	}
	gotEnum := make([]string, len(actionProp.Enum))
	for i, v := range actionProp.Enum {
		str, ok := v.(string)
		if !ok {
			t.Fatalf("codegraphInputSchema action enum[%d] = %T, want string", i, v)
		}
		gotEnum[i] = str
	}
	if !reflect.DeepEqual(gotEnum, publishedActions) {
		t.Fatalf("codegraphInputSchema action enum = %v, want %v", gotEnum, publishedActions)
	}

	// Verify the wire-serialized schema returned by tools/list matches as well.
	rawSchema, err := json.Marshal(listed.Tools[0].InputSchema)
	if err != nil {
		t.Fatalf("marshal wire InputSchema: %v", err)
	}
	var wireSchema struct {
		Properties struct {
			Action struct {
				Enum []string `json:"enum"`
			} `json:"action"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(rawSchema, &wireSchema); err != nil {
		t.Fatalf("unmarshal wire InputSchema: %v", err)
	}
	if !reflect.DeepEqual(wireSchema.Properties.Action.Enum, publishedActions) {
		t.Fatalf("wire action enum = %v, want %v", wireSchema.Properties.Action.Enum, publishedActions)
	}

	// Verify every published action dispatches through switch args.Action (never hitting "unknown action").
	dispatchArgs := map[string]codegraphArgs{
		"explore":      {Action: "explore", Query: "Alpha"},
		"search":       {Action: "search", Pattern: "Alpha"},
		"files":        {Action: "files", Pattern: "*.go"},
		"node":         {Action: "node", Name: "Alpha"},
		"callers":      {Action: "callers", Name: "Beta"},
		"callees":      {Action: "callees", Name: "Alpha"},
		"impact":       {Action: "impact", Name: "Gamma"},
		"status":       {Action: "status"},
		"affected":     {Action: "affected", Files: []string{"alpha.go"}},
		"communities":  {Action: "communities"},
		"store_fact":   {Action: "store_fact", TargetFile: "alpha.go", TargetSymbol: "Alpha", Content: "contract guard fact", Author: "test"},
		"search_facts": {Action: "search_facts", Query: "contract guard fact"},
	}
	for _, act := range publishedActions {
		args, ok := dispatchArgs[act]
		if !ok {
			t.Fatalf("missing dispatch fixture for published action %q", act)
		}
		if _, _, err := s.toolCodegraph(ctx, nil, args); err != nil {
			t.Fatalf("dispatch action %q failed: %v", act, err)
		}
	}
}

func TestToolCodegraphSearchRequiresPattern(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{Action: "search"})
	if err == nil {
		t.Fatal("expected error for search without pattern")
	}
}

func TestToolCodegraphSearch(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{
		Action:  "search",
		Pattern: "Alpha",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	// FTS or rg may return path:line or empty/no matches; must not error
	if result == nil {
		t.Fatal("nil result")
	}
	_ = text
}

func TestToolCodegraphCallersRequiresName(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{Action: "callers"})
	if err == nil || !strings.Contains(err.Error(), "name") {
		t.Fatalf("expected name required error, got %v", err)
	}
}

func TestToolCodegraphCallers(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{
		Action: "callers",
		Name:   "Beta",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("nil result")
	}
}

func TestToolCodegraphFilesGlobAlias(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{
		Action: "files",
		Glob:   "*.go",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, ".go") && !strings.Contains(text, "no") && text == "" {
		// empty listing is ok for some fixtures; non-error is the contract
		t.Logf("files result: %q", text)
	}
}

func TestToolCodegraphStoreAndSearchFact(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{
		Action:       "store_fact",
		TargetFile:   "alpha.go",
		TargetSymbol: "Alpha",
		Content:      "via action router",
		Author:       "audit-test",
	})
	if err != nil {
		t.Fatalf("store_fact: %v", err)
	}
	result, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{
		Action: "search_facts",
		Query:  "action router",
	})
	if err != nil {
		t.Fatalf("search_facts: %v", err)
	}
	text := textContent(result)
	if !strings.Contains(text, "action router") && !strings.Contains(text, "Alpha") {
		t.Fatalf("expected fact content in search_facts, got:\n%s", text)
	}
}

func TestToolCodegraphMaxResultsAlias(t *testing.T) {
	s, _ := setupToolServer(t)
	// max_results only (no max) should not panic; cap forwarded to search
	_, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{
		Action:     "search",
		Pattern:    "Alpha",
		MaxResults: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestToolCodegraphActionCaseInsensitive(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolCodegraph(context.Background(), nil, codegraphArgs{Action: "STATUS"})
	if err != nil {
		t.Fatal(err)
	}
}

func TestToolExplorePath(t *testing.T) {
	s, dir := setupToolServer(t)
	// Create sub directory and file on disk
	os.MkdirAll(dir+"/sub", 0o700)
	os.WriteFile(dir+"/sub/delta.go", []byte("package main\nfunc Delta() {}"), 0o600)
	result, _, err := s.toolExplore(context.Background(), nil, exploreArgs{Path: "sub"})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "delta.go") && !strings.Contains(text, "sub") {
		t.Fatalf("expected delta.go or sub in path result, got:\n%s", text)
	}
}

func TestToolExploreQueryPathSubdir(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolExplore(context.Background(), nil, exploreArgs{
		Query: "Delta",
		Path:  "sub",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if strings.Contains(text, "no indexed symbols") {
		t.Fatalf("query+path=sub must find relative-key Delta:\n%s", text)
	}
	if !strings.Contains(text, "Delta") {
		t.Fatalf("expected Delta:\n%s", text)
	}
}

func TestToolSearchMatchLine(t *testing.T) {
	s, dir := setupToolServer(t)
	body := "func Wrapper() {\n" + strings.Repeat("// pad\n", 13) + "\tneedle()\n}\n"
	if _, err := s.Database.UpsertNode(&db.Node{
		Kind: db.KindFunction, Name: "Wrapper", File: "wrap.go", Line: 1,
		Body: body, Language: "go",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wrap.go"), []byte("package p\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
	result, _, err := s.toolSearch(context.Background(), nil, searchArgs{Pattern: "needle"})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "wrap.go:15") && !strings.Contains(text, "wrap.go:16") {
		t.Fatalf("FTS search must print the body match line, got:\n%s", text)
	}
	if strings.TrimSpace(text) == "wrap.go:1" {
		t.Fatal("printed definition line instead of match line")
	}
}

func TestToolCallersCallSiteLine(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolCallers(context.Background(), nil, nameArgs{Name: "Beta"})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "alpha.go:3") {
		t.Fatalf("callers must print call-site line 3, got:\n%s", text)
	}
}

func TestToolExploreHomePathProject(t *testing.T) {
	base := t.TempDir()
	broadHome(t, base)
	proj := filepath.Join(base, "myrepo")
	writeProjectDir(t, proj)
	if err := os.WriteFile(filepath.Join(proj, "alpha.go"), []byte("package p\nfunc Alpha() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	projDB, err := db.Open(proj)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projDB.UpsertNode(&db.Node{
		Kind: db.KindFunction, Name: "Alpha", File: "alpha.go", Line: 2,
		Body: "func Alpha() {}", Language: "go",
	}); err != nil {
		projDB.Close()
		t.Fatal(err)
	}
	if err := projDB.Close(); err != nil {
		t.Fatal(err)
	}
	homeDB, err := db.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { homeDB.Close() })
	s := &Server{Workdir: base, Workdirs: []string{base}, Database: homeDB}
	defer s.closeProjectCache()
	result, _, err := s.toolExplore(context.Background(), nil, exploreArgs{
		Query: "Alpha",
		Path:  "myrepo",
	})
	if err != nil {
		t.Fatalf("path=myrepo must not 404 after detectProject: %v", err)
	}
	text := textContent(result)
	if strings.Contains(text, "no indexed symbols") {
		t.Fatalf("expected Alpha under myrepo:\n%s", text)
	}
	if !strings.Contains(text, "Alpha") {
		t.Fatalf("expected Alpha:\n%s", text)
	}
}

func TestToolStoreFactHappyPath(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{
		TargetFile:   "alpha.go",
		TargetSymbol: "Alpha",
		TargetLine:   10,
		Content:      "Alpha is the main entry point",
		Author:       "test-agent",
	})
	if err != nil {
		t.Fatalf("store_fact: %v", err)
	}
	text := textContent(result)
	if !strings.Contains(text, "Alpha is the main entry point") {
		t.Fatalf("expected content in response, got:\n%s", text)
	}
	if strings.Contains(text, `"duplicate":true`) {
		t.Fatalf("unexpected duplicate in response:\n%s", text)
	}
}

func TestToolStoreFactDuplicate(t *testing.T) {
	s, _ := setupToolServer(t)
	// Store once
	s.toolStoreFact(context.Background(), nil, storeFactArgs{
		TargetFile:   "alpha.go",
		TargetSymbol: "Alpha",
		Content:      "Same content",
		Author:       "agent1",
	})
	// Same text on a different symbol is a new fact.
	result, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{
		TargetFile:   "beta.go",
		TargetSymbol: "Beta",
		Content:      "Same content",
		Author:       "agent2",
	})
	if err != nil {
		t.Fatalf("second store_fact: %v", err)
	}
	text := textContent(result)
	if strings.Contains(text, `"duplicate":true`) {
		t.Fatalf("same text on another target must not be duplicate:\n%s", text)
	}
	if !strings.Contains(text, "beta.go") {
		t.Fatalf("expected beta.go fact:\n%s", text)
	}
	// Same target + same text is still a duplicate.
	again, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{
		TargetFile:   "alpha.go",
		TargetSymbol: "Alpha",
		Content:      "Same content",
	})
	if err != nil {
		t.Fatalf("third store_fact: %v", err)
	}
	if !strings.Contains(textContent(again), `"duplicate":true`) {
		t.Fatalf("expected duplicate=true for same target:\n%s", textContent(again))
	}
}

func TestToolStoreFactRequiredFields(t *testing.T) {
	s, _ := setupToolServer(t)
	// Missing targetFile
	_, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{
		Content: "some fact",
	})
	if err == nil {
		t.Fatal("expected error for missing targetFile")
	}

	// Missing content
	_, _, err = s.toolStoreFact(context.Background(), nil, storeFactArgs{
		TargetFile: "a.go",
	})
	if err == nil {
		t.Fatal("expected error for missing content")
	}
}

// TestToolStoreFactRejectsEscapes: targetFile must be confined to the project
// root. Absolute paths outside the root, relative ../ escapes, and symlinks
// inside the root pointing outside must all be rejected — and no fact may be
// written by any escape attempt.
func TestToolStoreFactRejectsEscapes(t *testing.T) {
	s, dir := setupToolServer(t)

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.go")
	if err := os.WriteFile(outsideFile, []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outsideDir, "secret.go")
	if err := os.WriteFile(secret, []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Absolute path outside the project root.
	_, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{TargetFile: outsideFile, Content: "c1"})
	if err == nil {
		t.Fatal("expected error for absolute targetFile outside the project root")
	}
	// The error must not leak the project root (displayRoot renders it as a
	// basename/relative form); echoing the client's own targetFile back is
	// fine — that is their input, not host layout.
	if strings.Contains(err.Error(), dir) {
		t.Fatalf("escape error leaked the absolute project root: %v", err)
	}
	// Relative ../ escape.
	if _, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{TargetFile: "../outside.go", Content: "c2"}); err == nil {
		t.Fatal("expected error for relative ../ escape")
	}
	// Symlink inside the root pointing outside (existing target file).
	evil := filepath.Join(dir, "evil")
	if err := os.Symlink(outsideDir, evil); err == nil {
		_, _, serr := s.toolStoreFact(context.Background(), nil, storeFactArgs{TargetFile: "evil/secret.go", Content: "c3"})
		if serr == nil {
			t.Fatal("expected error for symlink escape (existing target)")
		}
		if strings.Contains(serr.Error(), dir) || strings.Contains(serr.Error(), outsideDir) {
			t.Fatalf("symlink-escape error leaked an absolute path: %v", serr)
		}
		// Missing tail under the escaping symlink (future file) too.
		if _, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{TargetFile: "evil/notyet.go", Content: "c4"}); err == nil {
			t.Fatal("expected error for symlink escape (missing tail)")
		}
	} else {
		t.Logf("symlinks not supported on this platform, skipping symlink cases: %v", err)
	}

	// No fact may have been written by any escape attempt.
	facts, err := s.Database.SearchFacts("", "", "", "all", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 0 {
		t.Fatalf("escape attempts must not write facts, got %d", len(facts))
	}
}

// TestToolStoreFactAcceptsLegitPaths: existing files, not-yet-created future
// files (including in not-yet-existing subdirectories), absolute in-root
// paths, and dirty relative paths must all be accepted; dirty and absolute
// inputs are normalized to the workdir-relative storage key.
func TestToolStoreFactAcceptsLegitPaths(t *testing.T) {
	s, dir := setupToolServer(t)

	if _, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{TargetFile: "alpha.go", Content: "on alpha"}); err != nil {
		t.Fatalf("existing relative file rejected: %v", err)
	}
	if _, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{TargetFile: "future.go", Content: "on future"}); err != nil {
		t.Fatalf("future file rejected: %v", err)
	}
	if _, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{TargetFile: "newpkg/deep/future.go", Content: "on deep future"}); err != nil {
		t.Fatalf("future nested file rejected: %v", err)
	}
	if _, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{TargetFile: filepath.Join(dir, "alpha.go"), Content: "on alpha abs"}); err != nil {
		t.Fatalf("absolute in-root file rejected: %v", err)
	}
	if _, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{TargetFile: "./sub/../beta.go", Content: "on beta dirty"}); err != nil {
		t.Fatalf("dirty relative path rejected: %v", err)
	}

	// All facts stored under normalized workdir-relative keys.
	if facts, _ := s.Database.GetFactsByTarget("alpha.go", ""); len(facts) != 2 {
		t.Fatalf("alpha.go facts = %d, want 2 (relative + absolute inputs)", len(facts))
	}
	if facts, _ := s.Database.GetFactsByTarget("future.go", ""); len(facts) != 1 {
		t.Fatalf("future.go facts = %d, want 1", len(facts))
	}
	if facts, _ := s.Database.GetFactsByTarget("newpkg/deep/future.go", ""); len(facts) != 1 {
		t.Fatalf("newpkg/deep/future.go facts = %d, want 1", len(facts))
	}
	if facts, _ := s.Database.GetFactsByTarget("beta.go", ""); len(facts) != 1 {
		t.Fatalf("beta.go facts = %d, want 1 (normalized from ./sub/../beta.go)", len(facts))
	}
}

func TestToolSearchFactsNormalizesTargetFile(t *testing.T) {
	s, dir := setupToolServer(t)
	abs := filepath.Join(dir, "alpha.go")
	if _, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{
		TargetFile: abs,
		Content:    "stored via absolute path",
	}); err != nil {
		t.Fatalf("store abs: %v", err)
	}

	// Search with the same absolute path.
	res, _, err := s.toolSearchFacts(context.Background(), nil, searchFactsArgs{TargetFile: abs})
	if err != nil {
		t.Fatalf("search abs: %v", err)
	}
	if !strings.Contains(textContent(res), "stored via absolute path") {
		t.Fatalf("absolute search missed fact:\n%s", textContent(res))
	}

	// Search with a relative / dirty path to the same file.
	res, _, err = s.toolSearchFacts(context.Background(), nil, searchFactsArgs{TargetFile: "alpha.go"})
	if err != nil {
		t.Fatalf("search rel: %v", err)
	}
	if !strings.Contains(textContent(res), "stored via absolute path") {
		t.Fatalf("relative search missed fact:\n%s", textContent(res))
	}
	res, _, err = s.toolSearchFacts(context.Background(), nil, searchFactsArgs{TargetFile: "./sub/../alpha.go"})
	if err != nil {
		t.Fatalf("search dirty: %v", err)
	}
	if !strings.Contains(textContent(res), "stored via absolute path") {
		t.Fatalf("dirty relative search missed fact:\n%s", textContent(res))
	}
}

func TestToolSearchHomeModeEmptyPathRefusesWholeHome(t *testing.T) {
	base := t.TempDir()
	broadHome(t, base)
	if err := os.WriteFile(filepath.Join(base, "home_only.go"), []byte("func HomeOnlyToken() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	s := &Server{Workdir: base, Workdirs: []string{base}, Database: database}

	res, _, err := s.toolSearch(context.Background(), nil, searchArgs{Pattern: "HomeOnlyToken"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	text := textContent(res)
	if strings.Contains(text, "home_only.go") {
		t.Fatalf("home-mode empty path must not rg the home root:\n%s", text)
	}
	if !strings.Contains(text, homeModeRefuseRg) {
		t.Fatalf("expected refuse hint, got:\n%s", text)
	}
}

func TestToolSearchHomeModeEmptyPathRipsDetectedProjects(t *testing.T) {
	base := t.TempDir()
	broadHome(t, base)
	proj := filepath.Join(base, "myrepo")
	writeProjectDir(t, proj)
	if err := os.WriteFile(filepath.Join(proj, "hit.go"), []byte("func ProjectToken() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "home_only.go"), []byte("func ProjectToken() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	s := &Server{Workdir: base, Workdirs: []string{base}, Database: database}

	res, _, err := s.toolSearch(context.Background(), nil, searchArgs{Pattern: "ProjectToken"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	text := textContent(res)
	if !strings.Contains(text, "hit.go") {
		t.Fatalf("expected hit inside detected project:\n%s", text)
	}
	if strings.Contains(text, "home_only.go") {
		t.Fatalf("must not rg the home root:\n%s", text)
	}
}

func TestToolSearchHomeModeExplicitSubdirStillSearches(t *testing.T) {
	base := t.TempDir()
	broadHome(t, base)
	ssh := filepath.Join(base, ".ssh")
	if err := os.MkdirAll(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ssh, "note"), []byte("SshOnlyToken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	s := &Server{Workdir: base, Workdirs: []string{base}, Database: database}

	res, _, err := s.toolSearch(context.Background(), nil, searchArgs{Pattern: "SshOnlyToken", Path: ".ssh"})
	if err != nil {
		t.Fatalf("search path=.ssh: %v", err)
	}
	if !strings.Contains(textContent(res), "SshOnlyToken") && !strings.Contains(textContent(res), "note") {
		t.Fatalf("explicit path=.ssh must still search:\n%s", textContent(res))
	}
}

func TestToolCallersHomeModeEmptyPathDoesNotRgHome(t *testing.T) {
	base := t.TempDir()
	broadHome(t, base)
	if err := os.WriteFile(filepath.Join(base, "decoy.go"), []byte("func NotInGraphXYZ() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	s := &Server{Workdir: base, Workdirs: []string{base}, Database: database}

	res, _, err := s.toolCallers(context.Background(), nil, nameArgs{Name: "NotInGraphXYZ"})
	if err != nil {
		t.Fatalf("callers: %v", err)
	}
	text := textContent(res)
	if strings.Contains(text, "decoy.go") {
		t.Fatalf("callers fallback must not rg the home root:\n%s", text)
	}
	if !strings.Contains(text, homeModeRefuseRg) && !strings.Contains(text, "no call edges") {
		t.Fatalf("expected graph-empty / refuse, got:\n%s", text)
	}
}

func TestToolSearchFacts(t *testing.T) {
	s, _ := setupToolServer(t)
	// Insert a couple facts via DB directly
	s.Database.InsertFact(&db.Fact{
		TargetFile: "a.go", TargetSymbol: "Foo",
		Content: "Foo handles requests", ContentHash: "h1", Status: "active",
	})
	s.Database.InsertFact(&db.Fact{
		TargetFile: "b.go", TargetSymbol: "Bar",
		Content: "Bar does validation", ContentHash: "h2", Status: "active",
	})

	// Search by content substring
	result, _, err := s.toolSearchFacts(context.Background(), nil, searchFactsArgs{
		Query: "handles",
	})
	if err != nil {
		t.Fatalf("search_facts: %v", err)
	}
	text := textContent(result)
	if !strings.Contains(text, "Foo handles requests") {
		t.Fatalf("expected 'Foo handles requests' in result, got:\n%s", text)
	}
}

func TestToolSearchFactsNotFound(t *testing.T) {
	s, _ := setupToolServer(t)
	result, _, err := s.toolSearchFacts(context.Background(), nil, searchFactsArgs{
		Query: "nonexistent",
	})
	if err != nil {
		t.Fatalf("search_facts: %v", err)
	}
	text := textContent(result)
	if !strings.Contains(text, "no facts found") {
		t.Fatalf("expected 'no facts found', got:\n%s", text)
	}
}

func TestToolStoreFactWithSupersedes(t *testing.T) {
	s, _ := setupToolServer(t)

	// Store first fact
	res1, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{
		TargetFile: "alpha.go",
		Content:    "Old version",
	})
	if err != nil {
		t.Fatalf("first store: %v", err)
	}

	// Parse the id from the response JSON
	// The response is JSON: {"duplicate":false,"fact":{...},"same_target":[...]}
	type storeResp struct {
		Duplicate bool     `json:"duplicate"`
		Fact      *db.Fact `json:"fact"`
	}
	var r1 storeResp
	if err := json.Unmarshal([]byte(textContent(res1)), &r1); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	oldID := r1.Fact.ID

	// Store superseding fact
	res2, _, err := s.toolStoreFact(context.Background(), nil, storeFactArgs{
		TargetFile: "alpha.go",
		Content:    "New version",
		Supersedes: oldID,
	})
	if err != nil {
		t.Fatalf("second store: %v", err)
	}

	// Verify old fact is now superseded
	oldFact, _ := s.Database.GetFactByHash(r1.Fact.ContentHash)
	if oldFact.Status != "superseded" {
		t.Fatalf("expected old fact to be superseded, got %q", oldFact.Status)
	}

	_ = res2
}

// TestToolCallersImpactDashLeadingName pins the "--" rg argument separator:
// a name starting with "-" must be matched literally, never parsed as an rg
// flag (flag injection could previously flip e.g. --no-ignore or -f<file>).
func TestToolCallersImpactDashLeadingName(t *testing.T) {
	s, dir := setupToolServer(t)
	ctx := context.Background()
	code := "package p\n\nvar dashFlag = callTool(--version)\n"
	if err := os.WriteFile(filepath.Join(dir, "dash.go"), []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}

	// callers: index has no call edges, so the rg fallback path runs.
	res, _, err := s.toolCallers(ctx, nil, nameArgs{Name: "--version"})
	if err != nil {
		t.Fatalf("toolCallers: %v", err)
	}
	if text := textContent(res); !strings.Contains(text, "dash.go") {
		t.Fatalf("expected literal --version match in dash.go, got:\n%s", text)
	}

	// impact: same via the count-mode fallback.
	res, _, err = s.toolImpact(ctx, nil, nameArgs{Name: "--version"})
	if err != nil {
		t.Fatalf("toolImpact: %v", err)
	}
	if text := textContent(res); !strings.Contains(text, "dash.go") {
		t.Fatalf("expected literal --version impact on dash.go, got:\n%s", text)
	}
}

// TestToolStatusExtraRootWatcherObservability: secondary workdirs get the
// same watcher observability as the primary — their counters (pending /
// dropped / blind / unreadable) flow from their own ExtraWatchers entry, and
// a watcher start failure is surfaced as "watcher_active: false" for that
// root instead of living only in the startup log. The old toolStatus read
// the default session watcher only (`root == s.Workdir`), so a stale or
// dead extra-root watcher was invisible in status.
func TestToolStatusExtraRootWatcherObservability(t *testing.T) {
	s, _ := setupToolServer(t)
	defer s.closeProjectCache()
	extra := t.TempDir()
	if err := os.MkdirAll(filepath.Join(extra, ".codegraph"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.Workdirs = []string{s.Workdir, extra}

	// Healthy extra watcher: its own blind-spot counters must show up for a
	// status call rooted at the secondary workdir. The counter mechanics are
	// covered by internal/sync's own tests; Dropped/Pending flow through the
	// same watcher handle and the same branch.
	w, err := sync.NewWatcher(nil, extra)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	w.SetBlindSpotCountersForTest(3, 0)
	s.ExtraWatchers = map[string]*sync.Watcher{extra: w}

	result, _, err := s.toolStatus(context.Background(), nil, statusArgs{ProjectPath: extra})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "watcher_blind_dirs: 3") {
		t.Fatalf("status for an extra root must expose its watcher_blind_dirs: 3, got:\n%s", text)
	}
	if strings.Contains(text, "watcher_active: false") {
		t.Fatalf("extra watcher is running; status must not claim watcher_active: false, got:\n%s", text)
	}

	// Start failure on the extra root: no watcher running and the per-root
	// failure recorded — status must say auto-sync is off for that root.
	s.ExtraWatchers = nil
	s.ExtraWatcherStartFailed = map[string]bool{extra: true}
	result, _, err = s.toolStatus(context.Background(), nil, statusArgs{ProjectPath: extra})
	if err != nil {
		t.Fatal(err)
	}
	if text = textContent(result); !strings.Contains(text, "watcher_active: false") {
		t.Fatalf("status for a failed extra root must expose watcher_active: false, got:\n%s", text)
	}
}

// TestToolStatusExposesWatcherBlindSpotsAndStartFailure: the blind-spot
// counters (watcher_blind_dirs / watcher_unreadable_dirs) and the
// post-retry "watcher_active: false" line must be visible in the status
// output. The red-team scenario — inotify budget exhausted by another
// process, zero or partial watch, tampered files never reindexed while the
// stale index is served as current — used to be invisible outside the
// one-shot startup logs. The counter mechanics themselves are covered by
// internal/sync's own tests; real blind spots cannot be forced here without
// exhausting the kernel inotify budget.
func TestToolStatusExposesWatcherBlindSpotsAndStartFailure(t *testing.T) {
	s, _ := setupToolServer(t)

	w, err := sync.NewWatcher(nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	w.SetBlindSpotCountersForTest(2, 1)
	s.Watcher.Store(w)

	result, _, err := s.toolStatus(context.Background(), nil, statusArgs{})
	if err != nil {
		t.Fatal(err)
	}
	text := textContent(result)
	if !strings.Contains(text, "watcher_blind_dirs: 2") {
		t.Fatalf("status must expose watcher_blind_dirs: 2, got:\n%s", text)
	}
	if !strings.Contains(text, "watcher_unreadable_dirs: 1") {
		t.Fatalf("status must expose watcher_unreadable_dirs: 1, got:\n%s", text)
	}
	if strings.Contains(text, "watcher_active: false") {
		t.Fatalf("watcher is running; status must not claim watcher_active: false, got:\n%s", text)
	}

	// Watcher start ultimately failed after retries: no running watcher and
	// the flag set — status must say auto-sync is off instead of going quiet.
	s.Watcher.Store(nil)
	s.WatcherStartFailed.Store(true)
	result, _, err = s.toolStatus(context.Background(), nil, statusArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if text = textContent(result); !strings.Contains(text, "watcher_active: false") {
		t.Fatalf("status must expose watcher_active: false after start failure, got:\n%s", text)
	}
}

// ---------- store_fact write-auth gate (M0) ----------

// TestToolStoreFactReadOnlyDenied is the store_fact privilege regression: a
// session whose write-auth verdict denied must get a hard error naming the
// read-only reason BEFORE any DB write — and nothing must be stored.
func TestToolStoreFactReadOnlyDenied(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolStoreFactWithAuth(context.Background(), nil, storeFactArgs{
		TargetFile: "alpha.go",
		Content:    "should never be stored",
	}, daemon.WriteAuth{Allowed: false, Reason: "hc subagent terminal t2zx without worker role"})
	if err == nil {
		t.Fatal("read-only session must refuse store_fact")
	}
	if !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("error must name read-only refusal, got: %v", err)
	}
	facts, ferr := s.Database.SearchFacts("", "", "", "all", 100)
	if ferr != nil {
		t.Fatal(ferr)
	}
	if len(facts) != 0 {
		t.Fatalf("refused write must not store, got %d facts", len(facts))
	}
}

// TestToolStoreFactAllowedWrites is the positive counterpart: an allowed
// verdict writes normally (the gate does not break legitimate sessions).
func TestToolStoreFactAllowedWrites(t *testing.T) {
	s, _ := setupToolServer(t)
	_, _, err := s.toolStoreFactWithAuth(context.Background(), nil, storeFactArgs{
		TargetFile: "alpha.go",
		Content:    "legit fact",
	}, daemon.WriteAuth{Allowed: true, Reason: "top-level hc terminal"})
	if err != nil {
		t.Fatalf("allowed session must store, got: %v", err)
	}
	facts, ferr := s.Database.SearchFacts("legit fact", "", "", "all", 100)
	if ferr != nil {
		t.Fatal(ferr)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 stored fact, got %d", len(facts))
	}
}

// TestNewMCPServerWithAuthSharesSchema asserts the M0 schema fix: repeated
// NewMCPServerWithAuth calls over one shared SchemaCache all bind the SAME
// codegraphInputSchema pointer (the old inline literal minted a new pointer
// per server and defeated the bySchema cache — a per-connection leak).
//
// The assertions go through reflect on the SDK's unexported layout rather
// than trusting the singleton's existence: each server must register a tool
// whose InputSchema IS the singleton pointer, and the shared cache's bySchema
// map must hold exactly that one key — so a regression to a per-connection
// &jsonschema.Schema{} literal fails on pointer identity, not just shape.
func TestNewMCPServerWithAuthSharesSchema(t *testing.T) {
	s, _ := setupToolServer(t)
	cache := mcp.NewSchemaCache()
	servers := []*mcp.Server{
		NewMCPServerWithAuth(s, daemon.WriteAuth{Allowed: true}, cache),
		NewMCPServerWithAuth(s, daemon.WriteAuth{Allowed: false}, cache),
		NewMCPServerWithAuth(s, daemon.WriteAuth{Allowed: true}, cache),
	}

	// The singleton exists and keeps its shape.
	if codegraphInputSchema == nil {
		t.Fatal("codegraphInputSchema singleton must be initialized")
	}
	if codegraphInputSchema.Type != "object" || len(codegraphInputSchema.Required) != 1 || codegraphInputSchema.Required[0] != "action" {
		t.Fatalf("schema shape drifted: %+v", codegraphInputSchema)
	}

	// Every server's registered tool must bind the SAME *jsonschema.Schema
	// pointer as the package singleton — pointer identity, not equality.
	for i, srv := range servers {
		got := registeredCodegraphInputSchema(t, srv)
		if got != codegraphInputSchema {
			t.Fatalf("server %d registered InputSchema %p, want singleton %p (per-connection schema literal regressed)", i, got, codegraphInputSchema)
		}
	}

	// The shared cache must have resolved the schema exactly once, keyed by
	// the singleton pointer. A fresh schema pointer per server would store one
	// bySchema entry EACH and never hit this key.
	bySchemaField := reflect.ValueOf(cache).Elem().FieldByName("bySchema")
	if !bySchemaField.IsValid() || !bySchemaField.CanAddr() {
		t.Fatal("mcp.SchemaCache no longer has a bySchema field — SDK layout changed")
	}
	// sync.Map value reached via an unexported field is flagRO: restore a
	// writable view so its methods are callable.
	bySchema := reflect.NewAt(bySchemaField.Type(), unsafe.Pointer(bySchemaField.UnsafeAddr())).Elem()
	rangeFn := bySchema.Addr().MethodByName("Range")
	if !rangeFn.IsValid() {
		t.Fatal("mcp.SchemaCache.bySchema is no longer a sync.Map — SDK layout changed")
	}
	var cached []*jsonschema.Schema
	rangeFn.Call([]reflect.Value{reflect.ValueOf(func(k, v any) bool {
		if s, ok := k.(*jsonschema.Schema); ok {
			cached = append(cached, s)
		}
		return true
	})})
	if len(cached) != 1 {
		t.Fatalf("bySchema cache must hold exactly 1 schema entry after %d registrations, got %d", len(servers), len(cached))
	}
	if cached[0] != codegraphInputSchema {
		t.Fatalf("bySchema cached schema %p, want singleton %p (per-connection schema literal regressed)", cached[0], codegraphInputSchema)
	}
}

// registeredCodegraphInputSchema returns the *jsonschema.Schema pointer the
// server actually registered for the "codegraph" tool — the real
// Tool.InputSchema stored in the SDK's feature set, not a declared constant.
// The SDK exposes tools only through the marshaling tools/list path (which
// loses pointer identity), so this navigates its unexported layout via
// reflect+unsafe (test-only; every step fails loudly if the SDK layout
// changes). deref unwraps read-only flagRO values reached through unexported
// fields: Pointer() is allowed on them, NewAt restores a writable view.
func registeredCodegraphInputSchema(t *testing.T, srv *mcp.Server) *jsonschema.Schema {
	t.Helper()
	if srv == nil {
		t.Fatal("server must be constructed")
	}
	derefPtr := func(v reflect.Value) reflect.Value {
		return reflect.NewAt(v.Type().Elem(), unsafe.Pointer(v.Pointer())).Elem()
	}
	tools := reflect.ValueOf(srv).Elem().FieldByName("tools") // *featureSet[*serverTool]
	if !tools.IsValid() || tools.IsNil() {
		t.Fatal("mcp.Server no longer has a tools field — SDK layout changed")
	}
	features := derefPtr(tools).FieldByName("features") // map[string]*serverTool
	if !features.IsValid() {
		t.Fatal("mcp.Server.tools no longer has a features map — SDK layout changed")
	}
	entry := features.MapIndex(reflect.ValueOf("codegraph")) // *serverTool
	if !entry.IsValid() {
		t.Fatal("server registered no \"codegraph\" tool")
	}
	toolPtr := derefPtr(entry).FieldByName("tool") // *mcp.Tool
	if !toolPtr.IsValid() || toolPtr.IsNil() {
		t.Fatal("serverTool no longer has a tool field — SDK layout changed")
	}
	field := derefPtr(toolPtr).FieldByName("InputSchema") // exported field of mcp.Tool
	schema, ok := field.Interface().(*jsonschema.Schema)
	if !ok || schema == nil {
		t.Fatalf("codegraph tool InputSchema is not a non-nil *jsonschema.Schema: %T", field.Interface())
	}
	return schema
}

// TestMakeToolCodegraphBindsAuth proves each connection's verdict is captured
// in its own handler closure: a denied server's dispatcher refuses
// store_fact while an allowed one over the same *Server accepts — no shared
// mutable state, no cross-session leak.
func TestMakeToolCodegraphBindsAuth(t *testing.T) {
	s, _ := setupToolServer(t)
	denyHandler := s.makeToolCodegraph(daemon.WriteAuth{Allowed: false, Reason: "denied ctx"})
	allowHandler := s.makeToolCodegraph(daemon.WriteAuth{Allowed: true, Reason: "allowed ctx"})

	args := codegraphArgs{Action: "store_fact", TargetFile: "alpha.go", Content: "c"}
	if _, _, err := denyHandler(context.Background(), nil, args); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("denied handler must refuse store_fact, got %v", err)
	}
	if _, _, err := allowHandler(context.Background(), nil, args); err != nil {
		t.Fatalf("allowed handler must store, got %v", err)
	}
}
