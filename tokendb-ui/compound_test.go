package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestP2CompoundIndexAndExploration(t *testing.T) {
	tsv := strings.Join([]string{
		"# schema_version=1",
		"# cost_step=0.001",
		"# format=word\\tcost_milli",
		"web\t6000",
		"cloud\t6000",
		"app\t6500",
		"design\t7000",
		"hub\t7000",
		"lab\t7000",
		"weber\t10000",
		"webdesign\t12000",
		"webapp\t11500",
		"appweb\t12500",
		"webhub\t12000",
		"cloudapp\t12000",
		"cloudhub\t12000",
		"cloudlab\t12000",
		"designhub\t13000",
	}, "\n")
	lex, err := LoadLexiconFromReader(strings.NewReader(tsv))
	if err != nil {
		t.Fatal(err)
	}

	idx := BuildCompoundIndex(lex, "boundary")
	webM, ok := idx.Tokens["web"]
	if !ok {
		t.Fatal("expected web in compound index")
	}
	if webM.RightProd < 3 || webM.LeftProd != 1 {
		t.Fatalf("unexpected web productivity: L=%d R=%d", webM.LeftProd, webM.RightProd)
	}
	if webM.Directionality <= 0 || webM.Stance != "prefix-leaning" {
		t.Fatalf("expected prefix-leaning web, got D=%v stance=%s", webM.Directionality, webM.Stance)
	}
	if webM.BidirCount != 1 || webM.ReversalRate <= 0 {
		t.Fatalf("expected bidirectional appweb/webapp pair, got bidir=%d rev=%v", webM.BidirCount, webM.ReversalRate)
	}

	cands := idx.Explore("web", CompoundExploreOptions{
		Profile: "boundary",
		Filter:  "all",
		TopN:    100,
	})
	if len(cands) == 0 {
		t.Fatal("expected candidates for web")
	}

	byName := make(map[string]CompoundCandidate, len(cands))
	for _, c := range cands {
		byName[c.Name] = c
	}
	if c, ok := byName["webapp"]; !ok || !c.Observed || c.Op != CompOpObserved || !c.BidirectionalSupport {
		t.Fatalf("expected observed bidirectional webapp, got %+v", c)
	}
	if c, ok := byName["hubweb"]; !ok || c.Observed || c.Op != CompOpPermutation {
		t.Fatalf("expected generated permutation hubweb, got %+v", c)
	}
	if c, ok := byName["weblab"]; !ok || c.Observed {
		t.Fatalf("expected generated weblab, got %+v", c)
	}
	if c, ok := byName["webdesignhub"]; !ok || c.Observed || c.Op != CompOpExpansion {
		t.Fatalf("expected generated expansion webdesignhub, got %+v", c)
	}

	// Verify generated-only filter excludes observed items.
	genOnly := idx.Explore("web", CompoundExploreOptions{Profile: "boundary", Filter: "generated", TopN: 100})
	for _, c := range genOnly {
		if c.Observed {
			t.Fatalf("generated-only filter leaked observed item %+v", c)
		}
	}

	// Verify directional score antisymmetry: web (R>L, D>0) + hub (L>R, D<0) -> forward > 0.
	dir := idx.DirectionalScore("web", "hub")
	if dir.Score <= 0 || dir.PreferredOrder != "forward" {
		t.Fatalf("expected web+hub forward preference, got %+v", dir)
	}
	rev := idx.DirectionalScore("hub", "web")
	if rev.Score >= 0 || rev.PreferredOrder != "reverse" {
		t.Fatalf("expected hub+web reverse preference, got %+v", rev)
	}

	// Verify P0/P1 scoring profile changes split penalty cleanly.
	stats := ComputeStatistics(lex)
	cfgBound := ApplyParseProfile(DefaultParseConfig(), "boundary")
	aBound, err := AnalyzeParseTopK(lex, &stats, "webdesign", cfgBound)
	if err != nil {
		t.Fatal(err)
	}
	if len(aBound.Interpretations) != 2 || aBound.Interpretations[1].TotalCost != 15000 {
		t.Fatalf("expected split_pen=2000 on boundary profile (6000+7000+2000=15000), got %+v", aBound.Interpretations)
	}
}

func TestP2CompoundsUIAndAPI(t *testing.T) {
	lex := mustLoadSampleLexicon(t)
	srv, err := newAppServer(lex)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.routes()

	paths := []string{
		"/compounds",
		"/compounds?anchor=cloud&b=tech&profile=boundary",
		"/compounds?anchor=unknownword",
		"/token?w=cloud",
		"/parse?q=cloudtech&profile=balanced",
	}
	for _, p := range paths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d", p, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "ZgotmplZ") {
			t.Fatalf("GET %s produced ZgotmplZ", p)
		}
	}

	// /api/compounds JSON check
	req := httptest.NewRequest(http.MethodGet, "/api/compounds?anchor=cloud&b=tech&profile=boundary", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/compounds status=%d", rec.Code)
	}
	var payload struct {
		Profile                string                  `json:"profile"`
		Anchor                 string                  `json:"anchor"`
		TotalBoundaryCompounds uint64                  `json:"total_boundary_compounds"`
		Metrics                *CompoundTokenMetrics   `json:"metrics"`
		Candidates             []CompoundCandidate     `json:"candidates"`
		Directional            *CompoundDirectionalResult `json:"directional"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Profile != "boundary" || payload.Anchor != "cloud" || payload.Metrics == nil {
		t.Fatalf("unexpected /api/compounds payload: %+v", payload)
	}
	if payload.TotalBoundaryCompounds == 0 || len(payload.Candidates) == 0 || payload.Directional == nil {
		t.Fatalf("expected populated boundary compounds, candidates, and directional result: %+v", payload)
	}

	// /api/parse profile JSON check
	reqP := httptest.NewRequest(http.MethodGet, "/api/parse?q=cloudtech&profile=balanced", nil)
	recP := httptest.NewRecorder()
	h.ServeHTTP(recP, reqP)
	if recP.Code != http.StatusOK {
		t.Fatalf("GET /api/parse status=%d", recP.Code)
	}
	var pResp apiParseResponse
	if err := json.Unmarshal(recP.Body.Bytes(), &pResp); err != nil {
		t.Fatal(err)
	}
	if pResp.Profile != "balanced" || len(pResp.Interpretations) != 2 || pResp.Interpretations[1].TotalCost != 14500 {
		t.Fatalf("unexpected balanced /api/parse result: %+v", pResp)
	}
}

func TestP2CompoundsRealLexiconHTTP(t *testing.T) {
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

	req := httptest.NewRequest(http.MethodGet, "/compounds?anchor=web&b=app&profile=boundary&top=25", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET real /compounds status=%d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "ZgotmplZ") || !strings.Contains(body, "webapp") {
		t.Fatalf("expected clean rendered /compounds with webapp")
	}

	reqAPI := httptest.NewRequest(http.MethodGet, "/api/compounds?anchor=cloud&filter=generated&top=20", nil)
	recAPI := httptest.NewRecorder()
	h.ServeHTTP(recAPI, reqAPI)
	if recAPI.Code != http.StatusOK {
		t.Fatalf("GET real /api/compounds status=%d", recAPI.Code)
	}
	var payload struct {
		Candidates []CompoundCandidate `json:"candidates"`
	}
	if err := json.Unmarshal(recAPI.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Candidates) == 0 {
		t.Fatalf("expected non-empty generated candidates for cloud")
	}
	for _, c := range payload.Candidates {
		if c.Observed {
			t.Fatalf("expected generated-only candidate, got %+v", c)
		}
	}
}
