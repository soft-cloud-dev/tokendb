# Strict streaming CZDS master-file reader with SOA completeness, ordering, and special-zone filtering.
# Compatible with One True AWK (macOS BSD awk), mawk, and gawk under LC_ALL=C.

BEGIN {
    FS = "\t"
    OFS = "|"

    for (i = 1; i < 256; i++) {
        c = sprintf("%c", i)
        ord[c] = i
        if (i < 128) {
            lowc = (i >= 65 && i <= 90) ? sprintf("%c", i + 32) : c
            if (lowc ~ /^[a-z0-9_-]$/) escaped_oct[i] = lowc
            else escaped_oct[i] = sprintf("\\%03d", i)
            raw_low_byte[i] = (i >= 65 && i <= 90) ? (i + 32) : i
        }
    }
    escaped_oct[0] = "\\000"
    raw_low_byte[0] = 0

    has_special = 0
    special_has_root = 0
    if (special_file != "") {
        while ((_sz_rc = (getline szline < special_file)) > 0) {
            sub(/\r$/, "", szline)
            gsub(/^[ \t\r\n\v\f]+|[ \t\r\n\v\f]+$/, "", szline)
            if (szline == "" || szline ~ /^#/) continue
            sub(/\|.*/, "", szline)
            sz = normalize_name(szline)
            special_set[sz] = 1
            if (sz == "") {
                special_has_root = 1
            } else {
                ztld = sz
                sub(/.*\./, "", ztld)
                special_tlds[ztld] = 1
            }
            has_special = 1
        }
        if (_sz_rc < 0) fail_code("special_zones_io")
        close(special_file)
    }

    apex_hint = ""
    if (expected_apex != "") {
        apex_hint = normalize_name(expected_apex)
    }

    FS = "\t"
    records = 0
    apex = ""
    apex_set = 0
    apex_suffix = ""
    apex_sfx_len = 0
    apex_dot = ""
    apex_dot_len = 0
    apex_is_special = 0
    apex_pfx_max = 0
    first_soa_serial = "NA"
    soa_count = 0
    saw_final_soa = 0
    last_record_is_soa = 0

    has_current_owner = 0
    current_owner = ""
    has_prev_owner = 0
    previous_owner = ""
    plain_order_possible = 1
    canonical_order_possible = 1
    has_last_owner_raw = 0
    last_owner_raw = ""
    last_owner = ""
    prev_canon_n = 0

    delegated_names = 0
    delegation_edges = 0
    excluded_owners = 0
    excluded_targets = 0
    target_cnt = 0
    cur_targets_special = 0
    last_rdata_special = 0
    rdata_cache_cnt = 0
    failed = 0

    has_deleg = (delegation_file != "")
    if (has_deleg) {
        printf "" > delegation_file
    }
}

function fail_code(code) {
    if (error_file != "") {
        printf "%s\n", code > error_file
        close(error_file)
    } else {
        printf "TOKENDB_REASON:%s\n", code > "/dev/stderr"
    }
    failed = 1
    exit 2
}

function classify_record_fields(raw_line,    trimmed, lead, tabs, has_space_ctrl) {
    trimmed = raw_line
    gsub(/^[ \t\v\f\r\n]+|[ \t\v\f\r\n]+$/, "", trimmed)
    if (trimmed == "") return "record_blank"
    lead = substr(trimmed, 1, 1)
    if (lead == ";" || lead == "#") return "record_fields_comment"
    if (lead == "$") return "record_fields_directive"
    tabs = gsub(/\t/, "\t", raw_line)
    has_space_ctrl = (raw_line ~ /[ \v\f]/)
    if (tabs == 0) {
        if (has_space_ctrl) return "record_fields_space_delimited"
        return "record_fields_missing_tabs"
    }
    if (has_space_ctrl) return "record_fields_mixed_delimiters"
    return "record_fields_partial_tabs"
}

function parse_master_name_hex(value, canon_out,    source, n, idx, c, oct, lbl_idx, lbl_len, wire_len, lsum, low_oct, hex_lbl) {
    source = value
    gsub(/^[ \t\v\f\r\n]+|[ \t\v\f\r\n]+$/, "", source)
    n = length(source)
    for (idx = 1; idx <= n; idx++) {
        c = substr(source, idx, 1)
        if (!(c in ord) || ord[c] > 127) {
            fail_code("dns_name_non_ascii")
        }
    }
    if (source == ".") {
        split("", canon_out)
        norm_str_out = ""
        return 0
    }

    lbl_idx = 1
    lbl_len = 0
    norm_lbl[1] = ""
    hex_lbl = ""
    idx = 1
    while (idx <= n) {
        c = substr(source, idx, 1)
        if (c == "\\") {
            idx++
            if (idx > n) fail_code("dns_escape_dangling")
            if (idx + 2 <= n && substr(source, idx, 3) ~ /^[0-9][0-9][0-9]$/) {
                oct = substr(source, idx, 3) + 0
                if (oct > 255) fail_code("dns_escape_decimal_range")
                idx += 3
            } else {
                oct = ord[substr(source, idx, 1)]
                idx++
            }
            norm_lbl[lbl_idx] = norm_lbl[lbl_idx] escaped_oct[oct]
            hex_lbl = hex_lbl sprintf("%02x", raw_low_byte[oct])
            lbl_len++
            continue
        }
        if (c == ".") {
            if (idx == n) {
                idx++
                break
            }
            if (lbl_len == 0) fail_code("dns_label_empty")
            lbl_sizes[lbl_idx] = lbl_len
            raw_hex_lbls[lbl_idx] = hex_lbl
            lbl_idx++
            lbl_len = 0
            norm_lbl[lbl_idx] = ""
            hex_lbl = ""
            idx++
            continue
        }
        oct = ord[c]
        norm_lbl[lbl_idx] = norm_lbl[lbl_idx] escaped_oct[oct]
        hex_lbl = hex_lbl sprintf("%02x", raw_low_byte[oct])
        lbl_len++
        idx++
    }
    if (lbl_len == 0) fail_code("dns_label_empty")
    lbl_sizes[lbl_idx] = lbl_len
    raw_hex_lbls[lbl_idx] = hex_lbl

    wire_len = 1
    norm_str_out = ""
    for (lsum = 1; lsum <= lbl_idx; lsum++) {
        if (lbl_sizes[lsum] > 63) fail_code("dns_label_too_long")
        wire_len += 1 + lbl_sizes[lsum]
        norm_str_out = (lsum == 1) ? norm_lbl[lsum] : (norm_str_out "." norm_lbl[lsum])
    }
    if (wire_len > 255) fail_code("dns_name_too_long")

    split("", canon_out)
    for (lsum = 1; lsum <= lbl_idx; lsum++) {
        canon_out[lsum] = raw_hex_lbls[lbl_idx - lsum + 1]
    }
    return lbl_idx
}

function normalize_name(value,    source, low, n, i, nl, parts, dummy_c) {
    source = value
    gsub(/^[ \t\v\f\r\n]+|[ \t\v\f\r\n]+$/, "", source)
    if (source ~ /^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*\.?$/) {
        sub(/\.$/, "", source)
        n = length(source)
        if (n <= 253) {
            if (n <= 63) return tolower(source)
            nl = split(source, parts, ".")
            for (i = 1; i <= nl; i++) {
                if (length(parts[i]) > 63) fail_code("dns_label_too_long")
            }
            return tolower(source)
        }
    }
    parse_master_name_hex(value, dummy_c)
    return norm_str_out
}

function canon_hex_key(value, out_lbls,    source, nl, i, low, parts, j, lstr, hstr, llen) {
    source = value
    gsub(/^[ \t\v\f\r\n]+|[ \t\v\f\r\n]+$/, "", source)
    if (source ~ /^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*\.?$/) {
        sub(/\.$/, "", source)
        if (length(source) <= 253) {
            low = tolower(source)
            nl = split(low, parts, ".")
            for (i = 1; i <= nl; i++) {
                lstr = parts[nl - i + 1]
                llen = length(lstr)
                if (llen > 63) fail_code("dns_label_too_long")
                out_lbls[i] = lstr
            }
            return nl
        }
    }
    return parse_master_name_hex(value, out_lbls)
}

function to_hex_str(s,    n, i, h) {
    n = length(s)
    h = ""
    for (i = 1; i <= n; i++) {
        h = h sprintf("%02x", ord[substr(s, i, 1)])
    }
    return h
}

function canon_lt(cur_n, cur_arr, prev_n, prev_arr, cur_is_hex, prev_is_hex,    m, i, a, b) {
    m = (cur_n < prev_n) ? cur_n : prev_n
    for (i = 1; i <= m; i++) {
        a = cur_arr[i]
        b = prev_arr[i]
        if (!cur_is_hex && prev_is_hex) a = to_hex_str(a)
        else if (cur_is_hex && !prev_is_hex) b = to_hex_str(b)
        if (("@" a) < ("@" b)) return 1
        if (("@" a) > ("@" b)) return 0
    }
    return (cur_n < prev_n) ? 1 : 0
}

function in_special_zone(name,    tld, pos, rest) {
    if (!has_special) return 0
    if (special_has_root) return 1
    tld = name
    sub(/.*\./, "", tld)
    if (!(tld in special_tlds)) return 0
    if (name in special_set) return 1
    rest = name
    while ((pos = index(rest, ".")) > 0) {
        rest = substr(rest, pos + 1)
        if (rest in special_set) return 1
    }
    return 0
}

function parse_single_name_rdata(rdata,    parts, np, source, len, idx, c, escaped, target, t) {
    if (rdata in rdata_cache) {
        last_rdata_special = rdata_special[rdata]
        return rdata_cache[rdata]
    }
    if (length(rdata) <= 64 && rdata ~ /^[a-z0-9_-]+(\.[a-z0-9_-]+)*\.$/) {
        target = substr(rdata, 1, length(rdata) - 1)
        if (rdata_cache_cnt >= 65536) {
            split("", rdata_cache)
            split("", rdata_special)
            rdata_cache_cnt = 0
        }
        rdata_cache[rdata] = target
        last_rdata_special = in_special_zone(target)
        rdata_special[rdata] = last_rdata_special
        rdata_cache_cnt++
        return target
    }
    if (index(rdata, "\\") == 0) {
        np = split(rdata, parts, /[ \t\v\f\r\n]+/)
        # Trim leading/trailing empty elements produced by split on leading/trailing space
        source = ""
        for (idx = 1; idx <= np; idx++) {
            if (parts[idx] != "") {
                if (source != "") fail_code("ns_rdata_extra")
                source = parts[idx]
            }
        }
        if (source == "") fail_code("ns_target_empty")
    } else {
        source = rdata
        gsub(/^[ \t\v\f\r\n]+|[ \t\v\f\r\n]+$/, "", source)
        if (source == "") fail_code("ns_target_empty")
        len = length(source)
        escaped = 0
        idx = 1
        while (idx <= len) {
            c = substr(source, idx, 1)
            if (escaped) {
                if (idx + 2 <= len && substr(source, idx, 3) ~ /^[0-9][0-9][0-9]$/) {
                    idx += 3
                } else {
                    idx++
                }
                escaped = 0
                continue
            }
            if (c == "\\") {
                escaped = 1
                idx++
                continue
            }
            if (c ~ /[ \t\v\f\r\n]/) {
                t = substr(source, idx)
                gsub(/[ \t\v\f\r\n]+/, "", t)
                if (t != "") fail_code("ns_rdata_extra")
                source = substr(source, 1, idx - 1)
                break
            }
            idx++
        }
        if (escaped) fail_code("ns_target_escape_dangling")
    }

    target = normalize_name(source)
    if (target == "") fail_code("ns_target_root")
    if (rdata_cache_cnt >= 65536) {
        split("", rdata_cache)
        split("", rdata_special)
        rdata_cache_cnt = 0
    }
    rdata_cache[rdata] = target
    last_rdata_special = in_special_zone(target)
    rdata_special[rdata] = last_rdata_special
    rdata_cache_cnt++
    return target
}

function flush_owner(    t, excl, retained, handle) {
    if (!has_current_owner || target_cnt == 0) {
        has_current_owner = 0
        current_owner = ""
        split("", current_targets)
        target_cnt = 0
        cur_targets_special = 0
        return
    }
    handle = substr(current_owner, 1, length(current_owner) - apex_sfx_len)
    if (has_deleg && handle != "") {
        printf "%s\n", handle > delegation_file
    }
    if (has_special && (apex_is_special || cur_targets_special > 0)) {
        if (apex_is_special && in_special_zone(current_owner)) {
            excluded_owners++
            has_current_owner = 0
            current_owner = ""
            split("", current_targets)
            target_cnt = 0
            cur_targets_special = 0
            return
        }
        excl = 0
        if (cur_targets_special > 0) {
            for (t in current_targets) {
                if (in_special_zone(t)) excl++
            }
        }
        if (excl == target_cnt) {
            excluded_targets += excl
            has_current_owner = 0
            current_owner = ""
            split("", current_targets)
            target_cnt = 0
            cur_targets_special = 0
            return
        }
        excluded_targets += excl
        retained = target_cnt - excl
    } else {
        retained = target_cnt
    }

    delegated_names++
    delegation_edges += retained
    if (!discard_handles && handle != "") {
        printf "%s\n", handle
    }
    has_current_owner = 0
    current_owner = ""
    split("", current_targets)
    target_cnt = 0
    cur_targets_special = 0
}

function extract_soa_serial(rdata,    sf, n, i, toks, tc) {
    n = split(rdata, sf, /[ \t\v\f\r\n]+/)
    tc = 0
    for (i = 1; i <= n; i++) {
        if (sf[i] != "") {
            tc++
            toks[tc] = sf[i]
            if (tc >= 3) break
        }
    }
    if (tc < 3) return "NA"
    if (toks[3] !~ /^[+-]?[0-9]+$/) return "NA"
    if (substr(toks[3], 1, 1) == "+") toks[3] = substr(toks[3], 2)
    return toks[3]
}

{
    if (NF < 5) {
        raw_line = $0
        if (length(raw_line) > 0 && substr(raw_line, length(raw_line), 1) == "\r") {
            raw_line = substr(raw_line, 1, length(raw_line) - 1)
        }
        if (raw_line == "") fail_code("record_blank")
        fail_code(classify_record_fields(raw_line))
    }

    owner_raw = $1
    rrclass = $3
    rrtype = $4
    if (NF == 5) {
        rdata = $5
    } else {
        rdata = $5
        for (fi = 6; fi <= NF; fi++) rdata = rdata "\t" $fi
    }
    if (length(rdata) > 0 && substr(rdata, length(rdata), 1) == "\r") {
        rdata = substr(rdata, 1, length(rdata) - 1)
    }

    if (has_last_owner_raw && owner_raw == last_owner_raw) {
        owner = last_owner
    } else if (apex_dot_len > 0 && length(owner_raw) > apex_dot_len && length(owner_raw) <= apex_pfx_max && substr(owner_raw, length(owner_raw) - apex_dot_len + 1) == apex_dot) {
        _opfx = substr(owner_raw, 1, length(owner_raw) - apex_dot_len)
        if (_opfx ~ /^[a-z0-9_-]+$/) {
            owner = _opfx "." apex
        } else {
            owner = normalize_name(owner_raw)
        }
        has_last_owner_raw = 1
        last_owner_raw = owner_raw
        last_owner = owner
    } else {
        owner = normalize_name(owner_raw)
        has_last_owner_raw = 1
        last_owner_raw = owner_raw
        last_owner = owner
    }

    rrclass_low = (rrclass == "in") ? "in" : ((rrclass == "IN") ? "in" : tolower(rrclass))
    rrtype_low = (rrtype == "ns") ? "ns" : ((rrtype == "NS") ? "ns" : tolower(rrtype))
    records++

    if (records == 1) {
        if (rrclass_low == "in" && rrtype_low == "soa") {
            apex = owner
            apex_set = 1
        } else if (expected_apex != "") {
            apex = apex_hint
            apex_set = 1
        } else {
            fail_code("apex_hint_missing")
        }
        apex_suffix = "." apex
        apex_sfx_len = length(apex_suffix)
        if (index(apex, "\\") == 0) {
            apex_dot = apex_suffix "."
            apex_dot_len = apex_sfx_len + 1
            _rmax = 253 - apex_sfx_len
            if (_rmax > 63) _rmax = 63
            apex_pfx_max = _rmax + apex_dot_len
        }
        if (has_special) {
            if (special_has_root) {
                apex_is_special = 1
            } else {
                _atld = apex
                sub(/.*\./, "", _atld)
                apex_is_special = (_atld in special_tlds) ? 1 : 0
            }
        }
    }

    if (saw_final_soa) fail_code("after_final_soa")

    if (rrtype_low == "soa") {
        if (owner != apex || rrclass_low != "in") fail_code("soa_owner_class")
        serial = extract_soa_serial(rdata)
        if (serial == "NA") fail_code("soa_serial_invalid")
        if (soa_count > 0 && serial != first_soa_serial) fail_code("soa_serial_mismatch")
        soa_count++
        if (soa_count > 2) fail_code("soa_excess")
        first_soa_serial = serial
        last_record_is_soa = 1
        if (soa_count == 2) {
            flush_owner()
            saw_final_soa = 1
        }
        next
    }

    last_record_is_soa = 0

    if (owner == apex) next
    if (rrclass_low != "in" || rrtype_low != "ns") next

    if (!has_current_owner || current_owner != owner) {
        olen = length(owner)
        if (olen <= apex_sfx_len || substr(owner, olen - apex_sfx_len + 1) != apex_suffix) {
            fail_code("ns_owner_outside_apex")
        }

        cur_is_hex = 0
        if (canonical_order_possible) {
            if (index(owner_raw, "\\") != 0 || owner_raw !~ /^[ \t]*[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*\.?[ \t]*$/) {
                cur_is_hex = 1
            }
            cur_canon_n = canon_hex_key(owner_raw, cur_canon_lbl)
        }

        if (has_prev_owner) {
            if (("@" owner) < ("@" previous_owner)) plain_order_possible = 0
            if (canonical_order_possible && canon_lt(cur_canon_n, cur_canon_lbl, prev_canon_n, prev_canon_lbl, cur_is_hex, prev_is_hex)) {
                canonical_order_possible = 0
            }
            if (!plain_order_possible && !canonical_order_possible) {
                fail_code("ns_owner_order")
            }
        }

        flush_owner()
        has_current_owner = 1
        current_owner = owner
        has_prev_owner = 1
        previous_owner = owner
        if (canonical_order_possible) {
            prev_is_hex = cur_is_hex
            prev_canon_n = cur_canon_n
            for (ci = 1; ci <= cur_canon_n; ci++) prev_canon_lbl[ci] = cur_canon_lbl[ci]
        }
    }

    target = parse_single_name_rdata(rdata)
    if (!(target in current_targets)) {
        current_targets[target] = 1
        target_cnt++
        if (last_rdata_special) cur_targets_special++
    }
}

END {
    if (failed) exit 2
    flush_owner()
    if (!apex_set) fail_code("zone_empty")
    if (soa_count == 0) fail_code("soa_missing")
    if (!last_record_is_soa) fail_code("soa_final_missing")

    if (has_deleg) {
        close(delegation_file)
    }
    if (summary_file != "") {
        printf "%s|%s|%d|%d|%d|%d|%d\n", \
            apex, first_soa_serial, records, delegated_names, delegation_edges, \
            excluded_owners, excluded_targets > summary_file
        close(summary_file)
    }
}
