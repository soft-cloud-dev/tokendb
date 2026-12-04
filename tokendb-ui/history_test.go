package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestLexiconFile(t *testing.T, dir, name string, lines []string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func makeLexHeader(id, costStep, kLex, kLexTwo string) []string {
	return []string{
		"# schema_version=1",
		"# lexicon_id=" + id,
		"# corpus_snapshot=test",
		"# corpus_zones=5",
		"# cost_step=" + costStep,
		"# k_lex=" + kLex,
		"# k_lex_two_char=" + kLexTwo,
		"# format=word\\tcost_milli",
	}
}

func TestHistoryDiscoveryAndVariantFiltering(t *testing.T) {
	dir := t.TempDir()

	for _, name := range []string{
		"lex-2026-12-04.tsv",
		"lex-2026-12-02.tsv",
		"lex-2026-12-02.tsv.zst",
		"lex-2026-12-04-milli.tsv.zst",
		"lex-2026-12-04-net.tsv.zst",
		"lex-2026-h2.tsv.gz",
		"lex-2026-13-01.tsv", // invalid month
		"notes.txt",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("# schema_version=1\naa\t6000\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Subdirectory matching pattern should also be ignored.
	if err := os.Mkdir(filepath.Join(dir, "lex-2026-12-05.tsv"), 0o700); err != nil {
		t.Fatal(err)
	}

	refs, err := DiscoverSnapshots(dir)
	if err != nil {
		t.Fatalf("DiscoverSnapshots failed: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("expected 2 snapshots, got %d: %+v", len(refs), refs)
	}
	if refs[0].Date != "2026-12-02" || refs[0].Format != "tsv.zst" {
		t.Fatalf("expected 2026-12-02 .tsv.zst preference, got %+v", refs[0])
	}
	if refs[1].Date != "2026-12-04" || refs[1].Format != "tsv" {
		t.Fatalf("expected 2026-12-04 .tsv, got %+v", refs[1])
	}
}

func TestHistoryCompareAndWordTimeline(t *testing.T) {
	dir := t.TempDir()

	day1 := append(makeLexHeader("lex-2026-12-01", "0.5", "25", "200"),
		"cloud\t6500",
		"data\t7000",
		"legacy\t9000",
		"stable\t8000",
		"tech\t7500",
	)
	day2 := append(makeLexHeader("lex-2026-12-02", "0.5", "25", "200"),
		"cloud\t6000",
		"data\t8500",
		"stable\t8000",
		// "tech" absent on day 2 (gap)
		"neural\t9500",
	)
	day3 := append(makeLexHeader("lex-2026-12-03", "0.5", "25", "200"),
		"ai\t7000",
		"cloud\t5500",
		"data\t8000",
		"neural\t8000",
		"stable\t8000",
		"tech\t6500", // returned at lower cost
	)

	writeTestLexiconFile(t, dir, "lex-2026-12-01.tsv", day1)
	writeTestLexiconFile(t, dir, "lex-2026-12-02.tsv", day2)
	p3 := writeTestLexiconFile(t, dir, "lex-2026-12-03.tsv", day3)

	primaryLex, err := LoadLexicon(p3)
	if err != nil {
		t.Fatal(err)
	}

	hist := NewHistory(dir, p3, primaryLex)
	sums, err := hist.Snapshots()
	if err != nil {
		t.Fatalf("Snapshots failed: %v", err)
	}
	if len(sums) != 3 {
		t.Fatalf("expected 3 summaries, got %d", len(sums))
	}
	if sums[0].UniqueTokens != 5 || sums[1].UniqueTokens != 4 || sums[2].UniqueTokens != 6 {
		t.Fatalf("unexpected token counts: %+v", sums)
	}

	// Compare day1 -> day3 with minDelta=1000
	diff, err := hist.Compare("2026-12-01", "2026-12-03", 1000, 50)
	if err != nil {
		t.Fatalf("Compare failed: %v", err)
	}
	if len(diff.Warnings) != 0 {
		t.Fatalf("expected no compatibility warnings, got %v", diff.Warnings)
	}
	if diff.AddedCount != 2 || diff.RemovedCount != 1 || diff.CommonTokens != 4 {
		t.Fatalf("unexpected diff counts: %+v", diff)
	}
	if diff.Added[0].Word != "ai" || diff.Added[1].Word != "neural" {
		t.Fatalf("unexpected added tokens: %+v", diff.Added)
	}
	if diff.Removed[0].Word != "legacy" {
		t.Fatalf("unexpected removed tokens: %+v", diff.Removed)
	}
	// Expected movers >= 1000: cloud (-1000), data (+1000), tech (-1000); stable (0) excluded
	if diff.MoverCount != 3 || len(diff.Movers) != 3 {
		t.Fatalf("expected 3 movers, got %d: %+v", diff.MoverCount, diff.Movers)
	}

	// Verify limit capping preserves total counts.
	diffCapped, err := hist.Compare("2026-12-01", "2026-12-03", 1000, 1)
	if err != nil {
		t.Fatalf("Compare capped failed: %v", err)
	}
	if diffCapped.AddedCount != 2 || len(diffCapped.Added) != 1 || len(diffCapped.Movers) != 1 {
		t.Fatalf("expected capped slices with intact totals, got %+v", diffCapped)
	}

	// Timeline with gap for "tech"
	tl, err := hist.WordTimeline("TECH")
	if err != nil {
		t.Fatalf("WordTimeline failed: %v", err)
	}
	if len(tl) != 3 {
		t.Fatalf("expected 3 timeline points, got %d", len(tl))
	}
	if !tl[0].Present || tl[0].CostMilli != 7500 || tl[0].HasDelta {
		t.Fatalf("unexpected day 1 point: %+v", tl[0])
	}
	if tl[1].Present || tl[1].HasDelta {
		t.Fatalf("expected day 2 absent gap, got %+v", tl[1])
	}
	if !tl[2].Present || tl[2].CostMilli != 6500 || !tl[2].HasDelta || tl[2].DeltaMilli != -1000 {
		t.Fatalf("expected day 3 delta -1000 vs day 1, got %+v", tl[2])
	}

	chart := BuildWordTimelineChart("tech", tl)
	if chart == nil || len(chart.Segments) != 0 {
		t.Fatalf("expected 0 line segments when isolated points are separated by gap, got %+v", chart)
	}
}

func TestHistoryParamMismatchAndInvalidDates(t *testing.T) {
	dir := t.TempDir()
	writeTestLexiconFile(t, dir, "lex-2026-12-01.tsv", append(makeLexHeader("lex-1", "0.5", "25", "200"), "aa\t6000"))
	writeTestLexiconFile(t, dir, "lex-2026-12-02.tsv", append(makeLexHeader("lex-2", "1.0", "50", "250"), "aa\t6000"))

	hist := NewHistory(dir, "", nil)
	diff, err := hist.Compare("2026-12-01", "2026-12-02", 1000, 50)
	if err != nil {
		t.Fatalf("Compare failed: %v", err)
	}
	if len(diff.Warnings) != 3 {
		t.Fatalf("expected 3 compatibility warnings (cost_step, k_lex, k_lex_two_char), got %d: %v", len(diff.Warnings), diff.Warnings)
	}

	for _, bad := range []string{"../etc/passwd", "2026-99-99", "2026-12-03", "today"} {
		if _, err := hist.Compare(bad, "2026-12-02", 1000, 50); err == nil {
			t.Fatalf("expected error for invalid/missing from date %q", bad)
		}
		if _, err := hist.Compare("2026-12-01", bad, 1000, 50); err == nil {
			t.Fatalf("expected error for invalid/missing to date %q", bad)
		}
	}
}

func TestHistoryLRUCacheEviction(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"2026-12-01", "2026-12-02", "2026-12-03", "2026-12-04"} {
		writeTestLexiconFile(t, dir, "lex-"+d+".tsv", append(makeLexHeader("lex-"+d, "0.5", "25", "200"), "cloud\t6000"))
	}
	hist := NewHistory(dir, "", nil)
	hist.maxCache = 2

	tl, err := hist.WordTimeline("cloud")
	if err != nil {
		t.Fatalf("WordTimeline failed: %v", err)
	}
	if len(tl) != 4 {
		t.Fatalf("expected 4 points, got %d", len(tl))
	}
	if hist.lruList.Len() != 2 {
		t.Fatalf("expected LRU cache size capped at 2, got %d", hist.lruList.Len())
	}
}

func TestTrendsHTTPHandlersSingleAndMultiDay(t *testing.T) {
	// 1. Single-snapshot empty state
	singleDir := t.TempDir()
	pSingle := writeTestLexiconFile(t, singleDir, "lex-2026-12-04.tsv", append(makeLexHeader("lex-2026-12-04", "0.5", "25", "200"), "cloud\t6000", "tech\t7000"))
	lexSingle, err := LoadLexicon(pSingle)
	if err != nil {
		t.Fatal(err)
	}
	srvSingle, err := newAppServer(lexSingle)
	if err != nil {
		t.Fatal(err)
	}
	srvSingle.setHistory(NewHistory(singleDir, pSingle, lexSingle))
	hSingle := srvSingle.routes()

	req := httptest.NewRequest(http.MethodGet, "/trends", nil)
	rec := httptest.NewRecorder()
	hSingle.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /trends single snapshot returned %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Waiting for Multi-Day History") || strings.Contains(body, "ZgotmplZ") {
		t.Fatalf("unexpected single-snapshot /trends HTML")
	}

	reqAPI := httptest.NewRequest(http.MethodGet, "/api/trends", nil)
	recAPI := httptest.NewRecorder()
	hSingle.ServeHTTP(recAPI, reqAPI)
	if recAPI.Code != http.StatusOK {
		t.Fatalf("GET /api/trends single snapshot returned %d", recAPI.Code)
	}
	var singlePayload struct {
		SnapshotCount int               `json:"snapshot_count"`
		Snapshots     []SnapshotSummary `json:"snapshots"`
		Diff          *Diff             `json:"diff"`
	}
	if err := json.Unmarshal(recAPI.Body.Bytes(), &singlePayload); err != nil {
		t.Fatal(err)
	}
	if singlePayload.SnapshotCount != 1 || len(singlePayload.Snapshots) != 1 || singlePayload.Diff != nil {
		t.Fatalf("unexpected single-snapshot /api/trends payload: %+v", singlePayload)
	}

	// 2. Multi-snapshot trends & token timeline
	multiDir := t.TempDir()
	writeTestLexiconFile(t, multiDir, "lex-2026-12-03.tsv", append(makeLexHeader("lex-2026-12-03", "0.5", "25", "200"),
		"cloud\t7000",
		"legacy\t8000",
		"tech\t7500",
	))
	pLatest := writeTestLexiconFile(t, multiDir, "lex-2026-12-04.tsv", append(makeLexHeader("lex-2026-12-04", "0.5", "25", "200"),
		"cloud\t5500",
		"neural\t9000",
		"tech\t7500",
	))
	lexLatest, err := LoadLexicon(pLatest)
	if err != nil {
		t.Fatal(err)
	}
	srvMulti, err := newAppServer(lexLatest)
	if err != nil {
		t.Fatal(err)
	}
	srvMulti.setHistory(NewHistory(multiDir, pLatest, lexLatest))
	hMulti := srvMulti.routes()

	for _, path := range []string{
		"/trends",
		"/trends?from=2026-12-03&to=2026-12-04&min_delta=1000",
		"/token?w=cloud",
	} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		hMulti.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d", path, w.Code)
		}
		b := w.Body.String()
		if strings.Contains(b, "ZgotmplZ") {
			t.Fatalf("GET %s produced ZgotmplZ", path)
		}
		if path == "/token?w=cloud" && !strings.Contains(b, "Cost History Across Snapshots") {
			t.Fatalf("expected Cost History section on /token?w=cloud")
		}
		if strings.HasPrefix(path, "/trends") && !strings.Contains(b, "neural") {
			t.Fatalf("expected added token 'neural' on %s", path)
		}
	}

	// API trends JSON shape
	rTrends := httptest.NewRequest(http.MethodGet, "/api/trends?from=2026-12-03&to=2026-12-04&min_delta=1000", nil)
	wTrends := httptest.NewRecorder()
	hMulti.ServeHTTP(wTrends, rTrends)
	if wTrends.Code != http.StatusOK {
		t.Fatalf("GET /api/trends returned %d", wTrends.Code)
	}
	var multiPayload struct {
		SnapshotCount int                `json:"snapshot_count"`
		Snapshots     []SnapshotSummary  `json:"snapshots"`
		VocabSeries   []VocabSeriesPoint `json:"vocab_series"`
		Diff          *Diff              `json:"diff"`
	}
	if err := json.Unmarshal(wTrends.Body.Bytes(), &multiPayload); err != nil {
		t.Fatal(err)
	}
	if multiPayload.SnapshotCount != 2 || len(multiPayload.VocabSeries) != 2 || multiPayload.Diff == nil {
		t.Fatalf("unexpected /api/trends payload: %+v", multiPayload)
	}
	if multiPayload.Diff.MoverCount != 1 || multiPayload.Diff.Movers[0].Word != "cloud" || multiPayload.Diff.Movers[0].DeltaMilli != -1500 {
		t.Fatalf("unexpected movers in /api/trends: %+v", multiPayload.Diff.Movers)
	}

	// Invalid date rejected with 400 on API
	rBad := httptest.NewRequest(http.MethodGet, "/api/trends?from=../bad&to=2026-12-04", nil)
	wBad := httptest.NewRecorder()
	hMulti.ServeHTTP(wBad, rBad)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad date, got %d", wBad.Code)
	}

	// /api/token/history?word=cloud and /api/token?w=cloud
	rTokHist := httptest.NewRequest(http.MethodGet, "/api/token/history?word=cloud", nil)
	wTokHist := httptest.NewRecorder()
	hMulti.ServeHTTP(wTokHist, rTokHist)
	if wTokHist.Code != http.StatusOK {
		t.Fatalf("GET /api/token/history returned %d", wTokHist.Code)
	}
	var tokHistPayload struct {
		Word          string      `json:"word"`
		SnapshotCount int         `json:"snapshot_count"`
		History       []WordPoint `json:"history"`
	}
	if err := json.Unmarshal(wTokHist.Body.Bytes(), &tokHistPayload); err != nil {
		t.Fatal(err)
	}
	if tokHistPayload.Word != "cloud" || tokHistPayload.SnapshotCount != 2 || len(tokHistPayload.History) != 2 {
		t.Fatalf("unexpected /api/token/history payload: %+v", tokHistPayload)
	}

	rTokHistMissing := httptest.NewRequest(http.MethodGet, "/api/token/history", nil)
	wTokHistMissing := httptest.NewRecorder()
	hMulti.ServeHTTP(wTokHistMissing, rTokHistMissing)
	if wTokHistMissing.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing word on /api/token/history, got %d", wTokHistMissing.Code)
	}

	rTok := httptest.NewRequest(http.MethodGet, "/api/token?w=cloud", nil)
	wTok := httptest.NewRecorder()
	hMulti.ServeHTTP(wTok, rTok)
	if wTok.Code != http.StatusOK {
		t.Fatalf("GET /api/token returned %d", wTok.Code)
	}
	var tokDetail TokenDetail
	if err := json.Unmarshal(wTok.Body.Bytes(), &tokDetail); err != nil {
		t.Fatal(err)
	}
	if len(tokDetail.History) != 2 {
		t.Fatalf("expected 2 history points on /api/token, got %d", len(tokDetail.History))
	}
}

func TestHistoryRealLexiconDirAndZstSummary(t *testing.T) {
	realDir := filepath.Join("..", "lexicons")
	if _, err := os.Stat(filepath.Join(realDir, "lex-2026-12-04.tsv.zst")); err != nil {
		t.Skipf("real lexicons dir not present: %v", err)
	}

	refs, err := DiscoverSnapshots(realDir)
	if err != nil {
		t.Fatalf("DiscoverSnapshots(%s) failed: %v", realDir, err)
	}
	if len(refs) != 1 || refs[0].Date != "2026-12-04" || refs[0].Format != "tsv.zst" {
		t.Fatalf("expected only 2026-12-04 tsv.zst snapshot (variants excluded), got %+v", refs)
	}

	sum, err := LoadLexiconSummary(refs[0])
	if err != nil {
		t.Fatalf("LoadLexiconSummary failed: %v", err)
	}
	if sum.UniqueTokens != 94956 || sum.CostLevels != 18 || sum.CostStep != "0.5" || sum.KLex != "25" {
		t.Fatalf("unexpected real summary: %+v", sum)
	}
}
