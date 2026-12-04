package main

import (
	"os"
	"strings"
	"testing"
)

func mustLoadSampleLexicon(t *testing.T) *Lexicon {
	t.Helper()
	tsv := strings.Join([]string{
		"# schema_version=1",
		"# lexicon_id=test-lex",
		"# cost_step=0.5",
		"# format=word\\tcost_milli",
		"cloud\t7500",
		"tech\t6000",
		"consulting\t6500",
		"cloudtech\t13000",
		"zürich\t12000",
		"aa\t9000",
	}, "\n")
	lex, err := LoadLexiconFromReader(strings.NewReader(tsv))
	if err != nil {
		t.Fatalf("LoadLexiconFromReader failed: %v", err)
	}
	return lex
}

func TestLoadLexiconValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "missing schema_version",
			body: "# lexicon_id=x\ncloud\t7500\n",
		},
		{
			name: "unsupported schema_version",
			body: "# schema_version=2\ncloud\t7500\n",
		},
		{
			name: "invalid cost negative",
			body: "# schema_version=1\ncloud\t-10\n",
		},
		{
			name: "invalid cost overflow",
			body: "# schema_version=1\ncloud\t70000\n",
		},
		{
			name: "invalid cost non-numeric",
			body: "# schema_version=1\ncloud\tabc\n",
		},
		{
			name: "duplicate token",
			body: "# schema_version=1\ncloud\t7500\ncloud\t8000\n",
		},
		{
			name: "malformed missing tab",
			body: "# schema_version=1\ncloud 7500\n",
		},
		{
			name: "metadata after data",
			body: "# schema_version=1\ncloud\t7500\n# late=1\n",
		},
		{
			name: "empty tokens",
			body: "# schema_version=1\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadLexiconFromReader(strings.NewReader(tc.body)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestLoadRealZstdLexicon(t *testing.T) {
	path := "lexicons/lex-2026-12-04.tsv.zst"
	if _, err := os.Stat(path); err != nil {
		t.Skipf("real lexicon not present at %s: %v", path, err)
	}
	lex, err := LoadLexicon(path)
	if err != nil {
		t.Fatalf("LoadLexicon(%q) error: %v", path, err)
	}
	if len(lex.Tokens) != 94956 {
		t.Errorf("expected 94956 tokens, got %d", len(lex.Tokens))
	}
	if len(lex.Distribution) != 18 {
		t.Errorf("expected 18 cost levels, got %d", len(lex.Distribution))
	}
	if lex.MaxWordLen != 24 {
		t.Errorf("expected MaxWordLen=24, got %d", lex.MaxWordLen)
	}
	if lex.Metadata["lexicon_id"] != "lex-2026-12-04" {
		t.Errorf("unexpected lexicon_id %q", lex.Metadata["lexicon_id"])
	}
}

func TestFilterTokensModesAndSorting(t *testing.T) {
	lex := mustLoadSampleLexicon(t)

	// Prefix search
	p := lex.FilterTokens(LexiconQuery{Query: "cloud", Mode: "prefix", Sort: "alpha_asc"})
	if p.Total != 2 || p.Items[0].Word != "cloud" || p.Items[1].Word != "cloudtech" {
		t.Fatalf("prefix search mismatch: %+v", p.Items)
	}

	// Exact search
	p = lex.FilterTokens(LexiconQuery{Query: "cloud", Mode: "exact"})
	if p.Total != 1 || p.Items[0].Word != "cloud" {
		t.Fatalf("exact search mismatch: %+v", p.Items)
	}

	// Suffix search
	p = lex.FilterTokens(LexiconQuery{Query: "tech", Mode: "suffix", Sort: "cost_desc"})
	if p.Total != 2 || p.Items[0].Word != "cloudtech" || p.Items[1].Word != "tech" {
		t.Fatalf("suffix search mismatch: %+v", p.Items)
	}

	// Length & cost filtering (rune length of zürich is 6)
	minCost := uint16(7000)
	maxCost := uint16(12500)
	minLen := 6
	maxLen := 6
	p = lex.FilterTokens(LexiconQuery{
		MinCost: &minCost,
		MaxCost: &maxCost,
		MinLen:  &minLen,
		MaxLen:  &maxLen,
	})
	if p.Total != 1 || p.Items[0].Word != "zürich" {
		t.Fatalf("length/cost filter mismatch: %+v", p.Items)
	}

	// Pagination
	p1 := lex.FilterTokens(LexiconQuery{Sort: "alpha_asc", Page: 1, PageSize: 2})
	p2 := lex.FilterTokens(LexiconQuery{Sort: "alpha_asc", Page: 2, PageSize: 2})
	if p1.TotalPages != 3 || len(p1.Items) != 2 || len(p2.Items) != 2 {
		t.Fatalf("pagination mismatch: p1=%+v p2=%+v", p1, p2)
	}
	if p1.Items[0].Word == p2.Items[0].Word {
		t.Fatalf("expected distinct pages")
	}
}
