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
    ' || die "invalid UTC date in metadata.json: $1"
}

[ "$#" -eq 1 ] || { printf 'usage: %s <dist_dir>\n' "$0" >&2; exit 2; }
dist_dir="$1"

[ -n "$dist_dir" ] || die "dist_dir must be non-empty"
[ ! -L "$dist_dir" ] && [ -d "$dist_dir" ] || die "dist_dir missing or is a symlink: $dist_dir"
for cmd in awk sort gzip jq od cmp; do
    command -v "$cmd" >/dev/null 2>&1 || die "required command not found: $cmd"
done

work="$(mktemp -d "${TMPDIR:-/tmp}/tokendb_verify.XXXXXX")"
owner_pid="$$"
cleanup() {
    [ "${owner_pid:-}" = "$$" ] || return 0
    rm -rf "$work" 2>/dev/null || true
}
trap 'cleanup' EXIT
trap 'trap - EXIT HUP INT TERM; cleanup; exit 129' HUP
trap 'trap - EXIT HUP INT TERM; cleanup; exit 130' INT
trap 'trap - EXIT HUP INT TERM; cleanup; exit 143' TERM

# 1. Exactly the three expected regular files.
printf 'SHA256SUMS\nmetadata.json\ntokens.txt.gz\n' > "$work/expected_files"
: > "$work/present_raw"
for _entry in "$dist_dir"/* "$dist_dir"/.*; do
    [ -e "$_entry" ] || [ -L "$_entry" ] || continue
    _bn="${_entry##*/}"
    [ "$_bn" = "." ] || [ "$_bn" = ".." ] && continue
    [ ! -L "$_entry" ] && [ -f "$_entry" ] || die "artifact is not a regular file: $_bn"
    printf '%s\n' "$_bn" >> "$work/present_raw"
done
LC_ALL=C sort "$work/present_raw" > "$work/present_files"
cmp -s "$work/expected_files" "$work/present_files" || die "release directory file set does not match expected contract"

# 2. Checksums and gzip integrity/determinism.
LC_ALL=C awk -v out="$work/sum_names" '
    {
        if (length($0) < 67 || substr($0, 65, 2) != "  ") exit 2
        d = substr($0, 1, 64); f = substr($0, 67)
        if (d !~ /^[0-9a-f]+$/ || seen[f]++) exit 2
        print f > out
    }
' "$dist_dir/SHA256SUMS" || die "malformed SHA256SUMS"
LC_ALL=C sort "$work/sum_names" > "$work/sum_names.s"
printf 'metadata.json\ntokens.txt.gz\n' > "$work/expected_sums"
cmp -s "$work/expected_sums" "$work/sum_names.s" || die "SHA256SUMS must cover exactly metadata.json and tokens.txt.gz"

while IFS= read -r _line; do
    _dig="${_line%%  *}"
    _fn="${_line#*  }"
    [ "$(sha256_file "$dist_dir/$_fn")" = "$_dig" ] || die "SHA-256 mismatch: $_fn"
done < "$dist_dir/SHA256SUMS"

gzip -t -- "$dist_dir/tokens.txt.gz" || die "corrupt gzip archive: tokens.txt.gz"
hdr="$(od -An -tx1 -N 8 -- "$dist_dir/tokens.txt.gz" | tr -s '[:space:]' ' ' | sed 's/^ //; s/ $//')"
[ "$hdr" = "1f 8b 08 00 00 00 00 00" ] || die "non-deterministic gzip header in tokens.txt.gz"

# 3. Validate metadata.json structure and coverage invariants.
jq -e '
    type == "object"
    and .schema_version == 2
    and (.date | type == "string")
    and (.zones | type == "array" and length > 0 and all(type == "string" and test("^[a-z0-9-]+$")) and (. == (unique | sort)))
    and (.excluded_zones | type == "array" and all(type == "string" and test("^[a-z0-9-]+$")) and (. == (unique | sort)))
    and (((.zones + .excluded_zones) | length) == ((.zones + .excluded_zones) | unique | length))
    and (.coverage_complete | type == "boolean")
    and (.coverage_complete == ((.excluded_zones | length) == 0))
    and (.distinct_handles | type == "number" and floor == . and . >= 0)
    and (.tokens_published | type == "number" and floor == . and . >= 0)
    and (.threshold | type == "number" and floor == . and . >= 1)
    and (.interpreter_id | type == "string" and test("^interp-[0-9a-f]{12}$"))
    and (.input_manifest | type == "array" and length > 0 and all(
        type == "object"
        and (.filename | type == "string" and length > 0 and (contains("/") | not) and (contains("\\") | not))
        and (.sha256 | type == "string" and test("^[0-9a-f]{64}$"))
    ))
' "$dist_dir/metadata.json" >/dev/null || die "invalid metadata.json schema or invariants"

{
    IFS= read -r m_date
    IFS= read -r m_thr
    IFS= read -r m_dh
    IFS= read -r m_tp
} <<EOF
$(jq -r '.date, .threshold, .distinct_handles, .tokens_published' "$dist_dir/metadata.json")
EOF
validate_day "$m_date"

if [ -f "$ROOT_DIR/config/k.txt" ]; then
    exp_k="$(tr -d '[:space:]' < "$ROOT_DIR/config/k.txt")"
    [ "$m_thr" = "$exp_k" ] || die "threshold $m_thr != config/k.txt ($exp_k)"
fi
if [ -f "$ROOT_DIR/config/zones.txt" ]; then
    jq -r '(.zones + .excluded_zones)[]' "$dist_dir/metadata.json" | LC_ALL=C sort > "$work/meta_zones"
    LC_ALL=C sort -u "$ROOT_DIR/config/zones.txt" > "$work/cfg_zones"
    cmp -s "$work/cfg_zones" "$work/meta_zones" || die "metadata zones + excluded_zones do not match config/zones.txt"
fi

# 4. Verify compressed token counts stream.
( gzip -dc -- "$dist_dir/tokens.txt.gz" || : > "$work/gzfail" ) |
    LC_ALL=C awk \
        -v threshold="$m_thr" \
        -v max_handles="$m_dh" \
        -v expected_rows="$m_tp" \
        -f "$ROOT_DIR/awk/verify.awk"
[ ! -e "$work/gzfail" ] || die "failed decompressing tokens.txt.gz"

printf 'Verified %s (%s tokens, %s handles)\n' "$dist_dir" "$m_tp" "$m_dh"
