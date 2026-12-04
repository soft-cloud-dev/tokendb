#!/bin/sh
set -eu

LC_ALL=C
LANG=C
export LC_ALL LANG

ROOT_DIR="$(cd -- "$(dirname -- "$0")/.." && pwd)"
BENCH_DIR="$ROOT_DIR/benchmark"
OUT_TSV="${BENCH_OUT:-$BENCH_DIR/results.tsv}"
RUNS="${BENCH_RUNS:-5}"
SIZES="${BENCH_SIZES:-small medium}"
PROFILES="${BENCH_PROFILES:-mixed}"
INCLUDE_AWK_MEDIUM="${BENCH_INCLUDE_AWK_MEDIUM:-1}"

BIN="$ROOT_DIR/native/tokendb-lexicon"
if [ ! -x "$BIN" ]; then
    make -C "$ROOT_DIR/native" all >/dev/null
fi

sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        _o="$(sha256sum -- "$1")" && printf '%s\n' "${_o%%[ 	]*}"
    elif command -v shasum >/dev/null 2>&1; then
        _o="$(shasum -a 256 -- "$1")" && printf '%s\n' "${_o%%[ 	]*}"
    else
        sha256 -q -- "$1"
    fi
}

WORK="$(mktemp -d "${TMPDIR:-/tmp}/tokendb_bench.XXXXXX")"
OWNER_PID="$$"
cleanup() {
    [ "${owner_pid:-$OWNER_PID}" = "$$" ] || return 0
    rm -rf "$WORK" 2>/dev/null || true
}
trap 'cleanup' EXIT

printf 'dataset\tprofile\thandles\tinput_bytes\tvariant\trun\twall_sec\thandles_per_sec\tbytes_per_sec\tws_per_sec\tcpu_sec\tgpu_sec\textract_sec\tsort_sec\treduce_sec\tpeak_rss_bytes\tmetal_buf_bytes\tspill_bytes\tsha256\n' > "$OUT_TSV"

gen_dataset() {
    _path="$1"
    _count="$2"
    _prof="$3"
    python3 - "$_path" "$_count" "$_prof" <<'EOF'
import sys, random

path = sys.argv[1]
count = int(sys.argv[2])
prof = sys.argv[3]
random.seed(2026)

ascii_words = [
    "car", "blue", "cloud", "host", "shop", "service", "rental", "auto", "web",
    "data", "tech", "fast", "home", "best", "smart", "news", "mail", "book",
    "code", "soft", "hard", "net", "app", "pay", "bank", "safe", "zone", "star",
    "link", "pro", "max", "plus", "core", "edge", "grid", "node", "flow", "mind",
    "aa", "ab", "go", "it", "my", "no", "on", "to", "up", "us"
]
uni_labels = [
    "café-bar", "münchen-hotel", "xn--bcher-hotel-thb", "straße-shop", "école-art",
    "allgäu-tour", "bäckerei-haus", "crédit-bank", "diseño-web", "énergie-pro"
]

with open(path, "w", encoding="utf-8") as f:
    buf = []
    for i in range(count):
        if prof == "ascii":
            w1 = ascii_words[i % len(ascii_words)]
            w2 = ascii_words[(i * 7 + 3) % len(ascii_words)]
            w3 = ascii_words[(i * 13 + 5) % len(ascii_words)]
            buf.append(f"{w1}-{w2}-{w3}-{i % 100}\n")
        elif prof == "unicode":
            if i % 5 == 0:
                buf.append(uni_labels[i % len(uni_labels)] + "\n")
            else:
                w1 = ascii_words[i % len(ascii_words)]
                buf.append(f"café-{w1}-münchen\n")
        elif prof == "sparse":
            if i % 10 == 0:
                w1 = ascii_words[i % len(ascii_words)]
                w2 = ascii_words[(i * 5) % len(ascii_words)]
                buf.append(f"{w1}-{w2}\n")
            else:
                buf.append(f"singleword{i % 10000}\n")
        elif prof == "repetitive":
            buf.append(f"blue-car-service-{i % 10}\n")
        else:
            r = i % 20
            if r == 0:
                buf.append(uni_labels[i % len(uni_labels)] + "\n")
            elif r < 4:
                buf.append(f"redcar{i % 5000}\n")
            else:
                w1 = ascii_words[(i * 3) % len(ascii_words)]
                w2 = ascii_words[(i * 11 + 1) % len(ascii_words)]
                w3 = ascii_words[(i * 17 + 2) % len(ascii_words)]
                buf.append(f"{w1}-{w2}-{w3}\n")
        if len(buf) >= 16384:
            f.write("".join(buf))
            buf.clear()
    if buf:
        f.write("".join(buf))
EOF
}

run_one() {
    _ds="$1"; _prof="$2"; _handles="$3"; _bytes="$4"; _var="$5"; _run_idx="$6"; shift 6
    _out="$WORK/out_${_ds}_${_prof}_${_var}_${_run_idx}.tsv"
    _meta="$WORK/meta_${_ds}_${_prof}_${_var}_${_run_idx}.txt"

    if [ "$_var" = "A_awk" ]; then
        _awk_stats="$(python3 - "$_meta" "$_out" "$ROOT_DIR" "$@" <<'PYEOF'
import resource, subprocess, sys, time
meta_p, out_p, root_d = sys.argv[1:4]
in_args = sys.argv[4:]
cmd = [
    "awk",
    "-v", f"meta_file={meta_p}",
    "-f", f"{root_d}/awk/unicode/tables.awk",
    "-f", f"{root_d}/awk/unicode/punycode.awk",
    "-f", f"{root_d}/lib/lexicon_build.awk",
] + in_args
t0 = time.perf_counter()
with open(out_p, "wb") as f:
    subprocess.run(cmd, stdout=f, check=True)
t1 = time.perf_counter()
ru = resource.getrusage(resource.RUSAGE_CHILDREN)
rss = ru.ru_maxrss if sys.platform == "darwin" else ru.ru_maxrss * 1024
print(f"{t1 - t0:.6f} {rss}")
PYEOF
)"
        _wall="${_awk_stats%% *}"
        _rss="${_awk_stats#* }"
        _obs="$(grep '^total_observations=' "$_meta" | cut -d= -f2)"
        _cpu="$_wall"
        _gpu="0.000000"
        _ext="$_wall"
        _srt="0.000000"
        _red="0.000000"
        _mbuf="0"
        _spill="0"
    else
        "$BIN" "$@" --meta "$_meta" --output "$_out"
        _wall="$(grep '^wall_time_sec=' "$_meta" | cut -d= -f2)"
        _obs="$(grep '^total_observations=' "$_meta" | cut -d= -f2)"
        _cpu="$(grep '^cpu_time_sec=' "$_meta" | cut -d= -f2)"
        _gpu="$(grep '^gpu_time_sec=' "$_meta" | cut -d= -f2)"
        _ext="$(grep '^extract_time_sec=' "$_meta" | cut -d= -f2)"
        _srt="$(grep '^sort_time_sec=' "$_meta" | cut -d= -f2)"
        _red="$(grep '^reduce_time_sec=' "$_meta" | cut -d= -f2)"
        _rss="$(grep '^peak_rss_bytes=' "$_meta" | cut -d= -f2)"
        _mbuf="$(grep '^metal_buffer_bytes=' "$_meta" | cut -d= -f2)"
        _spill="$(grep '^spill_bytes=' "$_meta" | cut -d= -f2)"
    fi

    _sha="$(sha256_file "$_out")"
    _rates="$(python3 - <<EOF
w = max(float("$_wall"), 1e-9)
print(f"{int('$_handles')/w:.1f}\t{int('$_bytes')/w:.1f}\t{int('$_obs')/w:.1f}")
EOF
)"
    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' \
        "$_ds" "$_prof" "$_handles" "$_bytes" "$_var" "$_run_idx" "$_wall" "$_rates" \
        "$_cpu" "$_gpu" "$_ext" "$_srt" "$_red" "$_rss" "$_mbuf" "$_spill" "$_sha" >> "$OUT_TSV"
    rm -f "$_out" "$_meta"
}

has_metal=0
if "$BIN" --check-metal >/dev/null 2>&1; then
    has_metal=1
fi

for ds in $SIZES; do
    case "$ds" in
        small)  cnt=100000 ;;
        medium) cnt=1000000 ;;
        large)  cnt=10000000 ;;
        xl)     cnt=100000000 ;;
        *) printf 'unknown size: %s\n' "$ds" >&2; exit 2 ;;
    esac
    for prof in $PROFILES; do
        in_file="$WORK/${ds}_${prof}.txt"
        gen_dataset "$in_file" "$cnt" "$prof"
        in_bytes="$(wc -c < "$in_file" | tr -d '[:space:]')"

        r=1
        while [ "$r" -le "$RUNS" ]; do
            if [ "$ds" = "small" ] || { [ "$ds" = "medium" ] && [ "$INCLUDE_AWK_MEDIUM" = "1" ]; }; then
                run_one "$ds" "$prof" "$cnt" "$in_bytes" "A_awk" "$r" "$in_file"
            fi
            run_one "$ds" "$prof" "$cnt" "$in_bytes" "B_cpu_w1" "$r" --backend cpu --workers 1 --input "$in_file"
            for w in 2 4 6 8; do
                run_one "$ds" "$prof" "$cnt" "$in_bytes" "C_cpu_w${w}" "$r" --backend cpu --workers "$w" --input "$in_file"
            done
            if [ "$has_metal" -eq 1 ]; then
                run_one "$ds" "$prof" "$cnt" "$in_bytes" "D_metal_extract" "$r" --backend metal --metal-mode extract --batch-handles 131072 --threadgroup-size 128 --input "$in_file"
                run_one "$ds" "$prof" "$cnt" "$in_bytes" "E_metal_reduce" "$r" --backend metal --metal-mode reduce --batch-handles 131072 --threadgroup-size 128 --input "$in_file"
            fi
            r=$((r + 1))
        done
        rm -f "$in_file"
    done
done

sh "$BENCH_DIR/verify.sh" "$OUT_TSV"
