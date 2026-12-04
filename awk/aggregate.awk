# Lifecycle driver and unique-handle token aggregator.
# Reads deduplicated domain handles (1 per line), emits `token|count` rows,
# and writes total handles processed to meta_file (if set).
# Requires unicode/tables.awk, unicode/punycode.awk, lexicon.awk, segment.awk.

BEGIN {
    if (split_penalty == "") split_penalty = 1.0
    if (oov_base_cost == "") oov_base_cost = 8.0
    if (oov_char_cost == "") oov_char_cost = 3.0
    if (max_word_len == "") max_word_len = 24
    if (min_word_len == "") min_word_len = 2
    if (exact_digit_max_len == "") exact_digit_max_len = 4

    split_pen = int(split_penalty * 1000 + 0.5)
    oov_base = int(oov_base_cost * 1000 + 0.5)
    oov_char = int(oov_char_cost * 1000 + 0.5)
    oov_const = oov_base + split_pen
    min_wlen = min_word_len + 0
    max_wlen = max_word_len + 0
    edmax = exact_digit_max_len + 0

    _up_init_bytes()
    load_lexicon(lex_file)
    if (lex_actual_max < max_wlen) max_wlen = lex_actual_max
    cache_cnt = 0
}

{
    sub(/\r$/, "")
    if ($0 == "") next
    extract_keys_for_handle($0)
    for (k in seen_key) counts[k]++
    handles_processed++
}

END {
    for (k in counts) printf "%s|%d\n", k, counts[k]
    if (meta_file != "") {
        printf "%d\n", handles_processed + 0 > meta_file
        close(meta_file)
    }
}
