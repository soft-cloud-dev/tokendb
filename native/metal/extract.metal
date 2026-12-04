#include "metal_types.h"

static inline bool is_ascii_letter(uchar c) {
    return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z');
}

static inline uchar ascii_lower(uchar c) {
    return (c >= 'A' && c <= 'Z') ? (uchar)(c | 0x20u) : c;
}

kernel void k01_extract_ascii(
    device const uchar *input_bytes   [[buffer(0)]],
    device const handle_t *handles    [[buffer(1)]],
    device token_span_t *token_spans  [[buffer(2)]],
    device uint *token_counts         [[buffer(3)]],
    device gpu_status_t *status       [[buffer(4)]],
    constant gpu_params_t &params     [[buffer(5)]],
    uint tid                          [[thread_position_in_grid]])
{
    if (tid >= params.num_handles) return;

    handle_t hd = handles[tid];
    uint count = 0;
    uint h_start = hd.offset;
    uint h_end = hd.offset + hd.length;
    uint pos = h_start;

    while (pos < h_end) {
        uint lbl_start = pos;
        while (pos < h_end && input_bytes[pos] != '.') {
            pos++;
        }
        uint lbl_end = pos;
        if (pos < h_end && input_bytes[pos] == '.') {
            pos++;
        }

        if (lbl_end <= lbl_start) continue;

        bool has_hyphen = false;
        for (uint p = lbl_start; p < lbl_end; p++) {
            if (input_bytes[p] == '-') {
                has_hyphen = true;
                break;
            }
        }
        if (!has_hyphen) continue;

        uint frag_s = lbl_start;
        for (uint p = lbl_start; p <= lbl_end; p++) {
            if (p == lbl_end || input_bytes[p] == '-') {
                uint flen = p - frag_s;
                if (flen >= params.min_word_len && flen <= params.max_word_len) {
                    bool all_alpha = true;
                    for (uint k = frag_s; k < p; k++) {
                        if (!is_ascii_letter(input_bytes[k])) {
                            all_alpha = false;
                            break;
                        }
                    }
                    if (all_alpha) {
                        bool dup = false;
                        for (uint e = 0; e < count; e++) {
                            token_span_t prev = token_spans[hd.output_offset + e];
                            if (prev.length == flen) {
                                bool eq = true;
                                for (uint k = 0; k < flen; k++) {
                                    if (ascii_lower(input_bytes[prev.offset + k]) !=
                                        ascii_lower(input_bytes[frag_s + k])) {
                                        eq = false;
                                        break;
                                    }
                                }
                                if (eq) {
                                    dup = true;
                                    break;
                                }
                            }
                        }
                        if (!dup) {
                            if (count >= hd.output_capacity) {
                                atomic_store_explicit((device atomic_uint *)&status->error_code,
                                                      GPU_STATUS_CAP_OVERFLOW,
                                                      memory_order_relaxed);
                                atomic_store_explicit((device atomic_uint *)&status->overflow_handle,
                                                      tid,
                                                      memory_order_relaxed);
                                token_counts[tid] = count;
                                return;
                            }
                            token_span_t sp;
                            sp.offset = frag_s;
                            sp.length = flen;
                            token_spans[hd.output_offset + count] = sp;
                            count++;
                        }
                    }
                }
                frag_s = p + 1;
            }
        }
    }

    token_counts[tid] = count;
}
