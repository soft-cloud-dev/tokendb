package delegation

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeZstDomainset(t *testing.T, dir, zone string, handles []string) (string, string) {
	t.Helper()
	slices.Sort(handles)
	txtPath := filepath.Join(dir, zone+".txt")
	if err := os.WriteFile(txtPath, []byte(strings.Join(handles, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	zstPath := filepath.Join(dir, zone+".txt.zst")
	cmd := exec.Command("zstd", "-q", "-f", "-o", zstPath, txtPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("zstd compress %s: %v (%s)", zone, err, string(out))
	}
	_ = os.Remove(txtPath)
	sum, err := sha256File(zstPath)
	if err != nil {
		t.Fatal(err)
	}
	return zstPath, sum
}

func TestNormalizeHandle(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"  CNWEB. ", "cnweb"},
		{"CloudTech", "cloudtech"},
		{"sub.Example", "sub.example"},
		{"foo\\045bar", "foo-bar"},
		{"foo\\037bar", "foo\\037bar"},
		{"foo%bar", "foo\\037bar"},
		{"foo\\ bar", "foo\\032bar"},
		{"münchen", "xn--mnchen-3ya"},
		{"MÜNCHEN", "xn--mnchen-3ya"},
		{"xn--mnchen-3ya", "xn--mnchen-3ya"},
		{"Cafe\u0301", "xn--cafe-epa"},
		{"café", "xn--caf-dma"},
		{"straße", "xn--strae-oqa"},
		{"ẞ", "xn--zca"},
		{"bücher-hotel", "xn--bcher-hotel-thb"},
	}

	// Verify Cafe\u0301 == café consistency explicitly.
	n1, err := NormalizeHandle("Cafe\u0301")
	if err != nil {
		t.Fatal(err)
	}
	n2, err := NormalizeHandle("café")
	if err != nil {
		t.Fatal(err)
	}
	if n1 != n2 {
		t.Fatalf("expected NFC equivalence Cafe\\u0301 (%s) == café (%s)", n1, n2)
	}

	for _, tc := range cases {
		if tc.in == "Cafe\u0301" {
			continue
		}
		got, err := NormalizeHandle(tc.in)
		if err != nil {
			t.Fatalf("NormalizeHandle(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("NormalizeHandle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	badCases := []string{
		"",
		"   ",
		".",
		"a..b",
		strings.Repeat("a", 64),
		"foo\\",
		"foo\\256",
		"\xff\xfe",
	}
	for _, bad := range badCases {
		if got, err := NormalizeHandle(bad); err == nil {
			t.Errorf("NormalizeHandle(%q) expected error, got %q", bad, got)
		}
	}
}

func TestBuildIndexLookupAndAtomicReload(t *testing.T) {
	tmp := t.TempDir()
	domDir := filepath.Join(tmp, "domains")
	if err := os.MkdirAll(domDir, 0o700); err != nil {
		t.Fatal(err)
	}
	zonesCfg := filepath.Join(tmp, "zones.txt")
	if err := os.WriteFile(zonesCfg, []byte("biz\ncom\ngov\ninfo\nnet\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, comSum := writeZstDomainset(t, domDir, "com", []string{"cloudtech", "cnweb", "webcn", "xn--mnchen-3ya"})
	_, netSum := writeZstDomainset(t, domDir, "net", []string{"cloudtech", "webcn"})
	_, infoSum := writeZstDomainset(t, domDir, "info", []string{"cnweb"})
	_, bizSum := writeZstDomainset(t, domDir, "biz", []string{"webcn"})

	mf := DomainsetManifest{
		SchemaVersion: 1,
		SnapshotDate:  "2026-12-04",
		Zones: []ManifestZoneEntry{
			{Zone: "biz", Filename: "biz.txt.zst", SnapshotDate: "2026-12-04", SOASerial: "10", ValidationStatus: "validated", CoverageStatus: "indexed", DomainCount: 1, SHA256: bizSum},
			{Zone: "com", Filename: "com.txt.zst", SnapshotDate: "2026-12-04", SOASerial: "11", ValidationStatus: "validated", CoverageStatus: "indexed", DomainCount: 4, SHA256: comSum},
			{Zone: "gov", ValidationStatus: "missing", CoverageStatus: "excluded"},
			{Zone: "info", Filename: "info.txt.zst", SnapshotDate: "2026-12-04", SOASerial: "12", ValidationStatus: "validated", CoverageStatus: "indexed", DomainCount: 1, SHA256: infoSum},
			{Zone: "net", Filename: "net.txt.zst", SnapshotDate: "2026-12-04", SOASerial: "13", ValidationStatus: "validated", CoverageStatus: "indexed", DomainCount: 2, SHA256: netSum},
		},
	}
	mfBytes, _ := json.MarshalIndent(mf, "", "  ")
	if err := os.WriteFile(filepath.Join(domDir, "manifest.json"), mfBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmp, "delegations.db")
	rep, err := BuildIndex(BuildConfig{
		DomainsDir:      domDir,
		OutputPath:      dbPath,
		SnapshotDate:    "2026-12-04",
		ZonesConfigPath: zonesCfg,
	})
	if err != nil {
		t.Fatalf("BuildIndex failed: %v", err)
	}
	if rep.TotalHandles != 4 || rep.TotalDelegations != 8 || rep.IndexedZones != 4 || rep.ExpectedZones != 5 {
		t.Fatalf("unexpected build report: %+v", rep)
	}

	if _, err := VerifyIndexFile(dbPath); err != nil {
		t.Fatalf("VerifyIndexFile failed: %v", err)
	}

	store, err := OpenStore(dbPath, StoreOptions{
		ExpectedZones: []string{"biz", "com", "gov", "info", "net"},
		MaxZoneAge:    48 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	defer store.Close()

	// Single lookups including IDN normalization.
	if got, err := store.Lookup("  CNWEB. "); err != nil || !slices.Equal(got, []string{"com", "info"}) {
		t.Fatalf("Lookup(cnweb) = %v, %v", got, err)
	}
	if got, err := store.Lookup("webcn"); err != nil || !slices.Equal(got, []string{"biz", "com", "net"}) {
		t.Fatalf("Lookup(webcn) = %v, %v", got, err)
	}
	if got, err := store.Lookup("München"); err != nil || !slices.Equal(got, []string{"com"}) {
		t.Fatalf("Lookup(München) = %v, %v", got, err)
	}
	if got, err := store.Lookup("techcn"); err != nil || len(got) != 0 {
		t.Fatalf("Lookup(techcn) = %v, %v", got, err)
	}

	// Batch lookup.
	batch, err := store.LookupBatch([]string{"cnweb", "webcn", "techcn", "münchen", ""})
	if err != nil {
		t.Fatalf("LookupBatch failed: %v", err)
	}
	if !slices.Equal(batch["cnweb"], []string{"com", "info"}) ||
		!slices.Equal(batch["webcn"], []string{"biz", "com", "net"}) ||
		len(batch["techcn"]) != 0 ||
		!slices.Equal(batch["münchen"], []string{"com"}) {
		t.Fatalf("unexpected batch result: %+v", batch)
	}

	// Verify failed rebuild leaves existing delegations.db untouched.
	badZst := filepath.Join(domDir, "com.txt.zst")
	if err := os.WriteFile(badZst, []byte("corrupt zst"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildIndex(BuildConfig{
		DomainsDir:      domDir,
		OutputPath:      dbPath,
		SnapshotDate:    "2026-12-05",
		ZonesConfigPath: zonesCfg,
	}); err == nil {
		t.Fatal("expected BuildIndex failure on corrupt zst/checksum mismatch")
	}
	if got, err := store.Lookup("cnweb"); err != nil || !slices.Equal(got, []string{"com", "info"}) {
		t.Fatalf("existing DB corrupted after failed build: %v, %v", got, err)
	}

	// Now perform a valid full rebuild including gov and verify hot-reload.
	_, comSum2 := writeZstDomainset(t, domDir, "com", []string{"cloudtech", "cnweb", "webcn", "xn--mnchen-3ya"})
	_, govSum := writeZstDomainset(t, domDir, "gov", []string{"techcn"})
	mf.SnapshotDate = "2026-12-05"
	mf.Zones[1].SHA256 = comSum2
	mf.Zones[1].SnapshotDate = "2026-12-05"
	mf.Zones[2] = ManifestZoneEntry{Zone: "gov", Filename: "gov.txt.zst", SnapshotDate: "2026-12-05", SOASerial: "99", ValidationStatus: "validated", CoverageStatus: "indexed", DomainCount: 1, SHA256: govSum}
	for i := range mf.Zones {
		if mf.Zones[i].SnapshotDate != "" {
			mf.Zones[i].SnapshotDate = "2026-12-05"
		}
	}
	mfBytes2, _ := json.MarshalIndent(mf, "", "  ")
	if err := os.WriteFile(filepath.Join(domDir, "manifest.json"), mfBytes2, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := BuildIndex(BuildConfig{
		DomainsDir:      domDir,
		OutputPath:      dbPath,
		SnapshotDate:    "2026-12-05",
		ZonesConfigPath: zonesCfg,
	}); err != nil {
		t.Fatalf("full BuildIndex failed: %v", err)
	}

	// Reset lastStatCheck by reopening or forcing stat refresh; simulate >1s elapsing.
	store.mu.Lock()
	store.lastStatCheck = time.Now().Add(-2 * time.Second)
	store.mu.Unlock()

	if got, err := store.Lookup("techcn"); err != nil || !slices.Equal(got, []string{"gov"}) {
		t.Fatalf("expected hot-reloaded techcn -> [gov], got %v, %v", got, err)
	}
}

func TestCoverageMetadataAndFreshness(t *testing.T) {
	tmp := t.TempDir()
	domDir := filepath.Join(tmp, "domains")
	if err := os.MkdirAll(domDir, 0o700); err != nil {
		t.Fatal(err)
	}
	zonesCfg := filepath.Join(tmp, "zones.txt")
	if err := os.WriteFile(zonesCfg, []byte("biz\ncom\ngov\ninfo\nnet\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, comSum := writeZstDomainset(t, domDir, "com", []string{"cnweb"})
	_, netSum := writeZstDomainset(t, domDir, "net", []string{"cloudtech"})
	_, bizSum := writeZstDomainset(t, domDir, "biz", []string{"webcn"})
	_, infoSum := writeZstDomainset(t, domDir, "info", []string{"cnweb"})

	// Partial build: gov excluded, net snapshot older (2026-12-01).
	mf := DomainsetManifest{
		SchemaVersion: 1,
		SnapshotDate:  "2026-12-04",
		Zones: []ManifestZoneEntry{
			{Zone: "biz", Filename: "biz.txt.zst", SnapshotDate: "2026-12-04", SOASerial: "1", ValidationStatus: "validated", CoverageStatus: "indexed", DomainCount: 1, SHA256: bizSum},
			{Zone: "com", Filename: "com.txt.zst", SnapshotDate: "2026-12-04", SOASerial: "1", ValidationStatus: "validated", CoverageStatus: "indexed", DomainCount: 1, SHA256: comSum},
			{Zone: "gov", ValidationStatus: "missing", CoverageStatus: "excluded"},
			{Zone: "info", Filename: "info.txt.zst", SnapshotDate: "2026-12-04", SOASerial: "1", ValidationStatus: "validated", CoverageStatus: "indexed", DomainCount: 1, SHA256: infoSum},
			{Zone: "net", Filename: "net.txt.zst", SnapshotDate: "2026-12-01", SOASerial: "1", ValidationStatus: "validated", CoverageStatus: "indexed", DomainCount: 1, SHA256: netSum},
		},
	}
	mfBytes, _ := json.MarshalIndent(mf, "", "  ")
	_ = os.WriteFile(filepath.Join(domDir, "manifest.json"), mfBytes, 0o600)

	dbPath := filepath.Join(tmp, "delegations.db")
	if _, err := BuildIndex(BuildConfig{
		DomainsDir:      domDir,
		OutputPath:      dbPath,
		ZonesConfigPath: zonesCfg,
	}); err != nil {
		t.Fatal(err)
	}

	store, err := OpenStore(dbPath, StoreOptions{
		ExpectedZones: []string{"biz", "com", "gov", "info", "net"},
		MaxZoneAge:    48 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	refTime := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	sum := store.Summary(refTime)
	if sum.FreshZones != 3 || sum.OutdatedZones != 1 || sum.ExcludedZones != 1 {
		t.Fatalf("unexpected coverage summary: %+v", sum)
	}

	res := store.InspectBatch([]string{"cnweb", "techcn"}, refTime)
	if res["cnweb"].Status != StatusDelegated || !slices.Equal(res["cnweb"].DelegatedZones, []string{"com", "info"}) {
		t.Fatalf("unexpected cnweb inspection: %+v", res["cnweb"])
	}
	// techcn is absent from biz/com/info (fresh) AND gov/net (excluded/outdated -> Unknown).
	if res["techcn"].Status != StatusUnknown || !res["techcn"].PartialCoverage ||
		!slices.Equal(res["techcn"].NotObservedZones, []string{"biz", "com", "info"}) ||
		!slices.Equal(res["techcn"].UnknownZones, []string{"gov", "net"}) {
		t.Fatalf("unexpected partial-coverage techcn inspection: %+v", res["techcn"])
	}

	// Missing store gracefully reports Unknown across all configured zones.
	missingStore, err := OpenStore("", StoreOptions{
		ExpectedZones: []string{"biz", "com"},
		AllowMissing:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mRes := missingStore.Inspect("cnweb", refTime)
	if mRes.Status != StatusUnknown || !slices.Equal(mRes.UnknownZones, []string{"biz", "com"}) {
		t.Fatalf("unexpected missing store inspection: %+v", mRes)
	}
}
