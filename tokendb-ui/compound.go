package main

import (
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"tokendb-ui/delegation"
)

// CompoundOp enumerates candidate generation operations in P2.
type CompoundOp string

const (
	CompOpObserved         CompoundOp = "observed"
	CompOpPermutation      CompoundOp = "permutation"
	CompOpSubstitution     CompoundOp = "substitution"
	CompOpComposition      CompoundOp = "composition"
	CompOpCrossComposition CompoundOp = "cross_composition"
	CompOpExpansion        CompoundOp = "expansion"
	CompOpReduction        CompoundOp = "reduction"
)

// CompoundEdge records one directed adjacency partner inside a Viterbi-segmented compound.
type CompoundEdge struct {
	Partner    string `json:"partner"`
	Source     string `json:"source"`
	SourceCost uint16 `json:"source_cost"`
	SegRank    uint8  `json:"seg_rank"`
	NumSegs    uint8  `json:"num_segs"`
}

// CompoundTri records a 3-segment recognized compound.
type CompoundTri struct {
	Parts      [3]string `json:"parts"`
	Source     string    `json:"source"`
	SourceCost uint16    `json:"source_cost"`
	SegRank    uint8     `json:"seg_rank"`
}

// CompoundTokenMetrics summarizes recognized boundary vs raw substring productivity for a token.
type CompoundTokenMetrics struct {
	Word           string  `json:"word"`
	CostMilli      uint16  `json:"cost_milli"`
	CPLen          int     `json:"cp_len"`
	LeftProd       int     `json:"left_prod"`
	RightProd      int     `json:"right_prod"`
	TotalProd      int     `json:"total_prod"`
	BidirCount     int     `json:"bidir_count"`
	Directionality float64 `json:"directionality"`
	ReversalRate   float64 `json:"reversal_rate"`
	RawLeftProd    int     `json:"raw_left_prod"`
	RawRightProd   int     `json:"raw_right_prod"`
	Stance         string  `json:"stance"`

	leftEdges  []CompoundEdge
	rightEdges []CompoundEdge
	leftSet    map[string]struct{}
	rightSet   map[string]struct{}
}

// CompoundCandidate represents a single observed or generated compound suggestion with provenance.
type CompoundCandidate struct {
	Rank                 int        `json:"rank"`
	Name                 string     `json:"name"`
	Anchor               string     `json:"anchor"`
	Component            string     `json:"component"`
	Extra                string     `json:"extra,omitempty"`
	Source               string     `json:"source,omitempty"`
	Op                   CompoundOp `json:"op"`
	IsPrefixAnchor       bool       `json:"is_prefix_anchor"`
	Form                 string     `json:"form"`
	ComponentDisplay     string     `json:"component_display"`
	SourceCostMilli      uint16     `json:"source_cost_milli,omitempty"`
	ComponentCostMilli   uint32     `json:"component_cost_milli"`
	Observed             bool       `json:"observed"`
	ObservedCostMilli    uint16     `json:"observed_cost_milli,omitempty"`
	SegmentationRank     uint8                        `json:"segmentation_rank,omitempty"`
	BidirectionalSupport bool                         `json:"bidirectional_support"`
	TokenCount           int                          `json:"token_count"`
	RankScore            float64                      `json:"rank_score"`
	Delegation           *delegation.DelegationResult `json:"delegation,omitempty"`
}

// CompoundExploreOptions controls candidate generation and filtering.
type CompoundExploreOptions struct {
	Profile string
	Filter  string // "all", "observed", "generated", "bidirectional"
	Op      string // "" / "all" or one of CompoundOp
	TopN    int
}

// CompoundDirectionalResult compares A+B vs B+A ordering using positional productivity & D(t).
type CompoundDirectionalResult struct {
	Left           string  `json:"left"`
	Right          string  `json:"right"`
	ForwardForm    string  `json:"forward_form"`
	ReverseForm    string  `json:"reverse_form"`
	Score          float64 `json:"score"`
	PreferredOrder string  `json:"preferred_order"`
	PreferredLabel string  `json:"preferred_label"`
	LeftMetrics    *CompoundTokenMetrics `json:"left_metrics,omitempty"`
	RightMetrics   *CompoundTokenMetrics `json:"right_metrics,omitempty"`
}

// CompoundIndex caches component adjacency graphs, productivity metrics, and 3-part compounds.
type CompoundIndex struct {
	Profile                string
	Lex                    *Lexicon
	Tokens                 map[string]*CompoundTokenMetrics
	TopProd                []*CompoundTokenMetrics
	Tris                   []CompoundTri
	VocabSize              int
	TotalBoundaryCompounds uint64
	TotalRawCompounds      uint64
	TotalDirectedEdges     uint64
}

// BuildCompoundIndex constructs the P2 compound relationship index for a lexicon and Viterbi profile.
func BuildCompoundIndex(lex *Lexicon, profile string) *CompoundIndex {
	if lex == nil {
		return &CompoundIndex{}
	}
	prof := NormalizeParseProfile(profile)
	if prof == "unigram" {
		prof = "boundary"
	}
	cfg := ApplyParseProfile(ParseConfig{
		MaxInterpretations: 5,
		MaxCostDeltaMilli:  0,
		MaxInputLen:        DefaultMaxInputLen,
	}, prof)

	idx := &CompoundIndex{
		Profile:   prof,
		Lex:       lex,
		Tokens:    make(map[string]*CompoundTokenMetrics, len(lex.Tokens)),
		TopProd:   make([]*CompoundTokenMetrics, 0, len(lex.Tokens)),
		VocabSize: len(lex.Tokens),
	}

	for i, tok := range lex.Tokens {
		m := &CompoundTokenMetrics{
			Word:      tok.Word,
			CostMilli: tok.Cost,
			CPLen:     lex.runeLens[i],
			Stance:    "balanced",
		}
		idx.Tokens[tok.Word] = m
		idx.TopProd = append(idx.TopProd, m)
	}

	// Precompute split DP slices per token (matching native C vit_segment_topk Top-5 logic without OOV merges).
	for _, tok := range lex.Tokens {
		w := tok.Word
		wlen := len(w)

		// 1. Raw substring prefix/suffix matches (for comparison against Viterbi boundaries).
		if wlen >= 4 {
			rawFound := false
			for split := 2; split+2 <= wlen; split++ {
				lw := w[:split]
				rw := w[split:]
				lm, okL := idx.Tokens[lw]
				if !okL {
					continue
				}
				rm, okR := idx.Tokens[rw]
				if !okR {
					continue
				}
				lm.RawRightProd++
				rm.RawLeftProd++
				rawFound = true
			}
			if rawFound {
				idx.TotalRawCompounds++
			}
		}

		// 2. Recognized Top-5 Viterbi decomposition (best multi-segment all-known path >= 2 chars/seg).
		parts := topRecognizedMultiSplit(lex, w, cfg)
		if parts == nil {
			continue
		}
		idx.TotalBoundaryCompounds++
		segRank := uint8(parts.rank)
		numSegs := uint8(len(parts.words))

		for k := 0; k+1 < len(parts.words); k++ {
			lw := parts.words[k]
			rw := parts.words[k+1]
			lm := idx.Tokens[lw]
			rm := idx.Tokens[rw]
			if lm == nil || rm == nil {
				continue
			}
			lm.rightEdges = append(lm.rightEdges, CompoundEdge{
				Partner:    rw,
				Source:     w,
				SourceCost: tok.Cost,
				SegRank:    segRank,
				NumSegs:    numSegs,
			})
			rm.leftEdges = append(rm.leftEdges, CompoundEdge{
				Partner:    lw,
				Source:     w,
				SourceCost: tok.Cost,
				SegRank:    segRank,
				NumSegs:    numSegs,
			})
			idx.TotalDirectedEdges++
		}

		if len(parts.words) == 3 {
			idx.Tris = append(idx.Tris, CompoundTri{
				Parts:      [3]string{parts.words[0], parts.words[1], parts.words[2]},
				Source:     w,
				SourceCost: tok.Cost,
				SegRank:    segRank,
			})
		}
	}

	for _, tk := range idx.TopProd {
		tk.LeftProd = len(tk.leftEdges)
		tk.RightProd = len(tk.rightEdges)
		tk.TotalProd = tk.LeftProd + tk.RightProd
		if tk.TotalProd > 0 {
			tk.Directionality = float64(tk.RightProd-tk.LeftProd) / float64(tk.TotalProd)
		}
		if tk.Directionality > 0.25 {
			tk.Stance = "prefix-leaning"
		} else if tk.Directionality < -0.25 {
			tk.Stance = "suffix-leaning"
		}

		if len(tk.leftEdges) > 0 && len(tk.rightEdges) > 0 {
			tk.leftSet = make(map[string]struct{}, len(tk.leftEdges))
			tk.rightSet = make(map[string]struct{}, len(tk.rightEdges))
			for _, e := range tk.leftEdges {
				tk.leftSet[e.Partner] = struct{}{}
			}
			bi := 0
			seenRight := make(map[string]struct{}, len(tk.rightEdges))
			for _, e := range tk.rightEdges {
				tk.rightSet[e.Partner] = struct{}{}
				if _, ok := seenRight[e.Partner]; ok {
					continue
				}
				seenRight[e.Partner] = struct{}{}
				if _, ok := tk.leftSet[e.Partner]; ok {
					bi++
				}
			}
			tk.BidirCount = bi
			unionCnt := tk.LeftProd + tk.RightProd - bi
			if unionCnt > 0 {
				tk.ReversalRate = float64(bi) / float64(unionCnt)
			}
		} else {
			if len(tk.leftEdges) > 0 {
				tk.leftSet = make(map[string]struct{}, len(tk.leftEdges))
				for _, e := range tk.leftEdges {
					tk.leftSet[e.Partner] = struct{}{}
				}
			}
			if len(tk.rightEdges) > 0 {
				tk.rightSet = make(map[string]struct{}, len(tk.rightEdges))
				for _, e := range tk.rightEdges {
					tk.rightSet[e.Partner] = struct{}{}
				}
			}
		}

		slices.SortFunc(tk.leftEdges, cmpCompoundEdgeByCost)
		slices.SortFunc(tk.rightEdges, cmpCompoundEdgeByCost)
	}

	slices.SortFunc(idx.TopProd, func(a, b *CompoundTokenMetrics) int {
		if a.TotalProd != b.TotalProd {
			return b.TotalProd - a.TotalProd
		}
		if a.CostMilli != b.CostMilli {
			return int(a.CostMilli) - int(b.CostMilli)
		}
		return strings.Compare(a.Word, b.Word)
	})

	return idx
}

type recognizedSplit struct {
	words []string
	rank  int
}

func topRecognizedMultiSplit(lex *Lexicon, w string, cfg ParseConfig) *recognizedSplit {
	n := len(w)
	if n < 4 || n > cfg.MaxInputLen {
		return nil
	}
	interps, _, err := parseTopKSegments(lex, w, ParseConfig{
		Profile:            cfg.Profile,
		MaxInterpretations: 5,
		MaxCostDeltaMilli:  0,
		MaxInputLen:        cfg.MaxInputLen,
		SplitPenMilli:      cfg.SplitPenMilli,
		ShortPenMilli:      cfg.ShortPenMilli,
	})
	if err != nil {
		return nil
	}
	for rankIdx, it := range interps {
		if len(it.Tokens) < 2 {
			continue
		}
		words := make([]string, len(it.Tokens))
		valid := true
		for i, t := range it.Tokens {
			if utf8.RuneCountInString(t.Word) < 2 {
				valid = false
				break
			}
			words[i] = t.Word
		}
		if valid {
			return &recognizedSplit{words: words, rank: rankIdx + 1}
		}
	}
	return nil
}

func cmpCompoundEdgeByCost(a, b CompoundEdge) int {
	if a.SourceCost != b.SourceCost {
		return int(a.SourceCost) - int(b.SourceCost)
	}
	return strings.Compare(a.Partner, b.Partner)
}

// DirectionalScore returns >0 if left+right is favored over right+left, <0 if reversed.
func (idx *CompoundIndex) DirectionalScore(left, right string) CompoundDirectionalResult {
	l := strings.ToLower(strings.TrimSpace(left))
	r := strings.ToLower(strings.TrimSpace(right))
	res := CompoundDirectionalResult{
		Left:        l,
		Right:       r,
		ForwardForm: l + r,
		ReverseForm: r + l,
	}
	if idx == nil || l == "" || r == "" {
		res.PreferredOrder = "neutral"
		res.PreferredLabel = "Insufficient metrics"
		return res
	}
	lm := idx.Tokens[l]
	rm := idx.Tokens[r]
	res.LeftMetrics = lm
	res.RightMetrics = rm
	if lm == nil || rm == nil {
		res.PreferredOrder = "neutral"
		res.PreferredLabel = "Token not in index"
		return res
	}

	fwd := math.Log1p(float64(lm.RightProd)) + math.Log1p(float64(rm.LeftProd)) +
		1.5*lm.Directionality - 1.5*rm.Directionality
	rev := math.Log1p(float64(rm.RightProd)) + math.Log1p(float64(lm.LeftProd)) +
		1.5*rm.Directionality - 1.5*lm.Directionality
	score := fwd - rev
	res.Score = score

	if score > 1e-6 {
		res.PreferredOrder = "forward"
		res.PreferredLabel = res.ForwardForm + " favored (" + l + " + " + r + ")"
	} else if score < -1e-6 {
		res.PreferredOrder = "reverse"
		res.PreferredLabel = res.ReverseForm + " favored (" + r + " + " + l + ")"
	} else {
		res.PreferredOrder = "tie"
		res.PreferredLabel = "Symmetric / tied"
	}
	return res
}

func (idx *CompoundIndex) scoreCandidate(left, right *CompoundTokenMetrics, op CompoundOp,
	srcCost uint16, segRank uint8, bidir bool, nameLen int) float64 {
	compCostNorm := float64(uint32(left.CostMilli)+uint32(right.CostMilli)) / 1000.0
	srcBonus := 0.0
	if srcCost > 0 {
		srcBonus = 16.0 - float64(srcCost)/1000.0
	}
	prodScore := 1.4*math.Log1p(float64(left.RightProd)) + 1.4*math.Log1p(float64(right.LeftProd))
	dirScore := 1.8 * (left.Directionality - right.Directionality)
	bidirBonus := 0.0
	if bidir {
		bidirBonus = 2.5
	}
	rankPen := 0.0
	if segRank > 1 {
		rankPen = 0.6 * float64(segRank-1)
	}
	lenPen := 0.05 * float64(nameLen)
	shortAffixPen := 0.0
	if left.CPLen <= 2 {
		shortAffixPen += 2.0
	}
	if right.CPLen <= 2 {
		shortAffixPen += 2.0
	}
	expPen := 0.0
	if op == CompOpExpansion {
		expPen = 2.0
	}
	return 25.0 - compCostNorm + 0.6*srcBonus + prodScore + dirScore +
		bidirBonus - rankPen - lenPen - shortAffixPen - expPen
}

// Explore generates and ranks P2 candidates across all transformations around anchor.
func (idx *CompoundIndex) Explore(anchor string, opts CompoundExploreOptions) []CompoundCandidate {
	if idx == nil {
		return nil
	}
	a := strings.ToLower(strings.TrimSpace(anchor))
	anc := idx.Tokens[a]
	if anc == nil {
		return nil
	}

	filter := strings.ToLower(strings.TrimSpace(opts.Filter))
	if filter == "" {
		filter = "all"
	}
	opFilter := strings.ToLower(strings.TrimSpace(opts.Op))
	if opFilter == "all" {
		opFilter = ""
	}
	topN := opts.TopN
	if topN <= 0 {
		topN = 50
	}
	if topN > 500 {
		topN = 500
	}
	maxPerOp := 150

	seen := make(map[string]struct{}, 512)
	cands := make([]CompoundCandidate, 0, 256)

	push := func(name, comp, extra, src string, op CompoundOp, isPrefix bool,
		srcCost uint16, segRank uint8, bidir bool) {
		if len(name) == 0 || len(name) > DefaultMaxInputLen || name == a {
			return
		}
		if _, exists := seen[name]; exists {
			return
		}
		cm := idx.Tokens[comp]
		if cm == nil {
			return
		}
		obsCost, obs := idx.Lex.Costs[name]

		seen[name] = struct{}{}

		if opFilter != "" && string(op) != opFilter {
			return
		}
		switch filter {
		case "observed":
			if !obs {
				return
			}
		case "generated":
			if obs {
				return
			}
		case "bidirectional":
			if !bidir {
				return
			}
		}

		lm, rm := anc, cm
		form := a + " + " + comp
		compDisplay := "+ " + comp
		if !isPrefix {
			lm, rm = cm, anc
			form = comp + " + " + a
			compDisplay = comp + " +"
		}
		if extra != "" && op == CompOpExpansion {
			compDisplay = comp + " + " + extra
			form = a + " + " + comp + " + " + extra
		} else if extra != "" {
			compDisplay = compDisplay + " (via " + extra + ")"
		}

		compCost := uint32(anc.CostMilli) + uint32(cm.CostMilli)
		if extra != "" {
			if em := idx.Tokens[extra]; em != nil {
				compCost += uint32(em.CostMilli)
			}
		}

		tokCount := 2
		if extra != "" && op == CompOpExpansion {
			tokCount = 3
		}
		cands = append(cands, CompoundCandidate{
			Name:                 name,
			Anchor:               a,
			Component:            comp,
			Extra:                extra,
			Source:               src,
			Op:                   op,
			IsPrefixAnchor:       isPrefix,
			Form:                 form,
			ComponentDisplay:     compDisplay,
			SourceCostMilli:      srcCost,
			ComponentCostMilli:   compCost,
			Observed:             obs,
			ObservedCostMilli:    obsCost,
			SegmentationRank:     segRank,
			BidirectionalSupport: bidir,
			TokenCount:           tokCount,
			RankScore:            idx.scoreCandidate(lm, rm, op, srcCost, segRank, bidir, len(name)),
		})
	}

	// 0. Observed 2-part compounds (or 3+-part adjacent pair reductions)
	for i, e := range anc.rightEdges {
		if i >= maxPerOp {
			break
		}
		name := a + e.Partner
		_, obs := idx.Lex.Costs[name]
		op := CompOpReduction
		if obs {
			op = CompOpObserved
		}
		_, bidir := anc.leftSet[e.Partner]
		push(name, e.Partner, "", e.Source, op, true, e.SourceCost, e.SegRank, bidir)
	}
	for i, e := range anc.leftEdges {
		if i >= maxPerOp {
			break
		}
		name := e.Partner + a
		_, obs := idx.Lex.Costs[name]
		op := CompOpReduction
		if obs {
			op = CompOpObserved
		}
		_, bidir := anc.rightSet[e.Partner]
		push(name, e.Partner, "", e.Source, op, false, e.SourceCost, e.SegRank, bidir)
	}

	// 1. Permutation: x+a -> a+x, a+x -> x+a
	permCnt := 0
	for _, e := range anc.leftEdges {
		if permCnt >= maxPerOp {
			break
		}
		if e.Partner == a {
			continue
		}
		push(a+e.Partner, e.Partner, "", e.Source, CompOpPermutation, true, e.SourceCost, e.SegRank, false)
		permCnt++
	}
	for _, e := range anc.rightEdges {
		if permCnt >= maxPerOp {
			break
		}
		if e.Partner == a {
			continue
		}
		push(e.Partner+a, e.Partner, "", e.Source, CompOpPermutation, false, e.SourceCost, e.SegRank, false)
		permCnt++
	}

	// 2. Substitution (prefix anchor) & Cross-composition (suffix anchor) via top-frequency edges
	subCnt := 0
	rLim := len(anc.rightEdges)
	if rLim > 16 {
		rLim = 16
	}
	for i := 0; i < rLim && subCnt < maxPerOp; i++ {
		c1 := anc.rightEdges[i].Partner
		c1Tk := idx.Tokens[c1]
		if c1Tk == nil {
			continue
		}
		altLim := len(c1Tk.leftEdges)
		if altLim > 8 {
			altLim = 8
		}
		for al := 0; al < altLim && subCnt < maxPerOp; al++ {
			a2 := c1Tk.leftEdges[al].Partner
			if a2 == a {
				continue
			}
			a2Tk := idx.Tokens[a2]
			if a2Tk == nil {
				continue
			}
			r2Lim := len(a2Tk.rightEdges)
			if r2Lim > 8 {
				r2Lim = 8
			}
			for k := 0; k < r2Lim && subCnt < maxPerOp; k++ {
				c2 := a2Tk.rightEdges[k].Partner
				if c2 == a || c2 == c1 {
					continue
				}
				e2 := a2Tk.rightEdges[k]
				push(a+c2, c2, c1, e2.Source, CompOpSubstitution, true, e2.SourceCost, e2.SegRank, false)
				subCnt++
			}
		}
	}

	lLim := len(anc.leftEdges)
	if lLim > 16 {
		lLim = 16
	}
	for i := 0; i < lLim && subCnt < maxPerOp; i++ {
		c1 := anc.leftEdges[i].Partner
		c1Tk := idx.Tokens[c1]
		if c1Tk == nil {
			continue
		}
		altLim := len(c1Tk.rightEdges)
		if altLim > 8 {
			altLim = 8
		}
		for al := 0; al < altLim && subCnt < maxPerOp; al++ {
			a2 := c1Tk.rightEdges[al].Partner
			if a2 == a {
				continue
			}
			a2Tk := idx.Tokens[a2]
			if a2Tk == nil {
				continue
			}
			l2Lim := len(a2Tk.leftEdges)
			if l2Lim > 8 {
				l2Lim = 8
			}
			for k := 0; k < l2Lim && subCnt < maxPerOp; k++ {
				c2 := a2Tk.leftEdges[k].Partner
				if c2 == a || c2 == c1 {
					continue
				}
				e2 := a2Tk.leftEdges[k]
				push(c2+a, c2, c1, e2.Source, CompOpCrossComposition, false, e2.SourceCost, e2.SegRank, false)
				subCnt++
			}
		}
	}

	// 3. Composition with globally productive tokens
	compCnt := 0
	for _, tk := range idx.TopProd {
		if compCnt >= maxPerOp || tk.TotalProd == 0 {
			break
		}
		if tk.Word == a {
			continue
		}
		push(a+tk.Word, tk.Word, "", "", CompOpComposition, true, 0, 0, false)
		push(tk.Word+a, tk.Word, "", "", CompOpComposition, false, 0, 0, false)
		compCnt += 2
	}

	// 4. Expansion (anchor + c1 + c2)
	expCnt := 0
	expLim := len(anc.rightEdges)
	if expLim > 8 {
		expLim = 8
	}
	for i := 0; i < expLim && expCnt < maxPerOp/2; i++ {
		e1 := anc.rightEdges[i]
		c1Tk := idx.Tokens[e1.Partner]
		if c1Tk == nil {
			continue
		}
		r2Lim := len(c1Tk.rightEdges)
		if r2Lim > 4 {
			r2Lim = 4
		}
		for k := 0; k < r2Lim; k++ {
			c2 := c1Tk.rightEdges[k].Partner
			if c2 == a || c2 == e1.Partner {
				continue
			}
			push(a+e1.Partner+c2, e1.Partner, c2, e1.Source, CompOpExpansion, true, e1.SourceCost, e1.SegRank, false)
			expCnt++
		}
	}

	// 5. Reduction from 3-segment compounds containing anchor at edges
	redCnt := 0
	for _, tr := range idx.Tris {
		if redCnt >= maxPerOp/2 {
			break
		}
		if tr.Parts[0] == a {
			push(a+tr.Parts[2], tr.Parts[2], tr.Parts[1], tr.Source, CompOpReduction, true, tr.SourceCost, tr.SegRank, false)
			redCnt++
		} else if tr.Parts[2] == a {
			push(tr.Parts[0]+a, tr.Parts[0], tr.Parts[1], tr.Source, CompOpReduction, false, tr.SourceCost, tr.SegRank, false)
			redCnt++
		}
	}

	slices.SortFunc(cands, func(x, y CompoundCandidate) int {
		if x.RankScore != y.RankScore {
			if x.RankScore > y.RankScore {
				return -1
			}
			return 1
		}
		return strings.Compare(x.Name, y.Name)
	})

	if len(cands) > topN {
		cands = cands[:topN]
	}
	for i := range cands {
		cands[i].Rank = i + 1
	}
	return cands
}

// EnrichAndFilterCompoundCandidates enriches P2 candidates with delegation metadata,
// applies optional Section 2.6 filters, re-sorts if requested, and caps to topN.
func EnrichAndFilterCompoundCandidates(
	cands []CompoundCandidate,
	store *delegation.Store,
	f *DelegationFilter,
	topN int,
	refTime time.Time,
) []CompoundCandidate {
	if len(cands) == 0 {
		return cands
	}
	names := make([]string, len(cands))
	for i, c := range cands {
		names[i] = c.Name
	}
	resMap := store.InspectBatch(names, refTime)

	out := make([]CompoundCandidate, 0, len(cands))
	for _, c := range cands {
		r := resMap[c.Name]
		c.Delegation = &r
		if f != nil && f.HasActiveFilters() {
			effCost := uint64(c.ComponentCostMilli)
			if c.Observed {
				effCost = uint64(c.ObservedCostMilli)
			}
			tokCnt := c.TokenCount
			if tokCnt <= 0 {
				tokCnt = 2
			}
			if !MatchDelegationFilter(*f, c.Name, tokCnt, &effCost, c.Delegation) {
				continue
			}
		}
		out = append(out, c)
	}

	if f != nil && f.Sort != "" && f.Sort != "rank" {
		slices.SortFunc(out, func(a, b CompoundCandidate) int {
			za, zb := 0, 0
			if a.Delegation != nil {
				za = a.Delegation.ZoneCount
			}
			if b.Delegation != nil {
				zb = b.Delegation.ZoneCount
			}
			ca := uint64(a.ComponentCostMilli)
			if a.Observed {
				ca = uint64(a.ObservedCostMilli)
			}
			cb := uint64(b.ComponentCostMilli)
			if b.Observed {
				cb = uint64(b.ObservedCostMilli)
			}
			switch f.Sort {
			case "zones_desc":
				if za != zb {
					return zb - za
				}
			case "zones_asc":
				if za != zb {
					return za - zb
				}
			case "cost_asc":
				if ca != cb {
					if ca < cb {
						return -1
					}
					return 1
				}
			case "cost_desc":
				if ca != cb {
					if ca > cb {
						return -1
					}
					return 1
				}
			case "alpha_asc":
				return strings.Compare(a.Name, b.Name)
			}
			if a.RankScore != b.RankScore {
				if a.RankScore > b.RankScore {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Name, b.Name)
		})
	}

	if topN > 0 && len(out) > topN {
		out = out[:topN]
	}
	for i := range out {
		out[i].Rank = i + 1
	}
	return out
}
