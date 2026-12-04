#!/bin/sh
set -eu

LC_ALL=C
LANG=C
export LC_ALL LANG

ROOT_DIR="$(cd -- "$(dirname -- "$0")" && pwd)"

die() { printf 'error: %s\n' "$1" >&2; exit 1; }

sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        _out="$(sha256sum -- "$1")" && printf '%s\n' "${_out%%[ 	]*}"
    elif command -v shasum >/dev/null 2>&1; then
        _out="$(shasum -a 256 -- "$1")" && printf '%s\n' "${_out%%[ 	]*}"
    elif command -v sha256 >/dev/null 2>&1; then
        sha256 -q -- "$1"
    else
        die "no sha256 utility found"
    fi
}

sha256_stdin() {
    if command -v sha256sum >/dev/null 2>&1; then
        _out="$(sha256sum)" && printf '%s\n' "${_out%%[ 	]*}"
    elif command -v shasum >/dev/null 2>&1; then
        _out="$(shasum -a 256)" && printf '%s\n' "${_out%%[ 	]*}"
    elif command -v sha256 >/dev/null 2>&1; then
        sha256 -q
    else
        die "no sha256 utility found"
    fi
}

validate_day() {
    LC_ALL=C awk -v d="$1" '
        function leap(y) { return (y % 4 == 0 && (y % 100 != 0 || y % 400 == 0)) }
        BEGIN {
            if (d !~ /^[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]$/) exit 1
            y = substr(d, 1, 4) + 0; m = substr(d, 6, 2) + 0; day = substr(d, 9, 2) + 0
            if (m < 1 || m > 12 || day < 1) exit 1
            split("31,28,31,30,31,30,31,31,30,31,30,31", dim, ",")
            dim[2] = leap(y) ? 29 : 28
            exit !(day <= dim[m])
        }
    ' || die "invalid UTC date YYYY-MM-DD: $1"
}

[ "$#" -eq 3 ] || { printf 'usage: %s <YYYY-MM-DD> <zones_dir> <dist_dir>\n' "$0" >&2; exit 2; }
day="$1"
zones_dir="$2"
dist_dir="$3"

validate_day "$day"
[ -n "$zones_dir" ] && [ -n "$dist_dir" ] || die "zones_dir and dist_dir must be non-empty"
[ ! -L "$zones_dir" ] && [ -d "$zones_dir" ] || die "zones_dir missing or is a symlink: $zones_dir"
[ ! -L "$dist_dir" ] || die "dist_dir must not be a symlink: $dist_dir"
if [ -e "$dist_dir" ]; then
    [ -d "$dist_dir" ] || die "dist_dir exists and is not a directory: $dist_dir"
    for _dentry in "$dist_dir"/* "$dist_dir"/.*; do
        [ -e "$_dentry" ] || [ -L "$_dentry" ] || continue
        _dbn="${_dentry##*/}"
        [ "$_dbn" = "." ] || [ "$_dbn" = ".." ] && continue
        die "dist_dir already exists and is not empty: $dist_dir"
    done
fi

for cmd in awk sort gzip jq od cmp; do
    command -v "$cmd" >/dev/null 2>&1 || die "required command not found: $cmd"
done

domains_dir="${TOKENDB_DOMAINS_DIR:-$ROOT_DIR/domains}"
delegations_db="${TOKENDB_DELEGATIONS_DB:-$ROOT_DIR/delegations.db}"
[ -n "$domains_dir" ] || die "TOKENDB_DOMAINS_DIR must not be empty (use 'none' to disable)"
[ -n "$delegations_db" ] || die "TOKENDB_DELEGATIONS_DB must not be empty (use 'none' to disable)"
if [ "$domains_dir" != "none" ]; then
    [ ! -L "$domains_dir" ] || die "TOKENDB_DOMAINS_DIR must not be a symlink: $domains_dir"
    command -v zstd >/dev/null 2>&1 || die "required command not found: zstd"
fi
if [ "$delegations_db" != "none" ]; then
    [ ! -L "$delegations_db" ] || die "TOKENDB_DELEGATIONS_DB must not be a symlink: $delegations_db"
fi

[ -f "$zones_dir/.complete" ] || die "incomplete zones_dir (.complete missing): $zones_dir"
[ -f "$zones_dir/SHA256SUMS" ] && [ -s "$zones_dir/SHA256SUMS" ] || die "missing or empty SHA256SUMS in $zones_dir"
[ -f "$ROOT_DIR/config/k.txt" ] || die "missing config/k.txt"
[ -s "$ROOT_DIR/config/zones.txt" ] || die "missing or empty config/zones.txt"
[ -f "$ROOT_DIR/config/locally-served-dns-zones.txt" ] || die "missing config/locally-served-dns-zones.txt"
[ -f "$ROOT_DIR/lexicons/lex-2026-h2.tsv.gz" ] || die "missing lexicons/lex-2026-h2.tsv.gz"

k_val="$(tr -d '[:space:]' < "$ROOT_DIR/config/k.txt")"
case "$k_val" in ''|*[!0-9]*) die "invalid config/k.txt: $k_val" ;; esac
[ "$k_val" -ge 1 ] || die "threshold k must be >= 1"

umask 077
work="$(mktemp -d "${TMPDIR:-/tmp}/tokendb_build.XXXXXX")"
stage_parent="$(dirname -- "$dist_dir")"
stage_dir=""
owner_pid="$$"
cleanup() {
    [ "${owner_pid:-}" = "$$" ] || return 0
    rm -rf "$work" 2>/dev/null || true
    [ -n "${stage_dir:-}" ] && rm -rf "$stage_dir" 2>/dev/null || true
}
trap 'cleanup' EXIT
trap 'trap - EXIT HUP INT TERM; cleanup; exit 129' HUP
trap 'trap - EXIT HUP INT TERM; cleanup; exit 130' INT
trap 'trap - EXIT HUP INT TERM; cleanup; exit 143' TERM

# Verify zone input integrity from SHA256SUMS.
: > "$work/zone_files.tsv"
: > "$work/seen_files"
while IFS= read -r _line; do
    [ -n "$_line" ] || continue
    _dig="${_line%%  *}"
    _fn="${_line#*  }"
    [ "$_line" = "$_dig  $_fn" ] || die "malformed SHA256SUMS entry in $zones_dir"
    LC_ALL=C awk -v h="$_dig" 'BEGIN { exit !(length(h) == 64 && h ~ /^[0-9a-f]+$/) }' \
        || die "invalid SHA-256 digest in $zones_dir/SHA256SUMS"
    case "$_fn" in
        .|..|-*|*/*|*\\*|SHA256SUMS|.complete) die "unsafe filename in $zones_dir/SHA256SUMS: $_fn" ;;
    esac
    ! grep -qxF -- "$_fn" "$work/seen_files" || die "duplicate filename in $zones_dir/SHA256SUMS: $_fn"
    printf '%s\n' "$_fn" >> "$work/seen_files"
    [ ! -L "$zones_dir/$_fn" ] && [ -f "$zones_dir/$_fn" ] || die "missing zone file: $zones_dir/$_fn"
    [ "$(sha256_file "$zones_dir/$_fn")" = "$_dig" ] || die "checksum mismatch for $zones_dir/$_fn"
    printf '%s\t%s\n' "$_fn" "$_dig" >> "$work/zone_files.tsv"
done < "$zones_dir/SHA256SUMS"
[ -s "$work/zone_files.tsv" ] || die "no zone files listed in $zones_dir/SHA256SUMS"

# Compute deterministic interpreter_id over frozen tokenization inputs.
ihash="$(cat \
    "$ROOT_DIR/lexicons/lex-2026-h2.tsv.gz" \
    "$ROOT_DIR/config/locally-served-dns-zones.txt" \
    "$ROOT_DIR/awk/lexicon.awk" \
    "$ROOT_DIR/awk/segment.awk" \
    "$ROOT_DIR/awk/aggregate.awk" \
    "$ROOT_DIR/awk/unicode/tables.awk" \
    "$ROOT_DIR/awk/unicode/punycode.awk" | sha256_stdin)"
interp_id="interp-$(printf '%s' "$ihash" | cut -c 1-12)"

# Parse each zone file once and extract lexical handles + pre-exclusion domainsets.
mkdir -p "$work/raw" "$work/sort"
if [ "$domains_dir" != "none" ]; then
    mkdir -p "$work/deleg_raw" "$work/domains_stage"
    : > "$work/deleg_manifest_present.jsonl"
fi
: > "$work/seen_zones"
: > "$work/manifest.jsonl"
z_idx=0
while IFS='	' read -r fn sha; do
    [ -n "$fn" ] || continue
    z_idx=$((z_idx + 1))
    rm -f "$work/gzfail"
    _deleg_raw_arg=""
    if [ "$domains_dir" != "none" ]; then
        _deleg_raw_arg="$work/deleg_raw/z.$z_idx"
    fi
    ( gzip -dc -- "$zones_dir/$fn" || : > "$work/gzfail" ) |
        LC_ALL=C awk \
            -v special_file="$ROOT_DIR/config/locally-served-dns-zones.txt" \
            -v summary_file="$work/sum.$z_idx" \
            -v delegation_file="$_deleg_raw_arg" \
            -f "$ROOT_DIR/awk/extract.awk" > "$work/raw/z.$z_idx"
    [ ! -e "$work/gzfail" ] || die "corrupt gzip input: $fn"
    [ -s "$work/sum.$z_idx" ] || die "missing zone summary for: $fn"
    IFS='|' read -r apex soa_serial _rest < "$work/sum.$z_idx"
    grep -qxF -- "$apex" "$ROOT_DIR/config/zones.txt" || die "unauthorized zone apex: $apex"
    ! grep -qxF -- "$apex" "$work/seen_zones" || die "duplicate zone apex: $apex"
    printf '%s\n' "$apex" >> "$work/seen_zones"
    jq -nc --arg fn "$fn" --arg sha "$sha" '{filename: $fn, sha256: $sha}' >> "$work/manifest.jsonl"

    if [ "$domains_dir" != "none" ]; then
        LC_ALL=C sort -u -T "$work/sort" "$_deleg_raw_arg" > "$work/deleg_raw/$apex.txt"
        rm -f "$_deleg_raw_arg"
        _dom_cnt="$(wc -l < "$work/deleg_raw/$apex.txt" | tr -d '[:space:]')"
        zstd -q -f -o "$work/domains_stage/$apex.txt.zst" "$work/deleg_raw/$apex.txt"
        rm -f "$work/deleg_raw/$apex.txt"
        zstd -t -q "$work/domains_stage/$apex.txt.zst" || die "corrupt domainset zst: $apex.txt.zst"
        _zsha="$(sha256_file "$work/domains_stage/$apex.txt.zst")"
        jq -nc \
            --arg z "$apex" \
            --arg fn "$apex.txt.zst" \
            --arg sd "$day" \
            --arg ser "$soa_serial" \
            --argjson dc "$_dom_cnt" \
            --arg sha "$_zsha" \
            '{
                zone: $z,
                filename: $fn,
                snapshot_date: $sd,
                soa_serial: $ser,
                validation_status: "validated",
                coverage_status: "indexed",
                domain_count: $dc,
                sha256: $sha
            }' >> "$work/deleg_manifest_present.jsonl"
    fi
done < "$work/zone_files.tsv"

# Cross-TLD deduplication via external sort.
LC_ALL=C sort -u -T "$work/sort" "$work"/raw/z.* > "$work/handles"
rm -rf "$work/raw"

# Tokenize and aggregate directly in AWK.
gzip -dc -- "$ROOT_DIR/lexicons/lex-2026-h2.tsv.gz" > "$work/lex"
LC_ALL=C awk \
    -v lex_file="$work/lex" \
    -v meta_file="$work/nhandles" \
    -f "$ROOT_DIR/awk/unicode/tables.awk" \
    -f "$ROOT_DIR/awk/unicode/punycode.awk" \
    -f "$ROOT_DIR/awk/lexicon.awk" \
    -f "$ROOT_DIR/awk/segment.awk" \
    -f "$ROOT_DIR/awk/aggregate.awk" \
    "$work/handles" > "$work/counts"
rm -f "$work/handles" "$work/lex"

# Apply publication threshold and lexicographical sort.
LC_ALL=C awk -F '|' -v k="$k_val" '$2 >= k' "$work/counts" > "$work/counts_k"
LC_ALL=C sort -t '|' -k1,1 "$work/counts_k" > "$work/tokens.txt"

distinct_handles="$(cat "$work/nhandles")"
tokens_published="$(wc -l < "$work/tokens.txt" | tr -d '[:space:]')"

LC_ALL=C sort -u "$work/seen_zones" > "$work/zones_sorted"
LC_ALL=C sort -u "$ROOT_DIR/config/zones.txt" > "$work/expected_sorted"
LC_ALL=C awk 'NR == FNR { a[$0] = 1; next } !($0 in a) { print }' \
    "$work/zones_sorted" "$work/expected_sorted" > "$work/excluded_sorted"

cov_complete="true"
[ ! -s "$work/excluded_sorted" ] || cov_complete="false"

# Stage output on target filesystem, verify, and publish atomically.
mkdir -p "$stage_parent"
stage_dir="$(mktemp -d "${stage_parent}/.tokendb_stage.XXXXXX")"
chmod 755 "$stage_dir"

gzip -n -9 < "$work/tokens.txt" > "$stage_dir/tokens.txt.gz"
chmod 644 "$stage_dir/tokens.txt.gz"

jq -n \
    --arg date "$day" \
    --arg iid "$interp_id" \
    --argjson k "$k_val" \
    --argjson dh "$distinct_handles" \
    --argjson tp "$tokens_published" \
    --argjson cc "$cov_complete" \
    --slurpfile im "$work/manifest.jsonl" \
    --rawfile zf "$work/zones_sorted" \
    --rawfile ef "$work/excluded_sorted" '{
        schema_version: 2,
        date: $date,
        zones: ($zf | split("\n") | map(select(length > 0))),
        excluded_zones: ($ef | split("\n") | map(select(length > 0))),
        coverage_complete: $cc,
        distinct_handles: $dh,
        tokens_published: $tp,
        interpreter_id: $iid,
        threshold: $k,
        input_manifest: $im
    }' > "$stage_dir/metadata.json"
chmod 644 "$stage_dir/metadata.json"

{
    printf '%s  metadata.json\n' "$(sha256_file "$stage_dir/metadata.json")"
    printf '%s  tokens.txt.gz\n' "$(sha256_file "$stage_dir/tokens.txt.gz")"
} > "$stage_dir/SHA256SUMS"
chmod 644 "$stage_dir/SHA256SUMS"

sh "$ROOT_DIR/verify.sh" "$stage_dir" >/dev/null

# Publish private per-zone domainsets and rebuild delegations.db atomically after validation.
if [ "$domains_dir" != "none" ]; then
    cp "$work/deleg_manifest_present.jsonl" "$work/deleg_manifest_all.jsonl"
    while IFS= read -r _ex_zone; do
        [ -n "$_ex_zone" ] || continue
        jq -nc --arg z "$_ex_zone" '{
            zone: $z,
            filename: "",
            snapshot_date: "",
            soa_serial: "",
            validation_status: "missing",
            coverage_status: "excluded",
            domain_count: 0,
            sha256: ""
        }' >> "$work/deleg_manifest_all.jsonl"
    done < "$work/excluded_sorted"

    jq -n \
        --arg sd "$day" \
        --slurpfile zs "$work/deleg_manifest_all.jsonl" '{
            schema_version: 1,
            snapshot_date: $sd,
            zones: ($zs | sort_by(.zone))
        }' > "$work/domains_stage/manifest.json"

    if [ "$delegations_db" != "none" ]; then
        "$ROOT_DIR/bin/tokendb" delegation build \
            --domains-dir "$work/domains_stage" \
            --output "$delegations_db" \
            --snapshot-date "$day" \
            --zones-config "$ROOT_DIR/config/zones.txt" >/dev/null
    fi

    mkdir -p "$domains_dir"
    chmod 700 "$domains_dir"
    for _zst in "$work/domains_stage"/*.txt.zst; do
        [ -f "$_zst" ] || continue
        _bn="${_zst##*/}"
        _tmp_dom="$domains_dir/.tmp.$$.$_bn"
        cp "$_zst" "$_tmp_dom"
        chmod 600 "$_tmp_dom"
        mv -f "$_tmp_dom" "$domains_dir/$_bn"
    done
    _tmp_mf="$domains_dir/.tmp.$$.manifest.json"
    cp "$work/domains_stage/manifest.json" "$_tmp_mf"
    chmod 600 "$_tmp_mf"
    mv -f "$_tmp_mf" "$domains_dir/manifest.json"

    for _old_zst in "$domains_dir"/*.txt.zst; do
        [ -f "$_old_zst" ] || continue
        _old_bn="${_old_zst##*/}"
        _old_zone="${_old_bn%.txt.zst}"
        if ! grep -qxF -- "$_old_zone" "$work/seen_zones"; then
            rm -f "$_old_zst"
        fi
    done
fi

if [ -d "$dist_dir" ]; then rmdir "$dist_dir"; fi
mv "$stage_dir" "$dist_dir"
stage_dir=""
