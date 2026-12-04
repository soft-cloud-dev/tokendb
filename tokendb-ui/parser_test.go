package main

import (
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
)

func TestViterbiSegmentationAndTieBreaking(t *testing.T) {
	tsv := strings.Join([]string{
		"# schema_version=1",
		"cloud\t7500",
		"tech\t6000",
		"consulting\t6500",
		"cloudtech\t13500", // exact tie with cloud (7500) + tech (6000) = 13500
	}, "\n")
	lex, err := LoadLexiconFromReader(strings.NewReader(tsv))
	if err != nil {
		t.Fatal(err)
	}

	// Tie-breaking should deterministically prefer the longer token ("cloudtech") over "cloud"+"tech".
	res, err := SegmentLabel(lex, "  CLOUDTECH ")
	if err != nil {
		t.Fatalf("SegmentLabel failed: %v", err)
	}
	if !res.Complete || res.TotalCost != 13500 || len(res.Segments) != 1 || res.Segments[0].Word != "cloudtech" {
		t.Fatalf("unexpected tie-break result: %+v", res)
	}

	res2, err := SegmentLabel(lex, "cloudtechconsulting")
	if err != nil {
		t.Fatal(err)
	}
	if !res2.Complete || res2.TotalCost != 20000 || len(res2.Segments) != 2 {
		t.Fatalf("unexpected segmentation: %+v", res2)
	}
	if res2.Segments[0].Start != 0 || res2.Segments[0].End != 9 || res2.Segments[1].Start != 9 || res2.Segments[1].End != 19 {
		t.Fatalf("unexpected offsets: %+v", res2.Segments)
	}
}

func TestViterbiIncompleteAndValidation(t *testing.T) {
	lex := mustLoadSampleLexicon(t)

	// Incomplete label returns Complete=false without arbitrary OOV penalty.
	res, err := SegmentLabel(lex, "cloudxyztech")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Complete || res.TotalCost != 0 || len(res.Segments) != 0 {
		t.Fatalf("expected incomplete empty result, got %+v", res)
	}

	// Diagnostic analysis exposes coverage and unknown fragments.
	analysis, err := AnalyzeParse(lex, "cloudxyztech")
	if err != nil {
		t.Fatalf("AnalyzeParse failed: %v", err)
	}
	if analysis.Result.Complete {
		t.Fatal("expected incomplete analysis")
	}
	if analysis.CoveredChars != 9 || len(analysis.UnknownFragments) != 1 || analysis.UnknownFragments[0].Text != "xyz" {
		t.Fatalf("unexpected unknown fragments/coverage: %+v", analysis)
	}

	// Invalid inputs rejected (including >63 bytes).
	tooLong := strings.Repeat("a", 64)
	for _, bad := range []string{"", "   ", "cloud.tech", "café", "hello world", tooLong} {
		if _, err := SegmentLabel(lex, bad); err == nil {
			t.Errorf("expected error for invalid input %q", bad)
		}
	}
}

func TestTopKViterbiAndComparableDiscovery(t *testing.T) {
	tsv := strings.Join([]string{
		"# schema_version=1",
		"# cost_step=0.5",
		"# format=word\\tcost_milli",
		"cloud\t7500",
		"tech\t6000",
		"cloudtech\t13000",
		"cloudservices\t13000",
		"fintech\t10500",
		"biotech\t9500",
		"cl\t12000",
		"oudtech\t12000", // sum 24000 -> exceeds opt 13000 + 5000 = 18000, must be pruned
	}, "\n")
	lex, err := LoadLexiconFromReader(strings.NewReader(tsv))
	if err != nil {
		t.Fatal(err)
	}
	stats := ComputeStatistics(lex)

	interps := lex.Parse("cloudtech", 10)
	if len(interps) != 2 {
		t.Fatalf("expected 2 interpretations within +5.0 delta, got %d: %+v", len(interps), interps)
	}
	if interps[0].TotalCost != 13000 || len(interps[0].Tokens) != 1 || interps[0].Tokens[0].Word != "cloudtech" {
		t.Fatalf("unexpected rank 1: %+v", interps[0])
	}
	if interps[1].TotalCost != 13500 || len(interps[1].Tokens) != 2 || interps[1].Tokens[0].Word != "cloud" || interps[1].Tokens[1].Word != "tech" {
		t.Fatalf("unexpected rank 2: %+v", interps[1])
	}

	analysis, err := AnalyzeParseTopK(lex, &stats, "cloudtech", DefaultParseConfig())
	if err != nil {
		t.Fatalf("AnalyzeParseTopK failed: %v", err)
	}
	if len(analysis.DAG.Nodes) != 3 || len(analysis.DAG.Edges) != 3 {
		t.Fatalf("unexpected DAG geometry: nodes=%d edges=%d", len(analysis.DAG.Nodes), len(analysis.DAG.Edges))
	}
	assertDAGLayoutInvariants(t, analysis.DAG)

	roles := make(map[string]string)
	for _, rt := range analysis.RecognizedTokens {
		roles[rt.Word] = rt.Role
	}
	if roles["cloudtech"] != "Compound" || roles["cloud"] != "Component" || roles["tech"] != "Component" {
		t.Fatalf("unexpected token roles: %+v", roles)
	}

	rels := make(map[string]string)
	for _, c := range analysis.ComparableNames {
		rels[c.Name] = c.Relationship
	}
	if rels["cloudservices"] != "Shared prefix" {
		t.Errorf("expected cloudservices shared prefix, got %q", rels["cloudservices"])
	}
	if rels["fintech"] != "Shared suffix" || rels["biotech"] != "Shared suffix" {
		t.Errorf("expected fintech/biotech shared suffix, got %v", rels)
	}
	if !strings.Contains(rels["techcloud"], "Reordered components") {
		t.Errorf("expected techcloud reordered candidate, got %q", rels["techcloud"])
	}
}

func TestSegmentRealLexicon(t *testing.T) {
	path := "lexicons/lex-2026-12-04.tsv.zst"
	if _, err := os.Stat(path); err != nil {
		t.Skipf("real lexicon not present: %v", err)
	}
	lex, err := LoadLexicon(path)
	if err != nil {
		t.Fatal(err)
	}

	res, err := SegmentLabel(lex, "cloudtechconsulting")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Complete {
		t.Fatal("expected complete segmentation for cloudtechconsulting")
	}
	// cloudtech (13000) + consulting (6500) = 19500 < cloud (7500) + tech (6000) + consulting (6500) = 20000
	if res.TotalCost != 19500 {
		t.Fatalf("expected total cost 19500, got %d (%+v)", res.TotalCost, res.Segments)
	}

	interps := lex.Parse("cloudtech", 10)
	if len(interps) != 2 || interps[0].TotalCost != 13000 || interps[1].TotalCost != 13500 {
		t.Fatalf("unexpected real-lexicon Top-K for cloudtech: %+v", interps)
	}
}

func assertDAGLayoutInvariants(t *testing.T, dag SegmentationDAG) {
	t.Helper()
	if len(dag.Edges) == 0 {
		return
	}

	posIdx := make(map[int]int, len(dag.Nodes))
	nodeByPos := make(map[int]DAGNode, len(dag.Nodes))
	for i, n := range dag.Nodes {
		posIdx[n.Pos] = i
		nodeByPos[n.Pos] = n
		if i > 0 && n.X-dag.Nodes[i-1].X < dag.NodeRadius*2+20 {
			t.Errorf("nodes %d and %d too close: dx=%d", dag.Nodes[i-1].Pos, n.Pos, n.X-dag.Nodes[i-1].X)
		}
	}

	// Verify spans cover consecutive nodes cleanly.
	if len(dag.Spans) != len(dag.Nodes)-1 {
		t.Errorf("expected %d spans, got %d", len(dag.Nodes)-1, len(dag.Spans))
	}
	for _, sp := range dag.Spans {
		if sp.Text != dag.Input[sp.Start:sp.End] {
			t.Errorf("span [%d:%d] text %q != %q", sp.Start, sp.End, sp.Text, dag.Input[sp.Start:sp.End])
		}
	}

	// Verify no pill overlaps any node circle, no same-lane pills overlap, no non-adjacent lane-0 edges,
	// and edge path endpoints clear node circles so arrowheads remain visible.
	for i, e := range dag.Edges {
		if e.Lane == 0 && posIdx[e.End] != posIdx[e.Start]+1 {
			t.Errorf("non-adjacent edge %q [%d,%d] placed on lane 0", e.Word, e.Start, e.End)
		}
		if e.PillH < 24 {
			t.Errorf("edge %q pill height %d < 24", e.Word, e.PillH)
		}
		if e.PillY < 0 || e.PillY+e.PillH > dag.SpanTrackY {
			t.Errorf("edge %q pill [%d..%d] outside graph vertical bounds [0..%d]", e.Word, e.PillY, e.PillY+e.PillH, dag.SpanTrackY)
		}

		for _, n := range dag.Nodes {
			if e.PillX < n.X+dag.NodeRadius+2 && e.PillX+e.PillW > n.X-dag.NodeRadius-2 &&
				e.PillY < n.Y+dag.NodeRadius+2 && e.PillY+e.PillH > n.Y-dag.NodeRadius-2 {
				t.Errorf("edge %q pill (%d..%d, %d..%d) overlaps node %d (%d, %d)",
					e.Word, e.PillX, e.PillX+e.PillW, e.PillY, e.PillY+e.PillH, n.Pos, n.X, n.Y)
			}
		}

		for j := i + 1; j < len(dag.Edges); j++ {
			o := dag.Edges[j]
			if e.Lane == o.Lane && e.PillX < o.PillX+o.PillW+4 && o.PillX < e.PillX+e.PillW+4 {
				t.Errorf("same-lane (%d) pills overlap: %q [%d..%d] and %q [%d..%d]",
					e.Lane, e.Word, e.PillX, e.PillX+e.PillW, o.Word, o.PillX, o.PillX+o.PillW)
			}
		}

		// Parse start/end coordinates from PathD ("M x y ...") and verify endpoint clears target node circle.
		parts := strings.Fields(e.PathD)
		if len(parts) < 6 {
			t.Fatalf("unexpected PathD %q for %q", e.PathD, e.Word)
		}
		var ex, ey float64
		if _, err := fmt.Sscanf(parts[len(parts)-2]+" "+parts[len(parts)-1], "%f %f", &ex, &ey); err != nil {
			t.Fatalf("failed to parse PathD end %q: %v", e.PathD, err)
		}
		endNode := nodeByPos[e.End]
		distToEnd := math.Hypot(ex-float64(endNode.X), ey-float64(endNode.Y))
		if distToEnd <= float64(dag.NodeRadius) {
			t.Errorf("edge %q endpoint (%.1f, %.1f) inside target node %d circle (dist=%.1f <= r=%d)",
				e.Word, ex, ey, endNode.Pos, distToEnd, dag.NodeRadius)
		}
	}
}

func TestSegmentationDAGLayoutInvariants(t *testing.T) {
	tsv := strings.Join([]string{
		"# schema_version=1",
		"international\t7000",
		"cloud\t7500",
		"hosting\t8500",
		"services\t6500",
		"platform\t8000",
		"fin\t9000",
		"tech\t6000",
		"fintech\t10500",
		"consulting\t6500",
		"a\t5000",
		"b\t5000",
		"ab\t9500",
		"c\t5000",
		"bc\t9500",
		"abc\t14000",
	}, "\n")
	lex, err := LoadLexiconFromReader(strings.NewReader(tsv))
	if err != nil {
		t.Fatal(err)
	}
	stats := ComputeStatistics(lex)

	for _, query := range []string{
		"internationalcloudhostingservicesplatform",
		"fintechconsulting",
		"abc",
	} {
		analysis, err := AnalyzeParseTopK(lex, &stats, query, DefaultParseConfig())
		if err != nil {
			t.Fatalf("AnalyzeParseTopK(%q) failed: %v", query, err)
		}
		assertDAGLayoutInvariants(t, analysis.DAG)
	}
}

func BenchmarkParseTopK(b *testing.B) {
	path := "lexicons/lex-2026-12-04.tsv.zst"
	lex, err := LoadLexicon(path)
	if err != nil {
		b.Skipf("real lexicon not present: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := lex.Parse("cloudtechconsulting", 10)
		if len(res) == 0 {
			b.Fatal("expected interpretations")
		}
	}
}

func BenchmarkSegmentShort(b *testing.B) {
	path := "lexicons/lex-2026-12-04.tsv.zst"
	lex, err := LoadLexicon(path)
	if err != nil {
		b.Skipf("real lexicon not present: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := SegmentLabel(lex, "cloudtechconsulting")
		if err != nil || !res.Complete {
			b.Fatalf("unexpected parse failure: %v %+v", err, res)
		}
	}
}

func BenchmarkSegmentLong(b *testing.B) {
	path := "lexicons/lex-2026-12-04.tsv.zst"
	lex, err := LoadLexicon(path)
	if err != nil {
		b.Skipf("real lexicon not present: %v", err)
	}
	input := "internationalcloudhostingservicesplatform"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := SegmentLabel(lex, input)
		if err != nil || !res.Complete {
			b.Fatalf("unexpected parse failure: %v %+v", err, res)
		}
	}
}
