package main

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"tokendb-ui/delegation"
)

// DelegationFilter encapsulates Section 2.6 filtering and ranking parameters across Explorer views.
type DelegationFilter struct {
	IncludeZones []string `json:"include_zones,omitempty"`
	IncludeMode  string   `json:"include_mode,omitempty"` // "any" or "all"
	ExcludeZones []string `json:"exclude_zones,omitempty"`
	MinZones     *int     `json:"min_zones,omitempty"`
	MaxZones     *int     `json:"max_zones,omitempty"`
	Status       string   `json:"status,omitempty"` // "all", "delegated", "not_observed", "unknown"
	MinTokens    *int     `json:"min_tokens,omitempty"`
	MaxTokens    *int     `json:"max_tokens,omitempty"`
	MinCost      *uint16  `json:"min_cost,omitempty"`
	MaxCost      *uint16  `json:"max_cost,omitempty"`
	Prefix       string   `json:"prefix,omitempty"`
	Suffix       string   `json:"suffix,omitempty"`
	Sort         string   `json:"sort,omitempty"` // "rank", "cost_asc", "cost_desc", "zones_desc", "zones_asc", "alpha_asc"
}

// DelegationFilterRaw stores raw HTTP string inputs for sticky HTML form rendering and pagination URLs.
type DelegationFilterRaw struct {
	IncludeZones    []string
	IncludeZonesSet map[string]bool
	IncludeMode     string
	ExcludeZones    []string
	ExcludeZonesSet map[string]bool
	MinZones        string
	MaxZones        string
	Status          string
	MinTokens       string
	MaxTokens       string
	MinCost         string
	MaxCost         string
	Prefix          string
	Suffix          string
	Sort            string
}

// HasActiveFilters returns true if any delegation, zone, lexical, or affix constraint is active.
func (f DelegationFilter) HasActiveFilters() bool {
	return len(f.IncludeZones) > 0 ||
		len(f.ExcludeZones) > 0 ||
		f.MinZones != nil ||
		f.MaxZones != nil ||
		(f.Status != "" && f.Status != "all") ||
		f.MinTokens != nil ||
		f.MaxTokens != nil ||
		f.MinCost != nil ||
		f.MaxCost != nil ||
		f.Prefix != "" ||
		f.Suffix != ""
}

// HasDelegationConstraint returns true when any zone/status/zone-count filter or zone sort is active.
func (f DelegationFilter) HasDelegationConstraint() bool {
	return len(f.IncludeZones) > 0 ||
		len(f.ExcludeZones) > 0 ||
		f.MinZones != nil ||
		f.MaxZones != nil ||
		(f.Status != "" && f.Status != "all") ||
		f.Sort == "zones_desc" ||
		f.Sort == "zones_asc"
}

// ParseDelegationFilter extracts Section 2.6 filter parameters from an HTTP request.
func ParseDelegationFilter(r *http.Request) (DelegationFilter, DelegationFilterRaw, string) {
	q := r.URL.Query()
	incZones := parseZoneListParam(q["inc_zone"])
	excZones := parseZoneListParam(q["exc_zone"])

	incMode := strings.ToLower(strings.TrimSpace(q.Get("inc_mode")))
	if incMode != "all" {
		incMode = "any"
	}

	status := normalizeDelegationStatusFilter(q.Get("del_status"))
	if status == "all" && q.Get("status") != "" {
		status = normalizeDelegationStatusFilter(q.Get("status"))
	}

	minZonesRaw := strings.TrimSpace(q.Get("min_zones"))
	maxZonesRaw := strings.TrimSpace(q.Get("max_zones"))
	minTokRaw := strings.TrimSpace(q.Get("min_tokens"))
	maxTokRaw := strings.TrimSpace(q.Get("max_tokens"))
	minCostRaw := strings.TrimSpace(q.Get("min_cost"))
	maxCostRaw := strings.TrimSpace(q.Get("max_cost"))
	prefix := strings.ToLower(strings.TrimSpace(q.Get("prefix")))
	suffix := strings.ToLower(strings.TrimSpace(q.Get("suffix")))
	sortBy := normalizeDelegationSort(q.Get("sort"))

	var errs []string
	minZones, err := parseOptPositiveInt(minZonesRaw)
	if err != nil {
		errs = append(errs, "min_zones: "+err.Error())
	}
	maxZones, err := parseOptPositiveInt(maxZonesRaw)
	if err != nil {
		errs = append(errs, "max_zones: "+err.Error())
	}
	minTokens, err := parseOptPositiveInt(minTokRaw)
	if err != nil {
		errs = append(errs, "min_tokens: "+err.Error())
	}
	maxTokens, err := parseOptPositiveInt(maxTokRaw)
	if err != nil {
		errs = append(errs, "max_tokens: "+err.Error())
	}
	minCost, err := ParseCostFilter(minCostRaw)
	if err != nil {
		errs = append(errs, "min_cost: "+err.Error())
	}
	maxCost, err := ParseCostFilter(maxCostRaw)
	if err != nil {
		errs = append(errs, "max_cost: "+err.Error())
	}

	incSet := make(map[string]bool, len(incZones))
	for _, z := range incZones {
		incSet[z] = true
	}
	excSet := make(map[string]bool, len(excZones))
	for _, z := range excZones {
		excSet[z] = true
	}

	f := DelegationFilter{
		IncludeZones: incZones,
		IncludeMode:  incMode,
		ExcludeZones: excZones,
		MinZones:     minZones,
		MaxZones:     maxZones,
		Status:       status,
		MinTokens:    minTokens,
		MaxTokens:    maxTokens,
		MinCost:      minCost,
		MaxCost:      maxCost,
		Prefix:       prefix,
		Suffix:       suffix,
		Sort:         sortBy,
	}
	raw := DelegationFilterRaw{
		IncludeZones:    incZones,
		IncludeZonesSet: incSet,
		IncludeMode:     incMode,
		ExcludeZones:    excZones,
		ExcludeZonesSet: excSet,
		MinZones:        minZonesRaw,
		MaxZones:        maxZonesRaw,
		Status:          status,
		MinTokens:       minTokRaw,
		MaxTokens:       maxTokRaw,
		MinCost:         minCostRaw,
		MaxCost:         maxCostRaw,
		Prefix:          prefix,
		Suffix:          suffix,
		Sort:            sortBy,
	}
	return f, raw, strings.Join(errs, "; ")
}

func (raw DelegationFilterRaw) AppendToURLValues(vals url.Values) {
	for _, z := range raw.IncludeZones {
		vals.Add("inc_zone", z)
	}
	if raw.IncludeMode == "all" {
		vals.Set("inc_mode", "all")
	}
	for _, z := range raw.ExcludeZones {
		vals.Add("exc_zone", z)
	}
	if raw.MinZones != "" {
		vals.Set("min_zones", raw.MinZones)
	}
	if raw.MaxZones != "" {
		vals.Set("max_zones", raw.MaxZones)
	}
	if raw.Status != "" && raw.Status != "all" {
		vals.Set("del_status", raw.Status)
	}
	if raw.MinTokens != "" {
		vals.Set("min_tokens", raw.MinTokens)
	}
	if raw.MaxTokens != "" {
		vals.Set("max_tokens", raw.MaxTokens)
	}
	if raw.MinCost != "" {
		vals.Set("min_cost", raw.MinCost)
	}
	if raw.MaxCost != "" {
		vals.Set("max_cost", raw.MaxCost)
	}
	if raw.Prefix != "" {
		vals.Set("prefix", raw.Prefix)
	}
	if raw.Suffix != "" {
		vals.Set("suffix", raw.Suffix)
	}
}

func parseZoneListParam(rawVals []string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, item := range rawVals {
		for _, part := range strings.Split(item, ",") {
			z := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(part)), ".")
			if z == "" {
				continue
			}
			if _, ok := seen[z]; !ok {
				seen[z] = struct{}{}
				out = append(out, z)
			}
		}
	}
	slices.Sort(out)
	return out
}

func normalizeDelegationStatusFilter(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "delegated":
		return delegation.StatusDelegated
	case "not_observed", "none_observed", "none":
		return delegation.StatusNotObserved
	case "unknown":
		return delegation.StatusUnknown
	default:
		return "all"
	}
}

func normalizeDelegationSort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "cost_asc", "cost_desc", "zones_desc", "zones_asc", "alpha_asc", "alpha_desc", "len_asc", "len_desc":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "rank"
	}
}

// MatchDelegationFilter checks whether a candidate and its delegation result satisfy all filter rules.
func MatchDelegationFilter(f DelegationFilter, candidate string, tokenCount int, lexicalCostMilli *uint64, res *delegation.DelegationResult) bool {
	candLower := strings.ToLower(strings.TrimSpace(candidate))
	if f.Prefix != "" && !strings.HasPrefix(candLower, f.Prefix) {
		return false
	}
	if f.Suffix != "" && !strings.HasSuffix(candLower, f.Suffix) {
		return false
	}

	if f.MinTokens != nil && tokenCount < *f.MinTokens {
		return false
	}
	if f.MaxTokens != nil && tokenCount > *f.MaxTokens {
		return false
	}

	if f.MinCost != nil || f.MaxCost != nil {
		if lexicalCostMilli == nil {
			return false
		}
		if f.MinCost != nil && *lexicalCostMilli < uint64(*f.MinCost) {
			return false
		}
		if f.MaxCost != nil && *lexicalCostMilli > uint64(*f.MaxCost) {
			return false
		}
	}

	status := delegation.StatusUnknown
	zoneCount := 0
	var delZones []string
	if res != nil {
		status = res.Status
		zoneCount = res.ZoneCount
		delZones = res.DelegatedZones
	}

	if f.Status != "" && f.Status != "all" && status != f.Status {
		return false
	}
	if f.MinZones != nil && zoneCount < *f.MinZones {
		return false
	}
	if f.MaxZones != nil && zoneCount > *f.MaxZones {
		return false
	}

	if len(f.ExcludeZones) > 0 && len(delZones) > 0 {
		for _, ez := range f.ExcludeZones {
			if slices.Contains(delZones, ez) {
				return false
			}
		}
	}

	if len(f.IncludeZones) > 0 {
		if f.IncludeMode == "all" {
			for _, iz := range f.IncludeZones {
				if !slices.Contains(delZones, iz) {
					return false
				}
			}
		} else {
			anyHit := false
			for _, iz := range f.IncludeZones {
				if slices.Contains(delZones, iz) {
					anyHit = true
					break
				}
			}
			if !anyHit {
				return false
			}
		}
	}

	return true
}

// LexDelegationCache maintains a generation-indexed bitmask snapshot aligned with Lexicon.Tokens
// for sub-millisecond full-lexicon delegation filtering and sorting.
type LexDelegationCache struct {
	mu           sync.Mutex
	generation   uint64
	built        bool
	masks        []uint64
	counts       []uint8
	overflow     map[int][]string
	zoneIDByName map[string]int
	allFresh     bool
	allUnknown   bool
	summary      delegation.IndexSummary
}

func (c *LexDelegationCache) Ensure(lex *Lexicon, store *delegation.Store, refTime time.Time) bool {
	if c == nil || lex == nil || store == nil {
		return false
	}
	gen := store.Generation()
	avail := store.Available()

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.built && c.generation == gen {
		return avail
	}

	c.generation = gen
	c.built = true
	c.summary = store.Summary(refTime)
	c.zoneIDByName = make(map[string]int, len(c.summary.Zones))
	c.allFresh = c.summary.Available && len(c.summary.Zones) > 0 && c.summary.OutdatedZones == 0 && c.summary.ExcludedZones == 0 && c.summary.UnavailableZones == 0
	c.allUnknown = !c.summary.Available

	for _, z := range c.summary.Zones {
		if z.ZoneID >= 0 {
			c.zoneIDByName[z.Zone] = z.ZoneID
		}
	}

	n := len(lex.Tokens)
	c.masks = make([]uint64, n)
	c.counts = make([]uint8, n)
	c.overflow = nil

	if !avail {
		return false
	}

	words := make([]string, n)
	for i, tok := range lex.Tokens {
		words[i] = tok.Word
	}
	entries, _, err := store.QueryTokenMasks(words, refTime)
	if err != nil {
		c.allUnknown = true
		return false
	}

	for i, tok := range lex.Tokens {
		if e, ok := entries[tok.Word]; ok {
			c.masks[i] = e.Mask
			if e.ZoneCount > 255 {
				c.counts[i] = 255
			} else {
				c.counts[i] = uint8(e.ZoneCount)
			}
			if len(e.Zones) > 0 {
				if c.overflow == nil {
					c.overflow = make(map[int][]string)
				}
				c.overflow[i] = e.Zones
			}
		}
	}
	return true
}

func (c *LexDelegationCache) MatchIndex(idx int, f DelegationFilter) bool {
	mask := c.masks[idx]
	zc := int(c.counts[idx])

	if f.MinZones != nil && zc < *f.MinZones {
		return false
	}
	if f.MaxZones != nil && zc > *f.MaxZones {
		return false
	}

	if f.Status != "" && f.Status != "all" {
		switch f.Status {
		case delegation.StatusDelegated:
			if zc == 0 || c.allUnknown {
				return false
			}
		case delegation.StatusNotObserved:
			if zc > 0 || !c.allFresh {
				return false
			}
		case delegation.StatusUnknown:
			if zc > 0 || c.allFresh {
				return false
			}
		}
	}

	hasOverflow := c.overflow != nil
	hasZone := func(z string) bool {
		if c.allUnknown {
			return false
		}
		if hasOverflow {
			if zs, ok := c.overflow[idx]; ok {
				return slices.Contains(zs, z)
			}
		}
		zid, ok := c.zoneIDByName[z]
		if !ok || zid < 0 || zid >= 63 {
			return false
		}
		return (mask & (uint64(1) << uint(zid))) != 0
	}

	for _, ez := range f.ExcludeZones {
		if hasZone(ez) {
			return false
		}
	}
	if len(f.IncludeZones) > 0 {
		if f.IncludeMode == "all" {
			for _, iz := range f.IncludeZones {
				if !hasZone(iz) {
					return false
				}
			}
		} else {
			anyHit := false
			for _, iz := range f.IncludeZones {
				if hasZone(iz) {
					anyHit = true
					break
				}
			}
			if !anyHit {
				return false
			}
		}
	}
	return true
}

// DelegationCandidate represents an evaluated domain candidate enriched with lexical and delegation signals.
type DelegationCandidate struct {
	Candidate          string                       `json:"candidate"`
	Tokens             []string                     `json:"tokens"`
	TokenDisplay       string                       `json:"token_display"`
	TokenCount         int                          `json:"token_count"`
	Mechanism          string                       `json:"mechanism"`
	ObservedInLexicon  bool                         `json:"observed_in_lexicon"`
	ObservedCostMilli  uint16                       `json:"observed_cost_milli,omitempty"`
	EstimatedCostMilli uint64                       `json:"estimated_cost_milli,omitempty"`
	EffectiveCostMilli uint64                       `json:"effective_cost_milli"`
	HasLexicalCost     bool                         `json:"has_lexical_cost"`
	Delegation         *delegation.DelegationResult `json:"delegation,omitempty"`
	RankScore          float64                      `json:"rank_score"`
}

// DelegationExploreRequest configures candidate generation, enrichment, filtering, and ranking.
type DelegationExploreRequest struct {
	Query  string
	Filter DelegationFilter
	Limit  int
}

// DelegationExploreResult holds generated/filtered candidates and index coverage metadata.
type DelegationExploreResult struct {
	Query          string                  `json:"query"`
	ParsedTokens   []string                `json:"parsed_tokens,omitempty"`
	TotalGenerated int                     `json:"total_generated"`
	TotalMatched   int                     `json:"total_matched"`
	Candidates     []DelegationCandidate   `json:"candidates"`
	Summary        delegation.IndexSummary `json:"summary"`
}

// ExploreDelegationCandidates generates domain candidates from tokens or labels, enriches them
// via batch SQLite lookup, and filters/ranks by zone, delegation count, and lexical cost.
func ExploreDelegationCandidates(
	lex *Lexicon,
	stats *Statistics,
	store *delegation.Store,
	compIdx *CompoundIndex,
	cache *LexDelegationCache,
	req DelegationExploreRequest,
) DelegationExploreResult {
	refTime := time.Now().UTC()
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	res := DelegationExploreResult{
		Query:      strings.TrimSpace(req.Query),
		Candidates: []DelegationCandidate{},
		Summary:    store.Summary(refTime),
	}
	if lex == nil {
		return res
	}

	type rawCand struct {
		name      string
		tokens    []string
		mechanism string
		estCost   uint64
		hasEst    bool
		prio      int
	}

	pool := make(map[string]*rawCand)
	addCand := func(name string, tokens []string, mech string, prio int) {
		normName, err := delegation.NormalizeHandle(name)
		if err != nil {
			normName = strings.ToLower(strings.TrimSpace(name))
		}
		if normName == "" || len(normName) > 63 {
			return
		}
		var est uint64
		hasEst := len(tokens) > 0
		for _, t := range tokens {
			c, ok := lex.Costs[t]
			if !ok {
				hasEst = false
				break
			}
			est += uint64(c)
		}
		if existing, ok := pool[normName]; ok {
			if prio < existing.prio {
				existing.tokens = tokens
				existing.mechanism = mech
				existing.estCost = est
				existing.hasEst = hasEst
				existing.prio = prio
			}
			return
		}
		pool[normName] = &rawCand{
			name:      normName,
			tokens:    tokens,
			mechanism: mech,
			estCost:   est,
			hasEst:    hasEst,
			prio:      prio,
		}
	}

	q := strings.TrimSpace(req.Query)
	if q == "" {
		// Empty query: browse lexicon tokens (using cached delegation masks when available).
		if cache != nil {
			cache.Ensure(lex, store, refTime)
		}
		type idxToken struct {
			idx       int
			zoneCount int
		}
		var matched []idxToken
		for i, tok := range lex.Tokens {
			if req.Filter.Prefix != "" && !strings.HasPrefix(tok.Word, req.Filter.Prefix) {
				continue
			}
			if req.Filter.Suffix != "" && !strings.HasSuffix(tok.Word, req.Filter.Suffix) {
				continue
			}
			if req.Filter.MinCost != nil && tok.Cost < *req.Filter.MinCost {
				continue
			}
			if req.Filter.MaxCost != nil && tok.Cost > *req.Filter.MaxCost {
				continue
			}
			if cache != nil && !cache.MatchIndex(i, req.Filter) {
				continue
			}
			zc := 0
			if cache != nil {
				zc = int(cache.counts[i])
			}
			matched = append(matched, idxToken{idx: i, zoneCount: zc})
		}
		slices.SortFunc(matched, func(a, b idxToken) int {
			if a.zoneCount != b.zoneCount {
				return b.zoneCount - a.zoneCount
			}
			ta, tb := lex.Tokens[a.idx], lex.Tokens[b.idx]
			if ta.Cost != tb.Cost {
				return int(ta.Cost) - int(tb.Cost)
			}
			return strings.Compare(ta.Word, tb.Word)
		})
		capPool := limit * 4
		if capPool < 250 {
			capPool = 250
		}
		if len(matched) > capPool {
			matched = matched[:capPool]
		}
		for _, m := range matched {
			tok := lex.Tokens[m.idx]
			addCand(tok.Word, []string{tok.Word}, "Lexicon", 5)
		}
	} else if strings.ContainsAny(q, " \t+") {
		// Multi-token combination query (e.g. "cn + web" or "cloud tech").
		parts := parseTokenQueryList(q)
		res.ParsedTokens = parts
		if len(parts) == 1 {
			addCand(parts[0], parts, "Exact token", 0)
			populateSingleAnchorCandidates(lex, stats, compIdx, parts[0], addCand)
		} else if len(parts) >= 2 {
			addCand(strings.Join(parts, ""), parts, "Token combination", 0)
			// Permutations (all permutations up to 3 tokens; swaps/reverse for 4+).
			for _, perm := range generateAllSmallPermutations(parts) {
				addCand(strings.Join(perm, ""), perm, "Permutation", 1)
			}
			// Adjacent/pairwise combinations if >=3 tokens.
			if len(parts) >= 3 {
				for i := 0; i < len(parts); i++ {
					for j := 0; j < len(parts); j++ {
						if i == j {
							continue
						}
						pair := []string{parts[i], parts[j]}
						addCand(parts[i]+parts[j], pair, "Pairwise reduction", 2)
					}
				}
			}
			// Also enrich with ExtendedCandidates (substitutions & modifiers) from synthetic interpretation.
			synToks := make([]Token, len(parts))
			var tot uint64
			for i, p := range parts {
				c := lex.Costs[p]
				synToks[i] = Token{Word: p, Cost: c}
				tot += uint64(c)
			}
			synInterp := []RankedInterpretation{{Rank: 1, Tokens: synToks, TotalCost: tot}}
			for _, ec := range GenerateExtendedCandidates(lex, strings.Join(parts, ""), synInterp, 40) {
				addCand(ec.Candidate, ec.Components, ec.Mechanism, 3)
			}
		}
	} else {
		// Single label or single token (e.g. "cnweb", "web", "münchen", "cloudtech.com").
		label := stripKnownZoneSuffix(q, res.Summary.Zones)
		normLabel, err := delegation.NormalizeHandle(label)
		if err != nil {
			normLabel = strings.ToLower(strings.TrimSpace(label))
		}
		if normLabel != "" {
			res.ParsedTokens = []string{normLabel}
			var labelTokens []string
			if analysis, parseErr := AnalyzeParseTopK(lex, stats, normLabel, DefaultParseConfig()); parseErr == nil {
				if analysis.Optimal.Result.Complete && len(analysis.Optimal.Result.Segments) > 0 {
					for _, seg := range analysis.Optimal.Result.Segments {
						labelTokens = append(labelTokens, seg.Word)
					}
				}
				if len(labelTokens) > 1 {
					res.ParsedTokens = labelTokens
				} else if _, inLex := lex.Costs[normLabel]; inLex {
					labelTokens = []string{normLabel}
				}
				addCand(normLabel, labelTokens, "Exact query", 0)
				for _, it := range analysis.Interpretations {
					if len(it.Tokens) >= 2 {
						ws := make([]string, len(it.Tokens))
						for i, tk := range it.Tokens {
							ws[i] = tk.Word
						}
						for _, perm := range generateAllSmallPermutations(ws) {
							addCand(strings.Join(perm, ""), perm, "Permutation", 1)
						}
					}
				}
				for _, cc := range analysis.ComparableNames {
					addCand(cc.Name, cc.SharedComponents, cc.Relationship, 2)
				}
				for _, ec := range analysis.ExtendedCandidates {
					addCand(ec.Candidate, ec.Components, ec.Mechanism, 3)
				}
			} else {
				// IDN or hyphenated label that didn't pass strict ASCII-only AnalyzeParseTopK.
				addCand(label, []string{strings.ToLower(strings.TrimSpace(label))}, "Exact query", 0)
			}
			// If query is an anchor token in the lexicon (or has prefix/suffix compounds), expand around it.
			populateSingleAnchorCandidates(lex, stats, compIdx, strings.ToLower(strings.TrimSpace(label)), addCand)
		}
	}

	res.TotalGenerated = len(pool)
	if len(pool) == 0 {
		return res
	}

	names := make([]string, 0, len(pool))
	for k := range pool {
		names = append(names, k)
	}
	slices.Sort(names)

	delMap := store.InspectBatch(names, refTime)

	matched := make([]DelegationCandidate, 0, len(names))
	for _, name := range names {
		rc := pool[name]
		delRes := delMap[name]
		delCopy := delRes

		obsCost, obs := lex.Costs[name]
		toks := rc.tokens
		if len(toks) == 0 && obs {
			toks = []string{name}
		}
		tokCount := len(toks)
		if tokCount == 0 {
			tokCount = 1
		}
		tokDisplay := name
		if len(toks) > 0 {
			tokDisplay = strings.Join(toks, " + ")
		}

		var effCost uint64
		hasLexCost := false
		if obs {
			effCost = uint64(obsCost)
			hasLexCost = true
		} else if rc.hasEst {
			effCost = rc.estCost
			hasLexCost = true
		}

		var costPtr *uint64
		if hasLexCost {
			c := effCost
			costPtr = &c
		}

		if !MatchDelegationFilter(req.Filter, name, tokCount, costPtr, &delCopy) {
			continue
		}

		rankScore := scoreDelegationCandidate(delCopy.ZoneCount, obs, effCost, hasLexCost, rc.prio)
		matched = append(matched, DelegationCandidate{
			Candidate:          name,
			Tokens:             toks,
			TokenDisplay:       tokDisplay,
			TokenCount:         tokCount,
			Mechanism:          rc.mechanism,
			ObservedInLexicon:  obs,
			ObservedCostMilli:  obsCost,
			EstimatedCostMilli: rc.estCost,
			EffectiveCostMilli: effCost,
			HasLexicalCost:     hasLexCost,
			Delegation:         &delCopy,
			RankScore:          rankScore,
		})
	}

	sortDelegationCandidates(matched, req.Filter.Sort)
	res.TotalMatched = len(matched)
	if len(matched) > limit {
		matched = matched[:limit]
	}
	res.Candidates = matched
	return res
}

func populateSingleAnchorCandidates(
	lex *Lexicon,
	stats *Statistics,
	compIdx *CompoundIndex,
	anchor string,
	addCand func(name string, tokens []string, mech string, prio int),
) {
	if anchor == "" {
		return
	}
	groups := DiscoverCandidateGroups(lex, stats, anchor, CandidateFilter{})
	for i, g := range groups {
		if i >= 120 {
			break
		}
		addCand(g.PrefixForm, []string{anchor, g.Component}, "Prefix compound", 2)
		addCand(g.SuffixForm, []string{g.Component, anchor}, "Suffix compound", 2)
	}
	if compIdx != nil {
		for _, cc := range compIdx.Explore(anchor, CompoundExploreOptions{
			Profile: compIdx.Profile,
			Filter:  "all",
			TopN:    120,
		}) {
			var parts []string
			if cc.IsPrefixAnchor {
				parts = []string{cc.Anchor, cc.Component}
			} else {
				parts = []string{cc.Component, cc.Anchor}
			}
			if cc.Extra != "" && cc.Op == CompOpExpansion {
				parts = []string{cc.Anchor, cc.Component, cc.Extra}
			}
			addCand(cc.Name, parts, string(cc.Op), 3)
		}
	}
}

func parseTokenQueryList(raw string) []string {
	cleaned := strings.ReplaceAll(raw, "+", " ")
	fields := strings.Fields(cleaned)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		t := strings.ToLower(strings.TrimSpace(f))
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func stripKnownZoneSuffix(raw string, zones []delegation.ZoneRuntimeStatus) string {
	s := strings.TrimSuffix(strings.TrimSpace(raw), ".")
	low := strings.ToLower(s)
	for _, z := range zones {
		sfx := "." + z.Zone
		if strings.HasSuffix(low, sfx) && len(s) > len(sfx) {
			return s[:len(s)-len(sfx)]
		}
	}
	return s
}

func generateAllSmallPermutations(parts []string) [][]string {
	n := len(parts)
	if n < 2 {
		return nil
	}
	if n == 2 {
		if parts[0] == parts[1] {
			return [][]string{{parts[0], parts[1]}}
		}
		return [][]string{
			{parts[0], parts[1]},
			{parts[1], parts[0]},
		}
	}
	if n == 3 {
		seen := make(map[string]struct{}, 6)
		var out [][]string
		idxs := [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
		for _, p := range idxs {
			sl := []string{parts[p[0]], parts[p[1]], parts[p[2]]}
			k := strings.Join(sl, "\x00")
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				out = append(out, sl)
			}
		}
		return out
	}
	return generateReorderedSlices(parts)
}

func scoreDelegationCandidate(zoneCount int, obs bool, effCost uint64, hasCost bool, prio int) float64 {
	score := float64(zoneCount) * 10.0
	if obs {
		score += 4.0
	}
	if hasCost {
		score += 30.0 - float64(effCost)/1000.0
	}
	score -= float64(prio) * 0.5
	return score
}

func sortDelegationCandidates(items []DelegationCandidate, sortBy string) {
	slices.SortFunc(items, func(a, b DelegationCandidate) int {
		az, bz := 0, 0
		if a.Delegation != nil {
			az = a.Delegation.ZoneCount
		}
		if b.Delegation != nil {
			bz = b.Delegation.ZoneCount
		}
		switch sortBy {
		case "cost_asc":
			if a.HasLexicalCost != b.HasLexicalCost {
				if a.HasLexicalCost {
					return -1
				}
				return 1
			}
			if a.EffectiveCostMilli != b.EffectiveCostMilli {
				if a.EffectiveCostMilli < b.EffectiveCostMilli {
					return -1
				}
				return 1
			}
			if az != bz {
				return bz - az
			}
		case "cost_desc":
			if a.HasLexicalCost != b.HasLexicalCost {
				if a.HasLexicalCost {
					return -1
				}
				return 1
			}
			if a.EffectiveCostMilli != b.EffectiveCostMilli {
				if a.EffectiveCostMilli > b.EffectiveCostMilli {
					return -1
				}
				return 1
			}
		case "zones_desc":
			if az != bz {
				return bz - az
			}
			if a.EffectiveCostMilli != b.EffectiveCostMilli {
				if a.EffectiveCostMilli < b.EffectiveCostMilli {
					return -1
				}
				return 1
			}
		case "zones_asc":
			if az != bz {
				return az - bz
			}
			if a.EffectiveCostMilli != b.EffectiveCostMilli {
				if a.EffectiveCostMilli < b.EffectiveCostMilli {
					return -1
				}
				return 1
			}
		case "alpha_asc":
			return strings.Compare(a.Candidate, b.Candidate)
		default: // "rank"
			if a.RankScore != b.RankScore {
				if a.RankScore > b.RankScore {
					return -1
				}
				return 1
			}
			if az != bz {
				return bz - az
			}
		}
		return strings.Compare(a.Candidate, b.Candidate)
	})
}

// FormatDelegationTooltip returns a concise coverage summary string for UI badges.
func FormatDelegationTooltip(d *delegation.DelegationResult) string {
	if d == nil {
		return "Unknown coverage"
	}
	if d.NormalizationError != "" {
		return d.NormalizationError
	}
	var parts []string
	if len(d.DelegatedZones) > 0 {
		parts = append(parts, "Delegated: "+strings.Join(d.DelegatedZones, ", "))
	}
	if len(d.NotObservedZones) > 0 {
		parts = append(parts, fmt.Sprintf("Not observed in: %s", strings.Join(d.NotObservedZones, ", ")))
	}
	if len(d.UnknownZones) > 0 {
		parts = append(parts, fmt.Sprintf("Unknown: %s", strings.Join(d.UnknownZones, ", ")))
	}
	if len(parts) == 0 {
		return d.DisplayLabel
	}
	return strings.Join(parts, " | ")
}
