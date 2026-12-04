#include "lexicon.h"

#include <errno.h>
#include <fcntl.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define READER_IO_BUF_SIZE (4u * 1024u * 1024u)

struct lex_reader {
    int fd;
    bool close_fd;
    bool eof;
    bool err;
    uint8_t *buf;
    size_t pos;
    size_t end;
    size_t cap;
    uint64_t next_seq;
};

bool lex_batch_init(lex_batch_t *batch, uint32_t cap_handles, size_t cap_bytes) {
    memset(batch, 0, sizeof(*batch));
    if (cap_handles < 64) cap_handles = 64;
    if (cap_bytes < 4096) cap_bytes = 4096;
    batch->data = (char *)malloc(cap_bytes);
    batch->offsets = (uint64_t *)malloc(cap_handles * sizeof(uint64_t));
    batch->lengths = (uint32_t *)malloc(cap_handles * sizeof(uint32_t));
    if (!batch->data || !batch->offsets || !batch->lengths) {
        lex_batch_free(batch);
        return false;
    }
    batch->data_cap = cap_bytes;
    batch->cap_handles = cap_handles;
    return true;
}

void lex_batch_free(lex_batch_t *batch) {
    free(batch->data);
    free(batch->offsets);
    free(batch->lengths);
    memset(batch, 0, sizeof(*batch));
}

static bool batch_append_handle(lex_batch_t *batch, const char *line, size_t len) {
    if (len > UINT32_MAX) return false;
    if (batch->num_handles == batch->cap_handles) {
        uint32_t new_ch = batch->cap_handles * 2;
        if (new_ch < batch->cap_handles) return false;
        uint64_t *no = (uint64_t *)realloc(batch->offsets, new_ch * sizeof(uint64_t));
        uint32_t *nl = (uint32_t *)realloc(batch->lengths, new_ch * sizeof(uint32_t));
        if (!no || !nl) {
            if (no) batch->offsets = no;
            if (nl) batch->lengths = nl;
            return false;
        }
        batch->offsets = no;
        batch->lengths = nl;
        batch->cap_handles = new_ch;
    }
    if (batch->data_used > SIZE_MAX - len - 1) return false;
    size_t need = batch->data_used + len + 1;
    if (need > batch->data_cap) {
        size_t new_dc = batch->data_cap;
        while (new_dc < need) {
            if (new_dc > SIZE_MAX / 2) {
                new_dc = need;
                break;
            }
            new_dc *= 2;
        }
        char *nd = (char *)realloc(batch->data, new_dc);
        if (!nd) return false;
        batch->data = nd;
        batch->data_cap = new_dc;
    }

    uint32_t idx = batch->num_handles++;
    batch->offsets[idx] = (uint64_t)batch->data_used;
    batch->lengths[idx] = (uint32_t)len;
    if (len > 0) {
        memcpy(batch->data + batch->data_used, line, len);
    }
    batch->data[batch->data_used + len] = '\0';
    batch->data_used += len + 1;
    return true;
}

lex_reader_t *lex_reader_open(const char *path) {
    lex_reader_t *r = (lex_reader_t *)calloc(1, sizeof(lex_reader_t));
    if (!r) return NULL;
    r->cap = READER_IO_BUF_SIZE;
    r->buf = (uint8_t *)malloc(r->cap);
    if (!r->buf) {
        free(r);
        return NULL;
    }
    if (!path || strcmp(path, "-") == 0) {
        r->fd = STDIN_FILENO;
        r->close_fd = false;
    } else {
        r->fd = open(path, O_RDONLY);
        if (r->fd < 0) {
            free(r->buf);
            free(r);
            return NULL;
        }
        r->close_fd = true;
    }
    return r;
}

void lex_reader_close(lex_reader_t *r) {
    if (!r) return;
    if (r->close_fd && r->fd >= 0) {
        close(r->fd);
    }
    free(r->buf);
    free(r);
}

static bool reader_fill(lex_reader_t *r) {
    if (r->eof || r->err) return false;
    size_t rem = r->end - r->pos;
    if (rem > 0 && r->pos > 0) {
        memmove(r->buf, r->buf + r->pos, rem);
    }
    r->pos = 0;
    r->end = rem;

    while (r->end < r->cap) {
        ssize_t n = read(r->fd, r->buf + r->end, r->cap - r->end);
        if (n < 0) {
            if (errno == EINTR) continue;
            r->err = true;
            return false;
        }
        if (n == 0) {
            r->eof = true;
            break;
        }
        r->end += (size_t)n;
        break;
    }
    return r->end > r->pos;
}

int lex_reader_next_batch(lex_reader_t *r, lex_batch_t *batch, uint32_t max_handles, size_t max_bytes) {
    batch->num_handles = 0;
    batch->data_used = 0;
    batch->seq_start = r->next_seq;

    if (r->err) return -1;

    char *long_buf = NULL;
    size_t long_len = 0;
    size_t long_cap = 0;

    while (batch->num_handles < max_handles) {
        if (batch->num_handles > 0 && batch->data_used >= max_bytes && long_len == 0) {
            break;
        }
        if (r->pos >= r->end) {
            if (!reader_fill(r)) {
                if (r->err) {
                    free(long_buf);
                    return -1;
                }
                /* EOF: flush any partial trailing line without newline */
                if (long_len > 0) {
                    if (long_buf[long_len - 1] == '\r') long_len--;
                    if (long_len > 0) {
                        if (!batch_append_handle(batch, long_buf, long_len)) {
                            free(long_buf);
                            return -1;
                        }
                        r->next_seq++;
                    }
                    long_len = 0;
                }
                break;
            }
        }

        const uint8_t *cur = r->buf + r->pos;
        size_t avail = r->end - r->pos;
        const uint8_t *nl = (const uint8_t *)memchr(cur, '\n', avail);
        if (nl) {
            size_t seg_len = (size_t)(nl - cur);
            r->pos += seg_len + 1;

            if (long_len == 0) {
                if (seg_len > 0 && cur[seg_len - 1] == '\r') seg_len--;
                if (seg_len > 0) {
                    if (!batch_append_handle(batch, (const char *)cur, seg_len)) {
                        free(long_buf);
                        return -1;
                    }
                    r->next_seq++;
                }
            } else {
                if (long_len + seg_len > long_cap) {
                    size_t ncap = long_len + seg_len;
                    char *nb = (char *)realloc(long_buf, ncap);
                    if (!nb) {
                        free(long_buf);
                        return -1;
                    }
                    long_buf = nb;
                    long_cap = ncap;
                }
                if (seg_len > 0) memcpy(long_buf + long_len, cur, seg_len);
                long_len += seg_len;
                if (long_len > 0 && long_buf[long_len - 1] == '\r') long_len--;
                if (long_len > 0) {
                    if (!batch_append_handle(batch, long_buf, long_len)) {
                        free(long_buf);
                        return -1;
                    }
                    r->next_seq++;
                }
                long_len = 0;
            }
        } else {
            /* Line spans beyond current read buffer */
            if (long_len + avail > long_cap) {
                size_t ncap = (long_cap == 0) ? (avail * 2) : long_cap;
                while (ncap < long_len + avail) {
                    if (ncap > SIZE_MAX / 2) {
                        ncap = long_len + avail;
                        break;
                    }
                    ncap *= 2;
                }
                char *nb = (char *)realloc(long_buf, ncap);
                if (!nb) {
                    free(long_buf);
                    return -1;
                }
                long_buf = nb;
                long_cap = ncap;
            }
            memcpy(long_buf + long_len, cur, avail);
            long_len += avail;
            r->pos = r->end;
        }
    }

    free(long_buf);
    return (batch->num_handles > 0) ? 1 : 0;
}
