package main

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"tokendb-ui/delegation"
)

// CostBucket summarizes token counts and implied probability mass at a quantized cost level.
type CostBucket struct {
	CostMilli   uint16  `json:"cost_milli"`
	Cost        float64 `json:"cost"`
	Count       int     `json:"count"`
	Pct         float64 `json:"pct"`
	BarPct      float64 `json:"bar_pct"`
	ImpliedMass float64 `json:"implied_mass,omitempty"`
}

// LengthBucket summarizes token count and cost distribution for a given character length.
type LengthBucket struct {
	Length     int     `json:"length"`
	Count      int     `json:"count"`
	Pct        float64 `json:"pct"`
	BarPct     float64 `json:"bar_pct"`
	MinCost    uint16  `json:"min_cost_milli"`
	MaxCost    uint16  `json:"max_cost_milli"`
	MeanCost   float64 `json:"mean_cost"`
	MedianCost float64 `json:"median_cost"`
}

// CostPercentileEntry represents a cumulative percentile threshold in the lexicon cost distribution.
type CostPercentileEntry struct {
	Label      string  `json:"label"`
	Percentile float64 `json:"percentile"`
	CostMilli  uint16  `json:"cost_milli"`
	Cost       float64 `json:"cost"`
	TokenCount int     `json:"token_count"`
}

// MetadataEntry preserves header key-value ordering for display.
type MetadataEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// TokenDetail holds individual token statistics, sub-segmentations, and related lexicon entries.
type TokenDetail struct {
	Word             string                 `json:"word"`
	InLexicon        bool                   `json:"in_lexicon"`
	CostMilli        uint16                 `json:"cost_milli"`
	Cost             float64                `json:"cost"`
	Length           int                    `json:"length"`
	ByteLength       int                    `json:"byte_length"`
	CostPercentile   float64                `json:"cost_percentile"`
	CheaperCount     int                    `json:"cheaper_count"`
	EqualCount       int                    `json:"equal_count"`
	CostlierCount    int                    `json:"costlier_count"`
	CostModelConfirm bool                   `json:"cost_model_confirmed"`
	ImpliedProb      float64                `json:"implied_prob,omitempty"`
	Interpretations  []RankedInterpretation `json:"interpretations"`
	PrefixMatches    []Token                `json:"prefix_matches"`
	SuffixMatches    []Token                `json:"suffix_matches"`
	SubstringMatches []Token                `json:"substring_matches"`
	CandidateGroups  []CandidateGroup             `json:"candidate_groups"`
	Delegation       *delegation.DelegationResult `json:"delegation,omitempty"`
	History          []WordPoint                  `json:"history,omitempty"`
}

// Statistics holds all aggregate metrics derived from an immutable Lexicon.
type Statistics struct {
	UniqueTokens       int                   `json:"unique_tokens"`
	CostLevels         int                   `json:"cost_levels"`
	MinCostMilli       uint16                `json:"min_cost_milli"`
	MaxCostMilli       uint16                `json:"max_cost_milli"`
	MeanCostMilli      float64               `json:"mean_cost_milli"`
	MedianCostMilli    float64               `json:"median_cost_milli"`
	QuantizationMilli  uint16                `json:"quantization_step_milli"`
	MinCost            float64               `json:"min_cost"`
	MaxCost            float64               `json:"max_cost"`
	MeanCost           float64               `json:"mean_cost"`
	MedianCost         float64               `json:"median_cost"`
	QuantizationStep   float64               `json:"quantization_step"`
	CostModelConfirmed bool                  `json:"cost_model_confirmed"`
	ImpliedProbMass    float64               `json:"implied_prob_mass,omitempty"`
	CostDistribution   []CostBucket          `json:"cost_distribution"`
	LengthDistribution []LengthBucket        `json:"length_distribution"`
	CostPercentiles    []CostPercentileEntry `json:"cost_percentiles"`
	TopTokens          []Token               `json:"top_tokens"`
	Metadata           map[string]string     `json:"metadata"`
	MetadataList       []MetadataEntry       `json:"-"`

	percentileByCost map[uint16]float64
	cheaperByCost    map[uint16]int
}

// CostPercentile returns the cumulative percentage (0..100) of lexicon tokens with cost <= c.
// For costs between quantized levels, it interpolates against the sorted buckets.
func (s *Statistics) CostPercentile(c uint16) float64 {
	if s.UniqueTokens == 0 || len(s.CostDistribution) == 0 {
		return 0
	}
	if p, ok := s.percentileByCost[c]; ok {
		return p
	}
	cum := 0
	for _, b := range s.CostDistribution {
		if b.CostMilli > c {
			break
		}
		cum += b.Count
	}
	return float64(cum) * 100.0 / float64(s.UniqueTokens)
}

// ComputeStatistics computes summary metrics, distributions, percentiles, and top tokens from lex.
func ComputeStatistics(lex *Lexicon) Statistics {
	total := len(lex.Tokens)
	stats := Statistics{
		UniqueTokens:       total,
		CostLevels:         len(lex.Distribution),
		Metadata:           make(map[string]string, len(lex.Metadata)),
		MetadataList:       make([]MetadataEntry, 0, len(lex.MetadataKeys)),
		CostDistribution:   make([]CostBucket, 0, len(lex.Distribution)),
		LengthDistribution: make([]LengthBucket, 0),
		CostPercentiles:    make([]CostPercentileEntry, 0),
		TopTokens:          make([]Token, 0),
		percentileByCost:   make(map[uint16]float64, len(lex.Distribution)),
		cheaperByCost:      make(map[uint16]int, len(lex.Distribution)),
	}

	for _, k := range lex.MetadataKeys {
		v := lex.Metadata[k]
		stats.Metadata[k] = v
		stats.MetadataList = append(stats.MetadataList, MetadataEntry{Key: k, Value: v})
	}
	if total == 0 {
		return stats
	}

	levels := make([]uint16, 0, len(lex.Distribution))
	maxBucketCount := 0
	for c, cnt := range lex.Distribution {
		levels = append(levels, c)
		if cnt > maxBucketCount {
			maxBucketCount = cnt
		}
	}
	slices.Sort(levels)

	stats.MinCostMilli = levels[0]
	stats.MaxCostMilli = levels[len(levels)-1]
	stats.MinCost = float64(stats.MinCostMilli) / 1000.0
	stats.MaxCost = float64(stats.MaxCostMilli) / 1000.0

	var costSum uint64
	for _, t := range lex.Tokens {
		costSum += uint64(t.Cost)
	}
	stats.MeanCostMilli = float64(costSum) / float64(total)
	stats.MeanCost = stats.MeanCostMilli / 1000.0

	stats.MedianCostMilli = medianFromLevels(levels, lex.Distribution, total)
	stats.MedianCost = stats.MedianCostMilli / 1000.0

	stats.QuantizationMilli = determineQuantizationMilli(lex.Metadata, levels)
	stats.QuantizationStep = float64(stats.QuantizationMilli) / 1000.0

	stats.CostModelConfirmed = isCostModelConfirmed(lex.Metadata)

	var totalMass float64
	cum := 0
	for _, c := range levels {
		cnt := lex.Distribution[c]
		stats.cheaperByCost[c] = cum
		cum += cnt
		stats.percentileByCost[c] = float64(cum) * 100.0 / float64(total)

		pct := float64(cnt) * 100.0 / float64(total)
		barPct := 0.0
		if maxBucketCount > 0 {
			barPct = float64(cnt) * 100.0 / float64(maxBucketCount)
		}
		var mass float64
		if stats.CostModelConfirmed {
			mass = float64(cnt) * math.Exp(-float64(c)/1000.0)
			totalMass += mass
		}
		stats.CostDistribution = append(stats.CostDistribution, CostBucket{
			CostMilli:   c,
			Cost:        float64(c) / 1000.0,
			Count:       cnt,
			Pct:         pct,
			BarPct:      barPct,
			ImpliedMass: mass,
		})
	}
	if stats.CostModelConfirmed {
		stats.ImpliedProbMass = totalMass
	}

	stats.CostPercentiles = computePercentileTable(levels, lex.Distribution, total)

	lenCosts := make(map[int][]uint16)
	maxLenCount := 0
	for i, t := range lex.Tokens {
		rl := lex.runeLens[i]
		lenCosts[rl] = append(lenCosts[rl], t.Cost)
		if len(lenCosts[rl]) > maxLenCount {
			maxLenCount = len(lenCosts[rl])
		}
	}
	lens := make([]int, 0, len(lenCosts))
	for l := range lenCosts {
		lens = append(lens, l)
	}
	slices.Sort(lens)

	for _, l := range lens {
		costs := lenCosts[l]
		slices.Sort(costs)
		cnt := len(costs)
		var sum uint64
		for _, c := range costs {
			sum += uint64(c)
		}
		medMilli := 0.0
		if cnt%2 == 1 {
			medMilli = float64(costs[cnt/2])
		} else {
			medMilli = float64(uint32(costs[cnt/2-1])+uint32(costs[cnt/2])) / 2.0
		}
		barPct := 0.0
		if maxLenCount > 0 {
			barPct = float64(cnt) * 100.0 / float64(maxLenCount)
		}
		stats.LengthDistribution = append(stats.LengthDistribution, LengthBucket{
			Length:     l,
			Count:      cnt,
			Pct:        float64(cnt) * 100.0 / float64(total),
			BarPct:     barPct,
			MinCost:    costs[0],
			MaxCost:    costs[cnt-1],
			MeanCost:   (float64(sum) / float64(cnt)) / 1000.0,
			MedianCost: medMilli / 1000.0,
		})
	}

	const topN = 50
	sorted := make([]Token, len(lex.Tokens))
	copy(sorted, lex.Tokens)
	slices.SortFunc(sorted, func(a, b Token) int {
		if a.Cost != b.Cost {
			return int(a.Cost) - int(b.Cost)
		}
		return strings.Compare(a.Word, b.Word)
	})
	if len(sorted) > topN {
		sorted = sorted[:topN]
	}
	stats.TopTokens = sorted

	return stats
}

// InspectToken gathers statistics, alternative sub-segmentations, and related lexicon entries for a token.
func InspectToken(lex *Lexicon, stats *Statistics, rawWord string, cfg ParseConfig) TokenDetail {
	return InspectTokenWithFilter(lex, stats, rawWord, cfg, CandidateFilter{})
}

// InspectTokenWithFilter gathers token statistics and applies CandidateFilter to Candidate Discovery.
func InspectTokenWithFilter(lex *Lexicon, stats *Statistics, rawWord string, cfg ParseConfig, filter CandidateFilter) TokenDetail {
	w := strings.ToLower(strings.TrimSpace(rawWord))
	detail := TokenDetail{
		Word:             w,
		Length:           utf8.RuneCountInString(w),
		ByteLength:       len(w),
		CostModelConfirm: stats.CostModelConfirmed,
		Interpretations:  []RankedInterpretation{},
		PrefixMatches:    []Token{},
		SuffixMatches:    []Token{},
		SubstringMatches: []Token{},
		CandidateGroups:  []CandidateGroup{},
	}
	if w == "" {
		return detail
	}

	if cost, ok := lex.Costs[w]; ok {
		detail.InLexicon = true
		detail.CostMilli = cost
		detail.Cost = float64(cost) / 1000.0
		detail.CostPercentile = stats.CostPercentile(cost)
		detail.CheaperCount = stats.cheaperByCost[cost]
		detail.EqualCount = lex.Distribution[cost]
		detail.CostlierCount = stats.UniqueTokens - detail.CheaperCount - detail.EqualCount
		if stats.CostModelConfirmed {
			detail.ImpliedProb = math.Exp(-float64(cost) / 1000.0)
		}
	}

	if analysis, err := AnalyzeParseTopK(lex, stats, w, cfg); err == nil && len(analysis.Interpretations) > 0 {
		detail.Interpretations = analysis.Interpretations
	}

	const relatedLimit = 20
	var pref, suff, subs []Token
	for _, t := range lex.Tokens {
		if t.Word == w {
			continue
		}
		hasPref := strings.HasPrefix(t.Word, w)
		hasSuff := strings.HasSuffix(t.Word, w)
		if hasPref {
			pref = append(pref, t)
		}
		if hasSuff {
			suff = append(suff, t)
		}
		if !hasPref && !hasSuff && strings.Contains(t.Word, w) {
			subs = append(subs, t)
		}
	}

	sortByCostAsc := func(items []Token) []Token {
		slices.SortFunc(items, func(a, b Token) int {
			if a.Cost != b.Cost {
				return int(a.Cost) - int(b.Cost)
			}
			return strings.Compare(a.Word, b.Word)
		})
		if len(items) > relatedLimit {
			return items[:relatedLimit]
		}
		return items
	}

	detail.PrefixMatches = sortByCostAsc(pref)
	detail.SuffixMatches = sortByCostAsc(suff)
	detail.SubstringMatches = sortByCostAsc(subs)
	detail.CandidateGroups = DiscoverCandidateGroups(lex, stats, w, filter)
	return detail
}

// EnrichTokenDetailWithDelegation attaches delegation metadata to the token and its CandidateGroups
// while applying optional Section 2.6 filters.
func EnrichTokenDetailWithDelegation(detail *TokenDetail, store *delegation.Store, f *DelegationFilter, refTime time.Time) {
	if detail == nil || detail.Word == "" {
		return
	}
	res := store.Inspect(detail.Word, refTime)
	detail.Delegation = &res
	detail.CandidateGroups = EnrichAndFilterCandidateGroups(detail.CandidateGroups, store, f, refTime)
}

func computePercentileTable(levels []uint16, dist map[uint16]int, total int) []CostPercentileEntry {
	targets := []struct {
		label string
		pct   float64
	}{
		{"P1", 1},
		{"P5", 5},
		{"P10", 10},
		{"P25", 25},
		{"P50 (Median)", 50},
		{"P75", 75},
		{"P90", 90},
		{"P95", 95},
		{"P99", 99},
		{"P100 (Max)", 100},
	}
	out := make([]CostPercentileEntry, 0, len(targets))
	for _, t := range targets {
		rank := int(math.Ceil(t.pct / 100.0 * float64(total)))
		if rank < 1 {
			rank = 1
		}
		if rank > total {
			rank = total
		}
		cum := 0
		var chosen uint16
		for _, c := range levels {
			cum += dist[c]
			if cum >= rank {
				chosen = c
				break
			}
		}
		out = append(out, CostPercentileEntry{
			Label:      t.label,
			Percentile: t.pct,
			CostMilli:  chosen,
			Cost:       float64(chosen) / 1000.0,
			TokenCount: cum,
		})
	}
	return out
}

func medianFromLevels(levels []uint16, dist map[uint16]int, total int) float64 {
	if total == 0 {
		return 0
	}
	targetLo := (total - 1) / 2
	targetHi := total / 2
	var loVal, hiVal uint16
	foundLo, foundHi := false, false

	cum := 0
	for _, c := range levels {
		cum += dist[c]
		if !foundLo && cum > targetLo {
			loVal = c
			foundLo = true
		}
		if !foundHi && cum > targetHi {
			hiVal = c
			foundHi = true
			break
		}
	}
	return float64(uint32(loVal)+uint32(hiVal)) / 2.0
}

func determineQuantizationMilli(meta map[string]string, levels []uint16) uint16 {
	if raw, ok := meta["cost_step"]; ok {
		if step, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && step > 0 && !math.IsNaN(step) && !math.IsInf(step, 0) {
			m := math.Round(step * 1000.0)
			if m > 0 && m <= math.MaxUint16 {
				return uint16(m)
			}
		}
	}
	if len(levels) < 2 {
		return 0
	}
	g := uint16(0)
	for i := 1; i < len(levels); i++ {
		diff := levels[i] - levels[i-1]
		g = gcdU16(g, diff)
	}
	return g
}

func gcdU16(a, b uint16) uint16 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func isCostModelConfirmed(meta map[string]string) bool {
	format, hasFormat := meta["format"]
	if !hasFormat || (format != `word\tcost_milli` && format != "word\tcost_milli") {
		return false
	}
	rawStep, hasStep := meta["cost_step"]
	if !hasStep {
		return false
	}
	step, err := strconv.ParseFloat(strings.TrimSpace(rawStep), 64)
	if err != nil || step <= 0 || math.IsNaN(step) || math.IsInf(step, 0) {
		return false
	}
	if cm, ok := meta["cost_model"]; ok {
		switch strings.ToLower(strings.TrimSpace(cm)) {
		case "", "neg_log_prob", "nats", "nll":
			return true
		default:
			return false
		}
	}
	return true
}
