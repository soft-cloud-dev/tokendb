package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	lexicalmarket "lexical-market"
)

func TestParserAppraisalPanelAndAPI(t *testing.T) {
	lex := mustLoadSampleLexicon(t)
	srv, err := newAppServer(lex)
	if err != nil {
		t.Fatalf("newAppServer: %v", err)
	}

	// 1. Without historical sales loaded, /parse and /api/appraise show token evidence and Insufficient sales evidence.
	h := srv.routes()
	for _, p := range []string{"/parse?q=cloudtech.com", "/parse?q=cloud123tech.com", "/parse?q=cloudtech&ext=.com"} {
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
		if !strings.Contains(body, "Retail Appraisal") || !strings.Contains(body, "Insufficient sales evidence") {
			t.Fatalf("GET %s missing appraisal panel or insufficient evidence status", p)
		}
	}

	reqAPI := httptest.NewRequest(http.MethodGet, "/api/appraise?q=cloud123tech.com", nil)
	recAPI := httptest.NewRecorder()
	h.ServeHTTP(recAPI, reqAPI)
	if recAPI.Code != http.StatusOK {
		t.Fatalf("GET /api/appraise status=%d", recAPI.Code)
	}
	var res lexicalmarket.AppraisalResult
	if err := json.Unmarshal(recAPI.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode /api/appraise: %v", err)
	}
	if res.Domain != "cloud123tech.com" || res.Signals.Complete || res.Signals.CoveragePct != 75.0 {
		t.Fatalf("unexpected partial appraisal result: %+v", res)
	}
	if len(res.Signals.UnknownFragments) != 1 || res.Signals.UnknownFragments[0].Text != "123" {
		t.Fatalf("expected uncovered span 123, got %+v", res.Signals.UnknownFragments)
	}

	// 2. With historical sales loaded (ranges gated off by default until backtest validates),
	// ranked comps appear while price range remains withheld.
	srv.salesIndex = lexicalmarket.BuildSalesIndex([]lexicalmarket.RawSale{
		{Domain: "techcloud.com", Price: 9500, Date: time.Date(2025, 9, 1, 0, 0, 0, 0, time.UTC), Venue: "Afternic"},
		{Domain: "cloudconsulting.com", Price: 4200, Date: time.Date(2025, 8, 1, 0, 0, 0, 0, time.UTC), Venue: "Sedo"},
		{Domain: "consultingcloud.com", Price: 3600, Date: time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC), Venue: "Atom"},
	}, srv.lmLex)

	req2 := httptest.NewRequest(http.MethodGet, "/api/appraise?q=cloudtech.com", nil)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /api/appraise with sales status=%d", rec2.Code)
	}
	var res2 lexicalmarket.AppraisalResult
	if err := json.Unmarshal(rec2.Body.Bytes(), &res2); err != nil {
		t.Fatalf("decode /api/appraise 2: %v", err)
	}
	if len(res2.RankedComps) == 0 || res2.RankedComps[0].Domain != "techcloud.com" {
		t.Fatalf("expected techcloud.com #1 comp, got %+v", res2.RankedComps)
	}
	if res2.Estimate.ShowRange {
		t.Fatalf("expected price range to remain gated off before backtest validation: %+v", res2.Estimate)
	}

	// Verify HTML renders ranked sales cleanly.
	reqHTML := httptest.NewRequest(http.MethodGet, "/parse?q=cloudtech.com", nil)
	recHTML := httptest.NewRecorder()
	h.ServeHTTP(recHTML, reqHTML)
	if recHTML.Code != http.StatusOK || !strings.Contains(recHTML.Body.String(), "techcloud.com") {
		t.Fatalf("expected HTML appraisal panel to render techcloud.com comp")
	}
}
