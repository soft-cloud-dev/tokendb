package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"tokendb-ui/delegation"
)

func buildTestDelegationStore(t *testing.T) *delegation.Store {
	t.Helper()
	tmp := t.TempDir()
	domDir := filepath.Join(tmp, "domains")
	if err := os.MkdirAll(domDir, 0o700); err != nil {
		t.Fatal(err)
	}
	zonesCfg := filepath.Join(tmp, "zones.txt")
	if err := os.WriteFile(zonesCfg, []byte("biz\ncom\ngov\ninfo\nnet\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	today := time.Now().UTC().Format("2006-01-02")
	writeZone := func(z string, handles []string) delegation.ManifestZoneEntry {
		slices.Sort(handles)
		txt := filepath.Join(domDir, z+".txt")
		if err := os.WriteFile(txt, []byte(strings.Join(handles, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		zst := filepath.Join(domDir, z+".txt.zst")
		if out, err := exec.Command("zstd", "-q", "-f", "-o", zst, txt).CombinedOutput(); err != nil {
			t.Fatalf("zstd %s: %v (%s)", z, err, string(out))
		}
		_ = os.Remove(txt)
		return delegation.ManifestZoneEntry{
			Zone:             z,
			Filename:         z + ".txt.zst",
			SnapshotDate:     today,
			SOASerial:        "100",
			ValidationStatus: "validated",
			CoverageStatus:   "indexed",
			DomainCount:      int64(len(handles)),
		}
	}

	mf := delegation.DomainsetManifest{
		SchemaVersion: 1,
		SnapshotDate:  today,
		Zones: []delegation.ManifestZoneEntry{
			writeZone("biz", []string{"webcn"}),
			writeZone("com", []string{"cloud", "cloudtech", "cnweb", "web", "webcn", "xn--zrich-kva"}),
			writeZone("gov", []string{"cloud"}),
			writeZone("info", []string{"cnweb"}),
			writeZone("net", []string{"cloudtech", "webcn"}),
		},
	}
	mfBytes, _ := json.MarshalIndent(mf, "", "  ")
	if err := os.WriteFile(filepath.Join(domDir, "manifest.json"), mfBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmp, "delegations.db")
	if _, err := delegation.BuildIndex(delegation.BuildConfig{
		DomainsDir:      domDir,
		OutputPath:      dbPath,
		SnapshotDate:    today,
		ZonesConfigPath: zonesCfg,
	}); err != nil {
		t.Fatal(err)
	}

	st, err := delegation.OpenStore(dbPath, delegation.StoreOptions{
		ExpectedZones: []string{"biz", "com", "gov", "info", "net"},
		MaxZoneAge:    48 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestDelegationExplorerFilteringAndRanking(t *testing.T) {
	tsv := strings.Join([]string{
		"# schema_version=1",
		"# cost_step=0.5",
		"# format=word\\tcost_milli",
		"cn\t6500",
		"web\t6000",
		"tech\t7000",
		"cloud\t7500",
		"cloudtech\t13000",
		"cnweb\t10500",
		"webcn\t11000",
		"zürich\t12000",
	}, "\n")
	lex, err := LoadLexiconFromReader(strings.NewReader(tsv))
	if err != nil {
		t.Fatal(err)
	}
	stats := ComputeStatistics(lex)
	store := buildTestDelegationStore(t)
	compIdx := BuildCompoundIndex(lex, "boundary")
	cache := &LexDelegationCache{}

	// 1. Multi-token query "cn + web" surfaces cnweb (.com, .info) and webcn (.biz, .com, .net)
	// ranked with webcn (3 zones) before cnweb (2 zones).
	res := ExploreDelegationCandidates(lex, &stats, store, compIdx, cache, DelegationExploreRequest{
		Query: "cn + web",
		Limit: 50,
	})
	if len(res.Candidates) < 2 {
		t.Fatalf("expected >=2 candidates for cn + web, got %d", len(res.Candidates))
	}
	byName := make(map[string]DelegationCandidate)
	for _, c := range res.Candidates {
		byName[c.Candidate] = c
	}
	if byName["webcn"].Delegation == nil || !slices.Equal(byName["webcn"].Delegation.DelegatedZones, []string{"biz", "com", "net"}) {
		t.Fatalf("unexpected webcn delegation: %+v", byName["webcn"].Delegation)
	}
	if byName["cnweb"].Delegation == nil || !slices.Equal(byName["cnweb"].Delegation.DelegatedZones, []string{"com", "info"}) {
		t.Fatalf("unexpected cnweb delegation: %+v", byName["cnweb"].Delegation)
	}
	if res.Candidates[0].Candidate != "webcn" {
		t.Fatalf("expected webcn (3 zones) ranked first, got %s", res.Candidates[0].Candidate)
	}

	// 2. Include/Exclude zone filters: include .info AND exclude .biz -> matches cnweb only.
	filtered := ExploreDelegationCandidates(lex, &stats, store, compIdx, cache, DelegationExploreRequest{
		Query: "cn + web",
		Filter: DelegationFilter{
			IncludeZones: []string{"info"},
			IncludeMode:  "all",
			ExcludeZones: []string{"biz"},
			Status:       "delegated",
		},
	})
	if len(filtered.Candidates) != 1 || filtered.Candidates[0].Candidate != "cnweb" {
		t.Fatalf("expected only cnweb with inc=info exc=biz, got %+v", filtered.Candidates)
	}

	// 3. Zone count, token count, cost, prefix/suffix filters on lexicon browse.
	minZ := 2
	minTok := 1
	maxCost := uint16(11500)
	lexBrowse := ExploreDelegationCandidates(lex, &stats, store, compIdx, cache, DelegationExploreRequest{
		Filter: DelegationFilter{
			MinZones:  &minZ,
			MinTokens: &minTok,
			MaxCost:   &maxCost,
			Prefix:    "cn",
			Suffix:    "web",
		},
	})
	if len(lexBrowse.Candidates) != 1 || lexBrowse.Candidates[0].Candidate != "cnweb" {
		t.Fatalf("expected cnweb from affix/cost/zone filter, got %+v", lexBrowse.Candidates)
	}

	// 4. Not observed status filter (e.g. techcn generated from tech + cn).
	notObs := ExploreDelegationCandidates(lex, &stats, store, compIdx, cache, DelegationExploreRequest{
		Query: "tech + cn",
		Filter: DelegationFilter{
			Status: delegation.StatusNotObserved,
			Prefix: "tech",
		},
	})
	if len(notObs.Candidates) == 0 || notObs.Candidates[0].Candidate != "techcn" {
		t.Fatalf("expected techcn as not_observed, got %+v", notObs.Candidates)
	}
}

func TestHTTPDelegationEnrichmentAcrossViews(t *testing.T) {
	tsv := strings.Join([]string{
		"# schema_version=1",
		"# cost_step=0.5",
		"# format=word\\tcost_milli",
		"cn\t6500",
		"web\t6000",
		"tech\t7000",
		"cloud\t7500",
		"cloudtech\t13000",
		"techcloud\t14000",
		"cnweb\t10500",
		"webcn\t11000",
		"zürich\t12000",
	}, "\n")
	lex, err := LoadLexiconFromReader(strings.NewReader(tsv))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := newAppServer(lex)
	if err != nil {
		t.Fatal(err)
	}
	store := buildTestDelegationStore(t)
	srv.setDelegationStore(store)
	h := srv.routes()

	// HTML views must render cleanly without ZgotmplZ and show delegated zone pills.
	htmlPaths := []string{
		"/delegations",
		"/delegations?q=cn+%2B+web",
		"/delegations?inc_zone=com&del_status=delegated&sort=zones_desc",
		"/parse?q=cloudtech",
		"/token?w=web",
		"/compounds?anchor=web&b=tech",
		"/lexicon?inc_zone=com&del_status=delegated&sort=zones_desc",
		"/static/style.css",
	}
	for _, p := range htmlPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d", p, rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, "ZgotmplZ") {
			t.Fatalf("GET %s produced ZgotmplZ", p)
		}
		if p == "/delegations?q=cn+%2B+web" {
			if !strings.Contains(body, "cnweb") || !strings.Contains(body, ".info") || !strings.Contains(body, "Absence from a zone file") {
				t.Fatalf("GET %s missing expected delegation table content", p)
			}
			for _, cls := range []string{"label-inline", "tok-pill", "tok-sep", "zone-pill"} {
				if !strings.Contains(body, cls) {
					t.Fatalf("GET %s missing expected label class %q", p, cls)
				}
			}
		}
		if p == "/parse?q=cloudtech" {
			for _, cls := range []string{"kpi-val-zones", "zone-pill", "tok-pill", "tok-sep", "label-inline-end", "label-meta"} {
				if !strings.Contains(body, cls) {
					t.Fatalf("GET %s missing expected label class %q", p, cls)
				}
			}
		}
		if p == "/compounds?anchor=web&b=tech" && strings.Contains(body, "badge-ok") == false {
			t.Fatalf("GET %s missing badge-ok", p)
		}
	}

	// JSON API: /api/delegations batch handle lookup including IDN zürich -> xn--zrich-kva (.com).
	reqBatch := httptest.NewRequest(http.MethodGet, "/api/delegations?handles=cnweb,webcn,techcn,zürich", nil)
	recBatch := httptest.NewRecorder()
	h.ServeHTTP(recBatch, reqBatch)
	if recBatch.Code != http.StatusOK {
		t.Fatalf("GET /api/delegations batch status=%d", recBatch.Code)
	}
	var batchResp struct {
		Results []delegation.DelegationResult `json:"results"`
	}
	if err := json.Unmarshal(recBatch.Body.Bytes(), &batchResp); err != nil {
		t.Fatal(err)
	}
	if len(batchResp.Results) != 4 {
		t.Fatalf("expected 4 batch results, got %d", len(batchResp.Results))
	}
	if batchResp.Results[0].Status != delegation.StatusDelegated || !slices.Equal(batchResp.Results[0].DelegatedZones, []string{"com", "info"}) {
		t.Fatalf("unexpected cnweb API result: %+v", batchResp.Results[0])
	}
	if batchResp.Results[2].Status != delegation.StatusNotObserved {
		t.Fatalf("expected techcn not_observed, got %+v", batchResp.Results[2])
	}
	if batchResp.Results[3].Status != delegation.StatusDelegated || !slices.Equal(batchResp.Results[3].DelegatedZones, []string{"com"}) {
		t.Fatalf("expected zürich -> com, got %+v", batchResp.Results[3])
	}

	// JSON API: /api/parse includes input_delegation.
	reqParse := httptest.NewRequest(http.MethodGet, "/api/parse?q=cloudtech", nil)
	recParse := httptest.NewRecorder()
	h.ServeHTTP(recParse, reqParse)
	if recParse.Code != http.StatusOK {
		t.Fatalf("GET /api/parse status=%d", recParse.Code)
	}
	var parseResp apiParseResponse
	if err := json.Unmarshal(recParse.Body.Bytes(), &parseResp); err != nil {
		t.Fatal(err)
	}
	if parseResp.InputDelegation == nil || !slices.Equal(parseResp.InputDelegation.DelegatedZones, []string{"com", "net"}) {
		t.Fatalf("expected cloudtech input_delegation=[com net], got %+v", parseResp.InputDelegation)
	}

	// JSON API: /health includes delegation_summary.
	reqHealth := httptest.NewRequest(http.MethodGet, "/health", nil)
	recHealth := httptest.NewRecorder()
	h.ServeHTTP(recHealth, reqHealth)
	if recHealth.Code != http.StatusOK || !strings.Contains(recHealth.Body.String(), `"delegation_summary"`) {
		t.Fatalf("unexpected /health response: %s", recHealth.Body.String())
	}
}
