#!/bin/sh
set -eu

LC_ALL=C
LANG=C
export LC_ALL LANG

LIB_DIR="$(cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(cd -- "$LIB_DIR/.." && pwd)"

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

usage() {
    cat >&2 <<'EOF'
usage: tokendb lexicon build [options]

Required:
  --output PATH               Output lexicon path (.tsv, .tsv.gz, or .tsv.zst)
  --zones-dir DIR             Verified zones directory (.complete + SHA256SUMS or manifest.json)
    OR
  --zone-file PATH            Single gzipped zone file (.txt.gz)
    OR
  --handles PATH              Pre-deduplicated handle stream file (or - for stdin)

Options:
  --lexicon-id ID             Lexicon identifier (default: lex-local)
  --corpus-snapshot SNAP      Snapshot label (default: local)
  --backend awk|cpu|metal|auto  Execution backend (default: awk)
  --metal-mode extract|reduce Metal pipeline mode (default: extract)
  --workers N                 Worker threads for native CPU (default: 4)
  --memory-mib N              Memory budget in MiB (default: 2048)
  --batch-handles N           Batch size in handles for Metal (default: 131072)
  --threadgroup-size N        Metal threadgroup size: 64|128|256 (default: 128)
  --holdout PATH              Optional holdout handles output file
  --counts PATH               Optional unfiltered word counts output file
  --meta PATH                 Optional execution metadata output file
  --sha256 PATH               Optional SHA-256 checksum output file
  --min-word-len N            Minimum word length in code points (default: 2)
  --max-word-len N            Maximum word length in code points (default: 24)
  --k-lex N                   Minimum document frequency (default: 25)
  --k-lex-two-char N          Minimum DF for 2-char words (default: 200)
  --cost-step F               Cost quantization step (default: 0.5)
  --holdout-mod N             Holdout CRC32 modulus (default: 200, 0 disables)
  --holdout-max N             Maximum saved holdout records (default: 50000)
  --help                      Show this help
EOF
    exit 2
}

lex_build_main() {
    zones_dir=""
    zone_file=""
    handles_in=""
    lexicon_id="lex-local"
    corpus_snapshot="local"
    output_path=""
    backend="awk"
    metal_mode="extract"
    workers="4"
    memory_mib="2048"
    batch_handles="131072"
    threadgroup_size="128"
    holdout_path=""
    counts_path=""
    meta_path=""
    sha256_path=""
    min_word_len="2"
    max_word_len="24"
    k_lex="25"
    k_lex_two_char="200"
    cost_step="0.5"
    holdout_mod="200"
    holdout_max="50000"

    while [ "$#" -gt 0 ]; do
        case "$1" in
            --help|-h) usage ;;
            --zones-dir) [ "$#" -ge 2 ] || usage; zones_dir="$2"; shift 2 ;;
            --zone-file) [ "$#" -ge 2 ] || usage; zone_file="$2"; shift 2 ;;
            --handles) [ "$#" -ge 2 ] || usage; handles_in="$2"; shift 2 ;;
            --lexicon-id) [ "$#" -ge 2 ] || usage; lexicon_id="$2"; shift 2 ;;
            --corpus-snapshot) [ "$#" -ge 2 ] || usage; corpus_snapshot="$2"; shift 2 ;;
            --output) [ "$#" -ge 2 ] || usage; output_path="$2"; shift 2 ;;
            --backend) [ "$#" -ge 2 ] || usage; backend="$2"; shift 2 ;;
            --metal-mode) [ "$#" -ge 2 ] || usage; metal_mode="$2"; shift 2 ;;
            --workers) [ "$#" -ge 2 ] || usage; workers="$2"; shift 2 ;;
            --memory-mib) [ "$#" -ge 2 ] || usage; memory_mib="$2"; shift 2 ;;
            --batch-handles) [ "$#" -ge 2 ] || usage; batch_handles="$2"; shift 2 ;;
            --threadgroup-size) [ "$#" -ge 2 ] || usage; threadgroup_size="$2"; shift 2 ;;
            --holdout) [ "$#" -ge 2 ] || usage; holdout_path="$2"; shift 2 ;;
            --counts) [ "$#" -ge 2 ] || usage; counts_path="$2"; shift 2 ;;
            --meta) [ "$#" -ge 2 ] || usage; meta_path="$2"; shift 2 ;;
            --sha256) [ "$#" -ge 2 ] || usage; sha256_path="$2"; shift 2 ;;
            --min-word-len) [ "$#" -ge 2 ] || usage; min_word_len="$2"; shift 2 ;;
            --max-word-len) [ "$#" -ge 2 ] || usage; max_word_len="$2"; shift 2 ;;
            --k-lex) [ "$#" -ge 2 ] || usage; k_lex="$2"; shift 2 ;;
            --k-lex-two-char) [ "$#" -ge 2 ] || usage; k_lex_two_char="$2"; shift 2 ;;
            --cost-step) [ "$#" -ge 2 ] || usage; cost_step="$2"; shift 2 ;;
            --holdout-mod) [ "$#" -ge 2 ] || usage; holdout_mod="$2"; shift 2 ;;
            --holdout-max) [ "$#" -ge 2 ] || usage; holdout_max="$2"; shift 2 ;;
            *) die "unknown option: $1" ;;
        esac
    done

    [ -n "$output_path" ] || die "--output is required"
    _in_modes=0
    [ -n "$zones_dir" ] && _in_modes=$((_in_modes + 1))
    [ -n "$zone_file" ] && _in_modes=$((_in_modes + 1))
    [ -n "$handles_in" ] && _in_modes=$((_in_modes + 1))
    [ "$_in_modes" -eq 1 ] || die "specify exactly one of --zones-dir, --zone-file, or --handles"

    native_bin=""
    if [ -x "$ROOT_DIR/native/tokendb-lexicon" ]; then
        native_bin="$ROOT_DIR/native/tokendb-lexicon"
    elif [ -x "$ROOT_DIR/native/tokendb-lexicon-cpu" ]; then
        native_bin="$ROOT_DIR/native/tokendb-lexicon-cpu"
    fi

    case "$backend" in
        awk|cpu|metal|auto) ;;
        *) die "unknown --backend: $backend (expected awk|cpu|metal|auto)" ;;
    esac

    if [ "$backend" = "auto" ]; then
        if [ -n "$native_bin" ]; then
            backend="cpu"
        else
            backend="awk"
        fi
    fi

    if [ "$backend" = "cpu" ] || [ "$backend" = "metal" ]; then
        [ -n "$native_bin" ] || die "native binary not built; run 'make -C $ROOT_DIR/native'"
    fi
    if [ "$backend" = "metal" ]; then
        "$native_bin" --check-metal >/dev/null 2>&1 || die "Metal backend unavailable on this host"
    fi

    umask 077
    work="$(mktemp -d "${TMPDIR:-/tmp}/tokendb_lexbuild.XXXXXX")"
    out_dir="$(dirname -- "$output_path")"
    mkdir -p "$out_dir"
    stage_out="$(mktemp "$out_dir/.tokendb_lex_stage.XXXXXX")"
    stage_holdout=""
    owner_pid="$$"
    cleanup() {
        [ "${owner_pid:-}" = "$$" ] || return 0
        rm -rf "$work" 2>/dev/null || true
        [ -n "${stage_out:-}" ] && rm -f "$stage_out" 2>/dev/null || true
        [ -n "${stage_holdout:-}" ] && rm -f "$stage_holdout" 2>/dev/null || true
    }
    trap 'cleanup' EXIT
    trap 'trap - EXIT HUP INT TERM; cleanup; exit 129' HUP
    trap 'trap - EXIT HUP INT TERM; cleanup; exit 130' INT
    trap 'trap - EXIT HUP INT TERM; cleanup; exit 143' TERM

    corpus_zones=0
    handles_stream="$handles_in"

    if [ -n "$zones_dir" ]; then
        [ ! -L "$zones_dir" ] && [ -d "$zones_dir" ] || die "zones_dir missing or symlink: $zones_dir"
        [ -f "$zones_dir/.complete" ] || die "incomplete zones_dir (.complete missing): $zones_dir"

        _sums_file="$work/zone_sums.txt"
        if [ -f "$zones_dir/SHA256SUMS" ] && [ -s "$zones_dir/SHA256SUMS" ]; then
            cp "$zones_dir/SHA256SUMS" "$_sums_file"
        elif [ -f "$zones_dir/manifest.json" ] && [ -s "$zones_dir/manifest.json" ]; then
            command -v jq >/dev/null 2>&1 || die "jq required to parse manifest.json in $zones_dir"
            jq -r '.files[] | "\(.sha256)  \(.filename)"' "$zones_dir/manifest.json" > "$_sums_file"
        else
            die "missing SHA256SUMS or manifest.json in $zones_dir"
        fi
        [ -s "$_sums_file" ] || die "no zone entries found in $zones_dir"

        mkdir -p "$work/raw" "$work/sort"
        _zone_inputs=""
        z_idx=0
        while IFS= read -r _line; do
            [ -n "$_line" ] || continue
            _dig="${_line%%  *}"
            _fn="${_line#*  }"
            [ "$_line" = "$_dig  $_fn" ] || die "malformed checksum entry in $zones_dir"
            case "$_fn" in
                .|..|-*|*/*|*\\*|SHA256SUMS|.complete|manifest.json) die "unsafe filename in $zones_dir: $_fn" ;;
            esac
            [ ! -L "$zones_dir/$_fn" ] && [ -f "$zones_dir/$_fn" ] || die "missing zone file: $zones_dir/$_fn"
            [ "$(sha256_file "$zones_dir/$_fn")" = "$_dig" ] || die "checksum mismatch for $zones_dir/$_fn"
            z_idx=$((z_idx + 1))
            if [ "$backend" != "awk" ] && [ -x "$ROOT_DIR/native/tokendb-extract" ]; then
                printf '%s\n' "$zones_dir/$_fn" >> "$work/zone_paths"
            else
                rm -f "$work/gzfail"
                ( gzip -dc -- "$zones_dir/$_fn" || : > "$work/gzfail" ) |
                    LC_ALL=C awk \
                        -v special_file="$ROOT_DIR/config/locally-served-dns-zones.txt" \
                        -v summary_file="$work/sum.$z_idx" \
                        -f "$ROOT_DIR/awk/extract.awk" > "$work/raw/z.$z_idx"
                [ ! -e "$work/gzfail" ] || die "corrupt gzip input: $_fn"
                [ -s "$work/sum.$z_idx" ] || die "missing zone summary for: $_fn"
            fi
        done < "$_sums_file"
        [ "$z_idx" -ge 1 ] || die "no zone files listed in $zones_dir"
        corpus_zones="$z_idx"

        if [ "$backend" != "awk" ] && [ -x "$ROOT_DIR/native/tokendb-extract" ]; then
            set -- \
                --special-zones "$ROOT_DIR/config/locally-served-dns-zones.txt" \
                --workers "$workers" \
                --memory-mib "$memory_mib" \
                --spill-dir "$work" \
                --summary "$work/sum.all" \
                --relaxed \
                --sort \
                --output "$work/handles"
            while IFS= read -r _zp; do
                set -- "$@" "$_zp"
            done < "$work/zone_paths"
            "$ROOT_DIR/native/tokendb-extract" "$@"
        else
            LC_ALL=C sort -u -T "$work/sort" "$work"/raw/z.* > "$work/handles"
            rm -rf "$work/raw"
        fi
        handles_stream="$work/handles"
    elif [ -n "$zone_file" ]; then
        [ ! -L "$zone_file" ] && [ -f "$zone_file" ] || die "missing zone file: $zone_file"
        corpus_zones=1
        if [ "$backend" != "awk" ] && [ -x "$ROOT_DIR/native/tokendb-extract" ]; then
            "$ROOT_DIR/native/tokendb-extract" \
                --special-zones "$ROOT_DIR/config/locally-served-dns-zones.txt" \
                --workers "$workers" \
                --memory-mib "$memory_mib" \
                --spill-dir "$work" \
                --summary "$work/sum.1" \
                --relaxed \
                --output "$work/handles" \
                "$zone_file"
        else
            rm -f "$work/gzfail"
            ( gzip -dc -- "$zone_file" || : > "$work/gzfail" ) |
                LC_ALL=C awk \
                    -v special_file="$ROOT_DIR/config/locally-served-dns-zones.txt" \
                    -v summary_file="$work/sum.1" \
                    -f "$ROOT_DIR/awk/extract.awk" > "$work/handles"
            [ ! -e "$work/gzfail" ] || die "corrupt gzip input: $zone_file"
            [ -s "$work/sum.1" ] || die "missing zone summary for: $zone_file"
        fi
        handles_stream="$work/handles"
    else
        corpus_zones=1
        if [ "$handles_in" = "-" ]; then
            handles_stream="$work/stdin_handles"
            cat > "$handles_stream"
        fi
    fi

    holdout_tmp=""
    if [ -n "$holdout_path" ]; then
        holdout_dir="$(dirname -- "$holdout_path")"
        mkdir -p "$holdout_dir"
        stage_holdout="$(mktemp "$holdout_dir/.tokendb_ho_stage.XXXXXX")"
        holdout_tmp="$stage_holdout"
    fi

    counts_tmp=""
    if [ -n "$counts_path" ]; then
        counts_tmp="$work/counts.tsv"
    fi

    meta_tmp=""
    if [ -n "$meta_path" ]; then
        meta_tmp="$work/meta.txt"
    fi

    if [ "$backend" = "awk" ]; then
        LC_ALL=C awk \
            -v min_word_len="$min_word_len" \
            -v max_word_len="$max_word_len" \
            -v k_lex="$k_lex" \
            -v k_lex_two_char="$k_lex_two_char" \
            -v cost_step="$cost_step" \
            -v holdout_mod="$holdout_mod" \
            -v holdout_max="$holdout_max" \
            -v holdout_file="$holdout_tmp" \
            -v counts_file="$counts_tmp" \
            -v meta_file="$meta_tmp" \
            -f "$ROOT_DIR/awk/unicode/tables.awk" \
            -f "$ROOT_DIR/awk/unicode/punycode.awk" \
            -f "$ROOT_DIR/lib/lexicon_build.awk" \
            "$handles_stream" > "$work/body.tsv"
    else
        set -- \
            --backend "$backend" \
            --metal-mode "$metal_mode" \
            --workers "$workers" \
            --memory-mib "$memory_mib" \
            --batch-handles "$batch_handles" \
            --threadgroup-size "$threadgroup_size" \
            --min-word-len "$min_word_len" \
            --max-word-len "$max_word_len" \
            --k-lex "$k_lex" \
            --k-lex-two-char "$k_lex_two_char" \
            --cost-step "$cost_step" \
            --holdout-mod "$holdout_mod" \
            --holdout-max "$holdout_max" \
            --spill-dir "$work" \
            --shader-dir "$ROOT_DIR/native/metal" \
            --input "$handles_stream" \
            --output "$work/body.tsv"
        [ -n "$holdout_tmp" ] && set -- "$@" --holdout "$holdout_tmp"
        [ -n "$counts_tmp" ] && set -- "$@" --counts "$counts_tmp"
        [ -n "$meta_tmp" ] && set -- "$@" --meta "$meta_tmp"
        "$native_bin" "$@"
    fi

    {
        printf '# schema_version=1\n'
        printf '# lexicon_id=%s\n' "$lexicon_id"
        printf '# corpus_snapshot=%s\n' "$corpus_snapshot"
        printf '# corpus_zones=%s\n' "$corpus_zones"
        printf '# cost_step=%s\n' "$cost_step"
        printf '# k_lex=%s\n' "$k_lex"
        printf '# k_lex_two_char=%s\n' "$k_lex_two_char"
        printf '# license=CC0-1.0 / derived >=k_lex aggregate\n'
        printf '# priors=none\n'
        printf '# format=word\\tcost_milli\n'
        cat "$work/body.tsv"
    } > "$work/lexicon.tsv"

    case "$output_path" in
        *.zst|*.ZST)
            command -v zstd >/dev/null 2>&1 || die "zstd command not found for .zst output"
            zstd -q -f -o "$stage_out" "$work/lexicon.tsv"
            ;;
        *.gz|*.GZ)
            gzip -n -9 < "$work/lexicon.tsv" > "$stage_out"
            ;;
        *)
            cp "$work/lexicon.tsv" "$stage_out"
            ;;
    esac

    chmod 644 "$stage_out"
    if [ -n "$sha256_path" ]; then
        mkdir -p "$(dirname -- "$sha256_path")"
        printf '%s  %s\n' "$(sha256_file "$stage_out")" "$(basename -- "$output_path")" > "$sha256_path"
    fi
    if [ -n "$counts_tmp" ] && [ -f "$counts_tmp" ]; then
        mkdir -p "$(dirname -- "$counts_path")"
        cp "$counts_tmp" "$counts_path"
    fi
    if [ -n "$meta_tmp" ] && [ -f "$meta_tmp" ]; then
        mkdir -p "$(dirname -- "$meta_path")"
        cp "$meta_tmp" "$meta_path"
    fi
    if [ -n "$stage_holdout" ]; then
        chmod 644 "$stage_holdout"
        mv "$stage_holdout" "$holdout_path"
        stage_holdout=""
    fi

    mv "$stage_out" "$output_path"
    stage_out=""
}
