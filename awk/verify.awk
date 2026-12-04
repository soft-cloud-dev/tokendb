# Stream verifier for v2.0 tokens.txt.gz (`token|count` rows, no headers).
# Validates key syntax, strict LC_ALL=C sort order & uniqueness, threshold,
# upper bound (distinct_handles), and exact row count.

BEGIN {
    for (i = 1; i < 256; i++) {
        ord[sprintf("%c", i)] = i
    }
    thr = threshold + 0
    max_h = max_handles + 0
    exp_rows = expected_rows + 0
    has_prev = 0
    prev = ""
    rows = 0
}

function fail(msg) {
    printf "verify error (line %d): %s\n", NR, msg > "/dev/stderr"
    exit 2
}

function utf8_codepoints(s,    n, i, b, cp) {
    n = length(s)
    cp = 0
    for (i = 1; i <= n; i++) {
        b = ord[substr(s, i, 1)]
        if (b < 128 || b >= 192) cp++
    }
    return cp
}

function check_key(key,    n, i, oc, pfx, body, blen) {
    if (key == "") fail("empty token key")
    n = length(key)
    for (i = 1; i <= n; i++) {
        oc = ord[substr(key, i, 1)]
        if (oc <= 32 || oc == 127) fail("whitespace or control byte in key: " key)
    }
    if (index(key, ".") > 0) fail("dot not allowed in public key: " key)

    pfx = substr(key, 1, 2)
    body = substr(key, 3)
    if (pfx == "w:") {
        if (body ~ /[A-Z]/) fail("uppercase ASCII in w: key: " key)
        if (body ~ /^[a-z]+$/) {
            if (length(body) < 2) fail("single-char w: key forbidden: " key)
            return
        }
        if (body ~ /^[ -~]+$/) fail("invalid ASCII punctuation/digits in w: key: " key)
        if (utf8_codepoints(body) < 2) fail("single-codepoint w: key forbidden: " key)
        return
    }
    if (pfx == "n:") {
        if (body ~ /^[0-9]+$/) {
            if (length(body) > 4) fail("unbucketed >4-digit n: key: " key)
            return
        }
        if (body ~ /^#[0-9]+$/) {
            blen = substr(body, 2) + 0
            if (blen < 5) fail("bucketed n:#len must be >= 5: " key)
            return
        }
        fail("malformed n: key: " key)
    }
    fail("forbidden key prefix (expected w: or n:): " key)
}

{
    if (index($0, "\r") > 0) fail("CR byte in line")
    bar = index($0, "|")
    if (bar <= 1) fail("malformed row (expected token|count)")
    key = substr($0, 1, bar - 1)
    cnt_s = substr($0, bar + 1)
    if (index(cnt_s, "|") > 0) fail("extra delimiter in row")

    check_key(key)
    if (has_prev && ("@" key) <= ("@" prev)) fail("keys not strictly sorted/unique: " key)
    has_prev = 1
    prev = key

    if (cnt_s !~ /^[0-9]+$/) fail("non-integer count: " cnt_s)
    cnt = cnt_s + 0
    if (cnt < thr) fail("count " cnt " below threshold " thr " for " key)
    if (cnt > max_h) fail("count " cnt " exceeds distinct_handles " max_h " for " key)
    rows++
}

END {
    if (rows != exp_rows) fail("row count " rows " != tokens_published " exp_rows)
}
