package main

import (
	"os"
	"strings"
	"testing"
)

func TestBalancedOOVProfileMatchesViterbiParity(t *testing.T) {
	path := "../lexicons/objects/60079e4961cfb27c9061a80044c762ddc77395cf01e08822af531341a235f71a.tsv.zst"
	if _, err := os.Stat(path); err != nil {
		t.Skipf("lex-2026-12-06 CAS object not present: %v", err)
	}
	lex, err := LoadLexicon(path)
	if err != nil {
		t.Fatal(err)
	}
	stats := ComputeStatistics(lex)
	cfg := ApplyParseProfile(DefaultParseConfig(), "balanced-oov")
	if !cfg.OOVEnabled || cfg.SplitPenMilli != 1000 || cfg.MinOOVLen != 2 {
		t.Fatalf("unexpected balanced-oov config: %+v", cfg)
	}

	cases := []struct {
		input        string
		wantComplete bool
		wantWords    []string
		wantOOV      []string
	}{
		{"nsdb", true, []string{"ns", "db"}, nil},
		{"tokendb", true, []string{"token", "db"}, nil},
		{"rirdb", false, nil, []string{"rirdb"}},
		{"bhyve", false, nil, []string{"bhyve"}},
		{"cpython", false, nil, []string{"cpython"}},
	}

	for _, tc := range cases {
		analysis, err := AnalyzeParseTopK(lex, &stats, tc.input, cfg)
		if err != nil {
			t.Fatalf("AnalyzeParseTopK(%q) failed: %v", tc.input, err)
		}
		if analysis.Optimal.Result.Complete != tc.wantComplete {
			t.Errorf("%s: Complete=%v, want %v (chunks=%+v)", tc.input, analysis.Optimal.Result.Complete, tc.wantComplete, analysis.Optimal.DisplayChunks)
		}
		if len(analysis.Optimal.UnknownFragments) != len(tc.wantOOV) {
			t.Fatalf("%s: unknowns=%+v, want %v", tc.input, analysis.Optimal.UnknownFragments, tc.wantOOV)
		}
		for i, u := range tc.wantOOV {
			if analysis.Optimal.UnknownFragments[i].Text != u {
				t.Errorf("%s: unknown[%d]=%q, want %q", tc.input, i, analysis.Optimal.UnknownFragments[i].Text, u)
			}
		}
		if len(analysis.Optimal.Result.Segments) != len(tc.wantWords) {
			t.Fatalf("%s: segments=%+v, want %v", tc.input, analysis.Optimal.Result.Segments, tc.wantWords)
		}
		for i, w := range tc.wantWords {
			if analysis.Optimal.Result.Segments[i].Word != w {
				t.Errorf("%s: seg[%d]=%q, want %q", tc.input, i, analysis.Optimal.Result.Segments[i].Word, w)
			}
		}
	}
}

func TestBalancedOOVRejectsOneCharOrphanOOV(t *testing.T) {
	tsv := "# schema_version=1\npython\t10900\ncp\t8900\nyt\t9300\nhon\t11100\n"
	lex, err := LoadLexiconFromReader(strings.NewReader(tsv))
	if err != nil {
		t.Fatal(err)
	}
	cfg := ApplyParseProfile(DefaultParseConfig(), "balanced-oov")
	analysis, err := AnalyzeParseTopK(lex, nil, "cpython", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Optimal.Result.Complete {
		t.Fatalf("expected incomplete OOV span for cpython, got %+v", analysis.Optimal)
	}
	if len(analysis.Optimal.UnknownFragments) != 1 || analysis.Optimal.UnknownFragments[0].Text != "cpython" {
		t.Fatalf("expected single OOV span 'cpython' (no 1-char 'c' orphan), got %+v", analysis.Optimal.UnknownFragments)
	}
}
