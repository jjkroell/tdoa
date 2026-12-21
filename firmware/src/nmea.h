// Minimal NMEA reader: RMC for time, GGA for position. PC-testable.
#pragma once
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

struct Nmea {
  bool valid = false;            // last RMC had a fix
  uint32_t utc = 0;              // from the last RMC
  double lat = 0, lon = 0; float alt = 0, hdop = 99; int sats = 0, quality = 0;
  uint32_t sentences = 0, badChecksums = 0;
  enum Got { NONE, RMC, GGA };

  Got feed(char c) {
    if (c == '$') { n_ = 0; }
    if (c == '\r' || c == '\n') { buf_[n_] = 0; Got g = n_ > 6 ? parse() : NONE; n_ = 0; return g; }
    if (n_ < sizeof(buf_) - 1) buf_[n_++] = c; else n_ = 0;
    return NONE;
  }

  static uint32_t toUnix(int y, int m, int d, int hh, int mm, int ss) {
    y -= m <= 2; int era = y / 400; unsigned yoe = y - era * 400;
    unsigned doy = (153 * (m + (m > 2 ? -3 : 9)) + 2) / 5 + d - 1;
    unsigned doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    return (uint32_t)(era * 146097 + (int)doe - 719468) * 86400u + hh * 3600 + mm * 60 + ss;
  }

private:
  char buf_[100]; size_t n_ = 0;
  static int two(const char *p) { return (p[0] - '0') * 10 + (p[1] - '0'); }
  static double deg(const char *v, const char *hemi) {
    double x = atof(v); int d = (int)(x / 100); double r = d + (x - d * 100) / 60;
    return (*hemi == 'S' || *hemi == 'W') ? -r : r;
  }
  Got parse() {
    char *star = strchr(buf_, '*');
    if (buf_[0] != '$' || !star) return NONE;
    uint8_t x = 0; for (char *p = buf_ + 1; p < star; p++) x ^= (uint8_t)*p;
    if (x != strtoul(star + 1, nullptr, 16)) { badChecksums++; return NONE; }
    sentences++; *star = 0;
    const char *f[20]; int k = 0; f[k++] = buf_;
    for (char *p = buf_; *p && k < 20; p++) if (*p == ',') { *p = 0; f[k++] = p + 1; }
    const char *type = strlen(f[0]) >= 6 ? f[0] + 3 : "";
    if (!strcmp(type, "RMC") && k > 9) {
      valid = f[2][0] == 'A' && strlen(f[1]) >= 6 && strlen(f[9]) == 6;
      // Only whole-second fixes line up with a pulse.
      const char *dot = strchr(f[1], '.');
      if (valid && dot && atoi(dot + 1) != 0) valid = false;
      if (valid) utc = toUnix(2000 + two(f[9] + 4), two(f[9] + 2), two(f[9]), two(f[1]), two(f[1] + 2), two(f[1] + 4));
      return RMC;
    }
    if (!strcmp(type, "GGA") && k > 9) {
      quality = atoi(f[6]); sats = atoi(f[7]); hdop = *f[8] ? atof(f[8]) : 99;
      if (quality) { lat = deg(f[2], f[3]); lon = deg(f[4], f[5]); alt = atof(f[9]); }
      return GGA;
    }
    return NONE;
  }
};
