package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"tokendb-ui/delegation"
)

// Token represents a single vocabulary entry with its quantized integer milli-cost.
type Token struct {
	Word string `json:"word"`
	Cost uint16 `json:"cost"`
}

// Lexicon holds the immutable in-memory vocabulary, metadata, and frequency distribution.
type Lexicon struct {
	Metadata     map[string]string
	MetadataKeys []string
	Tokens       []Token
	Costs        map[string]uint16
	Distribution map[uint16]int
	MaxWordLen   int
	MaxWordBytes int

	runeLens []int
}

// LexiconQuery describes filtering, sorting, and pagination options for the Lexicon Explorer.
type LexiconQuery struct {
	Query    string
	Mode     string // "substring", "exact", "prefix", "suffix"
	MinCost  *uint16
	MaxCost  *uint16
	MinLen   *int
	MaxLen   *int
	Sort     string // "cost_asc", "cost_desc", "alpha_asc", "alpha_desc", "len_asc", "len_desc"
	Page     int
	PageSize int
}

// LexiconItem couples a vocabulary token with its live delegation inspection result.
type LexiconItem struct {
	Token
	Delegation *delegation.DelegationResult `json:"delegation,omitempty"`
}

// LexiconPage contains a paginated slice of filtered tokens and pagination metadata.
type LexiconPage struct {
	Items         []Token
	EnrichedItems []LexiconItem
	Total         int
	Page          int
	PageSize      int
	TotalPages    int
	StartIdx      int
	EndIdx        int
}

// LoadLexicon decompresses (via zstd for non-.tsv files) and loads a TokenDB lexicon.
func LoadLexicon(path string) (*Lexicon, error) {
	var lex *Lexicon
	err := withLexiconReader(path, func(r io.Reader) error {
		var parseErr error
		lex, parseErr = LoadLexiconFromReader(r)
		return parseErr
	})
	if err != nil {
		return nil, err
	}
	return lex, nil
}

func withLexiconReader(path string, fn func(io.Reader) error) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("lexicon path is required")
	}

	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("stat lexicon %q: %w", path, err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("resolve lexicon %q: %w", path, err)
	}

	if strings.HasSuffix(strings.ToLower(resolved), ".tsv") {
		f, err := os.Open(resolved)
		if err != nil {
			return fmt.Errorf("open lexicon %q: %w", path, err)
		}
		defer f.Close()
		if err := fn(f); err != nil {
			return fmt.Errorf("parse lexicon %q: %w", path, err)
		}
		return nil
	}

	cmd := exec.Command("zstd", "-dc", "--", resolved)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	reader, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("zstd stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start zstd for %q: %w", path, err)
	}

	parseErr := fn(reader)
	_ = reader.Close()
	waitErr := cmd.Wait()

	if waitErr != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return fmt.Errorf("zstd decompression failed for %q: %w (%s)", path, waitErr, errMsg)
		}
		return fmt.Errorf("zstd decompression failed for %q: %w", path, waitErr)
	}
	if parseErr != nil {
		return fmt.Errorf("parse lexicon %q: %w", path, parseErr)
	}
	return nil
}

// LoadLexiconFromReader parses and validates a TSV lexicon stream.
func LoadLexiconFromReader(r io.Reader) (*Lexicon, error) {
	lex := &Lexicon{
		Metadata:     make(map[string]string),
		Costs:        make(map[string]uint16),
		Distribution: make(map[uint16]int),
	}

	meta, keys, err := streamLexicon(r, func(lineNum int, word string, cost uint16) error {
		if _, dup := lex.Costs[word]; dup {
			return fmt.Errorf("line %d: duplicate token %q", lineNum, word)
		}

		runeLen := utf8.RuneCountInString(word)
		byteLen := len(word)
		if runeLen > lex.MaxWordLen {
			lex.MaxWordLen = runeLen
		}
		if byteLen > lex.MaxWordBytes {
			lex.MaxWordBytes = byteLen
		}

		lex.Costs[word] = cost
		lex.Distribution[cost]++
		lex.Tokens = append(lex.Tokens, Token{Word: word, Cost: cost})
		lex.runeLens = append(lex.runeLens, runeLen)
		return nil
	})
	if err != nil {
		return nil, err
	}
	lex.Metadata = meta
	lex.MetadataKeys = keys
	return lex, nil
}

func streamLexicon(r io.Reader, onRow func(lineNum int, word string, cost uint16) error) (map[string]string, []string, error) {
	meta := make(map[string]string)
	var keys []string

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	lineNum := 0
	seenData := false
	rowCount := 0

	for scanner.Scan() {
		lineNum++
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			continue
		}

		if strings.HasPrefix(line, "#") {
			if seenData {
				return nil, nil, fmt.Errorf("line %d: metadata comment after data rows", lineNum)
			}
			m := strings.TrimSpace(strings.TrimPrefix(line, "#"))
			if key, val, ok := strings.Cut(m, "="); ok {
				k := strings.TrimSpace(key)
				v := strings.TrimSpace(val)
				if k != "" {
					if _, exists := meta[k]; !exists {
						keys = append(keys, k)
					}
					meta[k] = v
				}
			}
			continue
		}

		if !seenData {
			if err := validateMetadata(meta); err != nil {
				return nil, nil, fmt.Errorf("line %d: %w", lineNum, err)
			}
			seenData = true
		}

		word, costStr, ok := strings.Cut(line, "\t")
		if !ok || strings.Contains(costStr, "\t") {
			return nil, nil, fmt.Errorf("line %d: expected word<TAB>cost_milli", lineNum)
		}
		if err := validateWord(word); err != nil {
			return nil, nil, fmt.Errorf("line %d: invalid token %q: %w", lineNum, word, err)
		}

		cost64, err := strconv.ParseUint(costStr, 10, 16)
		if err != nil {
			return nil, nil, fmt.Errorf("line %d: invalid cost %q for token %q: %w", lineNum, costStr, word, err)
		}
		if err := onRow(lineNum, word, uint16(cost64)); err != nil {
			return nil, nil, err
		}
		rowCount++
	}

	if err := scanner.Err(); err != nil {
		return nil, nil, fmt.Errorf("scanner error: %w", err)
	}
	if !seenData || rowCount == 0 {
		if err := validateMetadata(meta); err != nil {
			return nil, nil, err
		}
		return nil, nil, errors.New("lexicon contains no tokens")
	}
	return meta, keys, nil
}

func validateMetadata(meta map[string]string) error {
	sv, ok := meta["schema_version"]
	if !ok {
		return errors.New("missing # schema_version metadata header")
	}
	if sv != "1" {
		return fmt.Errorf("unsupported schema_version %q (expected 1)", sv)
	}
	return nil
}

func validateWord(word string) error {
	if word == "" {
		return errors.New("empty word")
	}
	if !utf8.ValidString(word) {
		return errors.New("invalid UTF-8")
	}
	for _, r := range word {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return errors.New("contains whitespace or control character")
		}
	}
	return nil
}

// ParseCostFilter parses either an integer milli-cost (e.g. "7500") or decimal cost (e.g. "7.5").
func ParseCostFilter(raw string) (*uint16, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if strings.ContainsRune(s, '.') {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
			return nil, fmt.Errorf("invalid cost %q", raw)
		}
		milli := math.Round(f * 1000.0)
		if milli > math.MaxUint16 {
			return nil, fmt.Errorf("cost %q out of uint16 range", raw)
		}
		v := uint16(milli)
		return &v, nil
	}
	v64, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("invalid cost %q", raw)
	}
	v := uint16(v64)
	return &v, nil
}

// FilterTokens searches, filters, sorts, and paginates tokens from the immutable lexicon.
func (l *Lexicon) FilterTokens(q LexiconQuery) LexiconPage {
	mode := normalizeSearchMode(q.Mode)
	sortBy := normalizeSortMode(q.Sort)
	pageSize := q.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 500 {
		pageSize = 500
	}

	needle := strings.ToLower(strings.TrimSpace(q.Query))

	type indexedToken struct {
		idx     int
		runeLen int
		tok     Token
	}

	matched := make([]indexedToken, 0, 256)
	for i, tok := range l.Tokens {
		if q.MinCost != nil && tok.Cost < *q.MinCost {
			continue
		}
		if q.MaxCost != nil && tok.Cost > *q.MaxCost {
			continue
		}
		rl := l.runeLens[i]
		if q.MinLen != nil && rl < *q.MinLen {
			continue
		}
		if q.MaxLen != nil && rl > *q.MaxLen {
			continue
		}
		if needle != "" && !matchToken(tok.Word, needle, mode) {
			continue
		}
		matched = append(matched, indexedToken{idx: i, runeLen: rl, tok: tok})
	}

	slices.SortFunc(matched, func(a, b indexedToken) int {
		switch sortBy {
		case "cost_desc":
			if a.tok.Cost != b.tok.Cost {
				return int(b.tok.Cost) - int(a.tok.Cost)
			}
			return strings.Compare(a.tok.Word, b.tok.Word)
		case "alpha_asc":
			return strings.Compare(a.tok.Word, b.tok.Word)
		case "alpha_desc":
			return strings.Compare(b.tok.Word, a.tok.Word)
		case "len_asc":
			if a.runeLen != b.runeLen {
				return a.runeLen - b.runeLen
			}
			if a.tok.Cost != b.tok.Cost {
				return int(a.tok.Cost) - int(b.tok.Cost)
			}
			return strings.Compare(a.tok.Word, b.tok.Word)
		case "len_desc":
			if a.runeLen != b.runeLen {
				return b.runeLen - a.runeLen
			}
			if a.tok.Cost != b.tok.Cost {
				return int(a.tok.Cost) - int(b.tok.Cost)
			}
			return strings.Compare(a.tok.Word, b.tok.Word)
		default: // "cost_asc"
			if a.tok.Cost != b.tok.Cost {
				return int(a.tok.Cost) - int(b.tok.Cost)
			}
			return strings.Compare(a.tok.Word, b.tok.Word)
		}
	})

	total := len(matched)
	totalPages := 1
	if total > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}
	page := q.Page
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}

	start := (page - 1) * pageSize
	end := start + pageSize
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}

	items := make([]Token, 0, end-start)
	for _, it := range matched[start:end] {
		items = append(items, it.tok)
	}

	startIdx := 0
	endIdx := 0
	if total > 0 {
		startIdx = start + 1
		endIdx = end
	}

	return LexiconPage{
		Items:      items,
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: totalPages,
		StartIdx:   startIdx,
		EndIdx:     endIdx,
	}
}

// FilterTokensWithDelegation filters, sorts, and paginates tokens using both lexical and
// delegation criteria, enriching the displayed page items via batch lookup.
func (l *Lexicon) FilterTokensWithDelegation(
	q LexiconQuery,
	df DelegationFilter,
	store *delegation.Store,
	cache *LexDelegationCache,
	refTime time.Time,
) LexiconPage {
	if !df.HasDelegationConstraint() && df.Prefix == "" && df.Suffix == "" && store == nil {
		return l.FilterTokens(q)
	}

	mode := normalizeSearchMode(q.Mode)
	sortBy := strings.ToLower(strings.TrimSpace(q.Sort))
	if sortBy == "" || sortBy == "rank" {
		sortBy = "cost_asc"
	}
	pageSize := q.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 500 {
		pageSize = 500
	}

	needle := strings.ToLower(strings.TrimSpace(q.Query))
	needCache := df.HasDelegationConstraint()
	if needCache && cache != nil {
		cache.Ensure(l, store, refTime)
	}

	type indexedToken struct {
		idx       int
		runeLen   int
		zoneCount int
		tok       Token
	}

	matched := make([]indexedToken, 0, 256)
	for i, tok := range l.Tokens {
		if q.MinCost != nil && tok.Cost < *q.MinCost {
			continue
		}
		if q.MaxCost != nil && tok.Cost > *q.MaxCost {
			continue
		}
		rl := l.runeLens[i]
		if q.MinLen != nil && rl < *q.MinLen {
			continue
		}
		if q.MaxLen != nil && rl > *q.MaxLen {
			continue
		}
		if needle != "" && !matchToken(tok.Word, needle, mode) {
			continue
		}
		if df.Prefix != "" && !strings.HasPrefix(tok.Word, df.Prefix) {
			continue
		}
		if df.Suffix != "" && !strings.HasSuffix(tok.Word, df.Suffix) {
			continue
		}
		zc := 0
		if needCache && cache != nil {
			if !cache.MatchIndex(i, df) {
				continue
			}
			zc = int(cache.counts[i])
		}
		matched = append(matched, indexedToken{idx: i, runeLen: rl, zoneCount: zc, tok: tok})
	}

	slices.SortFunc(matched, func(a, b indexedToken) int {
		switch sortBy {
		case "zones_desc":
			if a.zoneCount != b.zoneCount {
				return b.zoneCount - a.zoneCount
			}
			if a.tok.Cost != b.tok.Cost {
				return int(a.tok.Cost) - int(b.tok.Cost)
			}
			return strings.Compare(a.tok.Word, b.tok.Word)
		case "zones_asc":
			if a.zoneCount != b.zoneCount {
				return a.zoneCount - b.zoneCount
			}
			if a.tok.Cost != b.tok.Cost {
				return int(a.tok.Cost) - int(b.tok.Cost)
			}
			return strings.Compare(a.tok.Word, b.tok.Word)
		case "cost_desc":
			if a.tok.Cost != b.tok.Cost {
				return int(b.tok.Cost) - int(a.tok.Cost)
			}
			return strings.Compare(a.tok.Word, b.tok.Word)
		case "alpha_asc":
			return strings.Compare(a.tok.Word, b.tok.Word)
		case "alpha_desc":
			return strings.Compare(b.tok.Word, a.tok.Word)
		case "len_asc":
			if a.runeLen != b.runeLen {
				return a.runeLen - b.runeLen
			}
			if a.tok.Cost != b.tok.Cost {
				return int(a.tok.Cost) - int(b.tok.Cost)
			}
			return strings.Compare(a.tok.Word, b.tok.Word)
		case "len_desc":
			if a.runeLen != b.runeLen {
				return b.runeLen - a.runeLen
			}
			if a.tok.Cost != b.tok.Cost {
				return int(a.tok.Cost) - int(b.tok.Cost)
			}
			return strings.Compare(a.tok.Word, b.tok.Word)
		default: // "cost_asc"
			if a.tok.Cost != b.tok.Cost {
				return int(a.tok.Cost) - int(b.tok.Cost)
			}
			return strings.Compare(a.tok.Word, b.tok.Word)
		}
	})

	total := len(matched)
	totalPages := 1
	if total > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}
	page := q.Page
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}

	start := (page - 1) * pageSize
	end := start + pageSize
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}

	items := make([]Token, 0, end-start)
	words := make([]string, 0, end-start)
	for _, it := range matched[start:end] {
		items = append(items, it.tok)
		words = append(words, it.tok.Word)
	}

	delMap := store.InspectBatch(words, refTime)
	enriched := make([]LexiconItem, len(items))
	for i, tok := range items {
		r := delMap[tok.Word]
		rcopy := r
		enriched[i] = LexiconItem{
			Token:      tok,
			Delegation: &rcopy,
		}
	}

	startIdx := 0
	endIdx := 0
	if total > 0 {
		startIdx = start + 1
		endIdx = end
	}

	return LexiconPage{
		Items:         items,
		EnrichedItems: enriched,
		Total:         total,
		Page:          page,
		PageSize:      pageSize,
		TotalPages:    totalPages,
		StartIdx:      startIdx,
		EndIdx:        endIdx,
	}
}

// RuneCount returns the character length of word (precomputed if in lexicon, else counted).
func (l *Lexicon) RuneCount(word string) int {
	return utf8.RuneCountInString(word)
}

func matchToken(word, needle, mode string) bool {
	switch mode {
	case "exact":
		return word == needle
	case "prefix":
		return strings.HasPrefix(word, needle)
	case "suffix":
		return strings.HasSuffix(word, needle)
	default:
		return strings.Contains(word, needle)
	}
}

func normalizeSearchMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "exact", "prefix", "suffix", "substring":
		return strings.ToLower(strings.TrimSpace(mode))
	default:
		return "substring"
	}
}

func normalizeSortMode(sortBy string) string {
	switch strings.ToLower(strings.TrimSpace(sortBy)) {
	case "cost_asc", "cost_desc", "alpha_asc", "alpha_desc", "len_asc", "len_desc", "zones_desc", "zones_asc":
		return strings.ToLower(strings.TrimSpace(sortBy))
	default:
		return "cost_asc"
	}
}
