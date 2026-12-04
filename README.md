# TokenDB

TokenDB measures how frequently words appear in actively delegated DNS domain names and publishes a daily reproducible lexical histogram.

## Dependencies

POSIX `sh`, `awk`, `sort`, `gzip`, `curl`, `jq`, `od`, `cmp`, and `sha256sum` (or `shasum` on macOS / `sha256` on FreeBSD).

## Pipeline

```sh
sh fetch.sh "$day" "$work/zones"
sh build.sh "$day" "$work/zones" "$work/dist"
sh verify.sh "$work/dist"
```

1. `fetch.sh`: authenticates with ICANN CZDS (`ICANN_USERNAME`, `ICANN_PASSWORD`), downloads authorized `.gz` zone files, verifies gzip integrity, and writes `SHA256SUMS` and `.complete`.
2. `build.sh`: verifies zone checksums, extracts active `NS`-delegated handles with [extract.awk](awk/extract.awk) (filtering apex, glue, non-NS, and [locally-served-dns-zones.txt](config/locally-served-dns-zones.txt) entries), deduplicates handles globally across TLDs via `LC_ALL=C sort -u`, loads [lex-2026-h2.tsv.gz](lexicons/lex-2026-h2.tsv.gz) with [lexicon.awk](awk/lexicon.awk), segments with [segment.awk](awk/segment.awk), and aggregates in [aggregate.awk](awk/aggregate.awk), filters counts `>= k` (`config/k.txt`), writes `tokens.txt.gz`, `metadata.json`, and `SHA256SUMS`, and verifies the output before publishing to `$dist`.
3. `verify.sh`: confirms the exact three release files, `SHA256SUMS`, deterministic gzip headers, `metadata.json` schema and zone coverage against `config/zones.txt`, and sorted/valid/thresholded rows via [verify.awk](awk/verify.awk).

## Output Contract

Each release (`tokendb-YYYY-MM-DD`) contains three files:

- `tokens.txt.gz` — lexicographically sorted UTF-8 `token|count` rows (`w:<word>`, `n:<digits>`, `n:#<len>`) with `count >= 5`.
- `metadata.json` — `schema_version`, `date`, `zones`, `excluded_zones`, `coverage_complete`, `distinct_handles`, `tokens_published`, `interpreter_id`, `threshold`, `input_manifest`.
- `SHA256SUMS` — SHA-256 checksums of `metadata.json` and `tokens.txt.gz`.

## Tests

```sh
sh tests/run_tests.sh
dash tests/run_tests.sh
```
