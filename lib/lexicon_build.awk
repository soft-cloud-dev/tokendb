# Reference POSIX AWK Lexicon Builder (TokenDB Technical Specification v1.0).
# Reads globally deduplicated domain handles (one per line, TLD removed) under LC_ALL=C.
# Requires awk/unicode/tables.awk and awk/unicode/punycode.awk.
#
# Output: canonical UTF-8 TSV rows `word\tcost_milli` sorted in bytewise lexical order.
# Optional -v outputs:
#   holdout_file : path to write deterministic CRC32 holdout handles (up to holdout_max)
#   counts_file  : path to write unfiltered `word\tdf` rows (sorted bytewise)
#   meta_file    : path to write key=value summary metrics

BEGIN {
    _up_init_bytes()
    _init_unicode_tables()
    _crc32_init()

    if (min_word_len == "") min_word_len = 2
    if (max_word_len == "") max_word_len = 24
    if (k_lex == "") k_lex = 25
    if (k_lex_two_char == "") k_lex_two_char = 200
    if (cost_step == "") cost_step = 0.5
    if (holdout_mod == "") holdout_mod = 200
    if (holdout_max == "") holdout_max = 50000

    min_wlen = min_word_len + 0
    max_wlen = max_word_len + 0
    k_def = k_lex + 0
    k_two = k_lex_two_char + 0
    c_step = cost_step + 0.0
    h_mod = holdout_mod + 0
    h_max = holdout_max + 0

    total_handles = 0
    candidate_handles = 0
    train_handles = 0
    holdout_seen = 0
    holdout_saved = 0
    total_obs = 0
}

function _crc32_init(    i, a, b, r, p, x, y, k, b0, b1, b2, b3, lsb) {
    for (a = 0; a < 16; a++) {
        for (b = 0; b < 16; b++) {
            r = 0; p = 1; x = a; y = b
            for (k = 0; k < 4; k++) {
                if ((x % 2) != (y % 2)) r += p
                x = int(x / 2); y = int(y / 2); p *= 2
            }
            _xor4[a, b] = r
        }
    }
    for (i = 0; i < 256; i++) {
        b0 = i; b1 = 0; b2 = 0; b3 = 0
        for (k = 0; k < 8; k++) {
            lsb = b0 % 2
            b0 = int(b0 / 2) + (b1 % 2) * 128
            b1 = int(b1 / 2) + (b2 % 2) * 128
            b2 = int(b2 / 2) + (b3 % 2) * 128
            b3 = int(b3 / 2)
            if (lsb) {
                b0 = _xor4[int(b0 / 16), 2] * 16 + _xor4[b0 % 16, 0]
                b1 = _xor4[int(b1 / 16), 8] * 16 + _xor4[b1 % 16, 3]
                b2 = _xor4[int(b2 / 16), 11] * 16 + _xor4[b2 % 16, 8]
                b3 = _xor4[int(b3 / 16), 14] * 16 + _xor4[b3 % 16, 13]
            }
        }
        _crc_t0[i] = b0
        _crc_t1[i] = b1
        _crc_t2[i] = b2
        _crc_t3[i] = b3
    }
}

function _crc32_str(s,    n, i, b, c0, c1, c2, c3, idx) {
    c0 = 255; c1 = 255; c2 = 255; c3 = 255
    n = length(s)
    for (i = 1; i <= n; i++) {
        b = _up_ord[substr(s, i, 1)]
        idx = _xor4[int(c0 / 16), int(b / 16)] * 16 + _xor4[c0 % 16, b % 16]
        c0 = _xor4[int(c1 / 16), int(_crc_t0[idx] / 16)] * 16 + _xor4[c1 % 16, _crc_t0[idx] % 16]
        c1 = _xor4[int(c2 / 16), int(_crc_t1[idx] / 16)] * 16 + _xor4[c2 % 16, _crc_t1[idx] % 16]
        c2 = _xor4[int(c3 / 16), int(_crc_t2[idx] / 16)] * 16 + _xor4[c3 % 16, _crc_t2[idx] % 16]
        c3 = _crc_t3[idx]
    }
    c0 = 255 - c0; c1 = 255 - c1; c2 = 255 - c2; c3 = 255 - c3
    return c3 * 16777216 + c2 * 65536 + c1 * 256 + c0
}

function _lex_accept_cps(cps, seg_s, seg_e, seen_words, seen_cplen,    sc_n, sc_cps, i, low_n, low_cps, nfc_n, nfc_cps, is_lat, w) {
    if (seg_s > seg_e) return
    sc_n = 0
    for (i = seg_s; i <= seg_e; i++) {
        sc_n++
        sc_cps[sc_n] = cps[i]
    }
    low_n = up_lower_latin_cps(sc_cps, sc_n, low_cps)
    nfc_n = up_nfc_cps(low_cps, low_n, nfc_cps)
    if (nfc_n < min_wlen || nfc_n > max_wlen) return
    is_lat = 1
    for (i = 1; i <= nfc_n; i++) {
        if (!up_is_latin_cp(nfc_cps[i])) {
            is_lat = 0
            break
        }
    }
    if (!is_lat) return
    w = up_cps_to_utf8(nfc_cps, nfc_n)
    seen_words[w] = 1
    seen_cplen[w] = nfc_n
}

function _extract_lex_words(handle, seen_words, seen_cplen,    nl, li, lbl, np, pi, parts, frag, flen, w, decoded, raw_cps, raw_off, raw_n, nfc_cps, nfc_n, seg_s, i) {
    split("", seen_words)
    split("", seen_cplen)
    if (index(handle, "-") == 0) return

    nl = split(handle, labels, ".")
    for (li = 1; li <= nl; li++) {
        lbl = labels[li]
        if (lbl == "" || index(lbl, "-") == 0) continue

        if (lbl ~ /^[A-Za-z-]+$/ && !(length(lbl) > 4 && tolower(substr(lbl, 1, 4)) == "xn--")) {
            np = split(lbl, parts, "-")
            for (pi = 1; pi <= np; pi++) {
                frag = parts[pi]
                flen = length(frag)
                if (flen >= min_wlen && flen <= max_wlen) {
                    w = tolower(frag)
                    seen_words[w] = 1
                    seen_cplen[w] = flen
                }
            }
            continue
        }

        if (length(lbl) > 4 && tolower(substr(lbl, 1, 4)) == "xn--") {
            decoded = up_decode_idna_label(lbl)
        } else {
            decoded = lbl
        }
        if (index(decoded, "-") == 0) continue

        raw_n = up_utf8_to_cps(decoded, raw_cps, raw_off)
        nfc_n = up_nfc_cps(raw_cps, raw_n, nfc_cps)

        seg_s = 1
        for (i = 1; i <= nfc_n; i++) {
            if (nfc_cps[i] == 45) {
                _lex_accept_cps(nfc_cps, seg_s, i - 1, seen_words, seen_cplen)
                seg_s = i + 1
            }
        }
        _lex_accept_cps(nfc_cps, seg_s, nfc_n, seen_words, seen_cplen)
    }
}

function _qsort_keys(arr, n,    sp, lo_s, hi_s, lo, hi, mid, i, j, pivot, tmp) {
    if (n <= 1) return
    sp = 1
    lo_s[1] = 1
    hi_s[1] = n
    while (sp > 0) {
        lo = lo_s[sp]
        hi = hi_s[sp]
        sp--
        while (lo < hi) {
            mid = int((lo + hi) / 2)
            # Median of three
            if (("@" arr[mid]) < ("@" arr[lo])) { tmp = arr[mid]; arr[mid] = arr[lo]; arr[lo] = tmp }
            if (("@" arr[hi]) < ("@" arr[lo])) { tmp = arr[hi]; arr[hi] = arr[lo]; arr[lo] = tmp }
            if (("@" arr[hi]) < ("@" arr[mid])) { tmp = arr[hi]; arr[hi] = arr[mid]; arr[mid] = tmp }
            pivot = arr[mid]
            i = lo
            j = hi
            while (i <= j) {
                while (("@" arr[i]) < ("@" pivot)) i++
                while (("@" arr[j]) > ("@" pivot)) j--
                if (i <= j) {
                    tmp = arr[i]; arr[i] = arr[j]; arr[j] = tmp
                    i++; j--
                }
            }
            if ((j - lo) < (hi - i)) {
                if (i < hi) { sp++; lo_s[sp] = i; hi_s[sp] = hi }
                hi = j
            } else {
                if (lo < j) { sp++; lo_s[sp] = lo; hi_s[sp] = j }
                lo = i
            }
        }
    }
}

function _quantize_cost_milli(count, tot_obs, step,    p, cost, q, f, frac, qr) {
    p = count / tot_obs
    if (p >= 1.0) {
        cost = 0.0
    } else {
        cost = -log(p)
        if (cost < 0.0) cost = 0.0
    }
    q = cost / step
    f = int(q)
    frac = q - f
    if (frac < 0.5 - 1e-12) {
        qr = f
    } else if (frac > 0.5 + 1e-12) {
        qr = f + 1
    } else {
        qr = (f % 2 == 0) ? f : (f + 1)
    }
    return int(qr * step * 1000.0 + 0.5)
}

{
    sub(/\r$/, "")
    if ($0 == "") next
    total_handles++

    _extract_lex_words($0, seen_w, seen_cl)
    has_w = 0
    for (w in seen_w) {
        has_w = 1
        break
    }
    if (!has_w) next

    candidate_handles++
    if (h_mod > 0 && (_crc32_str($0) % h_mod) == 0) {
        holdout_seen++
        if (holdout_file != "" && holdout_saved < h_max) {
            printf "%s\n", $0 > holdout_file
            holdout_saved++
        }
        next
    }

    train_handles++
    for (w in seen_w) {
        df[w]++
        word_cl[w] = seen_cl[w]
        total_obs++
    }
}

END {
    if (holdout_file != "" && holdout_saved > 0) close(holdout_file)

    nall = 0
    nkeep = 0
    for (w in df) {
        all_keys[++nall] = w
        c = df[w]
        min_req = (word_cl[w] == 2) ? k_two : k_def
        if (c >= min_req) {
            keep_keys[++nkeep] = w
        }
    }

    if (counts_file != "") {
        _qsort_keys(all_keys, nall)
        for (i = 1; i <= nall; i++) {
            w = all_keys[i]
            printf "%s\t%d\n", w, df[w] > counts_file
        }
        close(counts_file)
    }

    _qsort_keys(keep_keys, nkeep)
    for (i = 1; i <= nkeep; i++) {
        w = keep_keys[i]
        printf "%s\t%d\n", w, _quantize_cost_milli(df[w], total_obs, c_step)
    }

    if (meta_file != "") {
        printf "total_handles=%d\n", total_handles > meta_file
        printf "candidate_handles=%d\n", candidate_handles > meta_file
        printf "train_handles=%d\n", train_handles > meta_file
        printf "holdout_seen=%d\n", holdout_seen > meta_file
        printf "holdout_saved=%d\n", holdout_saved > meta_file
        printf "total_observations=%d\n", total_obs > meta_file
        printf "unfiltered_vocab=%d\n", nall > meta_file
        printf "vocab_size=%d\n", nkeep > meta_file
        close(meta_file)
    }
}
