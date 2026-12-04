#!/bin/sh
set -eu

TSV="${1:-$(cd -- "$(dirname -- "$0")" && pwd)/results.tsv}"
[ -f "$TSV" ] || { printf 'error: missing %s\n' "$TSV" >&2; exit 1; }

python3 - "$TSV" <<'EOF'
import csv, sys, statistics
from collections import defaultdict

path = sys.argv[1]
by_ds_prof = defaultdict(list)
by_ds_prof_var = defaultdict(list)

with open(path, newline="") as f:
    r = csv.DictReader(f, delimiter="\t")
    for row in r:
        key = (row["dataset"], row["profile"])
        by_ds_prof[key].append(row)
        by_ds_prof_var[(row["dataset"], row["profile"], row["variant"])].append(row)

errors = 0
print(f"{'Dataset':<8} {'Profile':<8} {'Variant':<16} {'MedWall(s)':>10} {'Handles/s':>12} {'MB/s':>8} {'GPU(s)':>8} {'vs AWK':>8} {'vs CPU1':>8}")
print("-" * 96)

for (ds, prof), rows in sorted(by_ds_prof.items()):
    shas = {row["sha256"] for row in rows}
    if len(shas) != 1:
        print(f"ERROR: checksum mismatch for ({ds}, {prof}): {shas}", file=sys.stderr)
        errors += 1

    variants = sorted({row["variant"] for row in rows})
    medians = {}
    for var in variants:
        vrows = by_ds_prof_var[(ds, prof, var)]
        walls = [float(x["wall_sec"]) for x in vrows]
        hps = [float(x["handles_per_sec"]) for x in vrows]
        bps = [float(x["bytes_per_sec"]) for x in vrows]
        gpus = [float(x["gpu_sec"]) for x in vrows]
        medians[var] = (
            statistics.median(walls),
            statistics.median(hps),
            statistics.median(bps),
            statistics.median(gpus),
        )

    awk_med = medians["A_awk"][0] if "A_awk" in medians else None
    cpu1_med = medians["B_cpu_w1"][0] if "B_cpu_w1" in medians else None

    for var in variants:
        w, h, b, g = medians[var]
        vs_awk = f"{awk_med / w:.2f}x" if awk_med else "-"
        vs_cpu1 = f"{cpu1_med / w:.2f}x" if cpu1_med else "-"
        print(f"{ds:<8} {prof:<8} {var:<16} {w:10.4f} {h:12.0f} {b/(1024*1024):8.1f} {g:8.4f} {vs_awk:>8} {vs_cpu1:>8}")

if errors:
    sys.exit(1)
print("\nAll benchmark output checksums match identically within each (dataset, profile).")
EOF
