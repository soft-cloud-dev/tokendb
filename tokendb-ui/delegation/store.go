package delegation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

// ErrIndexUnavailable is returned when Lookup/LookupBatch is called with no readable delegations.db loaded.
var ErrIndexUnavailable = errors.New("delegation index is unavailable")

// StoreOptions configures read-only access, zone expectations, and freshness bounds.
type StoreOptions struct {
	ExpectedZones []string
	MaxZoneAge    time.Duration
	AllowMissing  bool
}

type fileIdentity struct {
	dev     uint64
	ino     uint64
	size    int64
	modTime time.Time
}

// Store provides thread-safe, read-only delegation lookups and coverage metadata inspection.
// It automatically detects atomic os.Rename replacements of delegations.db on disk.
type Store struct {
	mu            sync.RWMutex
	dbPath        string
	expectedZones []string
	maxZoneAge    time.Duration
	allowMissing  bool

	db            *sql.DB
	available     bool
	meta          map[string]string
	zones         []ZoneCoverage
	zoneIDByName  map[string]int
	ident         fileIdentity
	hasIdent      bool
	lastStatCheck time.Time
	generation    uint64
}

// OpenStore opens delegations.db in read-only mode. When opts.AllowMissing is true and dbPath is
// empty or missing on disk, OpenStore returns a valid Store reporting all zones as Unknown.
func OpenStore(dbPath string, opts StoreOptions) (*Store, error) {
	maxAge := opts.MaxZoneAge
	if maxAge <= 0 {
		maxAge = DefaultMaxZoneAge
	}
	exp := normalizeExpectedZones(opts.ExpectedZones)
	s := &Store{
		dbPath:        strings.TrimSpace(dbPath),
		expectedZones: exp,
		maxZoneAge:    maxAge,
		allowMissing:  opts.AllowMissing,
		meta:          make(map[string]string),
		zoneIDByName:  make(map[string]int),
	}
	if err := s.reloadLocked(true); err != nil {
		if !opts.AllowMissing {
			return nil, err
		}
	}
	return s, nil
}

// Close closes the underlying SQLite connection if open.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		err := s.db.Close()
		s.db = nil
		s.available = false
		return err
	}
	return nil
}

// Generation returns a monotonically increasing counter bumped whenever delegations.db is loaded or reloaded.
func (s *Store) Generation() uint64 {
	if s == nil {
		return 0
	}
	s.ensureFresh()
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.generation
}

// Available reports whether a valid delegations.db is currently open.
func (s *Store) Available() bool {
	if s == nil {
		return false
	}
	s.ensureFresh()
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.available
}

// Lookup normalizes handle consistently with the domainset generator and returns all zones
// in which it is delegated (sorted lexicographically).
func (s *Store) Lookup(handle string) ([]string, error) {
	if s == nil {
		return nil, ErrIndexUnavailable
	}
	norm, err := NormalizeHandle(handle)
	if err != nil {
		return nil, err
	}

	s.ensureFresh()
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.available || s.db == nil {
		return nil, ErrIndexUnavailable
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var maskInt int64
	var bits []byte
	err = s.db.QueryRowContext(ctx, `SELECT zone_mask, zone_bits FROM delegations WHERE handle = ?`, norm).Scan(&maskInt, &bits)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup %q: %w", norm, err)
	}
	return decodeZones(uint64(maskInt), bits, s.zones), nil
}

// LookupBatch normalizes all input handles, performs batched read-only SQLite lookups,
// and returns a map from each input handle to its sorted delegated zones.
func (s *Store) LookupBatch(handles []string) (map[string][]string, error) {
	if s == nil {
		return nil, ErrIndexUnavailable
	}
	s.ensureFresh()
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.available || s.db == nil {
		return nil, ErrIndexUnavailable
	}

	out := make(map[string][]string, len(handles))
	normByRaw := make(map[string]string, len(handles))
	uniqueNorms := make([]string, 0, len(handles))
	seenNorm := make(map[string]struct{}, len(handles))

	for _, raw := range handles {
		norm, err := NormalizeHandle(raw)
		if err != nil {
			out[raw] = nil
			continue
		}
		normByRaw[raw] = norm
		if _, ok := seenNorm[norm]; !ok {
			seenNorm[norm] = struct{}{}
			uniqueNorms = append(uniqueNorms, norm)
		}
	}

	zonesByNorm, err := s.queryBatchLocked(uniqueNorms)
	if err != nil {
		return nil, err
	}

	for _, raw := range handles {
		norm, ok := normByRaw[raw]
		if !ok {
			continue
		}
		if z := zonesByNorm[norm]; len(z) > 0 {
			cp := make([]string, len(z))
			copy(cp, z)
			out[raw] = cp
		} else {
			out[raw] = nil
		}
	}
	return out, nil
}

// TokenMaskEntry holds compact bitmask delegation state for one handle.
type TokenMaskEntry struct {
	Mask      uint64
	ZoneCount int
	Zones     []string
}

// QueryTokenMasks returns compact zone bitmask metadata keyed by input handle for every handle
// present in delegations.db. Absent or unnormalizable handles are omitted.
func (s *Store) QueryTokenMasks(handles []string, refTime time.Time) (map[string]TokenMaskEntry, IndexSummary, error) {
	if refTime.IsZero() {
		refTime = time.Now().UTC()
	} else {
		refTime = refTime.UTC()
	}
	if s == nil {
		return nil, IndexSummary{Available: false}, ErrIndexUnavailable
	}
	s.ensureFresh()
	s.mu.RLock()
	defer s.mu.RUnlock()

	sum := s.buildSummaryLocked(refTime)
	if !s.available || s.db == nil {
		return nil, sum, ErrIndexUnavailable
	}

	normByRaw := make(map[string]string, len(handles))
	uniqueNorms := make([]string, 0, len(handles))
	seen := make(map[string]struct{}, len(handles))
	for _, raw := range handles {
		norm, err := NormalizeHandle(raw)
		if err != nil {
			continue
		}
		normByRaw[raw] = norm
		if _, ok := seen[norm]; !ok {
			seen[norm] = struct{}{}
			uniqueNorms = append(uniqueNorms, norm)
		}
	}

	rawRows, err := s.queryRawBatchLocked(uniqueNorms)
	if err != nil {
		return nil, sum, err
	}

	out := make(map[string]TokenMaskEntry, len(rawRows))
	for raw, norm := range normByRaw {
		if entry, ok := rawRows[norm]; ok {
			out[raw] = entry
		}
	}
	return out, sum, nil
}

// Inspect returns tri-state delegation and zone coverage status for a single handle.
func (s *Store) Inspect(handle string, refTime time.Time) DelegationResult {
	res := s.InspectBatch([]string{handle}, refTime)
	if r, ok := res[handle]; ok {
		return r
	}
	return DelegationResult{
		Query:        handle,
		Status:       StatusUnknown,
		DisplayLabel: "Unknown",
	}
}

// InspectBatch normalizes handles, fetches delegations in batch, and classifies each handle's
// per-zone coverage status (Delegated vs Not observed vs Unknown) relative to refTime.
func (s *Store) InspectBatch(handles []string, refTime time.Time) map[string]DelegationResult {
	if refTime.IsZero() {
		refTime = time.Now().UTC()
	} else {
		refTime = refTime.UTC()
	}

	out := make(map[string]DelegationResult, len(handles))
	if s == nil {
		for _, h := range handles {
			out[h] = DelegationResult{
				Query:        h,
				Status:       StatusUnknown,
				DisplayLabel: "Unknown (index unavailable)",
			}
		}
		return out
	}

	s.ensureFresh()
	s.mu.RLock()
	defer s.mu.RUnlock()

	summary := s.buildSummaryLocked(refTime)
	freshZones := make([]string, 0, len(summary.Zones))
	unknownZones := make([]string, 0, len(summary.Zones))
	for _, zs := range summary.Zones {
		if zs.EffectiveStatus == "fresh" {
			freshZones = append(freshZones, zs.Zone)
		} else {
			unknownZones = append(unknownZones, zs.Zone)
		}
	}

	normByRaw := make(map[string]string, len(handles))
	errByRaw := make(map[string]string, len(handles))
	uniqueNorms := make([]string, 0, len(handles))
	seenNorm := make(map[string]struct{}, len(handles))

	for _, raw := range handles {
		norm, err := NormalizeHandle(raw)
		if err != nil {
			errByRaw[raw] = err.Error()
			continue
		}
		normByRaw[raw] = norm
		if _, ok := seenNorm[norm]; !ok {
			seenNorm[norm] = struct{}{}
			uniqueNorms = append(uniqueNorms, norm)
		}
	}

	var zonesByNorm map[string][]string
	var queryErr error
	if s.available && s.db != nil && len(uniqueNorms) > 0 {
		zonesByNorm, queryErr = s.queryBatchLocked(uniqueNorms)
	}

	for _, raw := range handles {
		if normErr, bad := errByRaw[raw]; bad {
			out[raw] = DelegationResult{
				Query:              raw,
				NormalizationError: normErr,
				Status:             StatusUnknown,
				UnknownZones:       slices.Clone(unknownZones),
				DisplayLabel:       "Invalid label",
			}
			continue
		}

		norm := normByRaw[raw]
		if !s.available || s.db == nil || queryErr != nil {
			allUnk := slices.Clone(s.allZoneNamesLocked())
			out[raw] = DelegationResult{
				Query:            raw,
				NormalizedHandle: norm,
				Status:           StatusUnknown,
				UnknownZones:     allUnk,
				PartialCoverage:  len(allUnk) > 0,
				DisplayLabel:     "Unknown (index unavailable)",
			}
			continue
		}

		delZones := zonesByNorm[norm]
		delSet := make(map[string]struct{}, len(delZones))
		for _, z := range delZones {
			delSet[z] = struct{}{}
		}

		notObs := make([]string, 0, len(freshZones))
		for _, z := range freshZones {
			if _, ok := delSet[z]; !ok {
				notObs = append(notObs, z)
			}
		}

		unk := make([]string, 0, len(unknownZones))
		for _, z := range unknownZones {
			if _, ok := delSet[z]; !ok {
				unk = append(unk, z)
			}
		}

		r := DelegationResult{
			Query:            raw,
			NormalizedHandle: norm,
			DelegatedZones:   slices.Clone(delZones),
			NotObservedZones: notObs,
			UnknownZones:     unk,
			ZoneCount:        len(delZones),
			PartialCoverage:  len(unk) > 0,
		}

		switch {
		case len(delZones) > 0:
			r.Status = StatusDelegated
			dots := make([]string, len(delZones))
			for i, z := range delZones {
				dots[i] = "." + z
			}
			r.DisplayLabel = strings.Join(dots, ", ")
		case len(unk) == 0 && len(notObs) > 0:
			r.Status = StatusNotObserved
			r.DisplayLabel = "None observed"
		case len(notObs) > 0 && len(unk) > 0:
			r.Status = StatusUnknown
			r.DisplayLabel = fmt.Sprintf("None observed (%d/%d zones)", len(notObs), len(notObs)+len(unk))
		default:
			r.Status = StatusUnknown
			r.DisplayLabel = "Unknown"
		}
		out[raw] = r
	}

	return out
}

// Summary returns index-level and per-zone snapshot, validation, and freshness metadata.
func (s *Store) Summary(refTime time.Time) IndexSummary {
	if refTime.IsZero() {
		refTime = time.Now().UTC()
	} else {
		refTime = refTime.UTC()
	}
	if s == nil {
		return IndexSummary{
			Available:       false,
			MaxZoneAgeHours: DefaultMaxZoneAge.Hours(),
			Notice:          "Delegation index not configured.",
		}
	}
	s.ensureFresh()
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.buildSummaryLocked(refTime)
}

func (s *Store) queryBatchLocked(uniqueNorms []string) (map[string][]string, error) {
	rawRows, err := s.queryRawBatchLocked(uniqueNorms)
	if err != nil {
		return nil, err
	}
	res := make(map[string][]string, len(rawRows))
	for h, entry := range rawRows {
		if len(entry.Zones) > 0 {
			res[h] = entry.Zones
		} else {
			res[h] = decodeZones(entry.Mask, nil, s.zones)
		}
	}
	return res, nil
}

func (s *Store) queryRawBatchLocked(uniqueNorms []string) (map[string]TokenMaskEntry, error) {
	res := make(map[string]TokenMaskEntry, len(uniqueNorms))
	if len(uniqueNorms) == 0 || !s.available || s.db == nil {
		return res, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const chunkSize = 500
	for start := 0; start < len(uniqueNorms); start += chunkSize {
		end := start + chunkSize
		if end > len(uniqueNorms) {
			end = len(uniqueNorms)
		}
		chunk := uniqueNorms[start:end]
		args := make([]any, len(chunk))
		var ph strings.Builder
		for i, h := range chunk {
			if i > 0 {
				ph.WriteByte(',')
			}
			ph.WriteByte('?')
			args[i] = h
		}
		q := `SELECT handle, zone_mask, zone_count, zone_bits FROM delegations WHERE handle IN (` + ph.String() + `)`
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("batch delegation query: %w", err)
		}
		for rows.Next() {
			var h string
			var maskInt int64
			var zc int
			var bits []byte
			if err := rows.Scan(&h, &maskInt, &zc, &bits); err != nil {
				_ = rows.Close()
				return nil, err
			}
			entry := TokenMaskEntry{
				Mask:      uint64(maskInt),
				ZoneCount: zc,
			}
			if len(bits) > 0 {
				entry.Zones = decodeZones(uint64(maskInt), bits, s.zones)
			}
			res[h] = entry
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return res, nil
}

func (s *Store) buildSummaryLocked(refTime time.Time) IndexSummary {
	sum := IndexSummary{
		Available:       s.available,
		DBPath:          s.dbPath,
		MaxZoneAgeHours: s.maxZoneAge.Hours(),
	}

	if s.available {
		sum.SchemaVersion = s.meta["schema_version"]
		sum.BuildDate = s.meta["build_date"]
		sum.BuiltAt = s.meta["built_at"]
		sum.TotalHandles, _ = strconv.ParseInt(s.meta["total_handles"], 10, 64)
		sum.TotalDelegations, _ = strconv.ParseInt(s.meta["total_delegations"], 10, 64)
	} else {
		sum.Notice = "delegations.db is not available; all zones report Unknown coverage."
	}

	seen := make(map[string]struct{}, len(s.zones)+len(s.expectedZones))
	all := make([]ZoneRuntimeStatus, 0, len(s.zones)+len(s.expectedZones))

	for _, zc := range s.zones {
		seen[zc.Zone] = struct{}{}
		rs := classifyZoneRuntime(zc, refTime, s.maxZoneAge)
		all = append(all, rs)
	}
	for _, ez := range s.expectedZones {
		if _, ok := seen[ez]; ok {
			continue
		}
		covStatus := CoverageUnavailable
		valStatus := ValidationMissing
		if s.available {
			covStatus = CoverageExcluded
		}
		rs := ZoneRuntimeStatus{
			ZoneCoverage: ZoneCoverage{
				ZoneID:           -1,
				Zone:             ez,
				ValidationStatus: valStatus,
				CoverageStatus:   covStatus,
			},
			EffectiveStatus: covStatus,
		}
		all = append(all, rs)
	}

	slices.SortFunc(all, func(a, b ZoneRuntimeStatus) int {
		return strings.Compare(a.Zone, b.Zone)
	})

	for _, rs := range all {
		switch rs.EffectiveStatus {
		case "fresh":
			sum.IndexedZones++
			sum.FreshZones++
		case "outdated":
			sum.IndexedZones++
			sum.OutdatedZones++
		case CoverageExcluded:
			sum.ExcludedZones++
		default:
			sum.UnavailableZones++
		}
	}
	sum.Zones = all
	return sum
}

func classifyZoneRuntime(zc ZoneCoverage, refTime time.Time, maxAge time.Duration) ZoneRuntimeStatus {
	rs := ZoneRuntimeStatus{ZoneCoverage: zc}
	if zc.ValidationStatus != ValidationValidated || zc.CoverageStatus != CoverageIndexed {
		if zc.CoverageStatus == CoverageExcluded {
			rs.EffectiveStatus = CoverageExcluded
		} else {
			rs.EffectiveStatus = CoverageUnavailable
		}
		return rs
	}

	snapTime, err := parseSnapshotTimestamp(zc.SnapshotDate, zc.IndexedAt)
	if err != nil {
		rs.Outdated = true
		rs.EffectiveStatus = "outdated"
		return rs
	}

	// SnapshotDate is YYYY-MM-DD UTC; age is measured from the end of that UTC day (or IndexedAt if same day)
	// so any snapshot within maxAge of refTime is fresh.
	age := refTime.Sub(snapTime)
	if age < 0 {
		age = 0
	}
	rs.AgeHours = age.Hours()
	if age <= maxAge {
		rs.Fresh = true
		rs.EffectiveStatus = "fresh"
	} else {
		rs.Outdated = true
		rs.EffectiveStatus = "outdated"
	}
	return rs
}

func parseSnapshotTimestamp(snapshotDate, indexedAt string) (time.Time, error) {
	sd := strings.TrimSpace(snapshotDate)
	if sd != "" {
		if d, err := time.Parse("2006-01-02", sd); err == nil {
			// Treat snapshot date as valid through end-of-day UTC (23:59:59) unless exact IndexedAt is available on same day.
			endOfDay := d.UTC().Add(24*time.Hour - time.Second)
			return endOfDay, nil
		}
		if t, err := time.Parse(time.RFC3339, sd); err == nil {
			return t.UTC(), nil
		}
	}
	if ia := strings.TrimSpace(indexedAt); ia != "" {
		if t, err := time.Parse(time.RFC3339, ia); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, errors.New("missing snapshot date")
}

func (s *Store) allZoneNamesLocked() []string {
	seen := make(map[string]struct{}, len(s.zones)+len(s.expectedZones))
	var out []string
	for _, z := range s.zones {
		if _, ok := seen[z.Zone]; !ok {
			seen[z.Zone] = struct{}{}
			out = append(out, z.Zone)
		}
	}
	for _, z := range s.expectedZones {
		if _, ok := seen[z]; !ok {
			seen[z] = struct{}{}
			out = append(out, z)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Store) ensureFresh() {
	if s == nil || s.dbPath == "" {
		return
	}
	now := time.Now()
	s.mu.RLock()
	recent := !s.lastStatCheck.IsZero() && now.Sub(s.lastStatCheck) < time.Second
	s.mu.RUnlock()
	if recent {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.lastStatCheck.IsZero() && now.Sub(s.lastStatCheck) < time.Second {
		return
	}
	s.lastStatCheck = now

	ident, ok := statIdentity(s.dbPath)
	if !ok {
		if s.available {
			if s.db != nil {
				_ = s.db.Close()
				s.db = nil
			}
			s.available = false
			s.hasIdent = false
			s.zones = nil
			s.zoneIDByName = make(map[string]int)
			s.meta = make(map[string]string)
			s.generation++
		}
		return
	}

	if s.available && s.hasIdent && ident == s.ident {
		return
	}
	_ = s.reloadLocked(false)
}

func (s *Store) reloadLocked(initial bool) error {
	if s.dbPath == "" {
		return ErrIndexUnavailable
	}
	ident, ok := statIdentity(s.dbPath)
	if !ok {
		return fmt.Errorf("stat %q: file not found", s.dbPath)
	}

	dsn := sqliteReadOnlyDSN(s.dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open read-only sqlite %q: %w", s.dbPath, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	meta := make(map[string]string)
	rows, err := db.QueryContext(ctx, `SELECT key, value FROM index_metadata`)
	if err != nil {
		_ = db.Close()
		return fmt.Errorf("read index_metadata: %w", err)
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			_ = rows.Close()
			_ = db.Close()
			return err
		}
		meta[k] = v
	}
	_ = rows.Close()
	if meta["schema_version"] != SchemaVersion {
		_ = db.Close()
		return fmt.Errorf("unsupported delegations schema_version %q", meta["schema_version"])
	}

	zones, err := queryZones(ctx, db)
	if err != nil {
		_ = db.Close()
		return err
	}

	if s.db != nil {
		_ = s.db.Close()
	}
	s.db = db
	s.available = true
	s.meta = meta
	s.zones = zones
	s.zoneIDByName = make(map[string]int, len(zones))
	for _, z := range zones {
		s.zoneIDByName[z.Zone] = z.ZoneID
	}
	s.ident = ident
	s.hasIdent = true
	if !initial || s.generation == 0 {
		s.generation++
	}
	return nil
}

func queryZones(ctx context.Context, db *sql.DB) ([]ZoneCoverage, error) {
	rows, err := db.QueryContext(ctx, `SELECT zone_id, zone, snapshot_date, soa_serial, validation_status, coverage_status, domain_count, domainset_sha256, indexed_at FROM zones ORDER BY zone_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("query zones: %w", err)
	}
	defer rows.Close()

	var zones []ZoneCoverage
	for rows.Next() {
		var z ZoneCoverage
		if err := rows.Scan(&z.ZoneID, &z.Zone, &z.SnapshotDate, &z.SOASerial, &z.ValidationStatus, &z.CoverageStatus, &z.DomainCount, &z.DomainsetSHA256, &z.IndexedAt); err != nil {
			return nil, err
		}
		zones = append(zones, z)
	}
	return zones, rows.Err()
}

func statIdentity(path string) (fileIdentity, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return fileIdentity{}, false
	}
	id := fileIdentity{
		size:    info.Size(),
		modTime: info.ModTime(),
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		id.dev = uint64(st.Dev)
		id.ino = uint64(st.Ino)
	}
	return id, true
}

func sqliteReadOnlyDSN(dbPath string) string {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = dbPath
	}
	u := url.URL{
		Scheme: "file",
		Path:   abs,
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "query_only(1)")
	q.Add("_pragma", "busy_timeout(2000)")
	u.RawQuery = q.Encode()
	return u.String()
}

func normalizeExpectedZones(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	var out []string
	for _, raw := range in {
		z := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), ".")
		if z == "" {
			continue
		}
		if _, ok := seen[z]; !ok {
			seen[z] = struct{}{}
			out = append(out, z)
		}
	}
	slices.Sort(out)
	return out
}
