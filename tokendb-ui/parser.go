package main

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"tokendb-ui/delegation"
)

const (
	DefaultMaxInterpretations = 10
	DefaultMaxCostDeltaMilli  = uint64(5000)
	DefaultMaxInputLen        = 63
)

// Segment represents a single matched token span within the segmented input.
type Segment struct {
	Word  string `json:"word"`
	Start int    `json:"start"`
	End   int    `json:"end"`
	Cost  uint16 `json:"cost"`
	OOV   bool   `json:"oov,omitempty"`
}

// ParseResult holds the canonical optimal Viterbi segmentation output.
type ParseResult struct {
	Input     string    `json:"input"`
	Segments  []Segment `json:"segments"`
	TotalCost uint64    `json:"total_cost"`
	Complete  bool      `json:"complete"`
}

// Interpretation represents one complete segmentation path returned by Top-K Viterbi.
type Interpretation struct {
	Tokens    []Token `json:"tokens"`
	TotalCost uint64  `json:"total_cost"`
}

// RankedInterpretation augments an Interpretation with offsets and comparative metrics.
type RankedInterpretation struct {
	Rank          int       `json:"rank"`
	Tokens        []Token   `json:"tokens"`
	Segments      []Segment `json:"segments"`
	TotalCost     uint64    `json:"total_cost"`
	MeanCostMilli float64   `json:"mean_cost_milli"`
	MeanCost      float64   `json:"mean_cost"`
	CostDiffMilli uint64    `json:"cost_diff_milli"`
	CostDiff      float64   `json:"cost_diff"`
}

// ParseConfig controls Top-K Viterbi limits and scoring profile penalties.
type ParseConfig struct {
	Profile            string
	MaxInterpretations int
	MaxCostDeltaMilli  uint64
	MaxInputLen        int
	SplitPenMilli      uint64
	ShortPenMilli      uint64
	OOVEnabled         bool
	OOVBaseMilli       uint64
	OOVCharMilli       uint64
	MinOOVLen          int
}

// NormalizeParseProfile canonicalizes a scoring profile name ("unigram", "balanced", "balanced-oov", "boundary", "exact").
func NormalizeParseProfile(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "balanced":
		return "balanced"
	case "balanced-oov", "oov", "viterbi":
		return "balanced-oov"
	case "boundary":
		return "boundary"
	case "exact":
		return "exact"
	default:
		return "unigram"
	}
}

// ApplyParseProfile populates split/short/OOV penalties from a named scoring profile.
func ApplyParseProfile(cfg ParseConfig, profile string) ParseConfig {
	p := NormalizeParseProfile(profile)
	cfg.Profile = p
	switch p {
	case "balanced":
		cfg.SplitPenMilli = 1000
		cfg.ShortPenMilli = 0
		cfg.OOVEnabled = false
	case "balanced-oov":
		cfg.SplitPenMilli = 1000
		cfg.ShortPenMilli = 0
		cfg.OOVEnabled = true
		cfg.OOVBaseMilli = 8000
		cfg.OOVCharMilli = 3000
		cfg.MinOOVLen = 2
	case "boundary":
		cfg.SplitPenMilli = 2000
		cfg.ShortPenMilli = 0
		cfg.OOVEnabled = false
	case "exact":
		cfg.SplitPenMilli = 250
		cfg.ShortPenMilli = 0
		cfg.OOVEnabled = false
	default:
		cfg.Profile = "unigram"
		cfg.SplitPenMilli = 0
		cfg.ShortPenMilli = 0
		cfg.OOVEnabled = false
	}
	return cfg
}

// DefaultParseConfig returns the standard Top-K parser configuration.
func DefaultParseConfig() ParseConfig {
	return ParseConfig{
		Profile:            "unigram",
		MaxInterpretations: DefaultMaxInterpretations,
		MaxCostDeltaMilli:  DefaultMaxCostDeltaMilli,
		MaxInputLen:        DefaultMaxInputLen,
	}
}

// RecognizedTokenInfo describes a unique token appearing across plausible interpretations.
type RecognizedTokenInfo struct {
	Word           string  `json:"word"`
	Cost           uint16  `json:"cost"`
	Length         int     `json:"length"`
	CostPercentile float64 `json:"cost_percentile"`
	Role           string  `json:"role"`
}

// ComparableCandidate describes a structurally related name discovered from plausible components.
type ComparableCandidate struct {
	Name             string                       `json:"name"`
	SharedComponents []string                     `json:"shared_components"`
	Relationship     string                       `json:"relationship"`
	TokenOrder       string                       `json:"token_order"`
	InLexicon        bool                         `json:"in_lexicon"`
	Cost             uint16                       `json:"cost,omitempty"`
	CostPercentile   float64                      `json:"cost_percentile,omitempty"`
	Delegation       *delegation.DelegationResult `json:"delegation,omitempty"`
}

// DAGNode represents an active character boundary in the segmentation graph.
type DAGNode struct {
	Pos       int
	X         int
	Y         int
	IsStart   bool
	IsEnd     bool
	IsOptimal bool
	RanksAttr string
}

// DAGSpan represents the input substring between two adjacent active boundary nodes.
type DAGSpan struct {
	Start int
	End   int
	Text  string
	X1    int
	X2    int
	Width int
	MidX  int
}

// DAGEdge represents a directed token transition between two boundary nodes.
type DAGEdge struct {
	Start     int
	End       int
	Word      string
	Cost      uint16
	CostLabel string
	IsOptimal bool
	Ranks     []int
	RanksAttr string
	Lane      int
	PathD     string
	LabelX    int
	LabelY    int
	PillX     int
	PillY     int
	PillW     int
	PillH     int
}

// DAGRankOption summarizes one Top-K interpretation for interactive path filtering.
type DAGRankOption struct {
	Rank      int
	TotalCost uint64
	DeltaCost uint64
	Label     string
}

// SegmentationDAG holds precomputed SVG coordinates for rendering the segmentation graph.
type SegmentationDAG struct {
	Input           string
	Width           int
	Height          int
	BaseY           int
	SpanTrackY      int
	SpanTextY       int
	NodeRadius      int
	HasAlternatives bool
	Nodes           []DAGNode
	Spans           []DAGSpan
	Edges           []DAGEdge
	RankOptions     []DAGRankOption
}

// UnknownFragment represents a maximal contiguous span not covered by any lexicon token.
type UnknownFragment struct {
	Text  string `json:"text"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// DisplayChunk represents either a matched token or an unknown fragment in left-to-right order.
type DisplayChunk struct {
	Text  string
	Start int
	End   int
	Cost  uint16
	Known bool
}

// ParseAnalysis holds single-path optimal/diagnostic output for a label.
type ParseAnalysis struct {
	Result           ParseResult
	CoveragePct      float64
	CoveredChars     int
	UnknownFragments []UnknownFragment
	DisplayChunks    []DisplayChunk
	Duration         time.Duration
}

// TopKAnalysis holds Top-K interpretations, token summaries, comparable names, and DAG layout.
type TopKAnalysis struct {
	Optimal            ParseAnalysis
	Interpretations    []RankedInterpretation
	RecognizedTokens   []RecognizedTokenInfo
	ComparableNames    []ComparableCandidate
	ExtendedCandidates []ExtendedCandidate
	InputDelegation    *delegation.DelegationResult
	DAG                SegmentationDAG
	Duration           time.Duration
	Config             ParseConfig
}

var (
	errEmptyInput   = errors.New("domain label cannot be empty")
	errInvalidLabel = errors.New("input must be a normalized ASCII domain label (a-z, 0-9, -)")
)

// NormalizeASCIIDomainLabel trims whitespace, lowercases, and validates an ASCII domain label (<= 63 bytes).
func NormalizeASCIIDomainLabel(raw string) (string, error) {
	return normalizeASCIIDomainLabelWithLimit(raw, DefaultMaxInputLen)
}

func normalizeASCIIDomainLabelWithLimit(raw string, maxLen int) (string, error) {
	if maxLen <= 0 {
		maxLen = DefaultMaxInputLen
	}
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", errEmptyInput
	}
	if len(s) > maxLen {
		return "", fmt.Errorf("domain label exceeds maximum length of %d bytes", maxLen)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '-' {
			return "", errInvalidLabel
		}
	}
	return s, nil
}

// Parse returns up to k plausible complete segmentations ordered deterministically by total cost.
func (l *Lexicon) Parse(input string, k int) []Interpretation {
	cfg := DefaultParseConfig()
	if k > 0 {
		cfg.MaxInterpretations = k
	}
	ranked, _, err := parseTopKSegments(l, input, cfg)
	if err != nil || len(ranked) == 0 {
		return nil
	}
	out := make([]Interpretation, len(ranked))
	for i, r := range ranked {
		out[i] = Interpretation{
			Tokens:    r.Tokens,
			TotalCost: r.TotalCost,
		}
	}
	return out
}

// SegmentLabel runs integer-only Viterbi dynamic programming and returns the rank-1 optimal path.
func SegmentLabel(lex *Lexicon, raw string) (ParseResult, error) {
	if lex == nil {
		return ParseResult{}, errors.New("lexicon is nil")
	}
	s, err := NormalizeASCIIDomainLabel(raw)
	if err != nil {
		return ParseResult{}, err
	}

	n := len(s)
	cost := make([]uint64, n+1)
	prev := make([]int, n+1)
	reachable := make([]bool, n+1)
	reachable[0] = true
	for i := 1; i <= n; i++ {
		prev[i] = -1
	}

	maxLen := lex.MaxWordBytes
	if maxLen <= 0 {
		maxLen = lex.MaxWordLen
	}
	if maxLen > n {
		maxLen = n
	}

	for j := 1; j <= n; j++ {
		lo := 0
		if j > maxLen {
			lo = j - maxLen
		}
		for i := lo; i < j; i++ {
			if !reachable[i] {
				continue
			}
			w := s[i:j]
			c, ok := lex.Costs[w]
			if !ok {
				continue
			}
			cand := cost[i] + uint64(c)
			if !reachable[j] || cand < cost[j] {
				cost[j] = cand
				prev[j] = i
				reachable[j] = true
			}
		}
	}

	if !reachable[n] {
		return ParseResult{
			Input:     s,
			Segments:  []Segment{},
			TotalCost: 0,
			Complete:  false,
		}, nil
	}

	segs := make([]Segment, 0, n/2+1)
	for pos := n; pos > 0; {
		start := prev[pos]
		w := s[start:pos]
		segs = append(segs, Segment{
			Word:  w,
			Start: start,
			End:   pos,
			Cost:  lex.Costs[w],
		})
		pos = start
	}
	for l, r := 0, len(segs)-1; l < r; l, r = l+1, r-1 {
		segs[l], segs[r] = segs[r], segs[l]
	}

	return ParseResult{
		Input:     s,
		Segments:  segs,
		TotalCost: cost[n],
		Complete:  true,
	}, nil
}

type dpPath struct {
	totalCost uint64
	segments  []Segment
}

func compareDPPaths(a, b dpPath) int {
	if a.totalCost != b.totalCost {
		if a.totalCost < b.totalCost {
			return -1
		}
		return 1
	}
	if len(a.segments) != len(b.segments) {
		if len(a.segments) < len(b.segments) {
			return -1
		}
		return 1
	}
	for i := range a.segments {
		la := len(a.segments[i].Word)
		lb := len(b.segments[i].Word)
		if la != lb {
			if la > lb {
				return -1
			}
			return 1
		}
		if a.segments[i].Word != b.segments[i].Word {
			return strings.Compare(a.segments[i].Word, b.segments[i].Word)
		}
	}
	return 0
}

func parseTopKSegments(lex *Lexicon, raw string, cfg ParseConfig) ([]RankedInterpretation, string, error) {
	if lex == nil {
		return nil, "", errors.New("lexicon is nil")
	}
	if cfg.MaxInterpretations <= 0 {
		cfg.MaxInterpretations = DefaultMaxInterpretations
	}
	if cfg.MaxInputLen <= 0 {
		cfg.MaxInputLen = DefaultMaxInputLen
	}

	s, err := normalizeASCIIDomainLabelWithLimit(raw, cfg.MaxInputLen)
	if err != nil {
		return nil, "", err
	}

	n := len(s)
	k := cfg.MaxInterpretations
	dp := make([][]dpPath, n+1)
	dp[0] = []dpPath{{totalCost: 0, segments: nil}}

	maxWordLen := lex.MaxWordBytes
	if maxWordLen <= 0 {
		maxWordLen = lex.MaxWordLen
	}
	if maxWordLen > n {
		maxWordLen = n
	}

	type oovCand struct {
		key  int64
		pos  int
		path dpPath
	}
	var oovBest []oovCand
	oovBase := cfg.OOVBaseMilli
	oovChar := cfg.OOVCharMilli
	minOOV := cfg.MinOOVLen
	if cfg.OOVEnabled {
		if oovBase == 0 {
			oovBase = 8000
		}
		if oovChar == 0 {
			oovChar = 3000
		}
		if minOOV <= 0 {
			minOOV = 2
		}
	}

	for j := 1; j <= n; j++ {
		var cands []dpPath
		if cfg.OOVEnabled {
			if j >= minOOV {
				cj := j - minOOV
				if cj == 0 {
					oovBest = append(oovBest, oovCand{
						key:  int64(oovBase),
						pos:  0,
						path: dpPath{totalCost: 0, segments: nil},
					})
				} else {
					for _, prefix := range dp[cj] {
						if len(prefix.segments) == 0 || prefix.segments[len(prefix.segments)-1].OOV {
							continue
						}
						key := int64(prefix.totalCost) + int64(cfg.SplitPenMilli) + int64(oovBase) - int64(cj)*int64(oovChar)
						oovBest = append(oovBest, oovCand{
							key:  key,
							pos:  cj,
							path: prefix,
						})
					}
				}
				if len(oovBest) > k {
					slices.SortFunc(oovBest, func(a, b oovCand) int {
						if a.key != b.key {
							if a.key < b.key {
								return -1
							}
							return 1
						}
						return a.pos - b.pos
					})
					oovBest = oovBest[:k]
				}
			}
			for _, oc := range oovBest {
				c64 := oc.key + int64(j)*int64(oovChar)
				if c64 < 0 {
					c64 = 0
				}
				segs := make([]Segment, len(oc.path.segments)+1)
				copy(segs, oc.path.segments)
				segs[len(oc.path.segments)] = Segment{
					Word:  s[oc.pos:j],
					Start: oc.pos,
					End:   j,
					Cost:  0,
					OOV:   true,
				}
				cands = append(cands, dpPath{
					totalCost: uint64(c64),
					segments:  segs,
				})
			}
		}

		lo := 0
		if j > maxWordLen {
			lo = j - maxWordLen
		}
		for i := lo; i < j; i++ {
			if len(dp[i]) == 0 {
				continue
			}
			w := s[i:j]
			c, ok := lex.Costs[w]
			if !ok {
				continue
			}
			seg := Segment{Word: w, Start: i, End: j, Cost: c}
			shortPen := uint64(0)
			if cfg.ShortPenMilli > 0 && utf8.RuneCountInString(w) <= 2 {
				shortPen = cfg.ShortPenMilli
			}
			for _, prefix := range dp[i] {
				segs := make([]Segment, len(prefix.segments)+1)
				copy(segs, prefix.segments)
				segs[len(prefix.segments)] = seg
				splitPen := uint64(0)
				if len(prefix.segments) > 0 && cfg.SplitPenMilli > 0 {
					splitPen = cfg.SplitPenMilli
				}
				cands = append(cands, dpPath{
					totalCost: prefix.totalCost + uint64(c) + splitPen + shortPen,
					segments:  segs,
				})
			}
		}
		if len(cands) == 0 {
			continue
		}
		slices.SortFunc(cands, compareDPPaths)
		if len(cands) > k {
			cands = cands[:k]
		}
		dp[j] = cands
	}

	if len(dp[n]) == 0 {
		return []RankedInterpretation{}, s, nil
	}

	optCost := dp[n][0].totalCost
	out := make([]RankedInterpretation, 0, len(dp[n]))
	for _, p := range dp[n] {
		diff := p.totalCost - optCost
		if cfg.MaxCostDeltaMilli > 0 && diff > cfg.MaxCostDeltaMilli {
			continue
		}
		tokens := make([]Token, len(p.segments))
		for i, seg := range p.segments {
			tokens[i] = Token{Word: seg.Word, Cost: seg.Cost}
		}
		meanMilli := float64(p.totalCost) / float64(len(p.segments))
		out = append(out, RankedInterpretation{
			Rank:          len(out) + 1,
			Tokens:        tokens,
			Segments:      p.segments,
			TotalCost:     p.totalCost,
			MeanCostMilli: meanMilli,
			MeanCost:      meanMilli / 1000.0,
			CostDiffMilli: diff,
			CostDiff:      float64(diff) / 1000.0,
		})
	}
	return out, s, nil
}

// AnalyzeParse runs optimal segmentation and, if incomplete, computes maximal-coverage diagnostics.
func AnalyzeParse(lex *Lexicon, raw string) (ParseAnalysis, error) {
	startTime := time.Now()
	res, err := SegmentLabel(lex, raw)
	elapsed := time.Since(startTime)
	if err != nil {
		return ParseAnalysis{}, err
	}
	return buildParseAnalysis(lex, res, elapsed), nil
}

// AnalyzeParseTopK runs Top-K Viterbi, builds recognized token metrics, comparable names, and DAG layout.
func AnalyzeParseTopK(lex *Lexicon, stats *Statistics, raw string, cfg ParseConfig) (TopKAnalysis, error) {
	startTime := time.Now()
	interps, normalized, err := parseTopKSegments(lex, raw, cfg)
	if err != nil {
		return TopKAnalysis{}, err
	}
	parseDur := time.Since(startTime)

	var optAnalysis ParseAnalysis
	if len(interps) > 0 {
		hasOOV := false
		for _, seg := range interps[0].Segments {
			if seg.OOV {
				hasOOV = true
				break
			}
		}
		if hasOOV {
			knownSegs := make([]Segment, 0, len(interps[0].Segments))
			displayChunks := make([]DisplayChunk, 0, len(interps[0].Segments))
			unknowns := make([]UnknownFragment, 0)
			covered := 0
			for _, seg := range interps[0].Segments {
				if seg.OOV {
					unknowns = append(unknowns, UnknownFragment{
						Text:  seg.Word,
						Start: seg.Start,
						End:   seg.End,
					})
					displayChunks = append(displayChunks, DisplayChunk{
						Text:  seg.Word,
						Start: seg.Start,
						End:   seg.End,
						Known: false,
					})
				} else {
					knownSegs = append(knownSegs, seg)
					covered += len(seg.Word)
					displayChunks = append(displayChunks, DisplayChunk{
						Text:  seg.Word,
						Start: seg.Start,
						End:   seg.End,
						Cost:  seg.Cost,
						Known: true,
					})
				}
			}
			covPct := 0.0
			if len(normalized) > 0 {
				covPct = float64(covered) * 100.0 / float64(len(normalized))
			}
			optAnalysis = ParseAnalysis{
				Result: ParseResult{
					Input:     normalized,
					Segments:  knownSegs,
					TotalCost: interps[0].TotalCost,
					Complete:  false,
				},
				CoveragePct:      covPct,
				CoveredChars:     covered,
				UnknownFragments: unknowns,
				DisplayChunks:    displayChunks,
				Duration:         parseDur,
			}
		} else {
			res := ParseResult{
				Input:     normalized,
				Segments:  interps[0].Segments,
				TotalCost: interps[0].TotalCost,
				Complete:  true,
			}
			optAnalysis = buildParseAnalysis(lex, res, parseDur)
		}
	} else {
		res := ParseResult{
			Input:     normalized,
			Segments:  []Segment{},
			TotalCost: 0,
			Complete:  false,
		}
		optAnalysis = buildParseAnalysis(lex, res, parseDur)
	}
	recognized := buildRecognizedTokens(normalized, interps, stats)
	comparable := DiscoverComparableNames(lex, stats, normalized, interps, 24)
	extended := GenerateExtendedCandidates(lex, normalized, interps, 20)
	dag := buildSegmentationDAG(normalized, interps)

	return TopKAnalysis{
		Optimal:            optAnalysis,
		Interpretations:    interps,
		RecognizedTokens:   recognized,
		ComparableNames:    comparable,
		ExtendedCandidates: extended,
		DAG:                dag,
		Duration:           time.Since(startTime),
		Config:             cfg,
	}, nil
}

func buildParseAnalysis(lex *Lexicon, res ParseResult, elapsed time.Duration) ParseAnalysis {
	if res.Complete {
		chunks := make([]DisplayChunk, len(res.Segments))
		for i, seg := range res.Segments {
			chunks[i] = DisplayChunk{
				Text:  seg.Word,
				Start: seg.Start,
				End:   seg.End,
				Cost:  seg.Cost,
				Known: true,
			}
		}
		return ParseAnalysis{
			Result:           res,
			CoveragePct:      100.0,
			CoveredChars:     len(res.Input),
			UnknownFragments: []UnknownFragment{},
			DisplayChunks:    chunks,
			Duration:         elapsed,
		}
	}

	s := res.Input
	n := len(s)
	uncov := make([]int, n+1)
	pcost := make([]uint64, n+1)
	pprev := make([]int, n+1)
	isTok := make([]bool, n+1)

	maxLen := lex.MaxWordBytes
	if maxLen <= 0 {
		maxLen = lex.MaxWordLen
	}
	if maxLen > n {
		maxLen = n
	}

	for j := 1; j <= n; j++ {
		uncov[j] = uncov[j-1] + 1
		pcost[j] = pcost[j-1]
		pprev[j] = j - 1
		isTok[j] = false

		lo := 0
		if j > maxLen {
			lo = j - maxLen
		}
		for i := lo; i < j; i++ {
			w := s[i:j]
			c, ok := lex.Costs[w]
			if !ok {
				continue
			}
			candUncov := uncov[i]
			candCost := pcost[i] + uint64(c)
			if candUncov < uncov[j] || (candUncov == uncov[j] && candCost < pcost[j]) {
				uncov[j] = candUncov
				pcost[j] = candCost
				pprev[j] = i
				isTok[j] = true
			}
		}
	}

	revChunks := make([]DisplayChunk, 0, n)
	for pos := n; pos > 0; {
		prevPos := pprev[pos]
		if isTok[pos] {
			w := s[prevPos:pos]
			revChunks = append(revChunks, DisplayChunk{
				Text:  w,
				Start: prevPos,
				End:   pos,
				Cost:  lex.Costs[w],
				Known: true,
			})
		} else {
			if len(revChunks) > 0 && !revChunks[len(revChunks)-1].Known && revChunks[len(revChunks)-1].Start == pos {
				last := &revChunks[len(revChunks)-1]
				last.Start = prevPos
				last.Text = s[last.Start:last.End]
			} else {
				revChunks = append(revChunks, DisplayChunk{
					Text:  s[prevPos:pos],
					Start: prevPos,
					End:   pos,
					Known: false,
				})
			}
		}
		pos = prevPos
	}

	chunks := make([]DisplayChunk, len(revChunks))
	unknowns := make([]UnknownFragment, 0)
	for i := range revChunks {
		c := revChunks[len(revChunks)-1-i]
		chunks[i] = c
		if !c.Known {
			unknowns = append(unknowns, UnknownFragment{
				Text:  c.Text,
				Start: c.Start,
				End:   c.End,
			})
		}
	}

	covered := n - uncov[n]
	covPct := 0.0
	if n > 0 {
		covPct = float64(covered) * 100.0 / float64(n)
	}

	return ParseAnalysis{
		Result:           res,
		CoveragePct:      covPct,
		CoveredChars:     covered,
		UnknownFragments: unknowns,
		DisplayChunks:    chunks,
		Duration:         elapsed,
	}
}

func buildRecognizedTokens(input string, interps []RankedInterpretation, stats *Statistics) []RecognizedTokenInfo {
	if len(interps) == 0 {
		return []RecognizedTokenInfo{}
	}

	// Collect all distinct segment spans to classify Compound vs Component roles.
	type span struct {
		start int
		end   int
	}
	allSpans := make(map[span]struct{})
	seenWord := make(map[string]struct{})
	var orderedSegs []Segment

	for _, interp := range interps {
		for _, seg := range interp.Segments {
			if seg.OOV {
				continue
			}
			allSpans[span{seg.Start, seg.End}] = struct{}{}
			if _, ok := seenWord[seg.Word]; !ok {
				seenWord[seg.Word] = struct{}{}
				orderedSegs = append(orderedSegs, seg)
			}
		}
	}

	// Build map of token word -> spans it appears at.
	wordSpans := make(map[string][]span)
	for _, interp := range interps {
		for _, seg := range interp.Segments {
			if seg.OOV {
				continue
			}
			wordSpans[seg.Word] = append(wordSpans[seg.Word], span{seg.Start, seg.End})
		}
	}

	out := make([]RecognizedTokenInfo, 0, len(orderedSegs))
	for _, seg := range orderedSegs {
		hasSubSpan := false
		hasSuperSpan := false
		for _, ws := range wordSpans[seg.Word] {
			for other := range allSpans {
				if other == ws {
					continue
				}
				if other.start >= ws.start && other.end <= ws.end {
					hasSubSpan = true
				}
				if other.start <= ws.start && other.end >= ws.end {
					hasSuperSpan = true
				}
			}
		}

		role := "Component"
		if hasSubSpan && hasSuperSpan {
			role = "Compound / Component"
		} else if hasSubSpan || (seg.Start == 0 && seg.End == len(input) && len(interps) > 1) {
			role = "Compound"
		} else if len(interps) == 1 && len(interps[0].Tokens) == 1 {
			role = "Whole"
		}

		pct := 0.0
		if stats != nil {
			pct = stats.CostPercentile(seg.Cost)
		}

		out = append(out, RecognizedTokenInfo{
			Word:           seg.Word,
			Cost:           seg.Cost,
			Length:         utf8.RuneCountInString(seg.Word),
			CostPercentile: pct,
			Role:           role,
		})
	}
	return out
}

// DiscoverComparableNames uses components from all plausible segmentations to surface
// structurally related lexicon entries and reordered-component candidates.
func DiscoverComparableNames(lex *Lexicon, stats *Statistics, input string, interps []RankedInterpretation, limit int) []ComparableCandidate {
	if lex == nil || len(interps) == 0 {
		return []ComparableCandidate{}
	}
	if limit <= 0 {
		limit = 24
	}

	type accum struct {
		name         string
		shared       map[string]struct{}
		sharedList   []string
		relationship string
		tokenOrder   string
		inLexicon    bool
		cost         uint16
		priority     int // 0 = reordered in-lexicon, 1 = reordered candidate, 2 = prefix/suffix/shared
	}

	candidates := make(map[string]*accum)
	addCandidate := func(name string, shared []string, rel, order string, inLex bool, cost uint16, prio int) {
		if name == "" || name == input {
			return
		}
		ex, ok := candidates[name]
		if !ok {
			ex = &accum{
				name:         name,
				shared:       make(map[string]struct{}),
				relationship: rel,
				tokenOrder:   order,
				inLexicon:    inLex,
				cost:         cost,
				priority:     prio,
			}
			candidates[name] = ex
		} else if prio < ex.priority {
			ex.relationship = rel
			ex.tokenOrder = order
			ex.priority = prio
		}
		for _, sw := range shared {
			if _, seen := ex.shared[sw]; !seen {
				ex.shared[sw] = struct{}{}
				ex.sharedList = append(ex.sharedList, sw)
			}
		}
	}

	prefixes := make([]string, 0)
	suffixes := make([]string, 0)
	middles := make([]string, 0)
	seenPref := make(map[string]struct{})
	seenSuff := make(map[string]struct{})
	seenMid := make(map[string]struct{})

	for _, interp := range interps {
		toks := interp.Tokens
		if len(toks) == 0 {
			continue
		}
		if len(toks) >= 2 {
			// Generate component reorderings (reversed & pairwise adjacent swaps).
			words := make([]string, len(toks))
			for i, t := range toks {
				words[i] = t.Word
			}
			perms := generateReorderings(words)
			for _, permName := range perms {
				if permName == input {
					continue
				}
				c, inLex := lex.Costs[permName]
				prio := 1
				rel := "Reordered components (candidate)"
				if inLex {
					prio = 0
					rel = "Reordered components"
				}
				addCandidate(permName, words, rel, "Permuted", inLex, c, prio)
			}
		}

		// Skip full-input single token when collecting prefix/suffix components if alternatives exist,
		// or include it as secondary if it is the only interpretation.
		if len(toks) == 1 && len(interps) > 1 {
			continue
		}

		first := toks[0].Word
		if _, ok := seenPref[first]; !ok {
			seenPref[first] = struct{}{}
			prefixes = append(prefixes, first)
		}
		last := toks[len(toks)-1].Word
		if _, ok := seenSuff[last]; !ok {
			seenSuff[last] = struct{}{}
			suffixes = append(suffixes, last)
		}
		for i := 1; i < len(toks)-1; i++ {
			mid := toks[i].Word
			if _, ok := seenMid[mid]; !ok {
				seenMid[mid] = struct{}{}
				middles = append(middles, mid)
			}
		}
	}

	const perPatternCap = 8
	prefMatches := make(map[string][]Token, len(prefixes))
	suffMatches := make(map[string][]Token, len(suffixes))
	midMatches := make(map[string][]Token, len(middles))

	for _, t := range lex.Tokens {
		if t.Word == input {
			continue
		}
		for _, p := range prefixes {
			if len(t.Word) > len(p) && strings.HasPrefix(t.Word, p) {
				prefMatches[p] = append(prefMatches[p], t)
			}
		}
		for _, sf := range suffixes {
			if len(t.Word) > len(sf) && strings.HasSuffix(t.Word, sf) {
				suffMatches[sf] = append(suffMatches[sf], t)
			}
		}
		for _, m := range middles {
			if len(t.Word) > len(m) && strings.Contains(t.Word, m) {
				midMatches[m] = append(midMatches[m], t)
			}
		}
	}

	sortAndAdd := func(matches []Token, comp, rel, order string) {
		slices.SortFunc(matches, func(a, b Token) int {
			if a.Cost != b.Cost {
				return int(a.Cost) - int(b.Cost)
			}
			return strings.Compare(a.Word, b.Word)
		})
		n := len(matches)
		if n > perPatternCap {
			n = perPatternCap
		}
		for _, t := range matches[:n] {
			addCandidate(t.Word, []string{comp}, rel, order, true, t.Cost, 2)
		}
	}

	for _, p := range prefixes {
		sortAndAdd(prefMatches[p], p, "Shared prefix", "Prefix match")
	}
	for _, sf := range suffixes {
		sortAndAdd(suffMatches[sf], sf, "Shared suffix", "Suffix match")
	}
	for _, m := range middles {
		sortAndAdd(midMatches[m], m, "Shared component", "Contains component")
	}

	list := make([]ComparableCandidate, 0, len(candidates))
	for _, ac := range candidates {
		pct := 0.0
		if ac.inLexicon && stats != nil {
			pct = stats.CostPercentile(ac.cost)
		}
		list = append(list, ComparableCandidate{
			Name:             ac.name,
			SharedComponents: ac.sharedList,
			Relationship:     ac.relationship,
			TokenOrder:       ac.tokenOrder,
			InLexicon:        ac.inLexicon,
			Cost:             ac.cost,
			CostPercentile:   pct,
		})
	}

	slices.SortFunc(list, func(a, b ComparableCandidate) int {
		if a.InLexicon != b.InLexicon {
			if a.InLexicon {
				return -1
			}
			return 1
		}
		if len(a.SharedComponents) != len(b.SharedComponents) {
			return len(b.SharedComponents) - len(a.SharedComponents)
		}
		if a.InLexicon && b.InLexicon && a.Cost != b.Cost {
			return int(a.Cost) - int(b.Cost)
		}
		return strings.Compare(a.Name, b.Name)
	})

	if len(list) > limit {
		list = list[:limit]
	}
	return list
}

func generateReorderings(words []string) []string {
	if len(words) < 2 {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(parts []string) {
		joined := strings.Join(parts, "")
		if _, ok := seen[joined]; !ok {
			seen[joined] = struct{}{}
			out = append(out, joined)
		}
	}

	rev := make([]string, len(words))
	for i := range words {
		rev[i] = words[len(words)-1-i]
	}
	add(rev)

	if len(words) > 2 {
		for i := 0; i < len(words)-1; i++ {
			swapped := make([]string, len(words))
			copy(swapped, words)
			swapped[i], swapped[i+1] = swapped[i+1], swapped[i]
			add(swapped)
		}
	}
	return out
}

func formatEdgeCostShort(costMilli uint16) string {
	if costMilli%1000 == 0 {
		return fmt.Sprintf("%.1f", float64(costMilli)/1000.0)
	}
	s := fmt.Sprintf("%.3f", float64(costMilli)/1000.0)
	s = strings.TrimRight(s, "0")
	if strings.HasSuffix(s, ".") {
		s += "0"
	}
	return s
}

func quadBezierPoint(x0, y0, x1, y1, x2, y2, t float64) (float64, float64) {
	mt := 1.0 - t
	return mt*mt*x0 + 2*mt*t*x1 + t*t*x2, mt*mt*y0 + 2*mt*t*y1 + t*t*y2
}

func trimmedQuadBezierPath(x1, y0, cx, cy, x2, stopR float64) string {
	// Find tStart where distance from (x1, y0) reaches stopR.
	lo, hi := 0.0, 0.45
	for i := 0; i < 18; i++ {
		mid := 0.5 * (lo + hi)
		px, py := quadBezierPoint(x1, y0, cx, cy, x2, y0, mid)
		if math.Hypot(px-x1, py-y0) < stopR {
			lo = mid
		} else {
			hi = mid
		}
	}
	tStart := hi

	// Find tEnd where distance from (x2, y0) reaches stopR.
	lo, hi = 0.55, 1.0
	for i := 0; i < 18; i++ {
		mid := 0.5 * (lo + hi)
		px, py := quadBezierPoint(x1, y0, cx, cy, x2, y0, mid)
		if math.Hypot(px-x2, py-y0) < stopR {
			hi = mid
		} else {
			lo = mid
		}
	}
	tEnd := lo

	if tStart >= tEnd {
		return fmt.Sprintf("M %.1f %.1f Q %.1f %.1f %.1f %.1f", x1, y0, cx, cy, x2, y0)
	}

	// De Casteljau split [0, 1] -> [0, tEnd], then [0, tEnd] -> [tStart/tEnd, 1].
	q1x := x1 + tEnd*(cx-x1)
	q1y := y0 + tEnd*(cy-y0)
	q2x, q2y := quadBezierPoint(x1, y0, cx, cy, x2, y0, tEnd)

	u := tStart / tEnd
	r0x, r0y := quadBezierPoint(x1, y0, q1x, q1y, q2x, q2y, u)
	r1x := q1x + u*(q2x-q1x)
	r1y := q1y + u*(q2y-q1y)
	return fmt.Sprintf("M %.1f %.1f Q %.1f %.1f %.1f %.1f", r0x, r0y, r1x, r1y, q2x, q2y)
}

func buildSegmentationDAG(input string, interps []RankedInterpretation) SegmentationDAG {
	if len(interps) == 0 {
		return SegmentationDAG{}
	}

	posSet := make(map[int]struct{})
	optPosSet := make(map[int]struct{})
	posRanks := make(map[int][]int)
	type edgeKey struct {
		start int
		end   int
		word  string
	}
	edgeMap := make(map[edgeKey]*DAGEdge)
	var edgeOrder []edgeKey
	rankOptions := make([]DAGRankOption, 0, len(interps))
	hasAlternatives := false

	for idx, interp := range interps {
		isOpt := idx == 0
		if !isOpt {
			hasAlternatives = true
		}
		rankNum := interp.Rank
		if rankNum <= 0 {
			rankNum = idx + 1
		}
		words := make([]string, 0, len(interp.Segments))
		for _, seg := range interp.Segments {
			words = append(words, seg.Word)
			posSet[seg.Start] = struct{}{}
			posSet[seg.End] = struct{}{}
			if isOpt {
				optPosSet[seg.Start] = struct{}{}
				optPosSet[seg.End] = struct{}{}
			}
			if !slices.Contains(posRanks[seg.Start], rankNum) {
				posRanks[seg.Start] = append(posRanks[seg.Start], rankNum)
			}
			if !slices.Contains(posRanks[seg.End], rankNum) {
				posRanks[seg.End] = append(posRanks[seg.End], rankNum)
			}
			k := edgeKey{seg.Start, seg.End, seg.Word}
			e, ok := edgeMap[k]
			if !ok {
				costLbl := formatEdgeCostShort(seg.Cost)
				labelText := seg.Word + " · " + costLbl
				pillW := utf8.RuneCountInString(labelText)*7 + 20
				if pillW < 66 {
					pillW = 66
				}
				e = &DAGEdge{
					Start:     seg.Start,
					End:       seg.End,
					Word:      seg.Word,
					Cost:      seg.Cost,
					CostLabel: costLbl,
					IsOptimal: isOpt,
					PillW:     pillW,
					PillH:     24,
				}
				edgeMap[k] = e
				edgeOrder = append(edgeOrder, k)
			} else if isOpt {
				e.IsOptimal = true
			}
			if !slices.Contains(e.Ranks, rankNum) {
				e.Ranks = append(e.Ranks, rankNum)
			}
		}
		rankOptions = append(rankOptions, DAGRankOption{
			Rank:      rankNum,
			TotalCost: interp.TotalCost,
			DeltaCost: interp.CostDiffMilli,
			Label:     strings.Join(words, " + "),
		})
	}

	positions := make([]int, 0, len(posSet))
	for p := range posSet {
		positions = append(positions, p)
	}
	slices.Sort(positions)

	posIndex := make(map[int]int, len(positions))
	for i, p := range positions {
		posIndex[p] = i
	}

	const (
		padX          = 36
		nodeR         = 13
		stopR         = 16
		pillH         = 24
		nodeClearance = 44
		minTotalSpan  = 600
	)

	// Compute horizontal positions satisfying adjacent character proportion, pill widths, and span text widths.
	relX := make([]int, len(positions))
	for j := 1; j < len(positions); j++ {
		charSpan := positions[j] - positions[j-1]
		step := charSpan * 18
		if step < 64 {
			step = 64
		}
		spanText := ""
		if positions[j-1] >= 0 && positions[j] <= len(input) && positions[j-1] < positions[j] {
			spanText = input[positions[j-1]:positions[j]]
		}
		spanMin := utf8.RuneCountInString(spanText)*8 + 28
		if spanMin > step {
			step = spanMin
		}
		xj := relX[j-1] + step
		for _, k := range edgeOrder {
			e := edgeMap[k]
			if e.End != positions[j] {
				continue
			}
			i := posIndex[e.Start]
			req := relX[i] + e.PillW + nodeClearance
			if req > xj {
				xj = req
			}
		}
		relX[j] = xj
	}

	if len(relX) > 1 && relX[len(relX)-1] > 0 && relX[len(relX)-1] < minTotalSpan {
		lastX := relX[len(relX)-1]
		for j := 1; j < len(relX); j++ {
			relX[j] = (relX[j] * minTotalSpan) / lastX
		}
	}

	xByPos := make(map[int]int, len(positions))
	for i, p := range positions {
		xByPos[p] = padX + relX[i]
	}
	width := padX*2 + 64
	if len(relX) > 0 {
		width = padX + relX[len(relX)-1] + padX
	}

	// Sort edges deterministically: optimal first, shorter spans first, start offset, then word.
	slices.SortFunc(edgeOrder, func(a, b edgeKey) int {
		ea := edgeMap[a]
		eb := edgeMap[b]
		if ea.IsOptimal != eb.IsOptimal {
			if ea.IsOptimal {
				return -1
			}
			return 1
		}
		sa := a.end - a.start
		sb := b.end - b.start
		if sa != sb {
			return sa - sb
		}
		if a.start != b.start {
			return a.start - b.start
		}
		return strings.Compare(a.word, b.word)
	})

	type placedEdge struct {
		key   edgeKey
		pillL int
		pillR int
	}
	occupiedLane := make(map[int][]placedEdge)
	overlaps := func(a placedEdge, b placedEdge) bool {
		charOverlap := a.key.start < b.key.end && b.key.start < a.key.end
		pillOverlap := a.pillL-10 < b.pillR && b.pillL-10 < a.pillR
		return charOverlap || pillOverlap
	}

	laneMidY := func(lane int) int {
		if lane == 0 {
			return -20
		}
		if lane < 0 {
			k := -lane
			return -54 - (k-1)*44
		}
		return 50 + (lane-1)*44
	}

	pickLane := func(e *DAGEdge, k edgeKey, cand placedEdge) int {
		adjacent := posIndex[e.End] == posIndex[e.Start]+1
		canUse := func(lane int) bool {
			for _, other := range occupiedLane[lane] {
				if overlaps(cand, other) {
					return false
				}
			}
			return true
		}

		if e.IsOptimal {
			if adjacent && canUse(0) {
				return 0
			}
			for step := 1; ; step++ {
				if canUse(-step) {
					return -step
				}
			}
		}

		for step := 1; ; step++ {
			if canUse(step) {
				return step
			}
			if step >= 2 && canUse(-step) {
				return -step
			}
		}
	}

	minY := -nodeR
	maxY := nodeR

	edges := make([]DAGEdge, 0, len(edgeOrder))
	for _, k := range edgeOrder {
		e := edgeMap[k]
		x1 := xByPos[e.Start]
		x2 := xByPos[e.End]
		midX := (x1 + x2) / 2
		pillL := midX - e.PillW/2
		pillR := pillL + e.PillW

		chosenLane := pickLane(e, k, placedEdge{key: k, pillL: pillL, pillR: pillR})
		occupiedLane[chosenLane] = append(occupiedLane[chosenLane], placedEdge{key: k, pillL: pillL, pillR: pillR})

		arcMidY := laneMidY(chosenLane)
		e.Lane = chosenLane
		e.LabelX = midX
		e.LabelY = arcMidY + 4
		e.PillX = pillL
		e.PillY = arcMidY - pillH/2

		rankStrs := make([]string, len(e.Ranks))
		for i, r := range e.Ranks {
			rankStrs[i] = strconv.Itoa(r)
		}
		e.RanksAttr = strings.Join(rankStrs, ",")

		if e.PillY < minY {
			minY = e.PillY
		}
		if e.PillY+pillH > maxY {
			maxY = e.PillY + pillH
		}
		edges = append(edges, *e)
	}

	const topPad = 16
	shiftY := topPad - minY
	baseY := shiftY

	for i := range edges {
		edges[i].LabelY += shiftY
		edges[i].PillY += shiftY
		x1 := float64(xByPos[edges[i].Start])
		x2 := float64(xByPos[edges[i].End])
		if edges[i].Lane == 0 {
			sx := x1 + stopR
			ex := x2 - stopR
			if sx >= ex {
				sx = x1
				ex = x2
			}
			edges[i].PathD = fmt.Sprintf("M %.1f %d L %.1f %d", sx, baseY, ex, baseY)
		} else {
			arcMidY := float64(edges[i].PillY + pillH/2)
			ctrlY := 2*arcMidY - float64(baseY)
			midX := 0.5 * (x1 + x2)
			edges[i].PathD = trimmedQuadBezierPath(x1, float64(baseY), midX, ctrlY, x2, stopR)
		}
	}

	nodes := make([]DAGNode, len(positions))
	maxPos := positions[len(positions)-1]
	for i, p := range positions {
		_, isOptNode := optPosSet[p]
		nr := posRanks[p]
		nrStrs := make([]string, len(nr))
		for j, r := range nr {
			nrStrs[j] = strconv.Itoa(r)
		}
		nodes[i] = DAGNode{
			Pos:       p,
			X:         xByPos[p],
			Y:         baseY,
			IsStart:   p == 0,
			IsEnd:     p == maxPos,
			IsOptimal: isOptNode,
			RanksAttr: strings.Join(nrStrs, ","),
		}
	}

	spans := make([]DAGSpan, 0, max(0, len(positions)-1))
	for i := 0; i+1 < len(positions); i++ {
		s := positions[i]
		t := positions[i+1]
		txt := ""
		if s >= 0 && t <= len(input) && s < t {
			txt = input[s:t]
		}
		x1 := xByPos[s]
		x2 := xByPos[t]
		spans = append(spans, DAGSpan{
			Start: s,
			End:   t,
			Text:  txt,
			X1:    x1,
			X2:    x2,
			Width: x2 - x1,
			MidX:  (x1 + x2) / 2,
		})
	}

	spanTrackY := maxY + shiftY + 18
	spanTextY := spanTrackY + 15
	height := spanTrackY + 28

	return SegmentationDAG{
		Input:           input,
		Width:           width,
		Height:          height,
		BaseY:           baseY,
		SpanTrackY:      spanTrackY,
		SpanTextY:       spanTextY,
		NodeRadius:      nodeR,
		HasAlternatives: hasAlternatives,
		Nodes:           nodes,
		Spans:           spans,
		Edges:           edges,
		RankOptions:     rankOptions,
	}
}

// EnrichAndFilterTopKAnalysis enriches the parsed label, ComparableNames, and ExtendedCandidates
// with local delegation lookup results and applies optional Section 2.6 filters.
func EnrichAndFilterTopKAnalysis(analysis *TopKAnalysis, store *delegation.Store, f *DelegationFilter, refTime time.Time) {
	if analysis == nil {
		return
	}
	names := make([]string, 0, 1+len(analysis.ComparableNames)+len(analysis.ExtendedCandidates))
	if analysis.Optimal.Result.Input != "" {
		names = append(names, analysis.Optimal.Result.Input)
	}
	for _, cc := range analysis.ComparableNames {
		names = append(names, cc.Name)
	}
	for _, ec := range analysis.ExtendedCandidates {
		names = append(names, ec.Candidate)
	}
	resMap := store.InspectBatch(names, refTime)

	if analysis.Optimal.Result.Input != "" {
		r := resMap[analysis.Optimal.Result.Input]
		analysis.InputDelegation = &r
	}

	compOut := make([]ComparableCandidate, 0, len(analysis.ComparableNames))
	for _, cc := range analysis.ComparableNames {
		r := resMap[cc.Name]
		cc.Delegation = &r
		if f != nil && f.HasActiveFilters() {
			var costPtr *uint64
			if cc.InLexicon {
				c := uint64(cc.Cost)
				costPtr = &c
			}
			tokCnt := len(cc.SharedComponents)
			if tokCnt < 1 {
				tokCnt = 1
			}
			if !MatchDelegationFilter(*f, cc.Name, tokCnt, costPtr, cc.Delegation) {
				continue
			}
		}
		compOut = append(compOut, cc)
	}
	analysis.ComparableNames = compOut

	extOut := make([]ExtendedCandidate, 0, len(analysis.ExtendedCandidates))
	for _, ec := range analysis.ExtendedCandidates {
		r := resMap[ec.Candidate]
		ec.Delegation = &r
		if f != nil && f.HasActiveFilters() {
			effCost := ec.EstimatedCost
			if ec.Exists {
				effCost = uint64(ec.ObservedCost)
			}
			tokCnt := ec.TokenCount
			if tokCnt <= 0 {
				tokCnt = len(ec.Components)
			}
			if !MatchDelegationFilter(*f, ec.Candidate, tokCnt, &effCost, ec.Delegation) {
				continue
			}
		}
		extOut = append(extOut, ec)
	}
	analysis.ExtendedCandidates = extOut
}
