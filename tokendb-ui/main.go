package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	lexicalmarket "lexical-market"
	"tokendb-ui/delegation"
)

//go:embed templates/*.html static/*
var embeddedFS embed.FS

type appServer struct {
	lex                *Lexicon
	lmLex              *lexicalmarket.Lexicon
	retailStats        *lexicalmarket.RetailStatsIndex
	salesIndex         *lexicalmarket.SalesIndex
	reliabilityProfile *lexicalmarket.ReliabilityProfile
	enableRanges       bool
	stats              Statistics
	lexiconID          string
	defaultCfg         ParseConfig
	templates          map[string]*template.Template
	compMu             sync.Mutex
	compIndexes        map[string]*CompoundIndex
	delegStore         *delegation.Store
	delegCache         *LexDelegationCache
	delegMaxAge        time.Duration
	history            *History
}

type appraisalOptions struct {
	RetailStatsPath        string
	SalesPath              string
	ReliabilityProfilePath string
	EnableRanges           bool
}

type basePageData struct {
	Title             string
	ActiveTab         string
	LexiconID         string
	TokenCount        int
	MaxWordLen        int
	Stats             Statistics
	DelegationSummary delegation.IndexSummary
}

type parserPageData struct {
	basePageData
	Query        string
	Ext          string
	Profile      string
	K            int
	Delta        string
	HasResult    bool
	HasAppraisal bool
	Error        string
	FilterRaw    DelegationFilterRaw
	FilterError  string
	Analysis     TopKAnalysis
	Appraisal    lexicalmarket.AppraisalResult
	RetailByWord map[string]lexicalmarket.TokenRetailEvidence
}

type tokenPageData struct {
	basePageData
	Query              string
	Evidence           string
	RecognizedOnly     bool
	ViterbiOnly        bool
	MaxLen             string
	MaxCompCost        string
	FilterRaw          DelegationFilterRaw
	FilterError        string
	TotalBoth          int
	TotalGenerated     int
	HasCompoundMetrics bool
	CompoundMetrics    *CompoundTokenMetrics
	Detail             TokenDetail
	HistoryChart       *TrendChart
}

type trendsPageData struct {
	basePageData
	HistoryDir    string
	Snapshots     []SnapshotSummary
	VocabSeries   []VocabSeriesPoint
	VocabChart    *TrendChart
	From          string
	To            string
	MinDelta      uint16
	Limit         int
	Diff          *Diff
	VocabDelta    int
	HasVocabDelta bool
	LatestMedian  float64
	Error         string
}

type compoundsPageData struct {
	basePageData
	Anchor         string
	CompareB       string
	Profile        string
	Filter         string
	Op             string
	TopN           int
	FilterRaw      DelegationFilterRaw
	FilterError    string
	Index          *CompoundIndex
	TopAnchors     []*CompoundTokenMetrics
	HasMetrics     bool
	Metrics        *CompoundTokenMetrics
	AnchorMissing  bool
	Candidates     []CompoundCandidate
	HasDirectional bool
	Directional    CompoundDirectionalResult
}

type lexiconPageData struct {
	basePageData
	Query     string
	Mode      string
	MinCost   string
	MaxCost   string
	MinLen    string
	MaxLen    string
	Sort      string
	FilterRaw DelegationFilterRaw
	Error     string
	Page      LexiconPage
	FirstURL  string
	PrevURL   string
	NextURL   string
	LastURL   string
}

type delegationsPageData struct {
	basePageData
	Query       string
	Limit       int
	FilterRaw   DelegationFilterRaw
	FilterError string
	Result      DelegationExploreResult
}

type statisticsPageData struct {
	basePageData
}

type apiParseResponse struct {
	Input              string                       `json:"input"`
	Profile            string                       `json:"profile"`
	Complete           bool                         `json:"complete"`
	TotalCost          uint64                       `json:"total_cost"`
	InputDelegation    *delegation.DelegationResult `json:"input_delegation,omitempty"`
	Segments           []Segment                    `json:"segments"`
	Interpretations    []RankedInterpretation       `json:"interpretations"`
	RecognizedTokens   []RecognizedTokenInfo        `json:"recognized_tokens"`
	ComparableNames    []ComparableCandidate        `json:"comparable_names"`
	ExtendedCandidates []ExtendedCandidate          `json:"extended_candidates"`
	CoveragePct        float64                      `json:"coverage_pct"`
	UnknownFragments   []UnknownFragment            `json:"unknown_fragments"`
	DurationNs         int64                        `json:"duration_ns"`
}

func newAppServer(lex *Lexicon, cfg ...ParseConfig) (*appServer, error) {
	if lex == nil {
		return nil, errors.New("lexicon cannot be nil")
	}

	parseCfg := DefaultParseConfig()
	if len(cfg) > 0 {
		parseCfg = cfg[0]
	}

	funcMap := template.FuncMap{
		"fmtInt":      formatIntWithCommas,
		"fmtInt64":    func(n int64) string { return formatIntWithCommas(int(n)) },
		"fmtCost":     func(c uint16) string { return fmt.Sprintf("%.3f", float64(c)/1000.0) },
		"fmtCostShort": func(c uint16) string { return fmt.Sprintf("%.1f", float64(c)/1000.0) },
		"fmtCost64":   func(c uint64) string { return fmt.Sprintf("%.3f", float64(c)/1000.0) },
		"fmtCostF":    func(f float64) string { return fmt.Sprintf("%.3f", f) },
		"fmtMean":      func(f float64) string { return fmt.Sprintf("%.2f", f) },
		"fmtFloat2":    func(f float64) string { return fmt.Sprintf("%.2f", f) },
		"fmtUSD":       formatUSD,
		"fmtPct":       func(f float64) string { return fmt.Sprintf("%.1f%%", f) },
		"fmtRatePct":   func(f float64) string { return fmt.Sprintf("%.2f%%", f*100.0) },
		"fmtSigned":     func(f float64) string { return fmt.Sprintf("%+.3f", f) },
		"fmtSignedCost": func(m int) string { return fmt.Sprintf("%+.3f", float64(m)/1000.0) },
		"fmtSignedInt":  formatSignedIntWithCommas,
		"fmtDuration":   formatDuration,
		"join":          strings.Join,
		"runeLen":       func(s string) int { return utf8.RuneCountInString(s) },
		"sub":           func(a, b int) int { return a - b },
		"urlquery":      url.QueryEscape,
		"fmtDelegTip":   FormatDelegationTooltip,
		"hasZone":       func(m map[string]bool, z string) bool { return m != nil && m[z] },
	}

	pages := []string{"parser", "token", "compounds", "lexicon", "delegations", "statistics", "trends"}
	tmpls := make(map[string]*template.Template, len(pages))
	for _, name := range pages {
		t, err := template.New(name).Funcs(funcMap).ParseFS(
			embeddedFS,
			"templates/layout.html",
			"templates/"+name+".html",
		)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", name, err)
		}
		tmpls[name] = t
	}

	stats := ComputeStatistics(lex)
	lexID := lex.Metadata["lexicon_id"]
	if lexID == "" {
		lexID = "lexicon"
	}

	lmLex := lexicalmarket.NewLexiconFromCosts(lex.Costs, lex.Metadata)
	defaultStore, _ := delegation.OpenStore("", delegation.StoreOptions{
		ExpectedZones: loadZonesConfigFile(defaultPathIfExists("config/zones.txt", filepath.Join("..", "config", "zones.txt"))),
		MaxZoneAge:    delegation.DefaultMaxZoneAge,
		AllowMissing:  true,
	})

	return &appServer{
		lex:         lex,
		lmLex:       lmLex,
		stats:       stats,
		lexiconID:   lexID,
		defaultCfg:  parseCfg,
		templates:   tmpls,
		compIndexes: make(map[string]*CompoundIndex),
		delegStore:  defaultStore,
		delegCache:  &LexDelegationCache{},
		delegMaxAge: delegation.DefaultMaxZoneAge,
	}, nil
}

func (s *appServer) setDelegationStore(store *delegation.Store) {
	if store == nil {
		return
	}
	if s.delegStore != nil && s.delegStore != store {
		_ = s.delegStore.Close()
	}
	s.delegStore = store
	s.delegCache = &LexDelegationCache{}
}

func (s *appServer) setHistory(h *History) {
	s.history = h
}

func (s *appServer) getCompoundIndex(profile string) *CompoundIndex {
	prof := NormalizeParseProfile(profile)
	if prof == "unigram" {
		prof = "boundary"
	}
	s.compMu.Lock()
	if idx, ok := s.compIndexes[prof]; ok {
		s.compMu.Unlock()
		return idx
	}
	s.compMu.Unlock()

	built := BuildCompoundIndex(s.lex, prof)

	s.compMu.Lock()
	if existing, ok := s.compIndexes[prof]; ok {
		s.compMu.Unlock()
		return existing
	}
	s.compIndexes[prof] = built
	s.compMu.Unlock()
	return built
}

func (s *appServer) loadAppraisalData(opts appraisalOptions) error {
	if opts.RetailStatsPath != "" {
		if _, err := os.Stat(opts.RetailStatsPath); err == nil {
			rs, err := lexicalmarket.LoadRetailStatsCSV(opts.RetailStatsPath)
			if err != nil {
				return fmt.Errorf("load retail stats %q: %w", opts.RetailStatsPath, err)
			}
			s.retailStats = rs
			log.Printf("loaded retail stats %q: %d keywords", opts.RetailStatsPath, len(rs.ByKeyword))
		}
	}
	if opts.SalesPath != "" {
		si, err := lexicalmarket.LoadSalesFile(opts.SalesPath, s.lmLex)
		if err != nil {
			return fmt.Errorf("load sales %q: %w", opts.SalesPath, err)
		}
		s.salesIndex = si
		log.Printf("loaded historical sales %q: %d records", opts.SalesPath, len(si.Records))
	}
	if opts.ReliabilityProfilePath != "" {
		rp, err := lexicalmarket.LoadReliabilityProfile(opts.ReliabilityProfilePath)
		if err != nil {
			return fmt.Errorf("load reliability profile %q: %w", opts.ReliabilityProfilePath, err)
		}
		s.reliabilityProfile = rp
		log.Printf("loaded backtest reliability profile %q", opts.ReliabilityProfilePath)
	}
	s.enableRanges = opts.EnableRanges
	return nil
}

func (s *appServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleParser)
	mux.HandleFunc("GET /parse", s.handleParser)
	mux.HandleFunc("GET /token", s.handleToken)
	mux.HandleFunc("GET /compounds", s.handleCompounds)
	mux.HandleFunc("GET /lexicon", s.handleLexicon)
	mux.HandleFunc("GET /delegations", s.handleDelegations)
	mux.HandleFunc("GET /statistics", s.handleStatistics)
	mux.HandleFunc("GET /trends", s.handleTrends)
	mux.HandleFunc("GET /api/parse", s.handleAPIParse)
	mux.HandleFunc("GET /api/appraise", s.handleAPIAppraise)
	mux.HandleFunc("GET /api/token", s.handleAPIToken)
	mux.HandleFunc("GET /api/token/history", s.handleAPITokenHistory)
	mux.HandleFunc("GET /api/candidates", s.handleAPICandidates)
	mux.HandleFunc("GET /api/compounds", s.handleAPICompounds)
	mux.HandleFunc("GET /api/delegations", s.handleAPIDelegations)
	mux.HandleFunc("GET /api/statistics", s.handleAPIStatistics)
	mux.HandleFunc("GET /api/trends", s.handleAPITrends)
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.Handle("GET /static/", http.FileServer(http.FS(embeddedFS)))
	return mux
}

func (s *appServer) baseData(title, activeTab string) basePageData {
	return basePageData{
		Title:             title,
		ActiveTab:         activeTab,
		LexiconID:         s.lexiconID,
		TokenCount:        s.stats.UniqueTokens,
		MaxWordLen:        s.lex.MaxWordLen,
		Stats:             s.stats,
		DelegationSummary: s.delegStore.Summary(time.Now().UTC()),
	}
}

func (s *appServer) parseConfigFromRequest(r *http.Request) ParseConfig {
	cfg := s.defaultCfg
	qParams := r.URL.Query()
	if prof := strings.TrimSpace(qParams.Get("profile")); prof != "" {
		cfg = ApplyParseProfile(cfg, prof)
	}
	if cfg.Profile == "" {
		cfg.Profile = "unigram"
	}
	if kRaw := strings.TrimSpace(qParams.Get("k")); kRaw != "" {
		if k, err := strconv.Atoi(kRaw); err == nil && k >= 1 && k <= 50 {
			cfg.MaxInterpretations = k
		}
	}
	if dRaw := strings.TrimSpace(qParams.Get("delta")); dRaw != "" {
		if d, err := strconv.ParseFloat(dRaw, 64); err == nil && !math.IsNaN(d) && !math.IsInf(d, 0) && d >= 0 && d <= 50 {
			cfg.MaxCostDeltaMilli = uint64(math.Round(d * 1000.0))
		}
	}
	return cfg
}

func (s *appServer) handleParser(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	extParam := strings.TrimSpace(r.URL.Query().Get("ext"))
	if extParam == "" {
		extParam = lexicalmarket.DefaultExtension
	}
	cfg := s.parseConfigFromRequest(r)
	delFilter, delRaw, delFilterErr := ParseDelegationFilter(r)
	data := parserPageData{
		basePageData: s.baseData("Segmentation Explorer", "parser"),
		Query:        q,
		Ext:          extParam,
		Profile:      cfg.Profile,
		K:            cfg.MaxInterpretations,
		Delta:        fmt.Sprintf("%.1f", float64(cfg.MaxCostDeltaMilli)/1000.0),
		FilterRaw:    delRaw,
		FilterError:  delFilterErr,
		RetailByWord: make(map[string]lexicalmarket.TokenRetailEvidence),
	}

	if strings.TrimSpace(q) != "" {
		label, ext, _, splitErr := lexicalmarket.SplitDomainInput(q, extParam)
		if splitErr != nil {
			data.Error = splitErr.Error()
		} else {
			data.Ext = ext
			analysis, err := AnalyzeParseTopK(s.lex, &s.stats, label, cfg)
			if err != nil {
				data.Error = err.Error()
			} else {
				var dfPtr *DelegationFilter
				if delFilter.HasActiveFilters() {
					dfPtr = &delFilter
				}
				EnrichAndFilterTopKAnalysis(&analysis, s.delegStore, dfPtr, time.Now().UTC())
				data.HasResult = true
				data.Analysis = analysis
				app := s.runAppraisal(analysis, ext)
				data.HasAppraisal = true
				data.Appraisal = app
				for _, rk := range app.RetailKeywordData {
					data.RetailByWord[rk.Word] = rk
				}
			}
		}
	}

	s.renderHTML(w, "parser", data)
}

func (s *appServer) runAppraisal(analysis TopKAnalysis, ext string) lexicalmarket.AppraisalResult {
	snap := toParseSnapshot(analysis)
	signals := lexicalmarket.ExtractNameSignals(s.lmLex, snap, ext)
	return lexicalmarket.AppraiseDomain(s.lmLex, signals, s.retailStats, s.salesIndex, lexicalmarket.AppraisalOptions{
		AsOf:               time.Now().UTC(),
		MaxComps:           12,
		EnableRanges:       s.enableRanges,
		ReliabilityProfile: s.reliabilityProfile,
	})
}

func toParseSnapshot(analysis TopKAnalysis) lexicalmarket.ParseSnapshot {
	segs := make([]lexicalmarket.Segment, len(analysis.Optimal.Result.Segments))
	for i, seg := range analysis.Optimal.Result.Segments {
		segs[i] = lexicalmarket.Segment{
			Word:  seg.Word,
			Start: seg.Start,
			End:   seg.End,
			Cost:  seg.Cost,
		}
	}
	if !analysis.Optimal.Result.Complete {
		// For partial parses, pull matched token chunks from DisplayChunks.
		segs = segs[:0]
		for _, ch := range analysis.Optimal.DisplayChunks {
			if ch.Known {
				segs = append(segs, lexicalmarket.Segment{
					Word:  ch.Text,
					Start: ch.Start,
					End:   ch.End,
					Cost:  ch.Cost,
				})
			}
		}
	}
	interps := make([]lexicalmarket.Interpretation, len(analysis.Interpretations))
	for i, it := range analysis.Interpretations {
		toks := make([]lexicalmarket.Token, len(it.Tokens))
		for j, tk := range it.Tokens {
			toks[j] = lexicalmarket.Token{Word: tk.Word, Cost: tk.Cost}
		}
		iSegs := make([]lexicalmarket.Segment, len(it.Segments))
		for j, sg := range it.Segments {
			iSegs[j] = lexicalmarket.Segment{Word: sg.Word, Start: sg.Start, End: sg.End, Cost: sg.Cost}
		}
		interps[i] = lexicalmarket.Interpretation{
			Rank:          it.Rank,
			Tokens:        toks,
			Segments:      iSegs,
			TotalCost:     it.TotalCost,
			MeanCost:      it.MeanCost,
			CostDiffMilli: it.CostDiffMilli,
			CostDiff:      it.CostDiff,
		}
	}
	unknowns := make([]lexicalmarket.UnknownFragment, len(analysis.Optimal.UnknownFragments))
	for i, u := range analysis.Optimal.UnknownFragments {
		unknowns[i] = lexicalmarket.UnknownFragment{Text: u.Text, Start: u.Start, End: u.End}
	}
	extCands := make([]string, len(analysis.ExtendedCandidates))
	for i, ec := range analysis.ExtendedCandidates {
		extCands[i] = ec.Candidate
	}
	return lexicalmarket.ParseSnapshot{
		Input:              analysis.Optimal.Result.Input,
		Complete:           analysis.Optimal.Result.Complete,
		TotalCost:          analysis.Optimal.Result.TotalCost,
		Segments:           segs,
		Interpretations:    interps,
		CoveragePct:        analysis.Optimal.CoveragePct,
		UnknownFragments:   unknowns,
		ExtendedCandidates: extCands,
	}
}

func parseCandidateFilterFromRequest(r *http.Request) (CandidateFilter, string, string, string) {
	q := r.URL.Query()
	ev := normalizeCandidateEvidence(q.Get("evidence"))
	recOnly := q.Get("recognized_only") == "1" || q.Get("recognized_only") == "true" || q.Get("recognized_only") == "on"
	vitOnly := q.Get("viterbi_only") == "1" || q.Get("viterbi_only") == "true" || q.Get("viterbi_only") == "on"
	maxLenRaw := strings.TrimSpace(q.Get("max_len"))
	maxCostRaw := strings.TrimSpace(q.Get("max_comp_cost"))

	var errs []string
	maxLen, err := parseOptPositiveInt(maxLenRaw)
	if err != nil {
		errs = append(errs, "max_len: "+err.Error())
	}
	maxCost, err := ParseCostFilter(maxCostRaw)
	if err != nil {
		errs = append(errs, "max_comp_cost: "+err.Error())
	}

	return CandidateFilter{
		Evidence:       ev,
		RecognizedOnly: recOnly,
		ViterbiOnly:    vitOnly,
		MaxLength:      maxLen,
		MaxCompCost:    maxCost,
	}, maxLenRaw, maxCostRaw, strings.Join(errs, "; ")
}

func (s *appServer) handleToken(w http.ResponseWriter, r *http.Request) {
	word := r.URL.Query().Get("w")
	filter, maxLenRaw, maxCostRaw, filterErr := parseCandidateFilterFromRequest(r)
	delFilter, delRaw, delFilterErr := ParseDelegationFilter(r)
	if delFilterErr != "" {
		if filterErr != "" {
			filterErr += "; " + delFilterErr
		} else {
			filterErr = delFilterErr
		}
	}

	detail := InspectTokenWithFilter(s.lex, &s.stats, word, s.defaultCfg, filter)
	var dfPtr *DelegationFilter
	if delFilter.HasActiveFilters() || delFilter.Sort != "rank" {
		dfPtr = &delFilter
	}
	EnrichTokenDetailWithDelegation(&detail, s.delegStore, dfPtr, time.Now().UTC())

	title := "Token Explorer"
	if detail.Word != "" {
		title = "Token: " + detail.Word
	}

	bothCnt, genCnt := 0, 0
	for _, g := range detail.CandidateGroups {
		if g.PrefixObserved && g.SuffixObserved {
			bothCnt++
		} else {
			genCnt++
		}
	}

	var compMetrics *CompoundTokenMetrics
	if detail.InLexicon {
		compIdx := s.getCompoundIndex("boundary")
		compMetrics = compIdx.Tokens[detail.Word]
	}

	var histChart *TrendChart
	if s.history != nil && detail.Word != "" {
		if pts, err := s.history.WordTimeline(detail.Word); err == nil && len(pts) >= 2 {
			detail.History = pts
			histChart = BuildWordTimelineChart(detail.Word, pts)
		}
	}

	data := tokenPageData{
		basePageData:       s.baseData(title, "lexicon"),
		Query:              word,
		Evidence:           filter.Evidence,
		RecognizedOnly:     filter.RecognizedOnly,
		ViterbiOnly:        filter.ViterbiOnly,
		MaxLen:             maxLenRaw,
		MaxCompCost:        maxCostRaw,
		FilterRaw:          delRaw,
		FilterError:        filterErr,
		TotalBoth:          bothCnt,
		TotalGenerated:     genCnt,
		HasCompoundMetrics: compMetrics != nil,
		CompoundMetrics:    compMetrics,
		Detail:             detail,
		HistoryChart:       histChart,
	}
	s.renderHTML(w, "token", data)
}

func normalizeCompoundProfile(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "balanced":
		return "balanced"
	case "exact":
		return "exact"
	default:
		return "boundary"
	}
}

func normalizeCompoundFilter(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "observed", "generated", "bidirectional":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "all"
	}
}

func normalizeCompoundOp(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "observed", "permutation", "substitution", "cross_composition", "composition", "expansion", "reduction":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "all"
	}
}

func (s *appServer) handleCompounds(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	anchor := strings.ToLower(strings.TrimSpace(q.Get("anchor")))
	if anchor == "" {
		anchor = strings.ToLower(strings.TrimSpace(q.Get("w")))
	}
	compareB := strings.ToLower(strings.TrimSpace(q.Get("b")))
	profile := normalizeCompoundProfile(q.Get("profile"))
	filter := normalizeCompoundFilter(q.Get("filter"))
	op := normalizeCompoundOp(q.Get("op"))
	topN := 40
	if tRaw := strings.TrimSpace(q.Get("top")); tRaw != "" {
		if tv, err := strconv.Atoi(tRaw); err == nil && tv >= 5 && tv <= 200 {
			topN = tv
		}
	}
	delFilter, delRaw, delFilterErr := ParseDelegationFilter(r)

	idx := s.getCompoundIndex(profile)
	topLim := 20
	if len(idx.TopProd) < topLim {
		topLim = len(idx.TopProd)
	}

	title := "Compound Explorer"
	if anchor != "" {
		title = "Compounds: " + anchor
	}
	data := compoundsPageData{
		basePageData: s.baseData(title, "compounds"),
		Anchor:       anchor,
		CompareB:     compareB,
		Profile:      profile,
		Filter:       filter,
		Op:           op,
		TopN:         topN,
		FilterRaw:    delRaw,
		FilterError:  delFilterErr,
		Index:        idx,
		TopAnchors:   idx.TopProd[:topLim],
	}

	if anchor != "" {
		if m, ok := idx.Tokens[anchor]; ok {
			data.HasMetrics = true
			data.Metrics = m
			fetchTop := topN
			if delFilter.HasActiveFilters() || delFilter.Sort != "rank" {
				fetchTop = 500
			}
			cands := idx.Explore(anchor, CompoundExploreOptions{
				Profile: profile,
				Filter:  filter,
				Op:      op,
				TopN:    fetchTop,
			})
			data.Candidates = EnrichAndFilterCompoundCandidates(cands, s.delegStore, &delFilter, topN, time.Now().UTC())
			if compareB != "" {
				data.HasDirectional = true
				data.Directional = idx.DirectionalScore(anchor, compareB)
			}
		} else {
			data.AnchorMissing = true
		}
	}

	s.renderHTML(w, "compounds", data)
}

func (s *appServer) handleAPICompounds(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	anchor := strings.ToLower(strings.TrimSpace(q.Get("anchor")))
	if anchor == "" {
		anchor = strings.ToLower(strings.TrimSpace(q.Get("w")))
	}
	compareB := strings.ToLower(strings.TrimSpace(q.Get("b")))
	profile := normalizeCompoundProfile(q.Get("profile"))
	filter := normalizeCompoundFilter(q.Get("filter"))
	op := normalizeCompoundOp(q.Get("op"))
	topN := 50
	if tRaw := strings.TrimSpace(q.Get("top")); tRaw != "" {
		if tv, err := strconv.Atoi(tRaw); err == nil && tv >= 1 && tv <= 500 {
			topN = tv
		}
	}
	delFilter, _, delErr := ParseDelegationFilter(r)
	if delErr != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": delErr})
		return
	}

	idx := s.getCompoundIndex(profile)
	topLim := 20
	if len(idx.TopProd) < topLim {
		topLim = len(idx.TopProd)
	}

	resp := map[string]any{
		"profile":                  profile,
		"vocab_size":               idx.VocabSize,
		"total_boundary_compounds": idx.TotalBoundaryCompounds,
		"total_raw_compounds":      idx.TotalRawCompounds,
		"total_directed_edges":     idx.TotalDirectedEdges,
		"tri_compounds":            len(idx.Tris),
		"top_anchors":              idx.TopProd[:topLim],
	}
	if anchor != "" {
		m, ok := idx.Tokens[anchor]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"error":   fmt.Sprintf("anchor token %q not found in lexicon", anchor),
				"profile": profile,
			})
			return
		}
		fetchTop := topN
		if delFilter.HasActiveFilters() || delFilter.Sort != "rank" {
			fetchTop = 500
		}
		cands := idx.Explore(anchor, CompoundExploreOptions{
			Profile: profile,
			Filter:  filter,
			Op:      op,
			TopN:    fetchTop,
		})
		cands = EnrichAndFilterCompoundCandidates(cands, s.delegStore, &delFilter, topN, time.Now().UTC())
		resp["anchor"] = anchor
		resp["metrics"] = m
		resp["candidates"] = cands
		if compareB != "" {
			resp["directional"] = idx.DirectionalScore(anchor, compareB)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *appServer) handleLexicon(w http.ResponseWriter, r *http.Request) {
	qParams := r.URL.Query()
	queryStr := qParams.Get("q")
	mode := normalizeSearchMode(qParams.Get("mode"))
	sortBy := normalizeSortMode(qParams.Get("sort"))
	minCostRaw := strings.TrimSpace(qParams.Get("min_cost"))
	maxCostRaw := strings.TrimSpace(qParams.Get("max_cost"))
	minLenRaw := strings.TrimSpace(qParams.Get("min_len"))
	maxLenRaw := strings.TrimSpace(qParams.Get("max_len"))

	pageNum := 1
	if pRaw := strings.TrimSpace(qParams.Get("page")); pRaw != "" {
		if p, err := strconv.Atoi(pRaw); err == nil && p >= 1 {
			pageNum = p
		}
	}
	pageSize := 50
	if psRaw := strings.TrimSpace(qParams.Get("page_size")); psRaw != "" {
		if ps, err := strconv.Atoi(psRaw); err == nil && ps >= 10 && ps <= 500 {
			pageSize = ps
		}
	}

	var filterErrs []string
	minCost, err := ParseCostFilter(minCostRaw)
	if err != nil {
		filterErrs = append(filterErrs, "min_cost: "+err.Error())
	}
	maxCost, err := ParseCostFilter(maxCostRaw)
	if err != nil {
		filterErrs = append(filterErrs, "max_cost: "+err.Error())
	}
	minLen, err := parseOptPositiveInt(minLenRaw)
	if err != nil {
		filterErrs = append(filterErrs, "min_len: "+err.Error())
	}
	maxLen, err := parseOptPositiveInt(maxLenRaw)
	if err != nil {
		filterErrs = append(filterErrs, "max_len: "+err.Error())
	}
	delFilter, delRaw, delFilterErr := ParseDelegationFilter(r)
	if delFilterErr != "" {
		filterErrs = append(filterErrs, delFilterErr)
	}

	page := s.lex.FilterTokensWithDelegation(LexiconQuery{
		Query:    queryStr,
		Mode:     mode,
		MinCost:  minCost,
		MaxCost:  maxCost,
		MinLen:   minLen,
		MaxLen:   maxLen,
		Sort:     sortBy,
		Page:     pageNum,
		PageSize: pageSize,
	}, delFilter, s.delegStore, s.delegCache, time.Now().UTC())

	buildPageURL := func(targetPage int) string {
		vals := url.Values{}
		if queryStr != "" {
			vals.Set("q", queryStr)
		}
		if mode != "substring" {
			vals.Set("mode", mode)
		}
		if minCostRaw != "" {
			vals.Set("min_cost", minCostRaw)
		}
		if maxCostRaw != "" {
			vals.Set("max_cost", maxCostRaw)
		}
		if minLenRaw != "" {
			vals.Set("min_len", minLenRaw)
		}
		if maxLenRaw != "" {
			vals.Set("max_len", maxLenRaw)
		}
		if sortBy != "cost_asc" {
			vals.Set("sort", sortBy)
		}
		if pageSize != 50 {
			vals.Set("page_size", strconv.Itoa(pageSize))
		}
		for _, z := range delRaw.IncludeZones {
			vals.Add("inc_zone", z)
		}
		if delRaw.IncludeMode == "all" {
			vals.Set("inc_mode", "all")
		}
		for _, z := range delRaw.ExcludeZones {
			vals.Add("exc_zone", z)
		}
		if delRaw.MinZones != "" {
			vals.Set("min_zones", delRaw.MinZones)
		}
		if delRaw.MaxZones != "" {
			vals.Set("max_zones", delRaw.MaxZones)
		}
		if delRaw.Status != "" && delRaw.Status != "all" {
			vals.Set("del_status", delRaw.Status)
		}
		if delRaw.Prefix != "" {
			vals.Set("prefix", delRaw.Prefix)
		}
		if delRaw.Suffix != "" {
			vals.Set("suffix", delRaw.Suffix)
		}
		if targetPage > 1 {
			vals.Set("page", strconv.Itoa(targetPage))
		}
		enc := vals.Encode()
		if enc == "" {
			return "/lexicon"
		}
		return "/lexicon?" + enc
	}

	prevPage := page.Page - 1
	if prevPage < 1 {
		prevPage = 1
	}
	nextPage := page.Page + 1
	if nextPage > page.TotalPages {
		nextPage = page.TotalPages
	}

	data := lexiconPageData{
		basePageData: s.baseData("Lexicon Explorer", "lexicon"),
		Query:        queryStr,
		Mode:         mode,
		MinCost:      minCostRaw,
		MaxCost:      maxCostRaw,
		MinLen:       minLenRaw,
		MaxLen:       maxLenRaw,
		Sort:         sortBy,
		FilterRaw:    delRaw,
		Error:        strings.Join(filterErrs, "; "),
		Page:         page,
		FirstURL:     buildPageURL(1),
		PrevURL:      buildPageURL(prevPage),
		NextURL:      buildPageURL(nextPage),
		LastURL:      buildPageURL(page.TotalPages),
	}

	s.renderHTML(w, "lexicon", data)
}

func (s *appServer) handleDelegations(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	delFilter, delRaw, delFilterErr := ParseDelegationFilter(r)
	limit := 100
	if lRaw := strings.TrimSpace(r.URL.Query().Get("limit")); lRaw != "" {
		if lv, err := strconv.Atoi(lRaw); err == nil && lv >= 10 && lv <= 500 {
			limit = lv
		}
	}

	var result DelegationExploreResult
	if q != "" || delFilter.HasActiveFilters() {
		compIdx := s.getCompoundIndex("boundary")
		result = ExploreDelegationCandidates(s.lex, &s.stats, s.delegStore, compIdx, s.delegCache, DelegationExploreRequest{
			Query:  q,
			Filter: delFilter,
			Limit:  limit,
		})
	} else {
		result = DelegationExploreResult{
			Candidates: []DelegationCandidate{},
			Summary:    s.delegStore.Summary(time.Now().UTC()),
		}
	}

	title := "Delegation Explorer"
	if q != "" {
		title = "Delegations: " + q
	}
	data := delegationsPageData{
		basePageData: s.baseData(title, "delegations"),
		Query:        q,
		Limit:        limit,
		FilterRaw:    delRaw,
		FilterError:  delFilterErr,
		Result:       result,
	}
	s.renderHTML(w, "delegations", data)
}

func (s *appServer) handleAPIDelegations(w http.ResponseWriter, r *http.Request) {
	qParams := r.URL.Query()
	if handlesParam := qParams["handle"]; len(handlesParam) > 0 || qParams.Get("handles") != "" {
		var handles []string
		for _, h := range handlesParam {
			if strings.TrimSpace(h) != "" {
				handles = append(handles, h)
			}
		}
		if csv := strings.TrimSpace(qParams.Get("handles")); csv != "" {
			for _, h := range strings.Split(csv, ",") {
				if strings.TrimSpace(h) != "" {
					handles = append(handles, strings.TrimSpace(h))
				}
			}
		}
		refTime := time.Now().UTC()
		resMap := s.delegStore.InspectBatch(handles, refTime)
		ordered := make([]delegation.DelegationResult, 0, len(handles))
		for _, h := range handles {
			ordered = append(ordered, resMap[h])
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"results": ordered,
			"summary": s.delegStore.Summary(refTime),
		})
		return
	}

	q := strings.TrimSpace(qParams.Get("q"))
	delFilter, _, delFilterErr := ParseDelegationFilter(r)
	if delFilterErr != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": delFilterErr})
		return
	}
	limit := 100
	if lRaw := strings.TrimSpace(qParams.Get("limit")); lRaw != "" {
		if lv, err := strconv.Atoi(lRaw); err == nil && lv >= 1 && lv <= 500 {
			limit = lv
		}
	}

	compIdx := s.getCompoundIndex("boundary")
	result := ExploreDelegationCandidates(s.lex, &s.stats, s.delegStore, compIdx, s.delegCache, DelegationExploreRequest{
		Query:  q,
		Filter: delFilter,
		Limit:  limit,
	})
	writeJSON(w, http.StatusOK, result)
}

func (s *appServer) handleStatistics(w http.ResponseWriter, r *http.Request) {
	data := statisticsPageData{
		basePageData: s.baseData("Statistics", "statistics"),
	}
	s.renderHTML(w, "statistics", data)
}

type trendsRequest struct {
	from     string
	to       string
	minDelta uint16
	limit    int
}

func (s *appServer) resolveTrendsRequest(r *http.Request) (trendsRequest, []SnapshotSummary, []VocabSeriesPoint, *Diff, error) {
	req := trendsRequest{
		minDelta: defaultDiffMinDelta,
		limit:    defaultDiffLimit,
	}
	if s.history == nil {
		return req, nil, nil, nil, nil
	}
	snapshots, err := s.history.Snapshots()
	if err != nil {
		return req, nil, nil, nil, err
	}
	series := make([]VocabSeriesPoint, 0, len(snapshots))
	for _, snap := range snapshots {
		series = append(series, VocabSeriesPoint{
			Date:         snap.Date,
			UniqueTokens: snap.UniqueTokens,
			CostLevels:   snap.CostLevels,
			MeanCost:     snap.MeanCost,
			MedianCost:   snap.MedianCost,
		})
	}

	q := r.URL.Query()
	if rawDelta := strings.TrimSpace(q.Get("min_delta")); rawDelta != "" {
		v, err := strconv.ParseUint(rawDelta, 10, 16)
		if err != nil {
			return req, snapshots, series, nil, fmt.Errorf("invalid min_delta %q (expected 0..65535 milli)", rawDelta)
		}
		req.minDelta = uint16(v)
	}
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		v, err := strconv.Atoi(rawLimit)
		if err != nil || v < 1 || v > maxDiffLimit {
			return req, snapshots, series, nil, fmt.Errorf("invalid limit %q (expected 1..%d)", rawLimit, maxDiffLimit)
		}
		req.limit = v
	}

	req.from = strings.TrimSpace(q.Get("from"))
	req.to = strings.TrimSpace(q.Get("to"))

	if req.from == "" && req.to == "" {
		if len(snapshots) < 2 {
			return req, snapshots, series, nil, nil
		}
		req.from = snapshots[len(snapshots)-2].Date
		req.to = snapshots[len(snapshots)-1].Date
	} else if req.from == "" || req.to == "" {
		return req, snapshots, series, nil, errors.New("both from and to snapshot dates are required")
	}

	diff, err := s.history.Compare(req.from, req.to, req.minDelta, req.limit)
	if err != nil {
		return req, snapshots, series, nil, err
	}
	return req, snapshots, series, diff, nil
}

func (s *appServer) handleTrends(w http.ResponseWriter, r *http.Request) {
	req, snapshots, series, diff, err := s.resolveTrendsRequest(r)

	data := trendsPageData{
		basePageData: s.baseData("Lexicon Trends", "trends"),
		HistoryDir:   s.history.Dir(),
		Snapshots:    snapshots,
		VocabSeries:  series,
		VocabChart:   BuildVocabTrendChart(series),
		From:         req.from,
		To:           req.to,
		MinDelta:     req.minDelta,
		Limit:        req.limit,
		Diff:         diff,
	}
	if len(snapshots) >= 2 {
		data.HasVocabDelta = true
		data.VocabDelta = snapshots[len(snapshots)-1].UniqueTokens - snapshots[0].UniqueTokens
	}
	if len(snapshots) > 0 {
		data.LatestMedian = snapshots[len(snapshots)-1].MedianCost
	}
	if err != nil {
		data.Error = err.Error()
	}
	s.renderHTML(w, "trends", data)
}

func (s *appServer) handleAPITrends(w http.ResponseWriter, r *http.Request) {
	_, snapshots, series, diff, err := s.resolveTrendsRequest(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if snapshots == nil {
		snapshots = []SnapshotSummary{}
	}
	if series == nil {
		series = []VocabSeriesPoint{}
	}
	resp := map[string]any{
		"snapshot_count": len(snapshots),
		"snapshots":      snapshots,
		"vocab_series":   series,
		"diff":           diff,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *appServer) handleAPIParse(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	cfg := s.parseConfigFromRequest(r)
	delFilter, _, delErr := ParseDelegationFilter(r)
	if delErr != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": delErr})
		return
	}
	analysis, err := AnalyzeParseTopK(s.lex, &s.stats, q, cfg)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var dfPtr *DelegationFilter
	if delFilter.HasActiveFilters() {
		dfPtr = &delFilter
	}
	EnrichAndFilterTopKAnalysis(&analysis, s.delegStore, dfPtr, time.Now().UTC())

	segs := analysis.Optimal.Result.Segments
	if segs == nil {
		segs = []Segment{}
	}
	unknowns := analysis.Optimal.UnknownFragments
	if unknowns == nil {
		unknowns = []UnknownFragment{}
	}

	resp := apiParseResponse{
		Input:              analysis.Optimal.Result.Input,
		Profile:            cfg.Profile,
		Complete:           analysis.Optimal.Result.Complete,
		TotalCost:          analysis.Optimal.Result.TotalCost,
		InputDelegation:    analysis.InputDelegation,
		Segments:           segs,
		Interpretations:    analysis.Interpretations,
		RecognizedTokens:   analysis.RecognizedTokens,
		ComparableNames:    analysis.ComparableNames,
		ExtendedCandidates: analysis.ExtendedCandidates,
		CoveragePct:        analysis.Optimal.CoveragePct,
		UnknownFragments:   unknowns,
		DurationNs:         analysis.Duration.Nanoseconds(),
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *appServer) handleAPIAppraise(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	extParam := strings.TrimSpace(r.URL.Query().Get("ext"))
	if extParam == "" {
		extParam = lexicalmarket.DefaultExtension
	}
	label, ext, _, err := lexicalmarket.SplitDomainInput(q, extParam)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	cfg := s.parseConfigFromRequest(r)
	analysis, err := AnalyzeParseTopK(s.lex, &s.stats, label, cfg)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res := s.runAppraisal(analysis, ext)
	writeJSON(w, http.StatusOK, res)
}

func (s *appServer) handleAPIToken(w http.ResponseWriter, r *http.Request) {
	word := strings.TrimSpace(r.URL.Query().Get("w"))
	if word == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing token query parameter w"})
		return
	}
	filter, _, _, filterErr := parseCandidateFilterFromRequest(r)
	if filterErr != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": filterErr})
		return
	}
	delFilter, _, delErr := ParseDelegationFilter(r)
	if delErr != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": delErr})
		return
	}
	detail := InspectTokenWithFilter(s.lex, &s.stats, word, s.defaultCfg, filter)
	var dfPtr *DelegationFilter
	if delFilter.HasActiveFilters() || delFilter.Sort != "rank" {
		dfPtr = &delFilter
	}
	EnrichTokenDetailWithDelegation(&detail, s.delegStore, dfPtr, time.Now().UTC())
	if s.history != nil && detail.Word != "" {
		if pts, err := s.history.WordTimeline(detail.Word); err == nil && len(pts) >= 2 {
			detail.History = pts
		}
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *appServer) handleAPITokenHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawWord := strings.TrimSpace(q.Get("word"))
	if rawWord == "" {
		rawWord = strings.TrimSpace(q.Get("w"))
	}
	word := strings.ToLower(rawWord)
	if word == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing token query parameter word"})
		return
	}
	var pts []WordPoint
	if s.history != nil {
		loaded, err := s.history.WordTimeline(word)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		pts = loaded
	}
	if pts == nil {
		pts = []WordPoint{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"word":           word,
		"snapshot_count": len(pts),
		"history":        pts,
	})
}

func (s *appServer) handleAPICandidates(w http.ResponseWriter, r *http.Request) {
	anchor := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("w")))
	if anchor == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing anchor query parameter w"})
		return
	}
	filter, _, _, filterErr := parseCandidateFilterFromRequest(r)
	if filterErr != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": filterErr})
		return
	}
	delFilter, _, delErr := ParseDelegationFilter(r)
	if delErr != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": delErr})
		return
	}
	raw := GenerateCandidates(anchor, s.lex.Costs)
	if raw == nil {
		raw = []Candidate{}
	}
	groups := DiscoverCandidateGroups(s.lex, &s.stats, anchor, filter)
	var dfPtr *DelegationFilter
	if delFilter.HasActiveFilters() || delFilter.Sort != "rank" {
		dfPtr = &delFilter
	}
	groups = EnrichAndFilterCandidateGroups(groups, s.delegStore, dfPtr, time.Now().UTC())
	anchorCost, anchorKnown := s.lex.Costs[anchor]
	writeJSON(w, http.StatusOK, map[string]any{
		"anchor":           anchor,
		"anchor_in_lexicon": anchorKnown,
		"anchor_cost":      anchorCost,
		"raw_count":        len(raw),
		"group_count":      len(groups),
		"candidates":       raw,
		"groups":           groups,
	})
}

func (s *appServer) handleAPIStatistics(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.stats)
}

func (s *appServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	delSum := s.delegStore.Summary(time.Now().UTC())
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"lexicon_id":         s.lexiconID,
		"unique_tokens":      s.stats.UniqueTokens,
		"cost_levels":        s.stats.CostLevels,
		"delegation_summary": delSum,
	})
}

func (s *appServer) renderHTML(w http.ResponseWriter, name string, data any) {
	t, ok := s.templates[name]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", data); err != nil {
		log.Printf("template %s error: %v", name, err)
		http.Error(w, "internal rendering error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = buf.WriteTo(w)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		http.Error(w, "json encoding error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func parseOptPositiveInt(raw string) (*int, error) {
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return nil, fmt.Errorf("expected non-negative integer, got %q", raw)
	}
	return &v, nil
}

func formatIntWithCommas(n int) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var out []byte
	rem := len(s) % 3
	if rem > 0 {
		out = append(out, s[:rem]...)
	}
	for i := rem; i < len(s); i += 3 {
		if len(out) > 0 {
			out = append(out, ',')
		}
		out = append(out, s[i:i+3]...)
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

func formatSignedIntWithCommas(n int) string {
	if n > 0 {
		return "+" + formatIntWithCommas(n)
	}
	if n < 0 {
		return "-" + formatIntWithCommas(-n)
	}
	return "0"
}

func formatDuration(d time.Duration) string {
	if d < time.Microsecond {
		return fmt.Sprintf("%d ns", d.Nanoseconds())
	}
	if d < time.Millisecond {
		return fmt.Sprintf("%.1f µs", float64(d.Nanoseconds())/1000.0)
	}
	return fmt.Sprintf("%.2f ms", float64(d.Nanoseconds())/1e6)
}

func formatUSD(v float64) string {
	if v <= 0 {
		return "$0"
	}
	return "$" + formatIntWithCommas(int(math.Round(v)))
}

func defaultPathIfExists(candidates ...string) string {
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

func loadZonesConfigFile(path string) []string {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var zones []string
	for _, line := range strings.Split(string(data), "\n") {
		z := strings.TrimSpace(line)
		if z != "" && !strings.HasPrefix(z, "#") {
			zones = append(zones, z)
		}
	}
	return zones
}

func main() {
	lexPath := flag.String("lexicon", "lexicons/lex-2026-12-04.tsv.zst", "path to .tsv.zst or .tsv lexicon file")
	lexDir := flag.String("lexicon-dir", "", "directory containing dated lex-YYYY-MM-DD.tsv[.zst] snapshots (default: directory of -lexicon)")
	listenAddr := flag.String("listen", "127.0.0.1:8080", "HTTP listen address")
	maxK := flag.Int("max-k", DefaultMaxInterpretations, "default maximum Top-K interpretations")
	maxDelta := flag.Float64("max-cost-delta", 5.0, "default maximum cost above optimal")
	maxInputLen := flag.Int("max-input-len", DefaultMaxInputLen, "maximum domain label length in bytes")
	delegDBPath := flag.String("delegations", os.Getenv("TOKENDB_DELEGATIONS_DB"), "path to local read-only delegations.db")
	zonesConfigPath := flag.String("zones-config", defaultPathIfExists("config/zones.txt", filepath.Join("..", "config", "zones.txt")), "path to config/zones.txt")
	maxZoneAge := flag.Duration("max-zone-age", delegation.DefaultMaxZoneAge, "maximum snapshot age before zone coverage is treated as outdated")
	retailStatsPath := flag.String("retail-stats", os.Getenv("LEXICAL_MARKET_RETAIL_STATS"), "path to NameBio retailstats CSV")
	salesPath := flag.String("sales", os.Getenv("LEXICAL_MARKET_SALES_PATH"), "path to historical domain sales CSV or JSONL")
	profilePath := flag.String("reliability-profile", os.Getenv("LEXICAL_MARKET_RELIABILITY_PROFILE"), "path to backtest reliability_profile.json")
	enableRanges := flag.Bool("enable-ranges", false, "enable retail price range output without a backtest profile")
	flag.Parse()

	if *delegDBPath == "" {
		*delegDBPath = defaultPathIfExists("delegations.db", filepath.Join("..", "delegations.db"))
	}
	if *retailStatsPath == "" {
		*retailStatsPath = defaultPathIfExists(
			filepath.Join("..", "..", "retailstats_20261204.csv"),
			"/Users/user/data/Projects/retailstats_20261204.csv",
		)
	}

	start := time.Now()
	lex, err := LoadLexicon(*lexPath)
	if err != nil {
		log.Fatalf("failed to load lexicon %q: %v", *lexPath, err)
	}
	loadDur := time.Since(start)

	cfg := ParseConfig{
		MaxInterpretations: *maxK,
		MaxCostDeltaMilli:  uint64(math.Round(*maxDelta * 1000.0)),
		MaxInputLen:        *maxInputLen,
	}
	srvApp, err := newAppServer(lex, cfg)
	if err != nil {
		log.Fatalf("failed to initialize server: %v", err)
	}
	resolvedLexDir := strings.TrimSpace(*lexDir)
	if resolvedLexDir == "" {
		resolvedLexDir = filepath.Dir(*lexPath)
	}
	hist := NewHistory(resolvedLexDir, *lexPath, lex)
	if err := hist.Refresh(); err != nil {
		log.Printf("warning: failed to scan lexicon history dir %q: %v", resolvedLexDir, err)
	}
	srvApp.setHistory(hist)
	log.Printf("lexicon history %q: %d dated snapshot(s)", resolvedLexDir, hist.Count())
	delStore, err := delegation.OpenStore(*delegDBPath, delegation.StoreOptions{
		ExpectedZones: loadZonesConfigFile(*zonesConfigPath),
		MaxZoneAge:    *maxZoneAge,
		AllowMissing:  true,
	})
	if err != nil {
		log.Fatalf("failed to open delegation store %q: %v", *delegDBPath, err)
	}
	srvApp.delegMaxAge = *maxZoneAge
	srvApp.setDelegationStore(delStore)
	defer func() {
		_ = srvApp.delegStore.Close()
	}()
	delSum := delStore.Summary(time.Now().UTC())
	if delSum.Available {
		log.Printf("loaded delegations %q: %d handles, %d delegations across %d/%d zones (%d fresh)",
			*delegDBPath, delSum.TotalHandles, delSum.TotalDelegations, delSum.IndexedZones, len(delSum.Zones), delSum.FreshZones)
	} else {
		log.Printf("delegations.db not present; running with Unknown delegation coverage")
	}
	if err := srvApp.loadAppraisalData(appraisalOptions{
		RetailStatsPath:        *retailStatsPath,
		SalesPath:              *salesPath,
		ReliabilityProfilePath: *profilePath,
		EnableRanges:           *enableRanges,
	}); err != nil {
		log.Fatalf("failed to load appraisal data: %v", err)
	}

	log.Printf("loaded %s: %d tokens, %d cost levels, max_word_len=%d in %s",
		srvApp.lexiconID, srvApp.stats.UniqueTokens, srvApp.stats.CostLevels, lex.MaxWordLen, loadDur.Round(time.Millisecond))
	log.Printf("listening on http://%s", *listenAddr)

	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           srvApp.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			log.Fatalf("http server error: %v", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("graceful shutdown error: %v", err)
		}
	}
}
