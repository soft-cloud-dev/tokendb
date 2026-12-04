package main

import (
	"container/list"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultHistoryMaxCache = 8
	defaultDiffMinDelta    = uint16(1000)
	defaultDiffLimit       = 50
	maxDiffLimit           = 500
)

var (
	snapshotFilePattern = regexp.MustCompile(`^lex-(\d{4}-\d{2}-\d{2})\.tsv(\.zst)?$`)
	snapshotDatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// SnapshotRef identifies a discovered dated lexicon snapshot file on disk.
type SnapshotRef struct {
	Date    string    `json:"date"`
	Path    string    `json:"-"`
	Format  string    `json:"format"`
	ModTime time.Time `json:"mod_time"`
	Size    int64     `json:"size_bytes"`
}

// SnapshotSummary captures aggregate metrics and compatibility headers for a dated snapshot.
type SnapshotSummary struct {
	Date            string      `json:"date"`
	LexiconID       string      `json:"lexicon_id"`
	UniqueTokens    int         `json:"unique_tokens"`
	CostLevels      int         `json:"cost_levels"`
	MinCostMilli    uint16      `json:"min_cost_milli"`
	MaxCostMilli    uint16      `json:"max_cost_milli"`
	MeanCostMilli   float64     `json:"mean_cost_milli"`
	MedianCostMilli float64     `json:"median_cost_milli"`
	MinCost         float64     `json:"min_cost"`
	MaxCost         float64     `json:"max_cost"`
	MeanCost        float64     `json:"mean_cost"`
	MedianCost      float64     `json:"median_cost"`
	CostStep        string      `json:"cost_step,omitempty"`
	KLex            string      `json:"k_lex,omitempty"`
	KLexTwoChar     string      `json:"k_lex_two_char,omitempty"`
	CorpusZones     string      `json:"corpus_zones,omitempty"`
	LengthCounts    map[int]int `json:"length_counts,omitempty"`

	path    string
	modTime time.Time
	size    int64
}

// VocabSeriesPoint represents one day on the vocabulary size and cost trend series.
type VocabSeriesPoint struct {
	Date         string  `json:"date"`
	UniqueTokens int     `json:"unique_tokens"`
	CostLevels   int     `json:"cost_levels"`
	MeanCost     float64 `json:"mean_cost"`
	MedianCost   float64 `json:"median_cost"`
}

// WordPoint represents a token's presence and cost on a single snapshot date.
type WordPoint struct {
	Date       string  `json:"date"`
	Present    bool    `json:"present"`
	CostMilli  uint16  `json:"cost_milli,omitempty"`
	Cost       float64 `json:"cost,omitempty"`
	DeltaMilli int     `json:"delta_milli,omitempty"`
	DeltaCost  float64 `json:"delta_cost,omitempty"`
	HasDelta   bool    `json:"has_delta,omitempty"`
}

// Mover describes a token whose cost changed by at least min_delta between two snapshots.
type Mover struct {
	Word       string  `json:"word"`
	FromCost   uint16  `json:"from_cost_milli"`
	ToCost     uint16  `json:"to_cost_milli"`
	DeltaMilli int     `json:"delta_milli"`
	AbsDelta   uint16  `json:"abs_delta_milli"`
	FromFloat  float64 `json:"from_cost"`
	ToFloat    float64 `json:"to_cost"`
	DeltaFloat float64 `json:"delta"`
	Direction  string  `json:"direction"` // "cheaper" or "costlier"
}

// Diff summarizes vocabulary and cost changes between two dated snapshots.
type Diff struct {
	From          string   `json:"from"`
	To            string   `json:"to"`
	FromTokens    int      `json:"from_tokens"`
	ToTokens      int      `json:"to_tokens"`
	CommonTokens  int      `json:"common_tokens"`
	ChangedCount  int      `json:"changed_count"`
	MoverCount    int      `json:"mover_count"`
	AddedCount    int      `json:"added_count"`
	RemovedCount  int      `json:"removed_count"`
	MeanDelta     float64  `json:"mean_delta_milli"`
	MeanDeltaCost float64  `json:"mean_delta"`
	MinDelta      uint16   `json:"min_delta_milli"`
	Limit         int      `json:"limit"`
	Added         []Token  `json:"added"`
	Removed       []Token  `json:"removed"`
	Movers        []Mover  `json:"movers"`
	Warnings      []string `json:"warnings,omitempty"`
}

// ChartPoint holds precomputed SVG coordinates for a trend or timeline chart point.
type ChartPoint struct {
	X       float64
	Y       float64
	Date    string
	Label   string
	Present bool
}

// TrendChart holds precomputed SVG geometry for inline HTML templates.
type TrendChart struct {
	Width     int
	Height    int
	BaseY     int
	Segments  []string
	AreaPath  string
	Points    []ChartPoint
	MinLabel  string
	MaxLabel  string
	FirstDate string
	LastDate  string
	AriaLabel string
}

type cachedLexiconEntry struct {
	date    string
	path    string
	modTime time.Time
	size    int64
	lex     *Lexicon
}

// History manages discovery, summary caching, and bounded LRU lexicon caching across dated snapshots.
type History struct {
	mu          sync.Mutex
	dir         string
	primaryPath string
	primaryLex  *Lexicon
	maxCache    int

	refs        []SnapshotRef
	refByDate   map[string]SnapshotRef
	summaries   map[string]SnapshotSummary
	orderedSums []SnapshotSummary

	lruList  *list.List
	lruIndex map[string]*list.Element
}

// NewHistory creates a History manager over dir. primaryPath and primaryLex (optional) allow
// reusing the already-loaded server lexicon without double memory or re-parsing.
func NewHistory(dir, primaryPath string, primaryLex *Lexicon) *History {
	resolvedPrimary := ""
	if primaryPath != "" {
		if r, err := filepath.EvalSymlinks(primaryPath); err == nil {
			resolvedPrimary = r
		} else if abs, err := filepath.Abs(primaryPath); err == nil {
			resolvedPrimary = abs
		} else {
			resolvedPrimary = primaryPath
		}
	}

	return &History{
		dir:         dir,
		primaryPath: resolvedPrimary,
		primaryLex:  primaryLex,
		maxCache:    defaultHistoryMaxCache,
		refByDate:   make(map[string]SnapshotRef),
		summaries:   make(map[string]SnapshotSummary),
		lruList:     list.New(),
		lruIndex:    make(map[string]*list.Element),
	}
}

// Dir returns the configured snapshot directory.
func (h *History) Dir() string {
	if h == nil {
		return ""
	}
	return h.dir
}

// Count returns the number of discovered snapshots after refreshing from disk.
func (h *History) Count() int {
	if h == nil {
		return 0
	}
	sums, err := h.Snapshots()
	if err != nil {
		return 0
	}
	return len(sums)
}

// IsValidSnapshotDate checks YYYY-MM-DD syntax and calendar validity.
func IsValidSnapshotDate(date string) bool {
	if !snapshotDatePattern.MatchString(date) {
		return false
	}
	_, err := time.Parse("2006-01-02", date)
	return err == nil
}

// DiscoverSnapshots scans dir for files matching lex-YYYY-MM-DD.tsv[.zst], ignoring variants
// like -milli or -net. When both .tsv.zst and .tsv exist for a date, .tsv.zst is preferred.
func DiscoverSnapshots(dir string) ([]SnapshotRef, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	byDate := make(map[string]SnapshotRef)
	for _, entry := range entries {
		name := entry.Name()
		m := snapshotFilePattern.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		dateStr := m[1]
		if !IsValidSnapshotDate(dateStr) {
			continue
		}

		fullPath := filepath.Join(dir, name)
		info, err := os.Stat(fullPath)
		if err != nil || info.IsDir() {
			continue
		}

		format := "tsv"
		if m[2] == ".zst" {
			format = "tsv.zst"
		}

		ref := SnapshotRef{
			Date:    dateStr,
			Path:    fullPath,
			Format:  format,
			ModTime: info.ModTime().UTC(),
			Size:    info.Size(),
		}

		if prev, exists := byDate[dateStr]; exists {
			// Prefer compressed .tsv.zst over plain .tsv when both exist for the same date.
			if prev.Format == "tsv.zst" && ref.Format != "tsv.zst" {
				continue
			}
		}
		byDate[dateStr] = ref
	}

	refs := make([]SnapshotRef, 0, len(byDate))
	for _, ref := range byDate {
		refs = append(refs, ref)
	}
	slices.SortFunc(refs, func(a, b SnapshotRef) int {
		return strings.Compare(a.Date, b.Date)
	})
	return refs, nil
}

// Refresh re-scans the snapshot directory and builds/updates summaries for new or modified snapshots.
func (h *History) Refresh() error {
	if h == nil || strings.TrimSpace(h.dir) == "" {
		return nil
	}
	refs, err := DiscoverSnapshots(h.dir)
	if err != nil {
		if os.IsNotExist(err) {
			h.mu.Lock()
			h.refs = nil
			h.refByDate = make(map[string]SnapshotRef)
			h.orderedSums = nil
			h.mu.Unlock()
			return nil
		}
		return err
	}

	h.mu.Lock()
	existingSums := make(map[string]SnapshotSummary, len(h.summaries))
	for k, v := range h.summaries {
		existingSums[k] = v
	}
	primaryPath := h.primaryPath
	primaryLex := h.primaryLex
	h.mu.Unlock()

	newSummaries := make(map[string]SnapshotSummary, len(refs))
	ordered := make([]SnapshotSummary, 0, len(refs))
	newRefByDate := make(map[string]SnapshotRef, len(refs))

	for _, ref := range refs {
		newRefByDate[ref.Date] = ref
		if prev, ok := existingSums[ref.Date]; ok &&
			prev.path == ref.Path &&
			prev.modTime.Equal(ref.ModTime) &&
			prev.size == ref.Size {
			newSummaries[ref.Date] = prev
			ordered = append(ordered, prev)
			continue
		}

		var sum SnapshotSummary
		if primaryLex != nil && primaryPath != "" && sameResolvedPath(ref.Path, primaryPath) {
			sum = SummarizeLexicon(primaryLex, ref)
		} else {
			loaded, err := LoadLexiconSummary(ref)
			if err != nil {
				return fmt.Errorf("summarize snapshot %s (%s): %w", ref.Date, ref.Path, err)
			}
			sum = loaded
		}
		newSummaries[ref.Date] = sum
		ordered = append(ordered, sum)
	}

	h.mu.Lock()
	h.refs = refs
	h.refByDate = newRefByDate
	h.summaries = newSummaries
	h.orderedSums = ordered
	for date, elem := range h.lruIndex {
		entry := elem.Value.(*cachedLexiconEntry)
		ref, ok := newRefByDate[date]
		if !ok || entry.path != ref.Path || !entry.modTime.Equal(ref.ModTime) || entry.size != ref.Size {
			h.lruList.Remove(elem)
			delete(h.lruIndex, date)
		}
	}
	h.mu.Unlock()
	return nil
}

// Snapshots returns all discovered snapshot summaries ordered ascending by date.
func (h *History) Snapshots() ([]SnapshotSummary, error) {
	if h == nil {
		return nil, nil
	}
	if err := h.Refresh(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]SnapshotSummary, len(h.orderedSums))
	copy(out, h.orderedSums)
	return out, nil
}

// VocabSeries returns the time series of vocabulary metrics across discovered snapshots.
func (h *History) VocabSeries() ([]VocabSeriesPoint, error) {
	sums, err := h.Snapshots()
	if err != nil {
		return nil, err
	}
	out := make([]VocabSeriesPoint, 0, len(sums))
	for _, s := range sums {
		out = append(out, VocabSeriesPoint{
			Date:         s.Date,
			UniqueTokens: s.UniqueTokens,
			CostLevels:   s.CostLevels,
			MeanCost:     s.MeanCost,
			MedianCost:   s.MedianCost,
		})
	}
	return out, nil
}

// WordTimeline returns the word's cost trajectory across all discovered snapshot dates.
func (h *History) WordTimeline(rawWord string) ([]WordPoint, error) {
	if h == nil {
		return nil, nil
	}
	word := strings.ToLower(strings.TrimSpace(rawWord))
	if word == "" {
		return nil, nil
	}
	if err := h.Refresh(); err != nil {
		return nil, err
	}

	h.mu.Lock()
	refs := make([]SnapshotRef, len(h.refs))
	copy(refs, h.refs)
	h.mu.Unlock()

	if len(refs) == 0 {
		return nil, nil
	}

	points := make([]WordPoint, 0, len(refs))
	var prevPresent *WordPoint

	for _, ref := range refs {
		lex, err := h.getLexicon(ref)
		if err != nil {
			return nil, err
		}
		pt := WordPoint{Date: ref.Date}
		if cost, ok := lex.Costs[word]; ok {
			pt.Present = true
			pt.CostMilli = cost
			pt.Cost = float64(cost) / 1000.0
			if prevPresent != nil {
				delta := int(cost) - int(prevPresent.CostMilli)
				pt.DeltaMilli = delta
				pt.DeltaCost = float64(delta) / 1000.0
				pt.HasDelta = true
			}
		}
		points = append(points, pt)
		if pt.Present {
			cp := pt
			prevPresent = &cp
		}
	}
	return points, nil
}

// Compare computes set differences and cost movers between two validated snapshot dates.
func (h *History) Compare(fromDate, toDate string, minDelta uint16, limit int) (*Diff, error) {
	if h == nil {
		return nil, errors.New("history is not initialized")
	}
	if !IsValidSnapshotDate(fromDate) {
		return nil, fmt.Errorf("invalid from date %q (expected YYYY-MM-DD)", fromDate)
	}
	if !IsValidSnapshotDate(toDate) {
		return nil, fmt.Errorf("invalid to date %q (expected YYYY-MM-DD)", toDate)
	}
	if err := h.Refresh(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultDiffLimit
	}
	if limit > maxDiffLimit {
		limit = maxDiffLimit
	}

	h.mu.Lock()
	fromRef, okFrom := h.refByDate[fromDate]
	toRef, okTo := h.refByDate[toDate]
	fromSum := h.summaries[fromDate]
	toSum := h.summaries[toDate]
	h.mu.Unlock()

	if !okFrom {
		return nil, fmt.Errorf("snapshot %q not found", fromDate)
	}
	if !okTo {
		return nil, fmt.Errorf("snapshot %q not found", toDate)
	}

	fromLex, err := h.getLexicon(fromRef)
	if err != nil {
		return nil, fmt.Errorf("load snapshot %s: %w", fromDate, err)
	}
	toLex, err := h.getLexicon(toRef)
	if err != nil {
		return nil, fmt.Errorf("load snapshot %s: %w", toDate, err)
	}

	var added, removed []Token
	var movers []Mover
	common := 0
	changed := 0
	moverCount := 0
	var deltaSum int64

	for _, t := range toLex.Tokens {
		oldCost, ok := fromLex.Costs[t.Word]
		if !ok {
			added = append(added, t)
			continue
		}
		common++
		d := int(t.Cost) - int(oldCost)
		deltaSum += int64(d)
		if d != 0 {
			changed++
		}
		absD := uint16(d)
		if d < 0 {
			absD = uint16(-d)
		}
		if absD >= minDelta {
			moverCount++
			dir := "costlier"
			if d < 0 {
				dir = "cheaper"
			} else if d == 0 {
				dir = "unchanged"
			}
			movers = append(movers, Mover{
				Word:       t.Word,
				FromCost:   oldCost,
				ToCost:     t.Cost,
				DeltaMilli: d,
				AbsDelta:   absD,
				FromFloat:  float64(oldCost) / 1000.0,
				ToFloat:    float64(t.Cost) / 1000.0,
				DeltaFloat: float64(d) / 1000.0,
				Direction:  dir,
			})
		}
	}

	for _, t := range fromLex.Tokens {
		if _, ok := toLex.Costs[t.Word]; !ok {
			removed = append(removed, t)
		}
	}

	sortTokensByCostAsc := func(items []Token) {
		slices.SortFunc(items, func(a, b Token) int {
			if a.Cost != b.Cost {
				return int(a.Cost) - int(b.Cost)
			}
			return strings.Compare(a.Word, b.Word)
		})
	}
	sortTokensByCostAsc(added)
	sortTokensByCostAsc(removed)

	slices.SortFunc(movers, func(a, b Mover) int {
		if a.AbsDelta != b.AbsDelta {
			return int(b.AbsDelta) - int(a.AbsDelta)
		}
		if a.DeltaMilli != b.DeltaMilli {
			return a.DeltaMilli - b.DeltaMilli
		}
		return strings.Compare(a.Word, b.Word)
	})

	addedCount := len(added)
	removedCount := len(removed)
	if len(added) > limit {
		added = added[:limit]
	}
	if len(removed) > limit {
		removed = removed[:limit]
	}
	if len(movers) > limit {
		movers = movers[:limit]
	}
	if added == nil {
		added = []Token{}
	}
	if removed == nil {
		removed = []Token{}
	}
	if movers == nil {
		movers = []Mover{}
	}

	meanDelta := 0.0
	if common > 0 {
		meanDelta = float64(deltaSum) / float64(common)
	}

	return &Diff{
		From:          fromDate,
		To:            toDate,
		FromTokens:    len(fromLex.Tokens),
		ToTokens:      len(toLex.Tokens),
		CommonTokens:  common,
		ChangedCount:  changed,
		MoverCount:    moverCount,
		AddedCount:    addedCount,
		RemovedCount:  removedCount,
		MeanDelta:     meanDelta,
		MeanDeltaCost: meanDelta / 1000.0,
		MinDelta:      minDelta,
		Limit:         limit,
		Added:         added,
		Removed:       removed,
		Movers:        movers,
		Warnings:      compatibilityWarnings(fromSum, toSum),
	}, nil
}

func compatibilityWarnings(a, b SnapshotSummary) []string {
	var warnings []string
	if a.CostStep != b.CostStep {
		warnings = append(warnings, fmt.Sprintf("cost_step changed from %q to %q; raw cost deltas may not be directly comparable", displayHeaderVal(a.CostStep), displayHeaderVal(b.CostStep)))
	}
	if a.KLex != b.KLex {
		warnings = append(warnings, fmt.Sprintf("k_lex threshold changed from %q to %q; vocabulary additions/removals reflect threshold shift", displayHeaderVal(a.KLex), displayHeaderVal(b.KLex)))
	}
	if a.KLexTwoChar != b.KLexTwoChar {
		warnings = append(warnings, fmt.Sprintf("k_lex_two_char threshold changed from %q to %q; 2-char token inclusion changed", displayHeaderVal(a.KLexTwoChar), displayHeaderVal(b.KLexTwoChar)))
	}
	if a.CorpusZones != "" && b.CorpusZones != "" && a.CorpusZones != b.CorpusZones {
		warnings = append(warnings, fmt.Sprintf("corpus_zones changed from %s to %s; token counts reflect zone coverage differences", a.CorpusZones, b.CorpusZones))
	}
	return warnings
}

func displayHeaderVal(v string) string {
	if v == "" {
		return "(unset)"
	}
	return v
}

func (h *History) getLexicon(ref SnapshotRef) (*Lexicon, error) {
	h.mu.Lock()
	if h.primaryLex != nil && h.primaryPath != "" && sameResolvedPath(ref.Path, h.primaryPath) {
		lex := h.primaryLex
		h.mu.Unlock()
		return lex, nil
	}
	if elem, ok := h.lruIndex[ref.Date]; ok {
		entry := elem.Value.(*cachedLexiconEntry)
		if entry.path == ref.Path && entry.modTime.Equal(ref.ModTime) && entry.size == ref.Size {
			h.lruList.MoveToFront(elem)
			lex := entry.lex
			h.mu.Unlock()
			return lex, nil
		}
		h.lruList.Remove(elem)
		delete(h.lruIndex, ref.Date)
	}
	h.mu.Unlock()

	lex, err := LoadLexicon(ref.Path)
	if err != nil {
		return nil, err
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if elem, ok := h.lruIndex[ref.Date]; ok {
		entry := elem.Value.(*cachedLexiconEntry)
		if entry.path == ref.Path && entry.modTime.Equal(ref.ModTime) && entry.size == ref.Size {
			h.lruList.MoveToFront(elem)
			return entry.lex, nil
		}
		h.lruList.Remove(elem)
		delete(h.lruIndex, ref.Date)
	}
	maxCache := h.maxCache
	if maxCache <= 0 {
		maxCache = defaultHistoryMaxCache
	}
	for h.lruList.Len() >= maxCache {
		back := h.lruList.Back()
		if back == nil {
			break
		}
		evicted := h.lruList.Remove(back).(*cachedLexiconEntry)
		delete(h.lruIndex, evicted.date)
	}
	entry := &cachedLexiconEntry{
		date:    ref.Date,
		path:    ref.Path,
		modTime: ref.ModTime,
		size:    ref.Size,
		lex:     lex,
	}
	elem := h.lruList.PushFront(entry)
	h.lruIndex[ref.Date] = elem
	return lex, nil
}

func sameResolvedPath(a, b string) bool {
	if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	if errA != nil {
		ra, _ = filepath.Abs(a)
	}
	rb, errB := filepath.EvalSymlinks(b)
	if errB != nil {
		rb, _ = filepath.Abs(b)
	}
	return ra != "" && ra == rb
}

// SummarizeLexicon builds a SnapshotSummary from an already-loaded Lexicon without re-reading disk.
func SummarizeLexicon(lex *Lexicon, ref SnapshotRef) SnapshotSummary {
	stats := ComputeStatistics(lex)
	lenCounts := make(map[int]int, len(stats.LengthDistribution))
	for _, b := range stats.LengthDistribution {
		lenCounts[b.Length] = b.Count
	}
	lexID := lex.Metadata["lexicon_id"]
	if lexID == "" {
		lexID = "lex-" + ref.Date
	}
	return SnapshotSummary{
		Date:            ref.Date,
		LexiconID:       lexID,
		UniqueTokens:    stats.UniqueTokens,
		CostLevels:      stats.CostLevels,
		MinCostMilli:    stats.MinCostMilli,
		MaxCostMilli:    stats.MaxCostMilli,
		MeanCostMilli:   stats.MeanCostMilli,
		MedianCostMilli: stats.MedianCostMilli,
		MinCost:         stats.MinCost,
		MaxCost:         stats.MaxCost,
		MeanCost:        stats.MeanCost,
		MedianCost:      stats.MedianCost,
		CostStep:        lex.Metadata["cost_step"],
		KLex:            lex.Metadata["k_lex"],
		KLexTwoChar:     lex.Metadata["k_lex_two_char"],
		CorpusZones:     lex.Metadata["corpus_zones"],
		LengthCounts:    lenCounts,
		path:            ref.Path,
		modTime:         ref.ModTime,
		size:            ref.Size,
	}
}

// LoadLexiconSummary streams a snapshot file and computes its SnapshotSummary without retaining
// the per-word slice or map in memory.
func LoadLexiconSummary(ref SnapshotRef) (SnapshotSummary, error) {
	var sum SnapshotSummary
	err := withLexiconReader(ref.Path, func(r io.Reader) error {
		var parseErr error
		sum, parseErr = summarizeLexiconFromReader(r, ref)
		return parseErr
	})
	if err != nil {
		return SnapshotSummary{}, err
	}
	return sum, nil
}

func summarizeLexiconFromReader(r io.Reader, ref SnapshotRef) (SnapshotSummary, error) {
	dist := make(map[uint16]int)
	lenCounts := make(map[int]int)
	total := 0
	var costSum uint64
	minCost := uint16(math.MaxUint16)
	maxCost := uint16(0)

	meta, _, err := streamLexicon(r, func(_ int, word string, cost uint16) error {
		total++
		costSum += uint64(cost)
		if cost < minCost {
			minCost = cost
		}
		if cost > maxCost {
			maxCost = cost
		}
		dist[cost]++
		lenCounts[utf8.RuneCountInString(word)]++
		return nil
	})
	if err != nil {
		return SnapshotSummary{}, err
	}

	levels := make([]uint16, 0, len(dist))
	for c := range dist {
		levels = append(levels, c)
	}
	slices.Sort(levels)
	medMilli := medianFromLevels(levels, dist, total)
	meanMilli := float64(costSum) / float64(total)

	lexID := meta["lexicon_id"]
	if lexID == "" {
		lexID = "lex-" + ref.Date
	}

	return SnapshotSummary{
		Date:            ref.Date,
		LexiconID:       lexID,
		UniqueTokens:    total,
		CostLevels:      len(dist),
		MinCostMilli:    minCost,
		MaxCostMilli:    maxCost,
		MeanCostMilli:   meanMilli,
		MedianCostMilli: medMilli,
		MinCost:         float64(minCost) / 1000.0,
		MaxCost:         float64(maxCost) / 1000.0,
		MeanCost:        meanMilli / 1000.0,
		MedianCost:      medMilli / 1000.0,
		CostStep:        meta["cost_step"],
		KLex:            meta["k_lex"],
		KLexTwoChar:     meta["k_lex_two_char"],
		CorpusZones:     meta["corpus_zones"],
		LengthCounts:    lenCounts,
		path:            ref.Path,
		modTime:         ref.ModTime,
		size:            ref.Size,
	}, nil
}

// BuildVocabTrendChart precomputes SVG polyline and point coordinates for VocabSeries.
func BuildVocabTrendChart(series []VocabSeriesPoint) *TrendChart {
	if len(series) == 0 {
		return nil
	}
	minV, maxV := series[0].UniqueTokens, series[0].UniqueTokens
	for _, p := range series[1:] {
		if p.UniqueTokens < minV {
			minV = p.UniqueTokens
		}
		if p.UniqueTokens > maxV {
			maxV = p.UniqueTokens
		}
	}

	const (
		width     = 640
		height    = 160
		padLeft   = 62
		padRight  = 18
		padTop    = 16
		padBottom = 26
	)
	plotW := float64(width - padLeft - padRight)
	plotH := float64(height - padTop - padBottom)
	baseY := height - padBottom

	pts := make([]ChartPoint, len(series))
	var polyParts []string
	for i, s := range series {
		x := float64(padLeft) + plotW/2.0
		if len(series) > 1 {
			x = float64(padLeft) + float64(i)*plotW/float64(len(series)-1)
		}
		y := float64(padTop) + plotH/2.0
		if maxV > minV {
			y = float64(padTop) + plotH - (float64(s.UniqueTokens-minV)/float64(maxV-minV))*plotH
		}
		pts[i] = ChartPoint{
			X:       x,
			Y:       y,
			Date:    s.Date,
			Label:   fmt.Sprintf("%s: %s tokens", s.Date, formatIntWithCommas(s.UniqueTokens)),
			Present: true,
		}
		polyParts = append(polyParts, fmt.Sprintf("%.1f,%.1f", x, y))
	}

	var segments []string
	var areaPath string
	if len(pts) >= 2 {
		segments = append(segments, strings.Join(polyParts, " "))
		areaPath = fmt.Sprintf("M %.1f,%.1f L %s L %.1f,%d L %.1f,%d Z",
			pts[0].X, pts[0].Y, strings.Join(polyParts[1:], " L "), pts[len(pts)-1].X, baseY, pts[0].X, baseY)
	}

	return &TrendChart{
		Width:     width,
		Height:    height,
		BaseY:     baseY,
		Segments:  segments,
		AreaPath:  areaPath,
		Points:    pts,
		MinLabel:  formatIntWithCommas(minV),
		MaxLabel:  formatIntWithCommas(maxV),
		FirstDate: series[0].Date,
		LastDate:  series[len(series)-1].Date,
		AriaLabel: fmt.Sprintf("Vocabulary size trend across %d snapshots from %s to %s", len(series), series[0].Date, series[len(series)-1].Date),
	}
}

// BuildWordTimelineChart precomputes SVG segments and markers for a token's cost history,
// breaking line segments whenever a snapshot does not contain the token.
func BuildWordTimelineChart(word string, history []WordPoint) *TrendChart {
	if len(history) == 0 {
		return nil
	}
	hasAny := false
	minC, maxC := uint16(math.MaxUint16), uint16(0)
	for _, h := range history {
		if !h.Present {
			continue
		}
		hasAny = true
		if h.CostMilli < minC {
			minC = h.CostMilli
		}
		if h.CostMilli > maxC {
			maxC = h.CostMilli
		}
	}
	if !hasAny {
		minC, maxC = 0, 0
	}

	const (
		width     = 640
		height    = 150
		padLeft   = 56
		padRight  = 18
		padTop    = 16
		padBottom = 26
	)
	plotW := float64(width - padLeft - padRight)
	plotH := float64(height - padTop - padBottom)
	baseY := height - padBottom

	pts := make([]ChartPoint, len(history))
	var segments []string
	var curSeg []string

	for i, h := range history {
		x := float64(padLeft) + plotW/2.0
		if len(history) > 1 {
			x = float64(padLeft) + float64(i)*plotW/float64(len(history)-1)
		}
		if !h.Present {
			if len(curSeg) >= 2 {
				segments = append(segments, strings.Join(curSeg, " "))
			}
			curSeg = nil
			pts[i] = ChartPoint{
				X:       x,
				Y:       float64(baseY),
				Date:    h.Date,
				Label:   fmt.Sprintf("%s: absent", h.Date),
				Present: false,
			}
			continue
		}
		y := float64(padTop) + plotH/2.0
		if maxC > minC {
			y = float64(padTop) + plotH - (float64(h.CostMilli-minC)/float64(maxC-minC))*plotH
		}
		pts[i] = ChartPoint{
			X:       x,
			Y:       y,
			Date:    h.Date,
			Label:   fmt.Sprintf("%s: %.3f (%d)", h.Date, h.Cost, h.CostMilli),
			Present: true,
		}
		curSeg = append(curSeg, fmt.Sprintf("%.1f,%.1f", x, y))
	}
	if len(curSeg) >= 2 {
		segments = append(segments, strings.Join(curSeg, " "))
	}

	minLabel, maxLabel := "—", "—"
	if hasAny {
		minLabel = fmt.Sprintf("%.3f", float64(minC)/1000.0)
		maxLabel = fmt.Sprintf("%.3f", float64(maxC)/1000.0)
	}

	return &TrendChart{
		Width:     width,
		Height:    height,
		BaseY:     baseY,
		Segments:  segments,
		Points:    pts,
		MinLabel:  minLabel,
		MaxLabel:  maxLabel,
		FirstDate: history[0].Date,
		LastDate:  history[len(history)-1].Date,
		AriaLabel: fmt.Sprintf("Cost timeline for token %s across %d snapshots", word, len(history)),
	}
}
