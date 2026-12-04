#include "lexicon.h"

#include <math.h>

uint64_t lex_quantize_cost_milli(uint64_t count, uint64_t total_obs, double cost_step) {
    if (total_obs == 0 || count == 0 || cost_step <= 0.0) {
        return 0;
    }
    double p = (double)count / (double)total_obs;
    double cost = (p >= 1.0) ? 0.0 : -log(p);
    if (cost < 0.0) {
        cost = 0.0;
    }
    double q = cost / cost_step;
    double f = floor(q);
    double frac = q - f;
    double qr;
    if (frac < 0.5 - 1e-12) {
        qr = f;
    } else if (frac > 0.5 + 1e-12) {
        qr = f + 1.0;
    } else {
        uint64_t fi = (uint64_t)f;
        qr = ((fi & 1ULL) == 0ULL) ? f : (f + 1.0);
    }
    return (uint64_t)(qr * cost_step * 1000.0 + 0.5);
}
