#!/bin/sh
set -eu

LC_ALL=C
LANG=C
export LC_ALL LANG

CZDS_AUTH_BASE="${TOKENDB_CZDS_AUTH_BASE:-https://account-api.icann.org}"
CZDS_BASE="${TOKENDB_CZDS_BASE:-https://czds-api.icann.org}"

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
    ' || die "invalid UTC date YYYY-MM-DD: $1"
}

verify_existing_zones() {
    _zdir="$1"
    [ -f "$_zdir/SHA256SUMS" ] && [ -s "$_zdir/SHA256SUMS" ] || die "completed zone dir missing SHA256SUMS: $_zdir"
    while IFS= read -r _line; do
        [ -n "$_line" ] || continue
        _dig="${_line%%  *}"
        _fn="${_line#*  }"
        [ "$_line" = "$_dig  $_fn" ] || die "malformed SHA256SUMS line in $_zdir"
        case "$_fn" in
            .|..|-*|*/*|*\\*|SHA256SUMS|.complete) die "unsafe filename in SHA256SUMS: $_fn" ;;
        esac
        [ ! -L "$_zdir/$_fn" ] && [ -f "$_zdir/$_fn" ] || die "missing zone file: $_zdir/$_fn"
        [ "$(sha256_file "$_zdir/$_fn")" = "$_dig" ] || die "checksum mismatch: $_zdir/$_fn"
        gzip -t -- "$_zdir/$_fn" || die "corrupt gzip file: $_zdir/$_fn"
    done < "$_zdir/SHA256SUMS"
}

sanitize_filename() {
    _noq="${1%%\?*}"
    _raw="$(basename -- "$_noq")"
    _safe="$(printf '%s' "$_raw" | LC_ALL=C sed 's/[^A-Za-z0-9._-]/_/g')"
    while true; do
        case "$_safe" in
            .*|-*) _safe="${_safe#?}" ;;
            *) break ;;
        esac
    done
    case "$_safe" in
        ''|.|..|SHA256SUMS|.complete) _safe="zone.txt.gz" ;;
    esac
    printf '%s\n' "$_safe"
}

[ "$#" -eq 2 ] || { printf 'usage: %s <YYYY-MM-DD> <zones_dir>\n' "$0" >&2; exit 2; }
day="$1"
zones_dir="$2"

validate_day "$day"
[ -n "$zones_dir" ] || die "zones_dir must be non-empty"
[ ! -L "$zones_dir" ] || die "zones_dir must not be a symlink: $zones_dir"
for cmd in curl jq gzip awk sort; do
    command -v "$cmd" >/dev/null 2>&1 || die "required command not found: $cmd"
done

umask 077
mkdir -p "$zones_dir"
chmod 700 "$zones_dir"

if [ -f "$zones_dir/.complete" ]; then
    verify_existing_zones "$zones_dir"
    exit 0
fi

for _existing in "$zones_dir"/* "$zones_dir"/.*; do
    [ -e "$_existing" ] || [ -L "$_existing" ] || continue
    _bn="${_existing##*/}"
    [ "$_bn" = "." ] || [ "$_bn" = ".." ] && continue
    die "zones_dir is not empty and lacks .complete (refusing overwrite/retry): $zones_dir"
done

[ -n "${ICANN_USERNAME:-}" ] && [ -n "${ICANN_PASSWORD:-}" ] \
    || die "ICANN_USERNAME and ICANN_PASSWORD environment variables are required"

work="$(mktemp -d "${TMPDIR:-/tmp}/tokendb_fetch.XXXXXX")"
owner_pid="$$"
cleanup() {
    [ "${owner_pid:-}" = "$$" ] || return 0
    rm -rf "$work" 2>/dev/null || true
}
trap 'cleanup' EXIT
trap 'trap - EXIT HUP INT TERM; cleanup; exit 129' HUP
trap 'trap - EXIT HUP INT TERM; cleanup; exit 130' INT
trap 'trap - EXIT HUP INT TERM; cleanup; exit 143' TERM

jq -n --arg u "$ICANN_USERNAME" --arg p "$ICANN_PASSWORD" '{username: $u, password: $p}' > "$work/auth.json"
curl -fsS --max-time 60 \
    -H 'Accept: application/json' -H 'Content-Type: application/json' \
    -X POST --data-binary "@$work/auth.json" \
    "$CZDS_AUTH_BASE/api/authenticate" > "$work/auth_resp.json" \
    || die "ICANN CZDS authentication failed"

token="$(jq -r '.accessToken // empty' "$work/auth_resp.json")"
LC_ALL=C awk -v t="$token" 'BEGIN {
    if (t == "" || t ~ /[ \t\r\n\v\f"\\]/ || t ~ /[\001-\037\177]/) exit 1
}' || die "ICANN authentication returned invalid accessToken"
printf 'header = "Authorization: Bearer %s"\n' "$token" > "$work/auth.cfg"

curl -fsS --max-time 60 -K "$work/auth.cfg" -H 'Accept: application/json' \
    "$CZDS_BASE/czds/downloads/links" > "$work/links.json" \
    || die "failed to fetch CZDS download links"
jq -r 'unique | sort | .[]' "$work/links.json" > "$work/links.txt"
[ -s "$work/links.txt" ] || die "CZDS returned no authorized download links"

: > "$zones_dir/SHA256SUMS"
while IFS= read -r url; do
    [ -n "$url" ] || continue
    fn="$(sanitize_filename "$url")"
    [ ! -e "$zones_dir/$fn" ] || die "duplicate sanitized filename: $fn"
    curl -fsSL --connect-timeout 30 --max-time 1800 -K "$work/auth.cfg" -o "$zones_dir/$fn" -- "$url" \
        || die "failed downloading zone: $url"
    gzip -t -- "$zones_dir/$fn" || die "downloaded zone is not valid gzip: $fn"
    sha="$(sha256_file "$zones_dir/$fn")"
    printf '%s  %s\n' "$sha" "$fn" >> "$zones_dir/SHA256SUMS"
done < "$work/links.txt"

date -u +%Y-%m-%dT%H:%M:%SZ > "$zones_dir/.complete"
