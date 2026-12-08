package tools

import (
	"context"
	"fmt"
	"math/rand"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dorokuma/codegraph-go/internal/db"

	"gonum.org/v1/gonum/graph/community"
	"gonum.org/v1/gonum/graph/simple"
)

// CommunityArgs are the arguments for the communities tool.
type CommunityArgs struct {
	ProjectPath string `json:"projectPath,omitempty" jsonschema:"absolute path to the project to query (or any directory inside it) — uses the nearest .codegraph/ index at or above that path. Omit for this session's default project.,optional"`
	Max         int    `json:"max,omitempty" jsonschema:"max communities to report (default 20),optional"`
	MinSize     int    `json:"minSize,omitempty" jsonschema:"minimum community size (nodes) to include in output (default 3),optional"`
}

// maxCommunityNodes bounds the graph Louvain will run on. GetGraphSnapshot
// can return up to graphSnapshotCap (~500k) nodes; full-graph Louvain on
// that size burns CPU for a long time while holding the DB read lock (audit
// high: communities had no timeout and no size guard). 100k nodes covers
// every realistic project (≈20k files) while keeping a hostile/oversized
// index from pinning the daemon. A var so tests can lower it.
var maxCommunityNodes = 100_000

// snapshotLoader loads the graph snapshot with context cancellation support.
// A var so tests can verify whether snapshot loading occurred or inject cancellation.
var snapshotLoader = func(ctx context.Context, database *db.DB) (*db.GraphSnapshot, error) {
	return database.GetCommunitySnapshotContext(ctx)
}

// ctxCheckInterval bounds how often the graph-build loops poll ctx: checking
// on every iteration would add a branch + atomic load per edge on a snapshot
// of up to ~500k rows, while every 4096 rows keeps the overhead negligible
// and a canceled request is still noticed within a single pass (worst case a
// few ms of extra work on a huge index).
const ctxCheckInterval = 4096

// ctxCheckEvery returns ctx.Err() at most once per ctxCheckInterval calls,
// i.e. periodically instead of on every iteration.
func ctxCheckEvery(ctx context.Context, i int) error {
	if i&(ctxCheckInterval-1) == 0 {
		return ctx.Err()
	}
	return nil
}

// maxCommunities caps reported communities (server layer clamps too; this
// is defense in depth for direct package use).
const maxCommunities = 100

// CommunityResult is the result of the communities tool.
type CommunityResult struct {
	Content []ContentItem `json:"content"`
}

// provenanceWeight maps edge provenance strings to weights for the weighted
// undirected graph. Multiple edges between the same pair of nodes accumulate weight.
// Package-level so tests can inspect the mapping.
var provenanceWeight = map[string]float64{
	"exact":     1.0,
	"import":    0.8,
	"proximity": 0.3,
	"heuristic": 0.1,
}

// weightFor returns the edge weight for a provenance string, defaulting to 0.5
// for unknown/empty provenance (consistent everywhere).
func weightFor(provenance string) float64 {
	if w, ok := provenanceWeight[provenance]; ok {
		return w
	}
	return 0.5
}

// CommunityInfo holds one detected community for output formatting.
type CommunityInfo struct {
	ID            int            `json:"id"`
	Size          int            `json:"size"`
	InternalEdges int            `json:"internalEdges"`
	TopSymbols    []topSymbol    `json:"topSymbols"`
	TopFiles      []string       `json:"topFiles"`
	KindDist      map[string]int `json:"kindDist"`
}

type topSymbol struct {
	Name           string  `json:"name"`
	File           string  `json:"file"`
	Line           int     `json:"line"`
	WeightedDegree float64 `json:"weightedDegree"`
}

type edgePairStat struct {
	weight float64
	count  int
}

type commEntry struct {
	id   int
	cids []int
}

// ToolCommunity runs community detection on the project's code graph to identify
// module/component boundaries. This helps answer global architecture questions
// like "how is this project organized?" or "what are the main modules?"
//
// The algorithm:
//  1. Fetch all nodes and edges from the index (RLock protected).
//  2. Filter out 'contains' edges (file-nesting edges that would dominate clustering).
//  3. Project directed edges as undirected with provenance-based weights.
//  4. Run Louvain community detection (resolution=1.0, fixed seed for determinism).
//  5. Report communities sorted by size descending.
func ToolCommunity(ctx context.Context, database *db.DB, workdir string, args CommunityArgs) (*CommunityResult, error) {
	if args.Max <= 0 {
		args.Max = 20
	}
	if args.Max > maxCommunities {
		args.Max = maxCommunities
	}
	if args.MinSize <= 0 {
		args.MinSize = 3
	}

	// Step 1: Pre-flight checks and graph snapshot load.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	nodeCount, err := database.CountNodesContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("count nodes: %w", err)
	}

	if nodeCount == 0 {
		return &CommunityResult{
			Content: []ContentItem{{Type: "text", Text: "No nodes in index. Nothing to analyze."}},
		}, nil
	}

	// Node-scale guard (audit high): refuse before the expensive snapshot load,
	// O(E) graph build, and Louvain pass instead of burning CPU/memory on an oversized index.
	if nodeCount > maxCommunityNodes {
		return nil, fmt.Errorf("community detection refused: index has %d nodes (max %d) — the full-graph Louvain pass would take too long; ask the operator to analyze a smaller index", nodeCount, maxCommunityNodes)
	}

	snapshot, err := snapshotLoader(ctx, database)
	if err != nil {
		return nil, fmt.Errorf("load graph snapshot: %w", err)
	}

	if len(snapshot.Nodes) == 0 {
		return &CommunityResult{
			Content: []ContentItem{{Type: "text", Text: "No nodes in index. Nothing to analyze."}},
		}, nil
	}

	// Cancellation gate: the Louvain pass itself is not interruptible and
	// the snapshot is expensive, so refuse a canceled request before
	// building the graph.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Step 2: Build node ID mapping (DB node id → 0-based compact ID for gonum;
	// snapshot.Nodes[cid] serves as O(1) reverse lookup).
	nodeIndex := make(map[int64]int, len(snapshot.Nodes)) // DB node ID → compact ID
	g := simple.NewWeightedUndirectedGraph(0, 0)
	for i, n := range snapshot.Nodes {
		if err := ctxCheckEvery(ctx, i); err != nil {
			return nil, err
		}
		nodeIndex[n.ID] = i
		g.AddNode(simple.Node(int64(i)))
	}

	// Step 3: Single-pass edge scan — filter out 'contains' edges, accumulate
	// per-node weighted degrees, self-loop counts, and undirected pair weights/counts.
	edgeWeights := make(map[[2]int64]edgePairStat, len(snapshot.Edges)/2)
	nodeWeightedDeg := make([]float64, len(snapshot.Nodes))
	var selfLoopCounts []int
	for i, e := range snapshot.Edges {
		if err := ctxCheckEvery(ctx, i); err != nil {
			return nil, err
		}
		if e.Kind == db.EdgeContains {
			continue
		}
		sid, sok := nodeIndex[e.SourceID]
		tid, tok := nodeIndex[e.TargetID]
		if !sok || !tok {
			continue
		}
		w := weightFor(e.Provenance)
		nodeWeightedDeg[sid] += w
		if sid == tid {
			if selfLoopCounts == nil {
				selfLoopCounts = make([]int, len(snapshot.Nodes))
			}
			selfLoopCounts[sid]++
			continue
		}
		nodeWeightedDeg[tid] += w
		// Normalize direction for undirected: always use [min,max]
		if sid > tid {
			sid, tid = tid, sid
		}
		pair := [2]int64{int64(sid), int64(tid)}
		st := edgeWeights[pair]
		st.weight += w
		st.count++
		edgeWeights[pair] = st
	}

	totalWeightedEdges := 0
	i := 0
	for pair, st := range edgeWeights {
		if err := ctxCheckEvery(ctx, i); err != nil {
			return nil, err
		}
		g.SetWeightedEdge(simple.WeightedEdge{
			F: simple.Node(pair[0]),
			T: simple.Node(pair[1]),
			W: st.weight,
		})
		totalWeightedEdges++
		i++
	}

	// Final cancellation gate before the (non-interruptible) Louvain pass.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Step 4: Run Louvain community detection.
	// Fixed seed (42) for deterministic results.
	src := rand.NewSource(42)
	reduced := community.Modularize(g, 1.0, rand.New(src))

	// Extract communities (each element is a slice of graph.Node with compact IDs).
	rawCommunities := reduced.Communities()

	// Build a filtered list: communities >= minSize, sorted descending by size.
	var commList []commEntry
	for i, c := range rawCommunities {
		if len(c) < args.MinSize {
			continue
		}
		cids := make([]int, len(c))
		for j, n := range c {
			cids[j] = int(n.ID())
		}
		commList = append(commList, commEntry{id: i, cids: cids})
	}
	sort.Slice(commList, func(i, j int) bool {
		return len(commList[i].cids) > len(commList[j].cids)
	})
	if len(commList) > args.Max {
		commList = commList[:args.Max]
	}

	// Step 5: Single-pass O(|edgeWeights|) community statistics enrichment.
	infos, err := buildCommunityInfos(ctx, commList, edgeWeights, nodeWeightedDeg, selfLoopCounts, snapshot.Nodes)
	if err != nil {
		return nil, err
	}

	// Global modularity Q.
	q := community.Q(g, rawCommunities, 1.0)

	// Step 6: Format output.
	var b strings.Builder

	b.WriteString("# Community Detection Report\n\n")
	if snapshot.Truncated {
		b.WriteString("Warning: graph snapshot was truncated (reached safety limit); community structure is approximate.\n\n")
	}
	b.WriteString(fmt.Sprintf("Total nodes: %d\n", len(snapshot.Nodes)))
	b.WriteString(fmt.Sprintf("Total edges (after filter, undirected): %d\n", totalWeightedEdges))
	b.WriteString(fmt.Sprintf("Communities found: %d (showing %d, min size %d)\n", len(rawCommunities), len(infos), args.MinSize))
	b.WriteString(fmt.Sprintf("Modularity Q: %.4f\n\n", q))

	for i, info := range infos {
		idx := i + 1
		b.WriteString(fmt.Sprintf("## Community %d (id=%d) — %d nodes, %d internal edges\n",
			idx, info.ID, info.Size, info.InternalEdges))

		if len(info.KindDist) > 0 {
			var kindParts []string
			for kind, cnt := range info.KindDist {
				kindParts = append(kindParts, fmt.Sprintf("%s:%d", kind, cnt))
			}
			sort.Strings(kindParts)
			b.WriteString(fmt.Sprintf("Kinds: %s\n", strings.Join(kindParts, ", ")))
		}

		if len(info.TopFiles) > 0 {
			b.WriteString(fmt.Sprintf("Top files: %s\n", strings.Join(info.TopFiles, ", ")))
		}

		if len(info.TopSymbols) > 0 {
			b.WriteString("Top symbols:\n")
			maxShow := 10
			if len(info.TopSymbols) < maxShow {
				maxShow = len(info.TopSymbols)
			}
			for _, s := range info.TopSymbols[:maxShow] {
				relFile := db.RelPath(workdir, s.File)
				b.WriteString(fmt.Sprintf("  %s (%s:%d  w=%.2f)\n", s.Name, relFile, s.Line, s.WeightedDegree))
			}
		}
		b.WriteString("\n")
	}

	return &CommunityResult{
		Content: []ContentItem{{Type: "text", Text: b.String()}},
	}, nil
}

// buildCommunityInfos computes statistics for all selected communities in a
// single pass over edgeWeights rather than scanning all snapshot edges once
// per community.
func buildCommunityInfos(ctx context.Context, commList []commEntry,
	edgeWeights map[[2]int64]edgePairStat, nodeWeightedDeg []float64,
	selfLoopCounts []int, nodes []db.Node) ([]CommunityInfo, error) {
	if len(commList) == 0 {
		return nil, ctx.Err()
	}

	commSlot := make([]int, len(nodes))
	for i := range commSlot {
		commSlot[i] = -1
	}
	internalCounts := make([]int, len(commList))
	for slot, ce := range commList {
		for _, cid := range ce.cids {
			commSlot[cid] = slot
			if selfLoopCounts != nil {
				internalCounts[slot] += selfLoopCounts[cid]
			}
		}
	}

	i := 0
	for pair, st := range edgeWeights {
		if err := ctxCheckEvery(ctx, i); err != nil {
			return nil, err
		}
		if s0 := commSlot[int(pair[0])]; s0 >= 0 && s0 == commSlot[int(pair[1])] {
			internalCounts[s0] += st.count
		}
		i++
	}

	infos := make([]CommunityInfo, len(commList))
	for slot, ce := range commList {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		infos[slot] = summarizeCommunity(ce.id, ce.cids, internalCounts[slot], nodeWeightedDeg, nodes)
	}
	return infos, nil
}

func summarizeCommunity(id int, cids []int, internalEdges int, nodeWeightedDeg []float64, nodes []db.Node) CommunityInfo {
	sort.Slice(cids, func(i, j int) bool {
		ci, cj := cids[i], cids[j]
		wi, wj := nodeWeightedDeg[ci], nodeWeightedDeg[cj]
		if wi != wj {
			return wi > wj
		}
		return nodes[ci].Name < nodes[cj].Name
	})

	topSymbols := make([]topSymbol, 0, len(cids))
	fileSet := make(map[string]int)
	kindDist := make(map[string]int)
	for _, cid := range cids {
		n := &nodes[cid]
		topSymbols = append(topSymbols, topSymbol{
			Name:           n.Name,
			File:           n.File,
			Line:           n.Line,
			WeightedDegree: nodeWeightedDeg[cid],
		})
		if n.File != "" {
			fileSet[n.File]++
		}
		if n.Kind != "" {
			kindDist[n.Kind]++
		}
	}

	type fileCnt struct {
		file string
		cnt  int
	}
	fcList := make([]fileCnt, 0, len(fileSet))
	for f, c := range fileSet {
		fcList = append(fcList, fileCnt{file: f, cnt: c})
	}
	sort.Slice(fcList, func(i, j int) bool {
		if fcList[i].cnt != fcList[j].cnt {
			return fcList[i].cnt > fcList[j].cnt
		}
		return fcList[i].file < fcList[j].file
	})
	topFiles := make([]string, 0, min(len(fcList), 5))
	for _, fc := range fcList {
		topFiles = append(topFiles, filepath.Base(fc.file))
		if len(topFiles) >= 5 {
			break
		}
	}

	return CommunityInfo{
		ID:            id,
		Size:          len(cids),
		InternalEdges: internalEdges,
		TopSymbols:    topSymbols,
		TopFiles:      topFiles,
		KindDist:      kindDist,
	}
}
