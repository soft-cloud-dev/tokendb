#ifndef TOKENDB_METAL_TYPES_H
#define TOKENDB_METAL_TYPES_H

#ifdef __METAL_VERSION__
#include <metal_stdlib>
using namespace metal;
typedef uint32_t u32;
typedef uint8_t u8;
#else
#include <stdint.h>
typedef uint32_t u32;
typedef uint8_t u8;
#endif

/* Handle descriptor (Section 6.4). */
typedef struct {
    u32 offset;
    u32 length;
    u32 output_offset;
    u32 output_capacity;
} handle_t;

/* Extracted word span (Section 6.4). */
typedef struct {
    u32 offset;
    u32 length;
} token_span_t;

/* Canonical zero-padded 24-byte key (Section 6.7). */
typedef struct {
    u8 bytes[24];
} gpu_key_t;

/* Segmented reduction output record (Kernel K05). */
typedef struct {
    gpu_key_t key;
    u32 count;
} gpu_reduced_entry_t;

/* Dispatch parameters uniform buffer. */
typedef struct {
    u32 num_handles;
    u32 min_word_len;
    u32 max_word_len;
    u32 num_tokens;
    u32 pass_byte;
    u32 num_groups;
    u32 _pad0;
    u32 _pad1;
} gpu_params_t;

/* Status and counters buffer. */
typedef struct {
    u32 error_code;
    u32 overflow_handle;
    u32 total_compacted;
    u32 unique_keys;
} gpu_status_t;

#define GPU_STATUS_OK             0u
#define GPU_STATUS_CAP_OVERFLOW   1u
#define GPU_STATUS_BOUNDS_ERROR   2u

#ifndef __METAL_VERSION__
_Static_assert(sizeof(handle_t) == 16, "handle_t must be 16 bytes");
_Static_assert(sizeof(token_span_t) == 8, "token_span_t must be 8 bytes");
_Static_assert(sizeof(gpu_key_t) == 24, "gpu_key_t must be 24 bytes");
_Static_assert(sizeof(gpu_reduced_entry_t) == 28, "gpu_reduced_entry_t must be 28 bytes");
_Static_assert(sizeof(gpu_params_t) == 32, "gpu_params_t must be 32 bytes");
_Static_assert(sizeof(gpu_status_t) == 16, "gpu_status_t must be 16 bytes");
#endif

#endif /* TOKENDB_METAL_TYPES_H */
