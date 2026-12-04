package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestStatisticsCalculations(t *testing.T) {
	tsvConfirmed := strings.Join([]string{
		"# schema_version=1",
		"# lexicon_id=stat-test",
		"# cost_step=0.5",
		"# format=word\\tcost_milli",
		"aa\t6000",
		"bb\t7000",
		"ccc\t7000",
		"dddd\t9000",
	}, "\n")
	lex, err := LoadLexiconFromReader(strings.NewReader(tsvConfirmed))
	if err != nil {
		t.Fatal(err)
	}
	stats := ComputeStatistics(lex)
	if stats.UniqueTokens != 4 || stats.CostLevels != 3 {
		t.Fatalf("unexpected counts: %+v", stats)
	}
	if stats.MinCostMilli != 6000 || stats.MaxCostMilli != 9000 {
		t.Fatalf("unexpected min/max: %+v", stats)
	}
	if math.Abs(stats.MeanCost-7.25) > 1e-6 {
		t.Fatalf("expected mean 7.25, got %v", stats.MeanCost)
	}
	if math.Abs(stats.MedianCost-7.0) > 1e-6 {
		t.Fatalf("expected median 7.0, got %v", stats.MedianCost)
	}
	if stats.QuantizationMilli != 500 {
		t.Fatalf("expected quantization step 500, got %d", stats.QuantizationMilli)
	}
	if !stats.CostModelConfirmed || stats.ImpliedProbMass <= 0 {
		t.Fatalf("expected confirmed cost model with positive implied mass")
	}
	if len(stats.CostPercentiles) == 0 {
		t.Fatalf("expected populated cost percentiles")
	}
	if pct := stats.CostPercentile(6000); math.Abs(pct-25.0) > 1e-6 {
		t.Fatalf("expected 25.0%% percentile for 6000, got %v", pct)
	}

	detail := InspectToken(lex, &stats, "aa", DefaultParseConfig())
	if !detail.InLexicon || detail.CheaperCount != 0 || detail.CostlierCount != 3 {
		t.Fatalf("unexpected token detail: %+v", detail)
	}

	// Without confirmed cost model metadata, ImpliedProbMass must not be populated.
	tsvUnconfirmed := "# schema_version=1\naa\t6000\nbb\t8000\n"
	lex2, err := LoadLexiconFromReader(strings.NewReader(tsvUnconfirmed))
	if err != nil {
		t.Fatal(err)
	}
	stats2 := ComputeStatistics(lex2)
	if stats2.CostModelConfirmed || stats2.ImpliedProbMass != 0 {
		t.Fatalf("expected unconfirmed cost model, got confirmed=%v mass=%v", stats2.CostModelConfirmed, stats2.ImpliedProbMass)
	}
}

func TestStatisticsRealLexicon(t *testing.T) {
	path := "lexicons/lex-2026-12-04.tsv.zst"
	if _, err := os.Stat(path); err != nil {
		t.Skipf("real lexicon not present: %v", err)
	}
	lex, err := LoadLexicon(path)
	if err != nil {
		t.Fatal(err)
	}
	stats := ComputeStatistics(lex)
	if stats.UniqueTokens != 94956 || stats.CostLevels != 18 {
		t.Fatalf("unexpected summary: tokens=%d levels=%d", stats.UniqueTokens, stats.CostLevels)
	}
	if stats.MinCostMilli != 5500 || stats.MaxCostMilli != 14000 {
		t.Fatalf("unexpected min/max: %d/%d", stats.MinCostMilli, stats.MaxCostMilli)
	}
	if math.Abs(stats.MeanCost-12.873) > 0.001 {
		t.Fatalf("unexpected mean cost: %.6f", stats.MeanCost)
	}
	if math.Abs(stats.MedianCost-13.000) > 1e-6 {
		t.Fatalf("unexpected median cost: %.6f", stats.MedianCost)
	}
	if !stats.CostModelConfirmed || math.Abs(stats.ImpliedProbMass-0.826168) > 0.001 {
		t.Fatalf("unexpected implied mass: confirmed=%v mass=%f", stats.CostModelConfirmed, stats.ImpliedProbMass)
	}
}

func TestHTTPHandlersAndTemplates(t *testing.T) {
	lex := mustLoadSampleLexicon(t)
	srv, err := newAppServer(lex)
	if err != nil {
		t.Fatalf("newAppServer failed: %v", err)
	}
	handler := srv.routes()

	htmlPaths := []string{
		"/",
		"/parse?q=cloudtech",
		"/parse?q=cloudtechconsulting",
		"/parse?q=cloudxyztech",
		"/parse?q=bad.label",
		"/token?w=cloud",
		"/token?w=cloudtech",
		"/lexicon",
		"/lexicon?q=cloud&mode=prefix&min_cost=5500&max_cost=14000&sort=alpha_asc&page=1",
		"/statistics",
	}
	for _, p := range htmlPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned status %d", p, rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, "ZgotmplZ") {
			t.Fatalf("GET %s produced ZgotmplZ in rendered HTML", p)
		}
	}

	// API parse (complete)
	req := httptest.NewRequest(http.MethodGet, "/api/parse?q=cloudtech", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/parse returned %d", rec.Code)
	}
	var parseResp apiParseResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &parseResp); err != nil {
		t.Fatalf("decode /api/parse JSON: %v", err)
	}
	if !parseResp.Complete || parseResp.TotalCost != 13000 || len(parseResp.Segments) != 1 {
		t.Fatalf("unexpected /api/parse payload: %+v", parseResp)
	}

	// API parse (empty -> 400)
	reqBad := httptest.NewRequest(http.MethodGet, "/api/parse?q=", nil)
	recBad := httptest.NewRecorder()
	handler.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty /api/parse, got %d", recBad.Code)
	}

	// API token, statistics, health & CSS
	for _, p := range []string{"/api/token?w=cloud", "/api/statistics", "/health", "/static/style.css"} {
		r := httptest.NewRequest(http.MethodGet, p, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d", p, w.Code)
		}
	}
}
