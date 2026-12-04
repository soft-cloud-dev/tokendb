package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestGenerateCandidatesBidirectional(t *testing.T) {
	tsv := strings.Join([]string{
		"# schema_version=1",
		"# cost_step=0.5",
		"# format=word\\tcost_milli",
		"web\t6500",
		"app\t6000",
		"cn\t6500",
		"design\t6500",
		"er\t9500",
		"webapp\t11500",
		"appweb\t13000",
		"cnweb\t10500",
		"webdesign\t9500",
		"weber\t10000",
		"webweb\t14000", // self-reverse must be excluded
	}, "\n")
	lex, err := LoadLexiconFromReader(strings.NewReader(tsv))
	if err != nil {
		t.Fatal(err)
	}
	stats := ComputeStatistics(lex)

	cands := GenerateCandidates("web", lex.Costs)
	if len(cands) == 0 {
		t.Fatal("expected generated candidates")
	}
	for _, c := range cands {
		if c.Observed == "webweb" {
			t.Fatalf("expected webweb self-reverse to be excluded, got %+v", c)
		}
	}

	// Verify aggregated groups and separation of observed vs estimated cost.
	groups := DiscoverCandidateGroups(lex, &stats, "web", CandidateFilter{})
	byComp := make(map[string]CandidateGroup)
	for _, g := range groups {
		byComp[g.Component] = g
	}

	appG, ok := byComp["app"]
	if !ok || appG.Evidence != "Both observed" || !appG.PrefixObserved || !appG.SuffixObserved {
		t.Fatalf("expected app Both observed, got %+v", appG)
	}
	if appG.PrefixCost != 11500 || appG.SuffixCost != 13000 || appG.EstimatedSegCost != 12500 {
		t.Fatalf("unexpected app costs: %+v", appG)
	}

	cnG, ok := byComp["cn"]
	if !ok || cnG.Evidence != "Suffix observed" || cnG.PrefixObserved || !cnG.SuffixObserved {
		t.Fatalf("expected cn Suffix observed, got %+v", cnG)
	}
	if cnG.SuffixCost != 10500 || !cnG.HasEstimatedSegCost || cnG.EstimatedSegCost != 13000 {
		t.Fatalf("unexpected cn costs (expected 10.5 observed, 13.0 est): %+v", cnG)
	}
	if !cnG.ViterbiSupported {
		t.Fatalf("expected cnweb -> cn + web (13000 <= 10500 + 5000) to be ViterbiSupported")
	}

	// weber (10.0) vs web (6.5) + er (9.5) = 16.0 (> +5.0 delta), so ViterbiSupported must be false!
	erG, ok := byComp["er"]
	if !ok || erG.ViterbiSupported {
		t.Fatalf("expected weber not to be ViterbiSupported, got %+v", erG)
	}

	// Filters: both observed, generated only, viterbi_only, max_len, max_comp_cost
	bothOnly := DiscoverCandidateGroups(lex, &stats, "web", CandidateFilter{Evidence: "both"})
	if len(bothOnly) != 1 || bothOnly[0].Component != "app" {
		t.Fatalf("expected only app for both filter, got %+v", bothOnly)
	}
	genOnly := DiscoverCandidateGroups(lex, &stats, "web", CandidateFilter{Evidence: "generated"})
	if len(genOnly) != 3 {
		t.Fatalf("expected 3 generated-only components, got %d", len(genOnly))
	}
	maxLen := 5
	shortOnly := DiscoverCandidateGroups(lex, &stats, "web", CandidateFilter{MaxLength: &maxLen})
	for _, g := range shortOnly {
		if g.CandidateLength > 5 {
			t.Fatalf("max_len filter violated: %+v", g)
		}
	}
}

func TestExtendedCandidatesMechanisms(t *testing.T) {
	tsv := strings.Join([]string{
		"# schema_version=1",
		"web\t6500",
		"design\t6500",
		"studio\t8000",
		"hosting\t8500",
		"pro\t7000",
		"webdesign\t9500",
		"webhosting\t11000",
		"webstudio\t12000",
		"webdesignstudio\t14000",
	}, "\n")
	lex, err := LoadLexiconFromReader(strings.NewReader(tsv))
	if err != nil {
		t.Fatal(err)
	}
	stats := ComputeStatistics(lex)

	analysis, err := AnalyzeParseTopK(lex, &stats, "webdesign", DefaultParseConfig())
	if err != nil {
		t.Fatal(err)
	}
	mechs := make(map[string]bool)
	cands := make(map[string]ExtendedCandidate)
	for _, ec := range analysis.ExtendedCandidates {
		mechs[ec.Mechanism] = true
		cands[ec.Candidate] = ec
	}
	if !mechs["Permutation"] || !mechs["Component substitution"] || !mechs["Component insertion"] {
		t.Fatalf("missing expected extended mechanisms: %+v", mechs)
	}
	if ec, ok := cands["designweb"]; !ok || ec.Exists || ec.EstimatedCost != 13000 {
		t.Fatalf("expected unverified permutation designweb with est cost 13000, got %+v", ec)
	}
	if ec, ok := cands["webhosting"]; !ok || !ec.Exists || ec.ObservedCost != 11000 {
		t.Fatalf("expected observed substitution webhosting, got %+v", ec)
	}
}

func TestCandidateDiscoveryRealLexiconAndHTTP(t *testing.T) {
	path := "lexicons/lex-2026-12-04.tsv.zst"
	if _, err := os.Stat(path); err != nil {
		t.Skipf("real lexicon not present: %v", err)
	}
	lex, err := LoadLexicon(path)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := newAppServer(lex)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.routes()

	for _, p := range []string{
		"/token?w=web",
		"/token?w=web&evidence=both&recognized_only=1",
		"/parse?q=webdesign",
	} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d", p, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "ZgotmplZ") {
			t.Fatalf("GET %s produced ZgotmplZ", p)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/candidates?w=web&evidence=both", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/candidates returned %d", rec.Code)
	}
	var payload struct {
		Anchor     string           `json:"anchor"`
		GroupCount int              `json:"group_count"`
		Groups     []CandidateGroup `json:"groups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Anchor != "web" || payload.GroupCount == 0 {
		t.Fatalf("unexpected /api/candidates payload: %+v", payload)
	}
}
