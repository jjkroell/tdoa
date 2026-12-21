#include "../src/timebase.h"
#include "../src/nmea.h"
#include <stdio.h>
#include <math.h>
#include <string>
static int fails = 0;
#define CHECK(c) do { if (!(c)) { printf("FAIL line %d: %s\n", __LINE__, #c); fails++; } } while (0)

// Counter running ppm fast, starting near the 32-bit wrap.
static double HZ = 80e6;
static uint32_t ticks(double t, double ppm, uint32_t start) { return start + (uint32_t)(uint64_t)llround(t * HZ * (1 + ppm * 1e-6)); }

template <class T> static void run(double ppm, uint32_t start, double limit) {
  HZ = T::HZ; T tb; const uint32_t U = 1797800000; Stamp s;
  double worst = 0; int ok = 0;
  for (int i = 0; i < 200; i++) {           // 200 s: wraps the counter 3+ times
    tb.addPulse(ticks(i, ppm, start));
    if (i > 2) {                            // event from the second that just ended
      double f = fmod(i * 0.377123, 1.0), t = i - 1 + f;
      auto r = tb.resolve(ticks(t, ppm, start), ticks(i + .01, ppm, start), s);
      CHECK(r == T::OK);
      if (r == T::OK) { double e = ((double)s.sec - (U + i - 1)) * 1e9 + (s.ns - f * 1e9); if (fabs(e) > worst) worst = fabs(e); ok++; }
      CHECK(tb.resolve(ticks(i + .2, ppm, start), ticks(i + .3, ppm, start), s) == T::PENDING);
    }
    tb.label(U + i, ticks(i + .3, ppm, start));
  }
  CHECK(worst < limit); CHECK(tb.locked(ticks(199.5, ppm, start))); CHECK(tb.badPeriods == 0 && tb.labelMismatches == 0);
  printf("%2.0f MHz ppm %+.0f: %d stamps, worst error %.1f ns\n", HZ / 1e6, ppm, ok, worst);
}

template <class T> static void cases() {
  HZ = T::HZ; const uint32_t S = T::HZ; Stamp s;
  { T tb;                                     // a missed pulse must not be interpolated across
    for (int i : {0, 1, 2, 4, 5}) { tb.addPulse(ticks(i, 0, 5)); tb.label(100 + i, ticks(i + .3, 0, 5)); }
    CHECK(tb.resolve(ticks(3.5, 0, 5), ticks(5.5, 0, 5), s) == T::FAILED);
    CHECK(tb.resolve(ticks(4.5, 0, 5), ticks(5.5, 0, 5), s) == T::OK && s.sec == 104 && s.ns == 500000000);
    CHECK(tb.badPeriods == 1); CHECK(!tb.locked(ticks(5.5, 0, 5))); }
  { T tb;                                     // wrong second from the GPS is caught
    for (int i = 0; i < 10; i++) { tb.addPulse(ticks(i, 0, 5)); tb.label(100 + i + (i == 9), ticks(i + .3, 0, 5)); }
    CHECK(tb.labelMismatches == 1); CHECK(!tb.locked(ticks(9.5, 0, 5)));
    CHECK(tb.resolve(ticks(8.5, 0, 5), ticks(9.5, 0, 5), s) == T::FAILED); }
  { T tb;                                     // no names at all, then pulses stop
    tb.addPulse(0); tb.addPulse(S);
    CHECK(tb.resolve(S / 2, S / 80 * 81, s) == T::FAILED);
    CHECK(tb.resolve(S / 8 * 9, S / 4 * 5, s) == T::PENDING);
    CHECK(tb.resolve(S / 8 * 9, S / 8 * 9 + S / 80 * 250, s) == T::FAILED); }
  { T tb; tb.addPulse(0); tb.label(7, S / 100); tb.addPulse(S);   // label too soon after pulse: ignored
    CHECK(tb.resolve(S / 2, S / 80 * 81, s) == T::FAILED); }
}

int main() {
  // A 16 MHz tick is 62.5 ns; rounding a random event to the tick gives up to ~31 ns.
  for (double p : {-40., 0., 25.}) for (uint32_t s : {0u, 0xFFFFFF00u, 0x7FFFFFF0u}) { run<Timebase>(p, s, 15); run<Timebase16>(p, s, 40); }
  cases<Timebase>(); cases<Timebase16>();
  auto line = [](std::string b) { uint8_t x = 0; for (char c : b) x ^= c; char e[8]; snprintf(e, 8, "*%02X\r\n", x); return "$" + b + e; };
  Nmea n; Nmea::Got g = Nmea::NONE;
  auto feed = [&](std::string t) { g = Nmea::NONE; for (char c : t) { auto r = n.feed(c); if (r) g = r; } };
  feed(line("GNRMC,181530.000,A,4916.5000,N,12306.0000,W,0.0,0.0,201226,,,A"));
  CHECK(g == Nmea::RMC && n.valid && n.utc == 1797790530u);
  feed(line("GNGGA,181530.000,4916.5000,N,12306.0000,W,1,14,0.8,55.2,M,-17.0,M,,"));
  CHECK(g == Nmea::GGA && n.sats == 14 && fabs(n.lat - 49.275) < 1e-9 && fabs(n.lon + 123.1) < 1e-9);
  feed(line("GNRMC,181531.000,V,,,,,,,201226,,,N")); CHECK(!n.valid);
  feed("$GNRMC,181532.000,A,4916.5000,N,12306.0000,W,0.0,0.0,201226,,,A*00\r\n"); CHECK(n.badChecksums == 1);
  feed(std::string(300, 'x') + "\n"); CHECK(g == Nmea::NONE);
  puts(fails ? "TESTS FAILED" : "all tests passed"); return fails != 0;
}
