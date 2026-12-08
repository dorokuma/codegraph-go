package tools

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/dorokuma/codegraph-go/internal/db"
)

func buildBenchGraphDB(b *testing.B, numNodes, fanIn, bodyBytes int) (*db.DB, string) {
	b.Helper()
	dir := b.TempDir()
	database, err := db.Open(dir)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = database.Close() })
	if err := database.DisableNodesFTSForTest(); err != nil {
		b.Fatal(err)
	}

	bigBody := strings.Repeat("x := computeSomethingImportant(a, b, c)\n", bodyBytes/40+1)
	nodes := make([]*db.Node, numNodes)
	for i := 0; i < numNodes; i++ {
		nodes[i] = &db.Node{
			Kind:      db.KindFunction,
			Name:      fmt.Sprintf("Func_%d", i),
			File:      fmt.Sprintf("pkg%d/file_%d.go", i%50, i%200),
			Line:      (i%100)*20 + 1,
			EndLine:   (i%100)*20 + 18,
			Body:      bigBody,
			Language:  "go",
			Signature: fmt.Sprintf("func Func_%d(ctx context.Context) error", i),
			Docstring: "Func processes graph input under context cancellation.",
		}
	}
	ids, err := database.UpsertNodes(nodes)
	if err != nil {
		b.Fatal(err)
	}

	var edges []db.Edge
	addEdge := func(srcIdx, tgtIdx, line int) {
		edges = append(edges, db.Edge{
			SourceID:   ids[srcIdx],
			TargetID:   ids[tgtIdx],
			Kind:       db.EdgeCalls,
			File:       nodes[srcIdx].File,
			Line:       line,
			Provenance: "exact",
		})
	}
	for i := 1; i <= fanIn && i < numNodes; i++ {
		addEdge(i, 0, 10)
		addEdge(i, 0, 14)
		for k := 0; k < 8; k++ {
			caller := fanIn + (i-1)*8 + k + 1
			if caller < numNodes {
				addEdge(caller, i, 20+k)
			}
		}
	}
	for i := 0; i < numNodes; i++ {
		cBase := (i / 50) * 50
		for off := 1; off <= 6; off++ {
			tgt := cBase + ((i - cBase + off) % 50)
			if tgt < numNodes && tgt != i {
				addEdge(i, tgt, 50+off)
			}
		}
	}
	if err := database.ReplaceSynthesizedEdges(edges); err != nil {
		b.Fatal(err)
	}
	return database, dir
}

func BenchmarkToolImpactGraph(b *testing.B) {
	database, dir := buildBenchGraphDB(b, 4000, 60, 4000)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, ok, err := ToolImpactGraph(ctx, database, dir, GraphQueryArgs{
			Name:  "Func_0",
			Depth: 3,
		})
		if err != nil || !ok {
			b.Fatalf("impact failed: ok=%v err=%v", ok, err)
		}
	}
}

func BenchmarkToolCallersGraph(b *testing.B) {
	database, dir := buildBenchGraphDB(b, 4000, 200, 4000)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, ok, err := ToolCallersGraph(ctx, database, dir, GraphQueryArgs{
			Name:       "Func_0",
			MaxResults: 40,
		})
		if err != nil || !ok {
			b.Fatalf("callers failed: ok=%v err=%v", ok, err)
		}
	}
}

func BenchmarkToolCommunity(b *testing.B) {
	database, dir := buildBenchGraphDB(b, 4000, 60, 4000)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := ToolCommunity(ctx, database, dir, CommunityArgs{
			Max:     20,
			MinSize: 3,
		})
		if err != nil || res == nil || len(res.Content) == 0 || res.Content[0].Text == "" {
			b.Fatalf("community failed: res=%v err=%v", res, err)
		}
	}
}

func BenchmarkToolNodeSummary(b *testing.B) {
	database, dir := buildBenchGraphDB(b, 4000, 200, 4000)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := ToolNodeIn(ctx, database, dir, NodeArgs{
			Name: "Func_0",
		})
		if err != nil || res == nil || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "Callers:") {
			b.Fatalf("node summary failed: res=%v err=%v", res, err)
		}
	}
}
