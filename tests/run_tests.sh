#!/bin/sh
set -eu

LC_ALL=C
LANG=C
export LC_ALL LANG

ROOT_DIR="$(cd -- "$(dirname -- "$0")/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/tokendb_test.XXXXXX")"
OWNER_PID="$$"
cleanup() {
    [ "${OWNER_PID:-}" = "$$" ] || return 0
    rm -rf "$WORK" 2>/dev/null || true
}
trap 'cleanup' EXIT
trap 'trap - EXIT HUP INT TERM; cleanup; exit 129' HUP
trap 'trap - EXIT HUP INT TERM; cleanup; exit 130' INT
trap 'trap - EXIT HUP INT TERM; cleanup; exit 143' TERM

PASS=0
FAIL=0

pass() { PASS=$((PASS + 1)); printf 'PASS: %s\n' "$1"; }
fail() { FAIL=$((FAIL + 1)); printf 'FAIL: %s -- %s\n' "$1" "$2" >&2; return 1; }
assert_eq() { [ "$1" = "$2" ] || fail "$3" "expected [$2], got [$1]"; }
assert_fail() { if "$@" >/dev/null 2>&1; then return 1; fi; return 0; }

sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        _o="$(sha256sum -- "$1")" && printf '%s\n' "${_o%%[ 	]*}"
    elif command -v shasum >/dev/null 2>&1; then
        _o="$(shasum -a 256 -- "$1")" && printf '%s\n' "${_o%%[ 	]*}"
    else
        sha256 -q -- "$1"
    fi
}

make_zone_gz() {
    _path="$1"; _apex="$2"; _serial="$3"; shift 3
    mkdir -p "$(dirname -- "$_path")"
    {
        printf '%s.\t900\tIN\tSOA\tns1.%s.\thost.%s.\t%s\t1\t1\t1\t1\n' "$_apex" "$_apex" "$_apex" "$_serial"
        printf '%s.\t172800\tIN\tNS\tns1.%s.\n' "$_apex" "$_apex"
        for _o in "$@"; do
            [ -n "$_o" ] && printf '%s.%s.\t172800\tIN\tNS\tns1.%s.\n' "$_o" "$_apex" "$_apex"
        done | LC_ALL=C sort
        printf '%s.\t900\tIN\tSOA\tns1.%s.\thost.%s.\t%s\t1\t1\t1\t1\n' "$_apex" "$_apex" "$_apex" "$_serial"
    } | gzip -n -c > "$_path"
}

seal_zones_dir() {
    _zdir="$1"
    : > "$_zdir/SHA256SUMS"
    for _f in "$_zdir"/*.gz; do
        [ -f "$_f" ] || continue
        _bn="${_f##*/}"
        printf '%s  %s\n' "$(sha256_file "$_f")" "$_bn" >> "$_zdir/SHA256SUMS"
    done
    date -u +%Y-%m-%dT%H:%M:%SZ > "$_zdir/.complete"
}

repack_dist_tokens() {
    _ddir="$1"; _tokens_file="$2"
    _tp="$(wc -l < "$_tokens_file" | tr -d '[:space:]')"
    gzip -n -9 < "$_tokens_file" > "$_ddir/tokens.txt.gz"
    jq --argjson tp "$_tp" '.tokens_published = $tp' "$_ddir/metadata.json" > "$_ddir/metadata.tmp"
    mv "$_ddir/metadata.tmp" "$_ddir/metadata.json"
    {
        printf '%s  metadata.json\n' "$(sha256_file "$_ddir/metadata.json")"
        printf '%s  tokens.txt.gz\n' "$(sha256_file "$_ddir/tokens.txt.gz")"
    } > "$_ddir/SHA256SUMS"
}

# 1. Extraction: NS-only, apex/glue/DS ignored, special-use excluded, truncated zone rejected.
test_extraction() {
    _d="$WORK/t_ext"; mkdir -p "$_d"
    cat > "$_d/zone.txt" <<'EOF'
com.	900	IN	SOA	ns1.com.	host.com.	42	1	1	1	1
com.	172800	IN	NS	ns1.com.
cloud-host.com.	172800	IN	NS	ns1.cloud-host.com.
ns1.cloud-host.com.	172800	IN	A	192.0.2.1
cloud-host.com.	172800	IN	DS	12345 13 2 ABCD
home.arpa.com.	172800	IN	NS	ns1.home.arpa.
onlyspecial.com.	172800	IN	NS	ns1.168.192.in-addr.arpa.
com.	900	IN	SOA	ns1.com.	host.com.	42	1	1	1	1
EOF
    LC_ALL=C awk -v special_file="$ROOT_DIR/config/locally-served-dns-zones.txt" \
        -v summary_file="$_d/sum" -v delegation_file="$_d/deleg.raw" -f "$ROOT_DIR/awk/extract.awk" "$_d/zone.txt" > "$_d/out"
    assert_eq "$(cat "$_d/out")" "cloud-host" "extraction filters apex, glue, DS, and special-use zones"
    # Pre-exclusion delegation owners must still preserve home.arpa and onlyspecial (before lexical exclusions).
    LC_ALL=C sort -u "$_d/deleg.raw" > "$_d/deleg.sorted"
    assert_eq "$(printf '%s\n' cloud-host home.arpa onlyspecial)" "$(cat "$_d/deleg.sorted")" "pre-exclusion delegation owners preserved"

    printf 'com.\t900\tIN\tSOA\tns1.com.\thost.com.\t42\t1\t1\t1\t1\nalpha.com.\t172800\tIN\tNS\tns1.alpha.com.\n' > "$_d/trunc.txt"
    assert_fail awk -v special_file="$ROOT_DIR/config/locally-served-dns-zones.txt" -f "$ROOT_DIR/awk/extract.awk" "$_d/trunc.txt" \
        || fail "test_extraction" "truncated zone should fail"
    pass "test_extraction"
}

# 2. Cross-TLD dedup, tokenization, counting, thresholding, and partial/complete coverage.
test_build_and_coverage() {
    _d="$WORK/t_build"; mkdir -p "$_d/z_part" "$_d/z_full"
    # gov omitted in z_part -> coverage_complete=false, excluded_zones=["gov"]
    # "brand" appears across all TLDs -> counts as 1 handle (suppressed at k=5).
    # "cool" appears in 4 handles -> suppressed at k=5.
    # "cloud" appears in 5 handles (cloud-host, cloudserver, cloud-cloud, cloud1, cloud2) -> count=5.
    # "münchen" via xn--mnchen-3ya appears in 5 handles -> count=5.
    make_zone_gz "$_d/z_part/com.txt.gz" com 10 \
        brand cloud-host cloudserver cloud-cloud cloud1 \
        cool1 cool2 cool3 \
        xn--mnchen-3ya a.xn--mnchen-3ya b.xn--mnchen-3ya
    make_zone_gz "$_d/z_part/net.txt.gz" net 10 brand cloud2 cool4 c.xn--mnchen-3ya
    make_zone_gz "$_d/z_part/biz.txt.gz" biz 10 brand d.xn--mnchen-3ya
    make_zone_gz "$_d/z_part/info.txt.gz" info 10 brand
    seal_zones_dir "$_d/z_part"

    TOKENDB_DOMAINS_DIR="$_d/domains_part" \
    TOKENDB_DELEGATIONS_DB="$_d/deleg_part.db" \
        sh "$ROOT_DIR/build.sh" 2026-12-04 "$_d/z_part" "$_d/dist_part"
    sh "$ROOT_DIR/verify.sh" "$_d/dist_part" >/dev/null
    "$ROOT_DIR/bin/tokendb" delegation verify "$_d/deleg_part.db" >/dev/null

    # Verify per-zone domainsets and pre-exclusion SQLite delegation index (gov excluded -> Unknown).
    [ -f "$_d/domains_part/com.txt.zst" ] && [ -f "$_d/domains_part/manifest.json" ] && [ ! -e "$_d/domains_part/gov.txt.zst" ] \
        || fail "test_build_and_coverage" "unexpected domainsets layout in domains_part"
    assert_eq "$("$ROOT_DIR/bin/tokendb" delegation lookup --db "$_d/deleg_part.db" brand | cut -f3)" "biz, com, info, net" \
        "brand delegated across 4 partial zones"
    assert_eq "$("$ROOT_DIR/bin/tokendb" delegation lookup --db "$_d/deleg_part.db" münchen | cut -f3)" "com" \
        "IDN münchen normalized to xn--mnchen-3ya in delegations.db"
    assert_eq "$("$ROOT_DIR/bin/tokendb" delegation lookup --db "$_d/deleg_part.db" techcn | cut -f2)" "unknown" \
        "absent handle with excluded gov reports unknown coverage"

    gzip -dc "$_d/dist_part/tokens.txt.gz" > "$_d/part_tokens.txt"
    grep -qxF 'w:cloud|5' "$_d/part_tokens.txt" || fail "test_build_and_coverage" "missing w:cloud|5"
    grep -qxF 'w:münchen|5' "$_d/part_tokens.txt" || fail "test_build_and_coverage" "missing w:münchen|5"
    if grep -qE '^w:(brand|cool|host|server)\|' "$_d/part_tokens.txt"; then
        fail "test_build_and_coverage" "sub-threshold token leaked into public output"
    fi

    jq -e '
        .schema_version == 2
        and .date == "2026-12-04"
        and .zones == ["biz","com","info","net"]
        and .excluded_zones == ["gov"]
        and .coverage_complete == false
        and .distinct_handles == 15
        and .tokens_published == 2
        and .threshold == 5
        and (.interpreter_id | test("^interp-[0-9a-f]{12}$"))
        and (.input_manifest | length == 4)
    ' "$_d/dist_part/metadata.json" >/dev/null || fail "test_build_and_coverage" "unexpected partial metadata.json"

    # Full coverage with gov included and gov having another brand handle (still 1 handle).
    cp "$_d/z_part"/*.gz "$_d/z_full/"
    make_zone_gz "$_d/z_full/gov.txt.gz" gov 10 brand
    seal_zones_dir "$_d/z_full"
    TOKENDB_DOMAINS_DIR="$_d/domains_full" \
    TOKENDB_DELEGATIONS_DB="$_d/deleg_full.db" \
        sh "$ROOT_DIR/build.sh" 2026-12-04 "$_d/z_full" "$_d/dist_full"
    jq -e '.zones == ["biz","com","gov","info","net"] and .excluded_zones == [] and .coverage_complete == true and .distinct_handles == 15' \
        "$_d/dist_full/metadata.json" >/dev/null || fail "test_build_and_coverage" "unexpected full metadata.json"
    assert_eq "$("$ROOT_DIR/bin/tokendb" delegation lookup --db "$_d/deleg_full.db" brand | cut -f3)" "biz, com, gov, info, net" \
        "brand delegated across all 5 zones"
    assert_eq "$("$ROOT_DIR/bin/tokendb" delegation lookup --db "$_d/deleg_full.db" techcn | cut -f2)" "not_observed" \
        "absent handle with full fresh coverage reports not_observed"

    # Failed build must preserve prior domains/ and delegations.db intact.
    cp "$_d/deleg_full.db" "$_d/deleg_keep.db"
    printf 'corrupt' > "$_d/z_part/com.txt.gz"
    seal_zones_dir "$_d/z_part"
    assert_fail env TOKENDB_DOMAINS_DIR="$_d/domains_full" TOKENDB_DELEGATIONS_DB="$_d/deleg_full.db" \
        sh "$ROOT_DIR/build.sh" 2026-12-04 "$_d/z_part" "$_d/dist_should_fail" \
        || fail "test_build_and_coverage" "corrupt build should fail"
    cmp -s "$_d/deleg_keep.db" "$_d/deleg_full.db" || fail "test_build_and_coverage" "failed build mutated delegations.db"
    pass "test_build_and_coverage"
}

# 3. Interrupted processing, corrupt input, unauthorized/duplicate zone, and fetch.sh.
test_failures_and_fetch() {
    _d="$WORK/t_fail"; mkdir -p "$_d/z_nocomp" "$_d/z_badgz" "$_d/z_unauth" "$_d/z_dup"

    # Missing .complete -> nonzero and no dist
    make_zone_gz "$_d/z_nocomp/com.txt.gz" com 1 alpha
    printf '%s  com.txt.gz\n' "$(sha256_file "$_d/z_nocomp/com.txt.gz")" > "$_d/z_nocomp/SHA256SUMS"
    assert_fail env TOKENDB_DOMAINS_DIR=none TOKENDB_DELEGATIONS_DB=none sh "$ROOT_DIR/build.sh" 2026-12-04 "$_d/z_nocomp" "$_d/dist_no1" || fail "test_failures" "missing .complete accepted"
    [ ! -e "$_d/dist_no1" ] || fail "test_failures" "failed build created dist_no1"

    # Corrupt .gz -> nonzero and no dist
    printf 'not gzip data' > "$_d/z_badgz/com.txt.gz"
    seal_zones_dir "$_d/z_badgz"
    assert_fail env TOKENDB_DOMAINS_DIR=none TOKENDB_DELEGATIONS_DB=none sh "$ROOT_DIR/build.sh" 2026-12-04 "$_d/z_badgz" "$_d/dist_no2" || fail "test_failures" "corrupt gz accepted"
    [ ! -e "$_d/dist_no2" ] || fail "test_failures" "failed build created dist_no2"

    # Unauthorized zone -> nonzero
    make_zone_gz "$_d/z_unauth/org.txt.gz" org 1 alpha
    seal_zones_dir "$_d/z_unauth"
    assert_fail env TOKENDB_DOMAINS_DIR=none TOKENDB_DELEGATIONS_DB=none sh "$ROOT_DIR/build.sh" 2026-12-04 "$_d/z_unauth" "$_d/dist_no3" || fail "test_failures" "unauthorized org accepted"

    # Duplicate apex across two files -> nonzero
    make_zone_gz "$_d/z_dup/a.txt.gz" com 1 alpha
    make_zone_gz "$_d/z_dup/b.txt.gz" com 1 beta
    seal_zones_dir "$_d/z_dup"
    assert_fail env TOKENDB_DOMAINS_DIR=none TOKENDB_DELEGATIONS_DB=none sh "$ROOT_DIR/build.sh" 2026-12-04 "$_d/z_dup" "$_d/dist_no4" || fail "test_failures" "duplicate apex accepted"

    # Mocked curl test for fetch.sh
    mkdir -p "$_d/bin" "$_d/srv" "$_d/fetched"
    make_zone_gz "$_d/srv/com.txt.gz" com 99 cloud1 cloud2 cloud3 cloud4 cloud5
    cat > "$_d/bin/curl" <<EOF
#!/bin/sh
set -eu
out=""
url=""
while [ "\$#" -gt 0 ]; do
    case "\$1" in
        -o) out="\$2"; shift 2 ;;
        -H|-X|-K|--max-time|--connect-timeout|--data-binary) shift 2 ;;
        -*) shift ;;
        *) url="\$1"; shift ;;
    esac
done
case "\$url" in
    */api/authenticate) printf '{"accessToken":"tok-abc123"}\n' ;;
    */czds/downloads/links) printf '["https://mock.invalid/dl/com.txt.gz?token=1"]\n' ;;
    */dl/com.txt.gz*) cp "$_d/srv/com.txt.gz" "\$out" ;;
    *) exit 22 ;;
esac
EOF
    chmod +x "$_d/bin/curl"
    PATH="$_d/bin:$PATH" ICANN_USERNAME=u ICANN_PASSWORD=p sh "$ROOT_DIR/fetch.sh" 2026-12-04 "$_d/fetched"
    [ -f "$_d/fetched/.complete" ] && [ -f "$_d/fetched/com.txt.gz" ] || fail "test_failures" "fetch.sh did not complete"
    # Idempotent rerun verifies existing completed dir without invoking curl
    ICANN_USERNAME="" ICANN_PASSWORD="" sh "$ROOT_DIR/fetch.sh" 2026-12-04 "$_d/fetched"

    # Non-empty dir without .complete must be rejected by fetch.sh
    mkdir -p "$_d/partial"
    printf 'leftover' > "$_d/partial/com.txt.gz"
    assert_fail env ICANN_USERNAME=u ICANN_PASSWORD=p sh "$ROOT_DIR/fetch.sh" 2026-12-04 "$_d/partial" \
        || fail "test_failures" "fetch.sh overwrote partial dir"

    pass "test_failures_and_fetch"
}

# 4. Verifier negative cases.
test_verifier_rejections() {
    _base="$WORK/t_build/dist_part"
    _d="$WORK/t_ver"; mkdir -p "$_d"

    # Extra file
    cp -R "$_base" "$_d/extra"
    printf 'x\n' > "$_d/extra/stray.txt"
    assert_fail sh "$ROOT_DIR/verify.sh" "$_d/extra" || fail "test_ver" "extra file not rejected"

    # Tampered SHA256SUMS
    cp -R "$_base" "$_d/badsha"
    sed 's/^./0/' "$_d/badsha/SHA256SUMS" > "$_d/badsha/SHA256SUMS.new" && mv "$_d/badsha/SHA256SUMS.new" "$_d/badsha/SHA256SUMS"
    assert_fail sh "$ROOT_DIR/verify.sh" "$_d/badsha" || fail "test_ver" "tampered checksum not rejected"

    # Unsorted keys
    cp -R "$_base" "$_d/unsorted"
    printf 'w:zz|5\nw:aa|5\n' > "$_d/unsorted_tok"
    repack_dist_tokens "$_d/unsorted" "$_d/unsorted_tok"
    assert_fail sh "$ROOT_DIR/verify.sh" "$_d/unsorted" || fail "test_ver" "unsorted keys not rejected"

    # Duplicate keys
    cp -R "$_base" "$_d/dupkey"
    printf 'w:aa|5\nw:aa|6\n' > "$_d/dup_tok"
    repack_dist_tokens "$_d/dupkey" "$_d/dup_tok"
    assert_fail sh "$ROOT_DIR/verify.sh" "$_d/dupkey" || fail "test_ver" "duplicate keys not rejected"

    # Count < k
    cp -R "$_base" "$_d/lowk"
    printf 'w:cloud|4\n' > "$_d/lowk_tok"
    repack_dist_tokens "$_d/lowk" "$_d/lowk_tok"
    assert_fail sh "$ROOT_DIR/verify.sh" "$_d/lowk" || fail "test_ver" "count < k not rejected"

    # Count > distinct_handles
    cp -R "$_base" "$_d/highcnt"
    printf 'w:cloud|999\n' > "$_d/high_tok"
    repack_dist_tokens "$_d/highcnt" "$_d/high_tok"
    assert_fail sh "$ROOT_DIR/verify.sh" "$_d/highcnt" || fail "test_ver" "count > distinct_handles not rejected"

    # Domain-like key with dot (private data guard)
    cp -R "$_base" "$_d/dotkey"
    printf 'w:foo.com|5\n' > "$_d/dot_tok"
    repack_dist_tokens "$_d/dotkey" "$_d/dot_tok"
    assert_fail sh "$ROOT_DIR/verify.sh" "$_d/dotkey" || fail "test_ver" "domain key with dot not rejected"

    # Non-deterministic gzip header (gzip without -n)
    cp -R "$_base" "$_d/nongz"
    gzip -dc "$_d/nongz/tokens.txt.gz" > "$_d/nongz/tokens.txt"
    gzip -9 -f "$_d/nongz/tokens.txt"
    {
        printf '%s  metadata.json\n' "$(sha256_file "$_d/nongz/metadata.json")"
        printf '%s  tokens.txt.gz\n' "$(sha256_file "$_d/nongz/tokens.txt.gz")"
    } > "$_d/nongz/SHA256SUMS"
    assert_fail sh "$ROOT_DIR/verify.sh" "$_d/nongz" || fail "test_ver" "non-deterministic gzip header not rejected"

    # Bad metadata (coverage_complete contradicts excluded_zones)
    cp -R "$_base" "$_d/badmeta"
    jq '.coverage_complete = true' "$_d/badmeta/metadata.json" > "$_d/badmeta/m.tmp"
    mv "$_d/badmeta/m.tmp" "$_d/badmeta/metadata.json"
    {
        printf '%s  metadata.json\n' "$(sha256_file "$_d/badmeta/metadata.json")"
        printf '%s  tokens.txt.gz\n' "$(sha256_file "$_d/badmeta/tokens.txt.gz")"
    } > "$_d/badmeta/SHA256SUMS"
    assert_fail sh "$ROOT_DIR/verify.sh" "$_d/badmeta" || fail "test_ver" "contradictory metadata not rejected"

    pass "test_verifier_rejections"
}

test_extraction
test_build_and_coverage
test_failures_and_fetch
test_verifier_rejections

printf '\nSummary: %d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
