# Lexicon TSV loader for Viterbi segmentation.
# Populates wc[word] = cost_milli, lex_nonempty, and lex_actual_max.
# Requires awk/unicode/punycode.awk under LC_ALL=C.

function load_lexicon(path,    rc, line, tab, w, c, wl, tmp_cp, tmp_off) {
    lex_nonempty = 0
    lex_actual_max = 1
    if (path == "") return

    while ((rc = (getline line < path)) > 0) {
        sub(/\r$/, "", line)
        if (line == "" || line ~ /^#/) continue
        tab = index(line, "\t")
        if (tab == 0) continue
        w = substr(line, 1, tab - 1)
        c = substr(line, tab + 1) + 0
        wc[w] = c
        lex_nonempty = 1
        wl = (w ~ /^[a-z]+$/) ? length(w) : up_utf8_to_cps(w, tmp_cp, tmp_off)
        if (wl > lex_actual_max) lex_actual_max = wl
    }
    if (rc < 0) {
        printf "failed reading lexicon file: %s\n", path > "/dev/stderr"
        exit 2
    }
    close(path)
}
