package delegation

import (
	"bufio"
	"container/heap"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// DomainsetManifest represents domains/manifest.json produced by build.sh.
type DomainsetManifest struct {
	SchemaVersion int                 `json:"schema_version"`
	SnapshotDate  string              `json:"snapshot_date"`
	Zones         []ManifestZoneEntry `json:"zones"`
}

// ManifestZoneEntry records per-zone domainset validation & snapshot metadata.
type ManifestZoneEntry struct {
	Zone             string `json:"zone"`
	Filename         string `json:"filename"`
	SnapshotDate     string `json:"snapshot_date"`
	SOASerial        string `json:"soa_serial"`
	ValidationStatus string `json:"validation_status"`
	CoverageStatus   string `json:"coverage_status"`
	DomainCount      int64  `json:"domain_count"`
	SHA256           string `json:"sha256"`
}

// BuildConfig configures streaming domainset ingestion and atomic SQLite publication.
type BuildConfig struct {
	DomainsDir      string
	OutputPath      string
	SnapshotDate    string
	ZonesConfigPath string
	ManifestPath    string
	BatchSize       int
}

// BuildReport summarizes the built and verified delegations.db index.
type BuildReport struct {
	OutputPath       string         `json:"output_path"`
	BuildDate        string         `json:"build_date"`
	BuiltAt          string         `json:"built_at"`
	TotalHandles     int64          `json:"total_handles"`
	TotalDelegations int64          `json:"total_delegations"`
	IndexedZones     int            `json:"indexed_zones"`
	ExpectedZones    int            `json:"expected_zones"`
	Zones            []ZoneCoverage `json:"zones"`
}

type zoneStreamSpec struct {
	cov      ZoneCoverage
	filePath string
}

// BuildIndex merges per-zone .txt.zst domainsets via a streaming K-way merge into a staged
// SQLite database, verifies integrity and row counts, and atomically replaces OutputPath.
func BuildIndex(cfg BuildConfig) (*BuildReport, error) {
	if strings.TrimSpace(cfg.DomainsDir) == "" {
		return nil, errors.New("domains directory is required")
	}
	if strings.TrimSpace(cfg.OutputPath) == "" {
		return nil, errors.New("output database path is required")
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 10000
	}

	specs, buildDate, err := resolveZoneStreams(cfg)
	if err != nil {
		return nil, err
	}
	if len(specs) == 0 {
		return nil, errors.New("no zones discovered for delegation index")
	}

	outDir := filepath.Dir(cfg.OutputPath)
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return nil, fmt.Errorf("create output directory %q: %w", outDir, err)
	}

	stageFile, err := os.CreateTemp(outDir, ".delegations.db.stage.*")
	if err != nil {
		return nil, fmt.Errorf("create staging db: %w", err)
	}
	stagePath := stageFile.Name()
	_ = stageFile.Close()
	_ = os.Chmod(stagePath, 0o600)

	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.Remove(stagePath)
		}
	}()

	builtAt := time.Now().UTC().Format(time.RFC3339)
	totalHandles, totalDelegations, indexedCount, err := buildStagedSQLite(stagePath, specs, buildDate, builtAt, cfg.BatchSize)
	if err != nil {
		return nil, err
	}

	if err := verifyStagedSQLite(stagePath, specs, totalHandles, totalDelegations); err != nil {
		return nil, fmt.Errorf("verify staged index: %w", err)
	}

	if err := os.Chmod(stagePath, 0o600); err != nil {
		return nil, fmt.Errorf("chmod staged db: %w", err)
	}
	if err := os.Rename(stagePath, cfg.OutputPath); err != nil {
		return nil, fmt.Errorf("atomic replace %q: %w", cfg.OutputPath, err)
	}
	cleanupStage = false

	covs := make([]ZoneCoverage, len(specs))
	for i, sp := range specs {
		covs[i] = sp.cov
	}

	return &BuildReport{
		OutputPath:       cfg.OutputPath,
		BuildDate:        buildDate,
		BuiltAt:          builtAt,
		TotalHandles:     totalHandles,
		TotalDelegations: totalDelegations,
		IndexedZones:     indexedCount,
		ExpectedZones:    len(specs),
		Zones:            covs,
	}, nil
}

func resolveZoneStreams(cfg BuildConfig) ([]zoneStreamSpec, string, error) {
	manifestPath := cfg.ManifestPath
	if manifestPath == "" {
		manifestPath = filepath.Join(cfg.DomainsDir, "manifest.json")
	}

	expectedZones, err := loadZonesConfig(cfg.ZonesConfigPath)
	if err != nil {
		return nil, "", err
	}

	buildDate := strings.TrimSpace(cfg.SnapshotDate)
	if manifestBytes, readErr := os.ReadFile(manifestPath); readErr == nil {
		var mf DomainsetManifest
		if err := json.Unmarshal(manifestBytes, &mf); err != nil {
			return nil, "", fmt.Errorf("parse domainset manifest %q: %w", manifestPath, err)
		}
		if buildDate == "" {
			buildDate = strings.TrimSpace(mf.SnapshotDate)
		}
		byZone := make(map[string]ManifestZoneEntry, len(mf.Zones))
		for _, ze := range mf.Zones {
			z := strings.ToLower(strings.TrimSpace(ze.Zone))
			if z == "" {
				continue
			}
			byZone[z] = ze
			if len(expectedZones) == 0 {
				expectedZones = append(expectedZones, z)
			}
		}
		if len(expectedZones) == 0 {
			return nil, "", errors.New("manifest contains no zones")
		}
		slices.Sort(expectedZones)
		expectedZones = compactSorted(expectedZones)

		specs := make([]zoneStreamSpec, 0, len(expectedZones))
		for idx, z := range expectedZones {
			ze, ok := byZone[z]
			if !ok {
				specs = append(specs, zoneStreamSpec{
					cov: ZoneCoverage{
						ZoneID:           idx,
						Zone:             z,
						ValidationStatus: ValidationMissing,
						CoverageStatus:   CoverageExcluded,
					},
				})
				continue
			}
			cov := ZoneCoverage{
				ZoneID:           idx,
				Zone:             z,
				SnapshotDate:     ze.SnapshotDate,
				SOASerial:        ze.SOASerial,
				ValidationStatus: normalizeValidationStatus(ze.ValidationStatus),
				CoverageStatus:   normalizeCoverageStatus(ze.CoverageStatus),
				DomainCount:      ze.DomainCount,
				DomainsetSHA256:  strings.ToLower(strings.TrimSpace(ze.SHA256)),
			}
			var fpath string
			if cov.ValidationStatus == ValidationValidated && cov.CoverageStatus == CoverageIndexed {
				fn := ze.Filename
				if fn == "" {
					fn = z + ".txt.zst"
				}
				if strings.ContainsAny(fn, "/\\") || fn == "." || fn == ".." {
					return nil, "", fmt.Errorf("unsafe domainset filename %q for zone %q", fn, z)
				}
				fpath = filepath.Join(cfg.DomainsDir, fn)
				if _, err := os.Stat(fpath); err != nil {
					cov.ValidationStatus = ValidationMissing
					cov.CoverageStatus = CoverageUnavailable
					cov.DomainCount = 0
					fpath = ""
				} else if cov.DomainsetSHA256 != "" {
					sum, err := sha256File(fpath)
					if err != nil {
						return nil, "", fmt.Errorf("hash domainset %q: %w", fpath, err)
					}
					if sum != cov.DomainsetSHA256 {
						return nil, "", fmt.Errorf("checksum mismatch for %q: got %s want %s", fpath, sum, cov.DomainsetSHA256)
					}
				}
			}
			specs = append(specs, zoneStreamSpec{cov: cov, filePath: fpath})
		}
		if buildDate == "" {
			buildDate = time.Now().UTC().Format("2006-01-02")
		}
		return specs, buildDate, nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return nil, "", fmt.Errorf("read manifest %q: %w", manifestPath, readErr)
	}

	// Fallback: discover *.txt.zst directly inside DomainsDir.
	if len(expectedZones) == 0 {
		entries, err := os.ReadDir(cfg.DomainsDir)
		if err != nil {
			return nil, "", fmt.Errorf("read domains dir %q: %w", cfg.DomainsDir, err)
		}
		for _, de := range entries {
			if de.IsDir() {
				continue
			}
			name := de.Name()
			if strings.HasSuffix(name, ".txt.zst") {
				expectedZones = append(expectedZones, strings.TrimSuffix(name, ".txt.zst"))
			}
		}
	}
	slices.Sort(expectedZones)
	expectedZones = compactSorted(expectedZones)
	if buildDate == "" {
		buildDate = time.Now().UTC().Format("2006-01-02")
	}

	specs := make([]zoneStreamSpec, 0, len(expectedZones))
	for idx, z := range expectedZones {
		fpath := filepath.Join(cfg.DomainsDir, z+".txt.zst")
		info, err := os.Stat(fpath)
		if err != nil {
			specs = append(specs, zoneStreamSpec{
				cov: ZoneCoverage{
					ZoneID:           idx,
					Zone:             z,
					ValidationStatus: ValidationMissing,
					CoverageStatus:   CoverageExcluded,
				},
			})
			continue
		}
		sum, err := sha256File(fpath)
		if err != nil {
			return nil, "", fmt.Errorf("hash %q: %w", fpath, err)
		}
		snapDate := buildDate
		if snapDate == "" {
			snapDate = info.ModTime().UTC().Format("2006-01-02")
		}
		specs = append(specs, zoneStreamSpec{
			cov: ZoneCoverage{
				ZoneID:           idx,
				Zone:             z,
				SnapshotDate:     snapDate,
				SOASerial:        "NA",
				ValidationStatus: ValidationValidated,
				CoverageStatus:   CoverageIndexed,
				DomainsetSHA256:  sum,
			},
			filePath: fpath,
		})
	}
	return specs, buildDate, nil
}

func loadZonesConfig(path string) ([]string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read zones config %q: %w", path, err)
	}
	var zones []string
	for _, line := range strings.Split(string(data), "\n") {
		z := strings.ToLower(strings.TrimSpace(line))
		if z == "" || strings.HasPrefix(z, "#") {
			continue
		}
		zones = append(zones, z)
	}
	return zones, nil
}

func compactSorted(sorted []string) []string {
	if len(sorted) == 0 {
		return nil
	}
	out := sorted[:0]
	for _, s := range sorted {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}

func normalizeValidationStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case ValidationValidated:
		return ValidationValidated
	case ValidationFailed:
		return ValidationFailed
	default:
		return ValidationMissing
	}
}

func normalizeCoverageStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case CoverageIndexed:
		return CoverageIndexed
	case CoverageUnavailable:
		return CoverageUnavailable
	default:
		return CoverageExcluded
	}
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type zstStreamReader struct {
	zoneID   int
	zone     string
	cmd      *exec.Cmd
	stdout   io.ReadCloser
	stderr   strings.Builder
	scanner  *bufio.Scanner
	current  string
	prev     string
	hasPrev  bool
	count    int64
	finished bool
}

func openZstStream(zoneID int, zone, path string) (*zstStreamReader, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", path, err)
	}
	cmd := exec.Command("zstd", "-dc", "--", resolved)
	sr := &zstStreamReader{
		zoneID: zoneID,
		zone:   zone,
		cmd:    cmd,
	}
	cmd.Stderr = &sr.stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	sr.stdout = out
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start zstd for %q: %w", path, err)
	}
	sr.scanner = bufio.NewScanner(out)
	sr.scanner.Buffer(make([]byte, 256*1024), 4*1024*1024)
	return sr, nil
}

func (sr *zstStreamReader) next() (bool, error) {
	if sr.finished {
		return false, nil
	}
	for sr.scanner.Scan() {
		line := strings.TrimRight(sr.scanner.Text(), "\r")
		if line == "" {
			continue
		}
		if sr.hasPrev && line <= sr.prev {
			if line == sr.prev {
				return false, fmt.Errorf("zone %s domainset contains duplicate handle %q", sr.zone, line)
			}
			return false, fmt.Errorf("zone %s domainset is not sorted in LC_ALL=C order (%q after %q)", sr.zone, line, sr.prev)
		}
		sr.prev = line
		sr.hasPrev = true
		sr.current = line
		sr.count++
		return true, nil
	}
	if err := sr.scanner.Err(); err != nil {
		return false, fmt.Errorf("scan zone %s: %w", sr.zone, err)
	}
	sr.finished = true
	if err := sr.cmd.Wait(); err != nil {
		msg := strings.TrimSpace(sr.stderr.String())
		if msg != "" {
			return false, fmt.Errorf("zstd decode zone %s failed: %w (%s)", sr.zone, err, msg)
		}
		return false, fmt.Errorf("zstd decode zone %s failed: %w", sr.zone, err)
	}
	return false, nil
}

func (sr *zstStreamReader) close() {
	if !sr.finished && sr.cmd != nil && sr.cmd.Process != nil {
		_ = sr.cmd.Process.Kill()
		_ = sr.cmd.Wait()
	}
}

type mergeHeapItem struct {
	handle string
	stream *zstStreamReader
}

type mergeHeap []mergeHeapItem

func (h mergeHeap) Len() int           { return len(h) }
func (h mergeHeap) Less(i, j int) bool { return h[i].handle < h[j].handle }
func (h mergeHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *mergeHeap) Push(x any)        { *h = append(*h, x.(mergeHeapItem)) }
func (h *mergeHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func buildStagedSQLite(stagePath string, specs []zoneStreamSpec, buildDate, builtAt string, batchSize int) (int64, int64, int, error) {
	db, err := sql.Open("sqlite", stagePath)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("open staging sqlite: %w", err)
	}
	defer db.Close()

	pragmas := []string{
		"PRAGMA page_size = 4096;",
		"PRAGMA journal_mode = OFF;",
		"PRAGMA synchronous = OFF;",
		"PRAGMA temp_store = MEMORY;",
		"PRAGMA cache_size = -65536;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			return 0, 0, 0, fmt.Errorf("exec pragma %q: %w", p, err)
		}
	}
	if _, err := db.Exec(schemaDDL); err != nil {
		return 0, 0, 0, fmt.Errorf("create schema: %w", err)
	}

	var streams []*zstStreamReader
	defer func() {
		for _, sr := range streams {
			sr.close()
		}
	}()

	h := &mergeHeap{}
	heap.Init(h)
	indexedZones := 0
	for i := range specs {
		if specs[i].filePath == "" {
			continue
		}
		sr, err := openZstStream(specs[i].cov.ZoneID, specs[i].cov.Zone, specs[i].filePath)
		if err != nil {
			return 0, 0, 0, err
		}
		streams = append(streams, sr)
		indexedZones++
		hasRow, err := sr.next()
		if err != nil {
			return 0, 0, 0, err
		}
		if hasRow {
			heap.Push(h, mergeHeapItem{handle: sr.current, stream: sr})
		}
	}

	tx, err := db.Begin()
	if err != nil {
		return 0, 0, 0, fmt.Errorf("begin build tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	stmt, err := tx.Prepare(`INSERT INTO delegations(handle, zone_mask, zone_count, zone_bits) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("prepare delegation insert: %w", err)
	}

	var totalHandles int64
	var totalDelegations int64
	var overflowNeeded bool
	for _, sp := range specs {
		if sp.cov.ZoneID >= 63 {
			overflowNeeded = true
			break
		}
	}
	overflowBytes := 0
	if overflowNeeded {
		maxID := specs[len(specs)-1].cov.ZoneID
		overflowBytes = ((maxID - 63) / 8) + 1
	}

	for h.Len() > 0 {
		curHandle := (*h)[0].handle
		var mask uint64
		var zoneCount int
		var bits []byte
		if overflowBytes > 0 {
			bits = make([]byte, overflowBytes)
		}

		for h.Len() > 0 && (*h)[0].handle == curHandle {
			item := heap.Pop(h).(mergeHeapItem)
			zid := item.stream.zoneID
			if zid < 63 {
				mask |= uint64(1) << uint(zid)
			} else {
				off := zid - 63
				bits[off/8] |= byte(1) << uint(off%8)
			}
			zoneCount++

			hasNext, err := item.stream.next()
			if err != nil {
				_ = stmt.Close()
				return 0, 0, 0, err
			}
			if hasNext {
				heap.Push(h, mergeHeapItem{handle: item.stream.current, stream: item.stream})
			}
		}

		var bitsArg any
		if hasNonZeroByte(bits) {
			bitsArg = bits
		}
		if _, err := stmt.Exec(curHandle, int64(mask), zoneCount, bitsArg); err != nil {
			_ = stmt.Close()
			return 0, 0, 0, fmt.Errorf("insert handle %q: %w", curHandle, err)
		}
		totalHandles++
		totalDelegations += int64(zoneCount)

		if batchSize > 0 && totalHandles%int64(batchSize) == 0 {
			// Keep single transaction for sequential leaf insertion; no action needed here.
		}
	}

	if err := stmt.Close(); err != nil {
		return 0, 0, 0, fmt.Errorf("close insert stmt: %w", err)
	}

	// Update verified observed domain counts per zone stream.
	countByZoneID := make(map[int]int64, len(streams))
	for _, sr := range streams {
		countByZoneID[sr.zoneID] = sr.count
	}
	for i := range specs {
		zid := specs[i].cov.ZoneID
		if c, ok := countByZoneID[zid]; ok {
			if specs[i].cov.DomainCount > 0 && specs[i].cov.DomainCount != c {
				return 0, 0, 0, fmt.Errorf("zone %s manifest domain_count (%d) != stream count (%d)",
					specs[i].cov.Zone, specs[i].cov.DomainCount, c)
			}
			specs[i].cov.DomainCount = c
			specs[i].cov.IndexedAt = builtAt
		}
	}

	zStmt, err := tx.Prepare(`INSERT INTO zones(
		zone_id, zone, snapshot_date, soa_serial, validation_status, coverage_status,
		domain_count, domainset_sha256, indexed_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("prepare zones insert: %w", err)
	}
	for _, sp := range specs {
		c := sp.cov
		if _, err := zStmt.Exec(
			c.ZoneID, c.Zone, c.SnapshotDate, c.SOASerial,
			c.ValidationStatus, c.CoverageStatus, c.DomainCount,
			c.DomainsetSHA256, c.IndexedAt,
		); err != nil {
			_ = zStmt.Close()
			return 0, 0, 0, fmt.Errorf("insert zone %q: %w", c.Zone, err)
		}
	}
	if err := zStmt.Close(); err != nil {
		return 0, 0, 0, fmt.Errorf("close zones stmt: %w", err)
	}

	meta := map[string]string{
		"schema_version":    SchemaVersion,
		"build_date":        buildDate,
		"built_at":          builtAt,
		"total_handles":     strconv.FormatInt(totalHandles, 10),
		"total_delegations": strconv.FormatInt(totalDelegations, 10),
		"indexed_zones":     strconv.Itoa(indexedZones),
		"expected_zones":    strconv.Itoa(len(specs)),
	}
	metaKeys := make([]string, 0, len(meta))
	for k := range meta {
		metaKeys = append(metaKeys, k)
	}
	sort.Strings(metaKeys)
	mStmt, err := tx.Prepare(`INSERT INTO index_metadata(key, value) VALUES (?, ?)`)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("prepare metadata insert: %w", err)
	}
	for _, k := range metaKeys {
		if _, err := mStmt.Exec(k, meta[k]); err != nil {
			_ = mStmt.Close()
			return 0, 0, 0, fmt.Errorf("insert metadata %q: %w", k, err)
		}
	}
	if err := mStmt.Close(); err != nil {
		return 0, 0, 0, fmt.Errorf("close metadata stmt: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, 0, fmt.Errorf("commit staged sqlite: %w", err)
	}

	return totalHandles, totalDelegations, indexedZones, nil
}

func hasNonZeroByte(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return true
		}
	}
	return false
}

func verifyStagedSQLite(dbPath string, expectedSpecs []zoneStreamSpec, expectedHandles, expectedDelegations int64) error {
	report, err := VerifyIndexFile(dbPath)
	if err != nil {
		return err
	}
	if report.TotalHandles != expectedHandles {
		return fmt.Errorf("verified handle count %d != expected %d", report.TotalHandles, expectedHandles)
	}
	if report.TotalDelegations != expectedDelegations {
		return fmt.Errorf("verified delegation count %d != expected %d", report.TotalDelegations, expectedDelegations)
	}
	if len(report.Zones) != len(expectedSpecs) {
		return fmt.Errorf("verified zone count %d != expected %d", len(report.Zones), len(expectedSpecs))
	}
	return nil
}

// VerifyIndexFile opens dbPath in read-only mode and checks SQLite integrity, schema, and count invariants.
func VerifyIndexFile(dbPath string) (*BuildReport, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("database path is required")
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return nil, fmt.Errorf("stat %q: %w", dbPath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%q is a directory", dbPath)
	}

	dsn := sqliteReadOnlyDSN(dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open read-only sqlite %q: %w", dbPath, err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var qc string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check;").Scan(&qc); err != nil {
		return nil, fmt.Errorf("quick_check failed: %w", err)
	}
	if qc != "ok" {
		return nil, fmt.Errorf("quick_check returned %q", qc)
	}

	meta := make(map[string]string)
	rows, err := db.QueryContext(ctx, "SELECT key, value FROM index_metadata;")
	if err != nil {
		return nil, fmt.Errorf("query index_metadata: %w", err)
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			_ = rows.Close()
			return nil, err
		}
		meta[k] = v
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if meta["schema_version"] != SchemaVersion {
		return nil, fmt.Errorf("unsupported schema_version %q", meta["schema_version"])
	}

	zones, err := queryZones(ctx, db)
	if err != nil {
		return nil, err
	}

	var zoneSum int64
	indexedCount := 0
	for _, z := range zones {
		if z.CoverageStatus == CoverageIndexed && z.ValidationStatus == ValidationValidated {
			zoneSum += z.DomainCount
			indexedCount++
		}
	}

	var actualHandles, actualDelegations int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(SUM(zone_count), 0) FROM delegations;").Scan(&actualHandles, &actualDelegations); err != nil {
		return nil, fmt.Errorf("count delegations: %w", err)
	}
	if actualDelegations != zoneSum {
		return nil, fmt.Errorf("delegation sum %d != sum(zones.domain_count) %d", actualDelegations, zoneSum)
	}

	expH, err := strconv.ParseInt(meta["total_handles"], 10, 64)
	if err != nil || expH != actualHandles {
		return nil, fmt.Errorf("metadata total_handles (%q) != actual (%d)", meta["total_handles"], actualHandles)
	}
	expD, err := strconv.ParseInt(meta["total_delegations"], 10, 64)
	if err != nil || expD != actualDelegations {
		return nil, fmt.Errorf("metadata total_delegations (%q) != actual (%d)", meta["total_delegations"], actualDelegations)
	}

	return &BuildReport{
		OutputPath:       dbPath,
		BuildDate:        meta["build_date"],
		BuiltAt:          meta["built_at"],
		TotalHandles:     actualHandles,
		TotalDelegations: actualDelegations,
		IndexedZones:     indexedCount,
		ExpectedZones:    len(zones),
		Zones:            zones,
	}, nil
}

func decodeZones(mask uint64, bits []byte, zones []ZoneCoverage) []string {
	if mask == 0 && len(bits) == 0 {
		return nil
	}
	var out []string
	for _, z := range zones {
		if z.ZoneID < 63 {
			if (mask & (uint64(1) << uint(z.ZoneID))) != 0 {
				out = append(out, z.Zone)
			}
		} else if len(bits) > 0 {
			off := z.ZoneID - 63
			byteIdx := off / 8
			if byteIdx < len(bits) && (bits[byteIdx]&(byte(1)<<uint(off%8))) != 0 {
				out = append(out, z.Zone)
			}
		}
	}
	return out
}

func encodeZoneMask64(zones []string, zoneIDByName map[string]int) uint64 {
	var m uint64
	for _, z := range zones {
		if id, ok := zoneIDByName[z]; ok && id < 63 {
			m |= uint64(1) << uint(id)
		}
	}
	return m
}

var _ = binary.LittleEndian
