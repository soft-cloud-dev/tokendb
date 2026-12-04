# Pure POSIX awk UTF-8 codec, RFC 3492 Punycode, IDNA2003 ToUnicode/Nameprep,
# Unicode 15.1.0 Latin classification, lowercasing, and NFC normalization.
# Requires lib/unicode_tables.awk and LC_ALL=C.

function _up_init_bytes(    i, c) {
    if (_up_bytes_ready) return
    for (i = 1; i < 256; i++) {
        c = sprintf("%c", i)
        _up_ord[c] = i
        _up_chr[i] = c
    }
    _up_b36["0"] = 26; _up_b36["1"] = 27; _up_b36["2"] = 28; _up_b36["3"] = 29; _up_b36["4"] = 30
    _up_b36["5"] = 31; _up_b36["6"] = 32; _up_b36["7"] = 33; _up_b36["8"] = 34; _up_b36["9"] = 35
    for (i = 0; i < 26; i++) {
        _up_b36[sprintf("%c", 97 + i)] = i
        _up_b36[sprintf("%c", 65 + i)] = i
        _up_enc36[i] = sprintf("%c", 97 + i)
    }
    for (i = 26; i < 36; i++) {
        _up_enc36[i] = sprintf("%c", 48 + i - 26)
    }
    _up_bytes_ready = 1
}

function up_in_ranges(cp, lo_arr, hi_arr, n,    lo, hi, mid) {
    lo = 1
    hi = n
    while (lo <= hi) {
        mid = int((lo + hi) / 2)
        if (cp < lo_arr[mid]) hi = mid - 1
        else if (cp > hi_arr[mid]) lo = mid + 1
        else return 1
    }
    return 0
}

function up_cp_to_utf8(cp,    b1, b2, b3, b4, rem) {
    _up_init_bytes()
    if (cp <= 0 || cp > 1114111) return ""
    if (cp < 128) return _up_chr[cp]
    if (cp < 2048) {
        b1 = 192 + int(cp / 64)
        b2 = 128 + (cp % 64)
        return _up_chr[b1] _up_chr[b2]
    }
    if (cp < 65536) {
        b1 = 224 + int(cp / 4096)
        rem = cp % 4096
        b2 = 128 + int(rem / 64)
        b3 = 128 + (rem % 64)
        return _up_chr[b1] _up_chr[b2] _up_chr[b3]
    }
    b1 = 240 + int(cp / 262144)
    rem = cp % 262144
    b2 = 128 + int(rem / 4096)
    rem = rem % 4096
    b3 = 128 + int(rem / 64)
    b4 = 128 + (rem % 64)
    return _up_chr[b1] _up_chr[b2] _up_chr[b3] _up_chr[b4]
}

function up_utf8_to_cps(s, cps, boff,    blen, i, k, b1, b2, b3, b4, cp) {
    _up_init_bytes()
    blen = length(s)
    boff[0] = 0
    k = 0
    i = 1
    while (i <= blen) {
        b1 = _up_ord[substr(s, i, 1)]
        if (b1 < 128) {
            k++
            cps[k] = b1
            boff[k] = i
            i++
            continue
        }
        if (b1 >= 194 && b1 <= 223 && i + 1 <= blen) {
            b2 = _up_ord[substr(s, i + 1, 1)]
            if (b2 >= 128 && b2 <= 191) {
                cp = (b1 - 192) * 64 + (b2 - 128)
                k++
                cps[k] = cp
                boff[k] = i + 1
                i += 2
                continue
            }
        } else if (b1 >= 224 && b1 <= 239 && i + 2 <= blen) {
            b2 = _up_ord[substr(s, i + 1, 1)]
            b3 = _up_ord[substr(s, i + 2, 1)]
            if (b2 >= 128 && b2 <= 191 && b3 >= 128 && b3 <= 191) {
                if (!(b1 == 224 && b2 < 160) && !(b1 == 237 && b2 >= 160)) {
                    cp = ((b1 - 224) * 64 + (b2 - 128)) * 64 + (b3 - 128)
                    k++
                    cps[k] = cp
                    boff[k] = i + 2
                    i += 3
                    continue
                }
            }
        } else if (b1 >= 240 && b1 <= 244 && i + 3 <= blen) {
            b2 = _up_ord[substr(s, i + 1, 1)]
            b3 = _up_ord[substr(s, i + 2, 1)]
            b4 = _up_ord[substr(s, i + 3, 1)]
            if (b2 >= 128 && b2 <= 191 && b3 >= 128 && b3 <= 191 && b4 >= 128 && b4 <= 191) {
                if (!(b1 == 240 && b2 < 144) && !(b1 == 244 && b2 > 143)) {
                    cp = (((b1 - 240) * 64 + (b2 - 128)) * 64 + (b3 - 128)) * 64 + (b4 - 128)
                    k++
                    cps[k] = cp
                    boff[k] = i + 3
                    i += 4
                    continue
                }
            }
        }
        # Invalid UTF-8 byte
        k++
        cps[k] = -1
        boff[k] = i
        i++
    }
    return k
}

function up_cps_to_utf8(cps, n,    i, out) {
    out = ""
    for (i = 1; i <= n; i++) out = out up_cp_to_utf8(cps[i])
    return out
}

function up_is_latin_cp(cp) {
    if ((cp >= 97 && cp <= 122) || (cp >= 65 && cp <= 90)) return 1
    if (cp < 128) return 0
    _init_unicode_tables()
    return up_in_ranges(cp, _ut_lat_lo, _ut_lat_hi, _ut_lat_n)
}

function up_is_word_cp(cp) {
    if ((cp >= 97 && cp <= 122) || (cp >= 65 && cp <= 90) || (cp >= 48 && cp <= 57)) return 1
    if (cp < 128) return 0
    _init_unicode_tables()
    return up_in_ranges(cp, _ut_w_lo, _ut_w_hi, _ut_w_n)
}

function up_is_digit_cp(cp) {
    if (cp >= 48 && cp <= 57) return 1
    if (cp < 128) return 0
    _init_unicode_tables()
    return up_in_ranges(cp, _ut_d_lo, _ut_d_hi, _ut_d_n)
}

function up_nfc_cps(cps, n, out_cps,    i, top, key, comb) {
    _init_unicode_tables()
    top = 0
    for (i = 1; i <= n; i++) {
        if (top > 0) {
            key = out_cps[top] "," cps[i]
            if (key in _ut_nfc) {
                out_cps[top] = _ut_nfc[key] + 0
                continue
            }
        }
        top++
        out_cps[top] = cps[i]
    }
    return top
}

function up_lower_latin_cps(cps, n, out_cps,    i, c, out_n, np, p, j) {
    _init_unicode_tables()
    out_n = 0
    for (i = 1; i <= n; i++) {
        c = cps[i]
        if (c >= 65 && c <= 90) {
            out_n++
            out_cps[out_n] = c + 32
        } else if (c >= 128 && (c in _ut_low)) {
            np = split(_ut_low[c], p, ",")
            for (j = 1; j <= np; j++) {
                out_n++
                out_cps[out_n] = p[j] + 0
            }
        } else {
            out_n++
            out_cps[out_n] = c
        }
    }
    return out_n
}

function _up_puny_adapt(delta, numpoints, firsttime,    k) {
    delta = firsttime ? int(delta / 700) : int(delta / 2)
    delta += int(delta / numpoints)
    k = 0
    while (delta > 455) {
        delta = int(delta / 35)
        k += 36
    }
    return k + int((36 * delta) / (delta + 38))
}

function _up_puny_encode(cps, n,    out, h, b, j, c, m, n_cp, delta, bias, q, k, t, idx) {
    _up_init_bytes()
    out = ""
    h = 0
    for (j = 1; j <= n; j++) {
        c = cps[j]
        if (c < 128) {
            out = out _up_chr[c]
            h++
        }
    }
    b = h
    if (b > 0) out = out "-"
    n_cp = 128
    delta = 0
    bias = 72

    while (h < n) {
        m = 2147483647
        for (j = 1; j <= n; j++) {
            c = cps[j]
            if (c >= n_cp && c < m) m = c
        }
        if ((m - n_cp) > int((2147483647 - delta) / (h + 1))) return ""
        delta += (m - n_cp) * (h + 1)
        n_cp = m
        for (j = 1; j <= n; j++) {
            c = cps[j]
            if (c < n_cp) {
                delta++
                if (delta > 2147483647) return ""
            } else if (c == n_cp) {
                q = delta
                k = 36
                while (1) {
                    t = (k <= bias) ? 1 : ((k >= bias + 26) ? 26 : (k - bias))
                    if (q < t) break
                    idx = t + ((q - t) % (36 - t))
                    out = out _up_enc36[idx]
                    q = int((q - t) / (36 - t))
                    k += 36
                }
                out = out _up_enc36[q]
                bias = _up_puny_adapt(delta, h + 1, h == b)
                delta = 0
                h++
            }
        }
        delta++
        n_cp++
    }
    return out
}

function up_decode_idna_label(label,    llen, body, blen, delim, j, pos, out_n, ch, oc, n, i, bias, oldi, w, k, d, t, sh, out_cps, np_cps, nfc_cps, nfc_n, has_nonascii, has_d1, has_d2, reenc) {
    _up_init_bytes()
    llen = length(label)
    if (llen <= 4 || llen > 63 || tolower(substr(label, 1, 4)) != "xn--") return label

    body = substr(label, 5)
    blen = length(body)
    if (blen == 0) return label

    delim = 0
    for (j = blen; j >= 1; j--) {
        if (substr(body, j, 1) == "-") {
            delim = j
            break
        }
    }

    out_n = 0
    if (delim > 0) {
        if (delim == blen) return label
        for (j = 1; j < delim; j++) {
            ch = substr(body, j, 1)
            oc = _up_ord[ch]
            if (oc >= 128 || oc == 0) return label
            out_n++
            out_cps[out_n] = oc
        }
        pos = delim + 1
    } else {
        pos = 1
    }

    n = 128
    i = 0
    bias = 72
    while (pos <= blen) {
        oldi = i
        w = 1
        k = 36
        while (1) {
            if (pos > blen) return label
            ch = substr(body, pos, 1)
            pos++
            if (!(ch in _up_b36)) return label
            d = _up_b36[ch]
            if (d > int((2147483647 - i) / w)) return label
            i += d * w
            t = (k <= bias) ? 1 : ((k >= bias + 26) ? 26 : (k - bias))
            if (d < t) break
            if (w > int(2147483647 / (36 - t))) return label
            w *= (36 - t)
            k += 36
        }
        out_n++
        bias = _up_puny_adapt(i - oldi, out_n, oldi == 0)
        if (int(i / out_n) > 1114111 - n) return label
        n += int(i / out_n)
        i = i % out_n
        if (n < 128 || (n >= 55296 && n <= 57343) || n > 1114111) return label
        for (sh = out_n; sh > i + 1; sh--) {
            out_cps[sh] = out_cps[sh - 1]
        }
        out_cps[i + 1] = n
        i++
    }

    # Verify non-ASCII presence, reject control chars (<32), check Nameprep/BiDi/NFC & round-trip.
    _init_unicode_tables()
    has_nonascii = 0
    has_d1 = 0
    has_d2 = 0
    for (j = 1; j <= out_n; j++) {
        oc = out_cps[j]
        if (oc < 32) return label
        if (oc >= 128) {
            has_nonascii = 1
            if (!up_in_ranges(oc, _ut_np_lo, _ut_np_hi, _ut_np_n)) return label
            if (up_in_ranges(oc, _ut_d1_lo, _ut_d1_hi, _ut_d1_n)) has_d1 = 1
            else if (up_in_ranges(oc, _ut_d2_lo, _ut_d2_hi, _ut_d2_n)) has_d2 = 1
            np_cps[j] = oc
        } else {
            if ((oc >= 65 && oc <= 90) || (oc >= 97 && oc <= 122)) has_d2 = 1
            np_cps[j] = (oc >= 65 && oc <= 90) ? (oc + 32) : oc
        }
    }
    if (!has_nonascii) return label
    if (has_d1) {
        if (has_d2) return label
        if (!up_in_ranges(np_cps[1], _ut_d1_lo, _ut_d1_hi, _ut_d1_n)) return label
        if (!up_in_ranges(np_cps[out_n], _ut_d1_lo, _ut_d1_hi, _ut_d1_n)) return label
    }

    nfc_n = up_nfc_cps(np_cps, out_n, nfc_cps)
    if (nfc_n != out_n) return label

    reenc = _up_puny_encode(np_cps, out_n)
    if (reenc == "" || length(reenc) + 4 > 63 || reenc != tolower(body)) return label

    return up_cps_to_utf8(out_cps, out_n)
}
