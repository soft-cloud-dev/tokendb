#!/bin/sh
set -eu

LC_ALL=C
LANG=C
export LC_ALL LANG

ROOT_DIR="$(cd -- "$(dirname -- "$0")/../.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/tokendb_native_test.XXXXXX")"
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

sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        _o="$(sha256sum -- "$1")" && printf '%s\n' "${_o%%[ 	]*}"
    elif command -v shasum >/dev/null 2>&1; then
        _o="$(shasum -a 256 -- "$1")" && printf '%s\n' "${_o%%[ 	]*}"
    else
        sha256 -q -- "$1"
    fi
}

# 1. Build native binaries (CPU-only and Metal-enabled on macOS) and run C unit tests.
make -C "$ROOT_DIR/native" clean >/dev/null
make -C "$ROOT_DIR/native" cpu >/dev/null
make -C "$ROOT_DIR/native" all >/dev/null

BIN="$ROOT_DIR/native/tokendb-lexicon"
BIN_CPU="$ROOT_DIR/native/tokendb-lexicon-cpu"
[ -x "$BIN" ] || fail "build" "missing $BIN"
[ -x "$BIN_CPU" ] || fail "build" "missing $BIN_CPU"

# Compile & run C unit tests with ASan + UBSan
SDK_FLAG=""
if [ "$(uname -s)" = "Darwin" ]; then
    SDK_PATH="$(xcrun -sdk macosx --show-sdk-path 2>/dev/null || true)"
    [ -n "$SDK_PATH" ] && SDK_FLAG="-isysroot $SDK_PATH"
fi

cc $SDK_FLAG -O1 -g -std=c11 -Wall -Wextra -Werror -fno-fast-math \
    -fsanitize=address,undefined -fno-omit-frame-pointer \
    -I"$ROOT_DIR/native/include" \
    "$ROOT_DIR/tests/native/unit_tests.c" \
    "$ROOT_DIR/native/common/"*.c \
    -lm -lpthread -o "$WORK/unit_tests"
"$WORK/unit_tests"
pass "unit_tests_asan_ubsan"

# Also compile ASan+UBSan CLI binaries for CPU lexicon and zone extractor
cc $SDK_FLAG -O1 -g -std=c11 -Wall -Wextra -Werror -fno-fast-math \
    -fsanitize=address,undefined -fno-omit-frame-pointer \
    -I"$ROOT_DIR/native/include" \
    "$ROOT_DIR/native/main.c" \
    "$ROOT_DIR/native/common/reader.c" \
    "$ROOT_DIR/native/common/unicode.c" \
    "$ROOT_DIR/native/common/extract.c" \
    "$ROOT_DIR/native/common/crc32.c" \
    "$ROOT_DIR/native/common/hash_table.c" \
    "$ROOT_DIR/native/common/reducer.c" \
    "$ROOT_DIR/native/common/quantize.c" \
    "$ROOT_DIR/native/cpu/scheduler.c" \
    "$ROOT_DIR/native/cpu/worker.c" \
    -lm -lpthread -o "$WORK/tokendb_asan"

cc $SDK_FLAG -O1 -g -std=c11 -Wall -Wextra -Werror -fno-fast-math \
    -fsanitize=address,undefined -fno-omit-frame-pointer \
    -I"$ROOT_DIR/native/include" \
    "$ROOT_DIR/native/extract_main.c" \
    "$ROOT_DIR/native/common/bucket_sort.c" \
    "$ROOT_DIR/native/cpu/zone_extract.c" \
    -lz -lpthread -o "$WORK/extract_asan"

# 2. Construct rich adversarial & boundary fixture (AC-001..AC-014)
python3 - <<'EOF' > "$WORK/fixture.txt"
import random, zlib

random.seed(12345)
lines = []

# Word length boundaries: 1/2 and 24/25 (ASCII + UTF-8)
lines.extend(["a-ab-abcdefghijklmnopqrstuvwx-abcdefghijklmnopqrstuvwxy"] * 220)
# 2-char word boundary at 199 vs 200 (zz=199, yy=200, öö=199, ää=200)
lines.extend(["zz-anchor"] * 199)
lines.extend(["yy-anchor"] * 200)
lines.extend(["öö-anchor"] * 199)
lines.extend(["ää-anchor"] * 200)
# >=3-char word boundary at 24 vs 25
lines.extend(["twentyfour-anchor"] * 24)
lines.extend(["twentyfive-anchor"] * 25)
# 24 vs 25 UTF-8 codepoints (multi-byte Latin)
cp24 = "é" * 24
cp25 = "é" * 25
lines.extend([f"{cp24}-{cp25}"] * 30)

# Repeated tokens, mixed case, multiple labels
lines.extend([
    "blue-car",
    "CAR-car-Car-SERVICE",
    "sub-one.main-two",
    "foo-FOO.foo-bar",
    "redcar",
    "123-456",
    "car1-test",
    "999-blue-888-car",
    "--empty--parts--",
    "Café-Bar",
    "CAFE\u0301-Bar",
    "İ-bar",
    "straße-shop",
    "xn--mnchen-3ya",                  # single-word punycode -> no hyphen after decode -> skipped
    "xn--bcher-hotel-thb",             # valid hyphenated punycode -> bücher, hotel
    "xn--",                            # malformed punycode
    "xn---",                           # malformed punycode
    "xn--invalid-punycode-999999999",  # malformed punycode fallback
    "xn--a-b-c",                       # non-roundtrip / ASCII-only punycode fallback
])

# Random corpus with ASCII, UTF-8, Punycode, and holdout-triggering records
vocab = ["alpha", "beta", "gamma", "delta", "cloud", "host", "car", "shop", "café", "münchen"]
for i in range(12000):
    if i % 25 == 0:
        lines.append("xn--bcher-hotel-thb")
    elif i % 30 == 0:
        lines.append(f"Cafe\u0301-{vocab[i % len(vocab)]}")
    elif i % 40 == 0:
        lines.append("nohyphenlabel")
    else:
        a = vocab[random.randrange(len(vocab))]
        b = vocab[random.randrange(len(vocab))]
        c = vocab[random.randrange(len(vocab))]
        if i % 4 == 0:
            a = a.upper()
        lines.append(f"{a}-{b}-{c}")

# Guarantee deterministic holdout hits exist
ho_added = 0
k = 0
while ho_added < 20:
    cand = f"holdoutword-testhold-{k}"
    if (zlib.crc32(cand.encode()) & 0xffffffff) % 200 == 0:
        lines.append(cand)
        ho_added += 1
    k += 1

print("\n".join(lines))
EOF

cp24="$(python3 -c 'print("é" * 24)')"
cp25="$(python3 -c 'print("é" * 25)')"

# Reference AWK run
LC_ALL=C awk \
    -v holdout_file="$WORK/awk.ho" \
    -v counts_file="$WORK/awk.cnt" \
    -v meta_file="$WORK/awk.meta" \
    -f "$ROOT_DIR/awk/unicode/tables.awk" \
    -f "$ROOT_DIR/awk/unicode/punycode.awk" \
    -f "$ROOT_DIR/lib/lexicon_build.awk" \
    "$WORK/fixture.txt" > "$WORK/awk.tsv"

# Verify boundary rules in AWK reference itself (AC-014)
! grep -q '^zz	' "$WORK/awk.tsv" || fail "boundary" "2-char count 199 leaked"
grep -q '^yy	' "$WORK/awk.tsv" || fail "boundary" "2-char count 200 missing"
! grep -q '^öö	' "$WORK/awk.tsv" || fail "boundary" "2-char UTF-8 count 199 leaked"
grep -q '^ää	' "$WORK/awk.tsv" || fail "boundary" "2-char UTF-8 count 200 missing"
! grep -q '^twentyfour	' "$WORK/awk.tsv" || fail "boundary" "count 24 leaked"
grep -q '^twentyfive	' "$WORK/awk.tsv" || fail "boundary" "count 25 missing"
! grep -q '^a	' "$WORK/awk.tsv" || fail "boundary" "len 1 word leaked"
grep -q '^ab	' "$WORK/awk.tsv" || fail "boundary" "len 2 word missing"
grep -q '^abcdefghijklmnopqrstuvwx	' "$WORK/awk.tsv" || fail "boundary" "len 24 word missing"
! grep -q '^abcdefghijklmnopqrstuvwxy	' "$WORK/awk.tsv" || fail "boundary" "len 25 word leaked"
grep -q "^${cp24}	" "$WORK/awk.tsv" || fail "boundary" "UTF-8 len 24 missing"
! grep -q "^${cp25}	" "$WORK/awk.tsv" || fail "boundary" "UTF-8 len 25 leaked"
! grep -q '^nohyphenlabel	' "$WORK/awk.cnt" || fail "boundary" "non-hyphenated label leaked"
! grep -q '^münchen	' "$WORK/awk.tsv" && true # münchen only if hyphenated
! grep -q '^holdoutword	' "$WORK/awk.tsv" || fail "holdout" "holdout record leaked into training"
pass "boundary_and_extraction_rules"

# Differential test helper
check_variant() {
    _tag="$1"; shift
    "$@" \
        --holdout "$WORK/${_tag}.ho" \
        --counts "$WORK/${_tag}.cnt" \
        --meta "$WORK/${_tag}.meta" \
        --input "$WORK/fixture.txt" \
        --output "$WORK/${_tag}.tsv"
    cmp -s "$WORK/awk.tsv" "$WORK/${_tag}.tsv" || fail "$_tag" "TSV mismatch vs AWK"
    cmp -s "$WORK/awk.cnt" "$WORK/${_tag}.cnt" || fail "$_tag" "unfiltered counts mismatch vs AWK"
    cmp -s "$WORK/awk.ho" "$WORK/${_tag}.ho" || fail "$_tag" "holdout mismatch vs AWK"
    _awk_obs="$(grep '^total_observations=' "$WORK/awk.meta" | cut -d= -f2)"
    _cur_obs="$(grep '^total_observations=' "$WORK/${_tag}.meta" | cut -d= -f2)"
    [ "$_awk_obs" = "$_cur_obs" ] || fail "$_tag" "total_observations mismatch ($_cur_obs != $_awk_obs)"
}

# AC-007: Worker counts 1, 2, 4, 6, 8
for w in 1 2 4 6 8; do
    check_variant "cpu_w${w}" "$BIN_CPU" --backend cpu --workers "$w"
done
pass "diff_cpu_workers_1_2_4_6_8"

# AC-009: Forced hash collision differential test
check_variant "cpu_coll" "$BIN_CPU" --backend cpu --workers 4 --force-hash-collision
pass "diff_cpu_forced_hash_collision"

# ASan+UBSan full CPU pipeline test
check_variant "cpu_asan" "$WORK/tokendb_asan" --backend cpu --workers 4
pass "diff_cpu_asan_ubsan"

# AC-011: Tight memory budget with disk spilling across multiple workers
python3 - <<'EOF' > "$WORK/spill_in.txt"
def tag(n):
    s = ""
    for _ in range(5):
        s = chr(97 + (n % 26)) + s
        n //= 26
    return s

for i in range(25000):
    t = tag(i)
    t2 = tag(i % 50)
    print(f"spilla{t}-spillb{t}")
    print(f"spilla{t2}-commonword")
EOF
LC_ALL=C awk -v k_lex=1 -v k_lex_two_char=1 -v holdout_mod=200 -v counts_file="$WORK/sp_awk.cnt" \
    -f "$ROOT_DIR/awk/unicode/tables.awk" -f "$ROOT_DIR/awk/unicode/punycode.awk" \
    -f "$ROOT_DIR/lib/lexicon_build.awk" "$WORK/spill_in.txt" > "$WORK/sp_awk.tsv"
"$BIN_CPU" --backend cpu --workers 4 --memory-bytes 65536 --k-lex 1 --k-lex-two-char 1 \
    --spill-dir "$WORK" --counts "$WORK/sp_c.cnt" --meta "$WORK/sp_c.meta" \
    --input "$WORK/spill_in.txt" --output "$WORK/sp_c.tsv"
cmp -s "$WORK/sp_awk.tsv" "$WORK/sp_c.tsv" || fail "spill" "spill TSV mismatch"
cmp -s "$WORK/sp_awk.cnt" "$WORK/sp_c.cnt" || fail "spill" "spill counts mismatch"
_sruns="$(grep '^spill_runs=' "$WORK/sp_c.meta" | cut -d= -f2)"
[ "$_sruns" -gt 0 ] || fail "spill" "expected spill_runs > 0, got $_sruns"
pass "diff_cpu_disk_spilling"

# AC-006: Holdout exclusion even when --holdout omitted + 50,000 cap test
"$BIN_CPU" --backend cpu --workers 4 --input "$WORK/fixture.txt" --output "$WORK/no_ho.tsv"
cmp -s "$WORK/awk.tsv" "$WORK/no_ho.tsv" || fail "holdout_excl" "training changed when --holdout omitted"

python3 - <<'EOF' > "$WORK/ho_cap.txt"
for i in range(150):
    print(f"capw-capx-{i}")
EOF
"$BIN_CPU" --backend cpu --workers 4 --holdout-mod 1 --holdout-max 50 \
    --k-lex 1 --k-lex-two-char 1 \
    --holdout "$WORK/ho_50.txt" --input "$WORK/ho_cap.txt" --output "$WORK/ho_50_out.tsv"
[ "$(wc -l < "$WORK/ho_50.txt" | tr -d '[:space:]')" -eq 50 ] || fail "holdout_cap" "expected 50 holdout lines"
head -n 50 "$WORK/ho_cap.txt" > "$WORK/ho_50_exp.txt"
cmp -s "$WORK/ho_50.txt" "$WORK/ho_50_exp.txt" || fail "holdout_order" "holdout lines out of input order"
pass "holdout_exclusion_order_and_cap"

# Metal tests (AC-008, AC-013, Metal API validation)
if "$BIN" --check-metal >/dev/null 2>&1; then
    for bs in 128 1024 4096 131072; do
        check_variant "m_ext_b${bs}" "$BIN" --backend metal --metal-mode extract --batch-handles "$bs" --threadgroup-size 128
    done
    for tg in 64 128 256; do
        check_variant "m_red_tg${tg}" "$BIN" --backend metal --metal-mode reduce --batch-handles 2048 --threadgroup-size "$tg"
    done
    pass "diff_metal_extract_and_reduce"

    # Metal API validation check
    MTL_DEBUG_LAYER=1 METAL_DEVICE_WRAPPER_TYPE=1 \
        "$BIN" --backend metal --metal-mode reduce --batch-handles 2048 --threadgroup-size 128 \
        --input "$WORK/fixture.txt" --output "$WORK/m_val.tsv"
    cmp -s "$WORK/awk.tsv" "$WORK/m_val.tsv" || fail "metal_validation" "MTL_DEBUG_LAYER mismatch"
    pass "metal_api_validation"

    # AC-013: Clean failure on Metal error (bad shader dir) with no partial output published
    if "$BIN" --backend metal --shader-dir "$WORK/nonexistent_shaders" \
        --input "$WORK/fixture.txt" --output "$WORK/should_not_exist.tsv" >/dev/null 2>&1; then
        fail "metal_err" "expected failure with nonexistent shader dir"
    fi
    [ ! -e "$WORK/should_not_exist.tsv" ] || fail "metal_err" "partial output created on Metal failure"
    pass "metal_clean_failure"
fi

# CLI wrapper integration (AC-005 + AC-015): ./bin/tokendb lexicon build with .tsv.zst and --zones-dir
mkdir -p "$WORK/zones"
python3 - <<'EOF' "$WORK/zones/com.txt"
import sys
with open(sys.argv[1], "w") as f:
    f.write("com.\t900\tIN\tSOA\tns1.com.\thost.com.\t1\t1\t1\t1\t1\n")
    f.write("com.\t172800\tIN\tNS\tns1.com.\n")
    rows = []
    for i in range(30):
        rows.append(f"blue-car-{i:02d}.com.\t172800\tIN\tNS\tns1.com.\n")
    for r in sorted(rows):
        f.write(r)
    f.write("com.\t900\tIN\tSOA\tns1.com.\thost.com.\t1\t1\t1\t1\t1\n")
EOF
gzip -n -f "$WORK/zones/com.txt"
printf '%s  com.txt.gz\n' "$(sha256_file "$WORK/zones/com.txt.gz")" > "$WORK/zones/SHA256SUMS"
date -u +%Y-%m-%dT%H:%M:%SZ > "$WORK/zones/.complete"

for be in awk cpu metal auto; do
    if [ "$be" = "metal" ] && ! "$BIN" --check-metal >/dev/null 2>&1; then
        continue
    fi
    "$ROOT_DIR/bin/tokendb" lexicon build \
        --zones-dir "$WORK/zones" \
        --lexicon-id lex-test \
        --output "$WORK/lex_${be}.tsv.zst" \
        --backend "$be" \
        --workers 4 \
        --memory-mib 64
    zstd -dc "$WORK/lex_${be}.tsv.zst" > "$WORK/lex_${be}.tsv"
done
cmp -s "$WORK/lex_awk.tsv" "$WORK/lex_cpu.tsv" || fail "cli_zst" "CPU .tsv.zst != AWK"
cmp -s "$WORK/lex_awk.tsv" "$WORK/lex_auto.tsv" || fail "cli_zst" "auto .tsv.zst != AWK"
if "$BIN" --check-metal >/dev/null 2>&1; then
    cmp -s "$WORK/lex_awk.tsv" "$WORK/lex_metal.tsv" || fail "cli_zst" "Metal .tsv.zst != AWK"
fi
pass "cli_tokendb_lexicon_build_zst"

# AC-015: Existing Viterbi & release pipeline tests must still pass
sh "$ROOT_DIR/tests/run_tests.sh" >/dev/null
pass "existing_viterbi_tests"

# Zone extractor (tokendb-extract) differential tests vs awk/extract.awk
EXT_BIN="$ROOT_DIR/native/tokendb-extract"
[ -x "$EXT_BIN" ] || fail "extract_bin" "missing $EXT_BIN"
python3 - <<'EOF' > "$WORK/zone_diff.txt"
print("com.\t900\tIN\tSOA\tns1.com.\thost.com.\t77\t1\t1\t1\t1")
print("com.\t172800\tIN\tNS\tns1.com.")
rows = []
for i in range(4000):
    name = f"dom-{i:04d}.com."
    rows.append(f"{name}\t172800\tIN\tNS\tns1.shared.net.")
    rows.append(f"{name}\t172800\tIN\tNS\tns2.shared.net.")
    if i % 10 == 0:
        rows.append(f"ns1.{name}\t172800\tIN\tA\t192.0.2.1")
        rows.append(f"{name}\t172800\tIN\tDS\t123 13 2 ABCD")
    if i % 50 == 0:
        rows.append(f"spec-{i:04d}.com.\t172800\tIN\tNS\tns1.home.arpa.")
for r in sorted(rows):
    print(r)
print("zzz\\045esc.com.\t172800\tIN\tNS\tns1.com.")
print("com.\t900\tIN\tSOA\tns1.com.\thost.com.\t77\t1\t1\t1\t1")
EOF
gzip -n -c "$WORK/zone_diff.txt" > "$WORK/zone_diff.txt.gz"

LC_ALL=C awk -v special_file="$ROOT_DIR/config/locally-served-dns-zones.txt" \
    -v summary_file="$WORK/z_awk.sum" -v delegation_file="$WORK/z_awk.deleg" -f "$ROOT_DIR/awk/extract.awk" "$WORK/zone_diff.txt" > "$WORK/z_awk.out"
LC_ALL=C sort -u "$WORK/z_awk.out" > "$WORK/z_awk.sorted"

"$EXT_BIN" --special-zones "$ROOT_DIR/config/locally-served-dns-zones.txt" \
    --summary "$WORK/z_c.sum" --delegation-output "$WORK/z_c.deleg" --workers 4 --output "$WORK/z_c.out" "$WORK/zone_diff.txt.gz"
"$WORK/extract_asan" --special-zones "$ROOT_DIR/config/locally-served-dns-zones.txt" \
    --workers 4 --sort --memory-mib 1 --spill-dir "$WORK" --delegation-output "$WORK/z_asan.deleg" --output "$WORK/z_c.sorted" "$WORK/zone_diff.txt.gz"
gzip -dc "$WORK/zone_diff.txt.gz" | "$EXT_BIN" --special-zones "$ROOT_DIR/config/locally-served-dns-zones.txt" \
    --workers 4 --sort --output "$WORK/z_c_stdin.sorted"

cmp -s "$WORK/z_awk.out" "$WORK/z_c.out" || fail "extract_diff" "unsorted extract != awk"
cmp -s "$WORK/z_awk.deleg" "$WORK/z_c.deleg" || fail "extract_diff" "delegation output != awk"
cmp -s "$WORK/z_awk.deleg" "$WORK/z_asan.deleg" || fail "extract_diff" "asan delegation output != awk"
grep -qxF "spec-0000" "$WORK/z_c.deleg" || fail "extract_diff" "pre-exclusion spec-0000 missing from delegation output"
cmp -s "$WORK/z_awk.sum" "$WORK/z_c.sum" || fail "extract_diff" "summary != awk"
cmp -s "$WORK/z_awk.sorted" "$WORK/z_c.sorted" || fail "extract_diff" "bucket sort != sort -u"
cmp -s "$WORK/z_awk.sorted" "$WORK/z_c_stdin.sorted" || fail "extract_diff" "stdin bucket sort != sort -u"

# Truncated zone must fail cleanly
printf 'com.\t900\tIN\tSOA\tns1.com.\thost.com.\t1\t1\t1\t1\t1\na.com.\t172800\tIN\tNS\tns1.a.com.\n' > "$WORK/z_trunc.txt"
if "$EXT_BIN" --special-zones "$ROOT_DIR/config/locally-served-dns-zones.txt" \
    --output "$WORK/z_trunc.out" "$WORK/z_trunc.txt" >/dev/null 2>&1; then
    fail "extract_trunc" "truncated zone should fail"
fi
pass "zone_extract_and_bucket_sort"

printf '\nNative Acceptance Summary: %d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
