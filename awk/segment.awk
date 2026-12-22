# Unified POSIX awk O(n * max_word) Viterbi unigram segmenter and public key extractor.
# Populates seen_key[key] = 1 for a single domain handle.
# Requires awk/unicode/tables.awk and awk/unicode/punycode.awk under LC_ALL=C.

function _vit_seg(s,    ascii, n, cps, off, i, j, lo,
                  w, v, best, prev, known, oov_min,
                  oov_prev, tokens, m, out, tok) {
    if (s == "") return

    ascii = (s ~ /^[a-z]+$/)
    n = ascii ? length(s) : up_utf8_to_cps(s, cps, off)

    if (n < min_wlen) return

    if (n <= min_wlen || !lex_nonempty) {
        if (s in wc) seen_key["w:" s] = 1
        return
    }

    # Cached ASCII segmentation, including empty results.
    if (ascii && (s in cache_val)) {
        m = split(cache_val[s], tokens, " ")
        for (i = 1; i <= m; i++)
            seen_key[tokens[i]] = 1
        return
    }

    min_oov = min_wlen >= 2 ? min_wlen : 1
    cost[0] = 0
    reach[0] = 1
    is_known[0] = 0
    oov_valid = 0
    oov_min = 0
    oov_prev = 0

    # Forward dynamic programming (OOV transitions enforce span length >= min_oov).
    for (i = 1; i <= n; i++) {
        if (i >= min_oov) {
            cj = i - min_oov
            if (cj == 0) {
                if (!oov_valid || 0 < oov_min) {
                    oov_min = 0
                    oov_prev = 0
                    oov_valid = 1
                }
            } else if (reach[cj] && is_known[cj]) {
                v = cost[cj] - cj * oov_char
                if (!oov_valid || v < oov_min) {
                    oov_min = v
                    oov_prev = cj
                    oov_valid = 1
                }
            }
        }

        has_best = 0
        best = 0
        prev = 0
        known = 0
        if (oov_valid) {
            best = oov_min + i * oov_char + oov_const
            prev = oov_prev
            has_best = 1
        }

        if (i >= min_wlen) {
            lo = i > max_wlen ? i - max_wlen : 0
            hi = i - min_wlen

            for (j = lo; j <= hi; j++) {
                if (!reach[j]) continue
                w = ascii \
                    ? substr(s, j + 1, i - j) \
                    : substr(s, off[j] + 1, off[i] - off[j])

                if (!(w in wc)) continue

                v = cost[j] + wc[w] + split_pen

                if (!has_best || v < best) {
                    best = v
                    prev = j
                    known = 1
                    has_best = 1
                }
            }
        }

        reach[i] = has_best
        cost[i] = best
        back[i] = prev
        is_known[i] = known
    }

    # Backtracking.
    out = ""
    for (i = n; i > 0; i = j) {
        j = back[i]
        if (!is_known[i] || i - j < min_wlen)
            continue

        w = ascii \
            ? substr(s, j + 1, i - j) \
            : substr(s, off[j] + 1, off[i] - off[j])

        tok = "w:" w
        seen_key[tok] = 1

        if (ascii)
            out = out == "" ? tok : out " " tok
    }

    # Bounded ASCII cache.
    if (ascii) {
        if (cache_cnt >= 8192) {
            split("", cache_val)
            cache_cnt = 0
        }
        cache_val[s] = out
        cache_cnt++
    }
}

function _emit_digits(d,    dl) {
    dl = length(d)
    if (dl <= edmax) seen_key["n:" d] = 1
    else seen_key["n:#" dl] = 1
}

function _process_subslice(cps, a, b,    i, all_dig, dstr, sc_n, sc_cps, low_n, low_cps, nfc_n, nfc_cps, is_lat, low_str) {
    if (a > b) return
    all_dig = 1
    dstr = ""
    for (i = a; i <= b; i++) {
        if (cps[i] < 48 || cps[i] > 57) {
            all_dig = 0
            break
        }
        dstr = dstr _up_chr[cps[i]]
    }
    if (all_dig) {
        _emit_digits(dstr)
        return
    }

    sc_n = 0
    for (i = a; i <= b; i++) {
        sc_n++
        sc_cps[sc_n] = cps[i]
    }
    low_n = up_lower_latin_cps(sc_cps, sc_n, low_cps)
    nfc_n = up_nfc_cps(low_cps, low_n, nfc_cps)

    is_lat = (nfc_n > 0)
    for (i = 1; i <= nfc_n; i++) {
        if (!up_is_latin_cp(nfc_cps[i])) {
            is_lat = 0
            break
        }
    }
    if (!is_lat) return

    low_str = up_cps_to_utf8(nfc_cps, nfc_n)
    _vit_seg(low_str)
}

function _process_word_run(cps, rs, re,    i, sub_start, cut, pc, cc, nc, pd, cd) {
    sub_start = rs
    for (i = rs + 1; i <= re; i++) {
        pc = cps[i - 1]
        cc = cps[i]
        cut = 0
        # CamelCase: (?<=[a-z])(?=[A-Z]) or (?<=[A-Z])(?=[A-Z][a-z])
        if (pc >= 97 && pc <= 122 && cc >= 65 && cc <= 90) {
            cut = 1
        } else if (i < re && pc >= 65 && pc <= 90 && cc >= 65 && cc <= 90) {
            nc = cps[i + 1]
            if (nc >= 97 && nc <= 122) cut = 1
        }
        # Digit/letter boundary: (?<=\d)(?=[^\W\d_])|(?<=[^\W\d_])(?=\d)
        if (!cut) {
            pd = up_is_digit_cp(pc)
            cd = up_is_digit_cp(cc)
            if (pd != cd) cut = 1
        }
        if (cut) {
            _process_subslice(cps, sub_start, i - 1)
            sub_start = i
        }
    }
    _process_subslice(cps, sub_start, re)
}

function _extract_label_slow(lbl,    decoded, raw_cps, raw_off, raw_n, nfc_cps, nfc_n, i, in_run, run_s) {
    if (length(lbl) > 4 && tolower(substr(lbl, 1, 4)) == "xn--") {
        decoded = up_decode_idna_label(lbl)
    } else {
        decoded = lbl
    }
    raw_n = up_utf8_to_cps(decoded, raw_cps, raw_off)
    nfc_n = up_nfc_cps(raw_cps, raw_n, nfc_cps)

    in_run = 0
    run_s = 1
    for (i = 1; i <= nfc_n; i++) {
        if (up_is_word_cp(nfc_cps[i])) {
            if (!in_run) {
                in_run = 1
                run_s = i
            }
        } else if (in_run) {
            _process_word_run(nfc_cps, run_s, i - 1)
            in_run = 0
        }
    }
    if (in_run) _process_word_run(nfc_cps, run_s, nfc_n)
}

function extract_keys_for_handle(handle,    nl, li, lbl, np, pi, parts, labels) {
    split("", seen_key)
    nl = split(handle, labels, ".")
    for (li = 1; li <= nl; li++) {
        lbl = labels[li]
        if (lbl == "") continue
        if (lbl ~ /^[a-z]+$/) {
            _vit_seg(lbl)
            continue
        }
        if (lbl ~ /^[0-9]+$/) {
            _emit_digits(lbl)
            continue
        }
        if (lbl ~ /^[a-z]+(-[a-z]+)+$/ && substr(lbl, 1, 4) != "xn--") {
            np = split(lbl, parts, "-")
            for (pi = 1; pi <= np; pi++) {
                if (parts[pi] != "") _vit_seg(parts[pi])
            }
            continue
        }
        _extract_label_slow(lbl)
    }
}
