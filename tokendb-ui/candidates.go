package main

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"tokendb-ui/delegation"
)

// Candidate represents a single directional prefix/suffix decomposition and its reversed permutation.
type Candidate struct {
	Component  string `json:"component"`
	Observed   string `json:"observed"`
	Generated  string `json:"generated"`
	SourceCost uint16 `json:"source_cost"`
	TargetCost uint16 `json:"target_cost"`
	Exists     bool   `json:"exists"`
}

// CandidateGroup aggregates bidirectional prefix and suffix evidence for one extracted component.
type CandidateGroup struct {
	Anchor              string  `json:"anchor"`
	Component           string  `json:"component"`
	PrefixForm          string  `json:"prefix_form"`
	SuffixForm          string  `json:"suffix_form"`
	PrefixObserved      bool    `json:"prefix_observed"`
	SuffixObserved      bool    `json:"suffix_observed"`
	PrefixCost          uint16  `json:"prefix_cost,omitempty"`
	SuffixCost          uint16  `json:"suffix_cost,omitempty"`
	Evidence            string  `json:"evidence"` // "Both observed", "Prefix observed", "Suffix observed"
	ComponentKnown      bool    `json:"component_known"`
	ComponentCost       uint16  `json:"component_cost,omitempty"`
	AnchorKnown         bool    `json:"anchor_known"`
	AnchorCost          uint16  `json:"anchor_cost,omitempty"`
	HasEstimatedSegCost bool    `json:"has_estimated_seg_cost"`
	EstimatedSegCost    uint64  `json:"estimated_seg_cost,omitempty"`
	ViterbiSupported    bool    `json:"viterbi_supported"`
	CandidateLength     int                          `json:"candidate_length"`
	BestObservedCost    uint16                       `json:"best_observed_cost"`
	ComponentPct        float64                      `json:"component_percentile,omitempty"`
	PrefixDelegation    *delegation.DelegationResult `json:"prefix_delegation,omitempty"`
	SuffixDelegation    *delegation.DelegationResult `json:"suffix_delegation,omitempty"`
}

// CandidateFilter specifies filtering options for Candidate Discovery.
type CandidateFilter struct {
	Evidence       string // "all", "both", "generated", "prefix", "suffix"
	RecognizedOnly bool
	ViterbiOnly    bool
	MaxLength      *int
	MaxCompCost    *uint16
}

// ExtendedCandidate represents a candidate produced via substitution, combination, insertion, removal, or recursion.
type ExtendedCandidate struct {
	Mechanism     string                       `json:"mechanism"`
	Source        string                       `json:"source"`
	Candidate     string                       `json:"candidate"`
	Components    []string                     `json:"components"`
	TokenCount    int                          `json:"token_count,omitempty"`
	Exists        bool                         `json:"exists"`
	ObservedCost  uint16                       `json:"observed_cost,omitempty"`
	EstimatedCost uint64                       `json:"estimated_cost"`
	Delegation    *delegation.DelegationResult `json:"delegation,omitempty"`
}

// GenerateCandidates performs bidirectional prefix/suffix extraction around anchor and reverses component order.
func GenerateCandidates(anchor string, lexicon map[string]uint16) []Candidate {
	anchor = strings.ToLower(strings.TrimSpace(anchor))
	if anchor == "" || len(lexicon) == 0 {
		return nil
	}

	var results []Candidate
	seen := make(map[string]struct{})

	for word, cost := range lexicon {
		if word == anchor {
			continue
		}

		add := func(component, generated string) {
			if component == "" || generated == word {
				return
			}
			key := word + "\x00" + generated
			if _, ok := seen[key]; ok {
				return
			}
			seen[key] = struct{}{}

			targetCost, exists := lexicon[generated]
			results = append(results, Candidate{
				Component:  component,
				Observed:   word,
				Generated:  generated,
				SourceCost: cost,
				TargetCost: targetCost,
				Exists:     exists,
			})
		}

		if strings.HasPrefix(word, anchor) {
			component := strings.TrimPrefix(word, anchor)
			add(component, component+anchor)
		}
		if strings.HasSuffix(word, anchor) {
			component := strings.TrimSuffix(word, anchor)
			add(component, anchor+component)
		}
	}

	slices.SortFunc(results, func(a, b Candidate) int {
		if a.Exists != b.Exists {
			if a.Exists {
				return -1
			}
			return 1
		}
		if a.SourceCost != b.SourceCost {
			return int(a.SourceCost) - int(b.SourceCost)
		}
		if a.Component != b.Component {
			return strings.Compare(a.Component, b.Component)
		}
		return strings.Compare(a.Observed, b.Observed)
	})

	return results
}

// DiscoverCandidateGroups aggregates bidirectional candidates by extracted component, enriches them
// with independent component recognition, estimated segmentation costs, and Viterbi boundary evidence.
func DiscoverCandidateGroups(lex *Lexicon, stats *Statistics, anchor string, filter CandidateFilter) []CandidateGroup {
	anchor = strings.ToLower(strings.TrimSpace(anchor))
	if lex == nil || anchor == "" {
		return []CandidateGroup{}
	}

	raw := GenerateCandidates(anchor, lex.Costs)
	if len(raw) == 0 {
		return []CandidateGroup{}
	}

	anchorCost, anchorKnown := lex.Costs[anchor]
	byComp := make(map[string]*CandidateGroup)
	var comps []string

	for _, c := range raw {
		g, ok := byComp[c.Component]
		if !ok {
			prefForm := anchor + c.Component
			suffForm := c.Component + anchor
			compCost, compKnown := lex.Costs[c.Component]

			var estCost uint64
			hasEst := false
			if anchorKnown && compKnown {
				estCost = uint64(anchorCost) + uint64(compCost)
				hasEst = true
			}
			var compPct float64
			if compKnown && stats != nil {
				compPct = stats.CostPercentile(compCost)
			}

			g = &CandidateGroup{
				Anchor:              anchor,
				Component:           c.Component,
				PrefixForm:          prefForm,
				SuffixForm:          suffForm,
				ComponentKnown:      compKnown,
				ComponentCost:       compCost,
				AnchorKnown:         anchorKnown,
				AnchorCost:          anchorCost,
				HasEstimatedSegCost: hasEst,
				EstimatedSegCost:    estCost,
				CandidateLength:     utf8.RuneCountInString(prefForm),
				ComponentPct:        compPct,
			}
			byComp[c.Component] = g
			comps = append(comps, c.Component)
		}

		if c.Observed == g.PrefixForm {
			g.PrefixObserved = true
			g.PrefixCost = c.SourceCost
			if c.Exists {
				g.SuffixObserved = true
				g.SuffixCost = c.TargetCost
			}
		} else if c.Observed == g.SuffixForm {
			g.SuffixObserved = true
			g.SuffixCost = c.SourceCost
			if c.Exists {
				g.PrefixObserved = true
				g.PrefixCost = c.TargetCost
			}
		}
	}

	evMode := normalizeCandidateEvidence(filter.Evidence)
	parseCfg := DefaultParseConfig()

	out := make([]CandidateGroup, 0, len(comps))
	for _, comp := range comps {
		g := byComp[comp]

		switch {
		case g.PrefixObserved && g.SuffixObserved:
			g.Evidence = "Both observed"
			g.BestObservedCost = g.PrefixCost
			if g.SuffixCost < g.BestObservedCost {
				g.BestObservedCost = g.SuffixCost
			}
		case g.PrefixObserved:
			g.Evidence = "Prefix observed"
			g.BestObservedCost = g.PrefixCost
		default:
			g.Evidence = "Suffix observed"
			g.BestObservedCost = g.SuffixCost
		}

		// Apply filters before expensive checks.
		switch evMode {
		case "both":
			if !(g.PrefixObserved && g.SuffixObserved) {
				continue
			}
		case "generated":
			if g.PrefixObserved && g.SuffixObserved {
				continue
			}
		case "prefix":
			if !g.PrefixObserved {
				continue
			}
		case "suffix":
			if !g.SuffixObserved {
				continue
			}
		}

		if filter.RecognizedOnly && !g.ComponentKnown {
			continue
		}
		if filter.MaxLength != nil && g.CandidateLength > *filter.MaxLength {
			continue
		}
		if filter.MaxCompCost != nil && (!g.ComponentKnown || g.ComponentCost > *filter.MaxCompCost) {
			continue
		}

		if g.ComponentKnown {
			if g.PrefixObserved && hasExactTwoTokenSplit(lex, g.PrefixForm, anchor, g.Component, parseCfg) {
				g.ViterbiSupported = true
			} else if g.SuffixObserved && hasExactTwoTokenSplit(lex, g.SuffixForm, g.Component, anchor, parseCfg) {
				g.ViterbiSupported = true
			}
		}
		if filter.ViterbiOnly && !g.ViterbiSupported {
			continue
		}

		out = append(out, *g)
	}

	slices.SortFunc(out, func(a, b CandidateGroup) int {
		aBoth := a.PrefixObserved && a.SuffixObserved
		bBoth := b.PrefixObserved && b.SuffixObserved
		if aBoth != bBoth {
			if aBoth {
				return -1
			}
			return 1
		}
		if a.ViterbiSupported != b.ViterbiSupported {
			if a.ViterbiSupported {
				return -1
			}
			return 1
		}
		if a.ComponentKnown != b.ComponentKnown {
			if a.ComponentKnown {
				return -1
			}
			return 1
		}
		if a.BestObservedCost != b.BestObservedCost {
			return int(a.BestObservedCost) - int(b.BestObservedCost)
		}
		return strings.Compare(a.Component, b.Component)
	})

	return out
}

// EnrichAndFilterCandidateGroups batch-looks up PrefixForm and SuffixForm in delegations.db
// and applies optional Section 2.6 DelegationFilter criteria.
func EnrichAndFilterCandidateGroups(
	groups []CandidateGroup,
	store *delegation.Store,
	f *DelegationFilter,
	refTime time.Time,
) []CandidateGroup {
	if len(groups) == 0 {
		return groups
	}
	forms := make([]string, 0, len(groups)*2)
	for _, g := range groups {
		forms = append(forms, g.PrefixForm, g.SuffixForm)
	}
	resMap := store.InspectBatch(forms, refTime)

	out := make([]CandidateGroup, 0, len(groups))
	for _, g := range groups {
		pRes := resMap[g.PrefixForm]
		sRes := resMap[g.SuffixForm]
		g.PrefixDelegation = &pRes
		g.SuffixDelegation = &sRes

		if f != nil && f.HasActiveFilters() {
			var pCostPtr, sCostPtr *uint64
			if g.PrefixObserved {
				c := uint64(g.PrefixCost)
				pCostPtr = &c
			} else if g.HasEstimatedSegCost {
				c := g.EstimatedSegCost
				pCostPtr = &c
			}
			if g.SuffixObserved {
				c := uint64(g.SuffixCost)
				sCostPtr = &c
			} else if g.HasEstimatedSegCost {
				c := g.EstimatedSegCost
				sCostPtr = &c
			}
			pMatch := MatchDelegationFilter(*f, g.PrefixForm, 2, pCostPtr, g.PrefixDelegation)
			sMatch := MatchDelegationFilter(*f, g.SuffixForm, 2, sCostPtr, g.SuffixDelegation)
			if !pMatch && !sMatch {
				continue
			}
		}
		out = append(out, g)
	}

	if f != nil && (f.Sort == "zones_desc" || f.Sort == "zones_asc" || f.Sort == "cost_asc" || f.Sort == "cost_desc") {
		maxZones := func(g CandidateGroup) int {
			mz := 0
			if g.PrefixDelegation != nil && g.PrefixDelegation.ZoneCount > mz {
				mz = g.PrefixDelegation.ZoneCount
			}
			if g.SuffixDelegation != nil && g.SuffixDelegation.ZoneCount > mz {
				mz = g.SuffixDelegation.ZoneCount
			}
			return mz
		}
		slices.SortFunc(out, func(a, b CandidateGroup) int {
			switch f.Sort {
			case "zones_desc":
				if za, zb := maxZones(a), maxZones(b); za != zb {
					return zb - za
				}
			case "zones_asc":
				if za, zb := maxZones(a), maxZones(b); za != zb {
					return za - zb
				}
			case "cost_asc":
				if a.BestObservedCost != b.BestObservedCost {
					return int(a.BestObservedCost) - int(b.BestObservedCost)
				}
			case "cost_desc":
				if a.BestObservedCost != b.BestObservedCost {
					return int(b.BestObservedCost) - int(a.BestObservedCost)
				}
			}
			return strings.Compare(a.Component, b.Component)
		})
	}
	return out
}

func hasExactTwoTokenSplit(lex *Lexicon, word, left, right string, cfg ParseConfig) bool {
	if len(word) > cfg.MaxInputLen {
		return false
	}
	interps, _, err := parseTopKSegments(lex, word, cfg)
	if err != nil {
		return false
	}
	for _, interp := range interps {
		if len(interp.Tokens) == 2 && interp.Tokens[0].Word == left && interp.Tokens[1].Word == right {
			return true
		}
	}
	return false
}

func normalizeCandidateEvidence(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "both", "generated", "prefix", "suffix":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "all"
	}
}

// GenerateExtendedCandidates produces substitution, combination, insertion, removal, and recursive
// permutation candidates from multi-token interpretations while separating observed vs estimated costs.
func GenerateExtendedCandidates(lex *Lexicon, input string, interps []RankedInterpretation, limit int) []ExtendedCandidate {
	if lex == nil || len(interps) == 0 {
		return []ExtendedCandidate{}
	}
	if limit <= 0 {
		limit = 20
	}

	seen := make(map[string]struct{})
	var out []ExtendedCandidate

	add := func(mech, src string, parts []string) {
		cand := strings.Join(parts, "")
		if cand == "" || cand == input || len(cand) > DefaultMaxInputLen {
			return
		}
		key := mech + "\x00" + cand
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}

		var est uint64
		for _, p := range parts {
			c, ok := lex.Costs[p]
			if !ok {
				return
			}
			est += uint64(c)
		}
		obsCost, exists := lex.Costs[cand]
		out = append(out, ExtendedCandidate{
			Mechanism:     mech,
			Source:        src,
			Candidate:     cand,
			Components:    parts,
			TokenCount:    len(parts),
			Exists:        exists,
			ObservedCost:  obsCost,
			EstimatedCost: est,
		})
	}

	// Collect top partner components for substitution / insertion from bidirectional lexicon compounds.
	topPartners := func(anchor string, wantRight bool, capN int) []string {
		type pair struct {
			word string
			cost uint16
		}
		var list []pair
		for w := range lex.Costs {
			if w == anchor {
				continue
			}
			var comp string
			if wantRight && strings.HasPrefix(w, anchor) {
				comp = strings.TrimPrefix(w, anchor)
			} else if !wantRight && strings.HasSuffix(w, anchor) {
				comp = strings.TrimSuffix(w, anchor)
			}
			if comp == "" {
				continue
			}
			if c, ok := lex.Costs[comp]; ok {
				list = append(list, pair{word: comp, cost: c})
			}
		}
		slices.SortFunc(list, func(a, b pair) int {
			if a.cost != b.cost {
				return int(a.cost) - int(b.cost)
			}
			return strings.Compare(a.word, b.word)
		})
		if len(list) > capN {
			list = list[:capN]
		}
		res := make([]string, len(list))
		for i, p := range list {
			res[i] = p.word
		}
		return res
	}

	// Frequent short insertion modifiers confirmed in the lexicon.
	modifiers := []string{"pro", "app", "online", "cloud", "tech", "web", "ai", "studio"}

	for _, interp := range interps {
		n := len(interp.Tokens)
		if n < 2 {
			continue
		}
		words := make([]string, n)
		for i, t := range interp.Tokens {
			words[i] = t.Word
		}
		srcLabel := strings.Join(words, " + ")

		// 1. Permutation (2 tokens) / Recursive segmentation (3+ tokens).
		mechName := "Permutation"
		if n >= 3 {
			mechName = "Recursive segmentation"
		}
		for _, permStr := range generateReorderedSlices(words) {
			add(mechName, srcLabel, permStr)
		}

		// 2. Component removal (3+ tokens: e.g. web+design+studio -> web+studio, web+design, design+studio).
		if n >= 3 {
			for skip := 0; skip < n; skip++ {
				reduced := make([]string, 0, n-1)
				for i, w := range words {
					if i != skip {
						reduced = append(reduced, w)
					}
				}
				add("Component removal", srcLabel, reduced)
			}
		}

		// 3. Component substitution (swap first or last token with frequent co-occurring components).
		rightSubs := topPartners(words[0], true, 4)
		for _, sub := range rightSubs {
			if sub == words[n-1] {
				continue
			}
			replaced := make([]string, n)
			copy(replaced, words)
			replaced[n-1] = sub
			add("Component substitution", srcLabel, replaced)
		}
		leftSubs := topPartners(words[n-1], false, 4)
		for _, sub := range leftSubs {
			if sub == words[0] {
				continue
			}
			replaced := make([]string, n)
			copy(replaced, words)
			replaced[0] = sub
			add("Component substitution", srcLabel, replaced)
		}

		// 4. Component insertion (append/prepend high-frequency modifiers when n == 2).
		if n == 2 {
			for _, m := range modifiers {
				if m == words[0] || m == words[1] {
					continue
				}
				if _, ok := lex.Costs[m]; !ok {
					continue
				}
				add("Component insertion", srcLabel, []string{words[0], words[1], m})
			}
		}
	}

	slices.SortFunc(out, func(a, b ExtendedCandidate) int {
		if a.Exists != b.Exists {
			if a.Exists {
				return -1
			}
			return 1
		}
		if a.EstimatedCost != b.EstimatedCost {
			if a.EstimatedCost < b.EstimatedCost {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Candidate, b.Candidate)
	})

	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func generateReorderedSlices(words []string) [][]string {
	if len(words) < 2 {
		return nil
	}
	seen := make(map[string]struct{})
	var out [][]string
	add := func(parts []string) {
		k := strings.Join(parts, "\x00")
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			cp := make([]string, len(parts))
			copy(cp, parts)
			out = append(out, cp)
		}
	}

	rev := make([]string, len(words))
	for i := range words {
		rev[i] = words[len(words)-1-i]
	}
	add(rev)

	if len(words) > 2 {
		// Left rotation and right rotation for recursive compound reordering (e.g. web+design+studio -> studio+web+design).
		rotRight := append([]string{words[len(words)-1]}, words[:len(words)-1]...)
		add(rotRight)
		rotLeft := append(append([]string{}, words[1:]...), words[0])
		add(rotLeft)
	}
	return out
}
