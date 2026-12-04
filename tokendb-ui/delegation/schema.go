package delegation

import (
	"time"
)

const (
	// SchemaVersion identifies the delegations.db SQLite schema format.
	SchemaVersion = "1"

	// DefaultMaxZoneAge is the default staleness threshold beyond which an indexed zone is treated as outdated (Unknown).
	DefaultMaxZoneAge = 48 * time.Hour

	// Validation status values stored in zones.validation_status.
	ValidationValidated = "validated"
	ValidationFailed    = "failed"
	ValidationMissing   = "missing"

	// Coverage status values stored in zones.coverage_status.
	CoverageIndexed     = "indexed"
	CoverageExcluded    = "excluded"
	CoverageUnavailable = "unavailable"

	// Tri-state delegation observation statuses (Section 2.7).
	StatusDelegated   = "delegated"
	StatusNotObserved = "not_observed"
	StatusUnknown     = "unknown"
)

const schemaDDL = `
CREATE TABLE index_metadata (
	key   TEXT PRIMARY KEY NOT NULL,
	value TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE zones (
	zone_id           INTEGER PRIMARY KEY,
	zone              TEXT NOT NULL UNIQUE,
	snapshot_date     TEXT NOT NULL,
	soa_serial        TEXT NOT NULL,
	validation_status TEXT NOT NULL,
	coverage_status   TEXT NOT NULL,
	domain_count      INTEGER NOT NULL,
	domainset_sha256  TEXT NOT NULL,
	indexed_at        TEXT NOT NULL
);

CREATE TABLE delegations (
	handle     TEXT PRIMARY KEY NOT NULL,
	zone_mask  INTEGER NOT NULL,
	zone_count INTEGER NOT NULL,
	zone_bits  BLOB
) WITHOUT ROWID;

CREATE VIEW delegation_zones AS
SELECT d.handle, z.zone
FROM delegations d
JOIN zones z ON z.zone_id < 63 AND ((d.zone_mask >> z.zone_id) & 1) = 1;
`

// ZoneCoverage captures persisted zone snapshot, validation, and coverage metadata.
type ZoneCoverage struct {
	ZoneID           int    `json:"zone_id"`
	Zone             string `json:"zone"`
	SnapshotDate     string `json:"snapshot_date"`
	SOASerial        string `json:"soa_serial"`
	ValidationStatus string `json:"validation_status"`
	CoverageStatus   string `json:"coverage_status"`
	DomainCount      int64  `json:"domain_count"`
	DomainsetSHA256  string `json:"domainset_sha256"`
	IndexedAt        string `json:"indexed_at"`
}

// ZoneRuntimeStatus augments persisted ZoneCoverage with freshness evaluation against a reference time.
type ZoneRuntimeStatus struct {
	ZoneCoverage
	Fresh           bool    `json:"fresh"`
	Outdated        bool    `json:"outdated"`
	AgeHours        float64 `json:"age_hours,omitempty"`
	EffectiveStatus string  `json:"effective_status"` // "fresh", "outdated", "excluded", "unavailable"
}

// IndexSummary summarizes the loaded delegations.db state and per-zone coverage/freshness.
type IndexSummary struct {
	Available        bool                `json:"available"`
	DBPath           string              `json:"db_path,omitempty"`
	SchemaVersion    string              `json:"schema_version,omitempty"`
	BuildDate        string              `json:"build_date,omitempty"`
	BuiltAt          string              `json:"built_at,omitempty"`
	TotalHandles     int64               `json:"total_handles"`
	TotalDelegations int64               `json:"total_delegations"`
	IndexedZones     int                 `json:"indexed_zones"`
	FreshZones       int                 `json:"fresh_zones"`
	OutdatedZones    int                 `json:"outdated_zones"`
	ExcludedZones    int                 `json:"excluded_zones"`
	UnavailableZones int                 `json:"unavailable_zones"`
	MaxZoneAgeHours  float64             `json:"max_zone_age_hours"`
	Zones            []ZoneRuntimeStatus `json:"zones"`
	Notice           string              `json:"notice,omitempty"`
}

// DelegationResult represents the tri-state delegation and zone coverage inspection for one handle.
type DelegationResult struct {
	Query              string   `json:"query"`
	NormalizedHandle   string   `json:"normalized_handle,omitempty"`
	NormalizationError string   `json:"normalization_error,omitempty"`
	Status             string   `json:"status"` // "delegated", "not_observed", "unknown"
	DelegatedZones     []string `json:"delegated_zones"`
	NotObservedZones   []string `json:"not_observed_zones,omitempty"`
	UnknownZones       []string `json:"unknown_zones,omitempty"`
	ZoneCount          int      `json:"zone_count"`
	PartialCoverage    bool     `json:"partial_coverage"`
	DisplayLabel       string   `json:"display_label"`
}
