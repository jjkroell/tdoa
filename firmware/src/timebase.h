// Turns raw capture-timer values into UTC time, using the GPS pulse (PPS).
// No Arduino or ESP code in here, so test/test_timebase.cpp can run on a PC.
//
// The GPS pulse and the radio's DIO1 pin are latched by the SAME free-running
// 32-bit counter (80 MHz on the ESP32-S3, 16 MHz on the nRF52840). An event is
// placed by interpolating between the pulse before it and the pulse after it,
// which cancels the board's clock error.
#pragma once
#include <stdint.h>

struct Stamp {
  uint32_t sec;     // UTC seconds (Unix)
  uint32_t ns;      // nanoseconds into that second
  uint32_t period;  // ticks between the two pulses: shows the local clock error
};

template <uint32_t TICK_HZ>
class TimebaseT {
public:
  static constexpr uint32_t HZ = TICK_HZ;
  static constexpr uint32_t TOL = HZ / 10000;  // accept a second within 100 ppm
  static constexpr int N = 16;
  enum Result { OK, PENDING, FAILED };

  uint32_t badPeriods = 0, labelMismatches = 0;

  void addPulse(uint32_t cap) {
    if (count_ && !goodSecond(cap - at(0).cap)) { badPeriods++; run_ = 0; }
    head_ = (head_ + 1) % N;
    ring_[head_] = {cap, 0, false};
    if (count_ < N) count_++;
  }

  // Call when a valid NMEA time arrives. It names the most recent pulse.
  void label(uint32_t utcSec, uint32_t now) {
    if (!count_) return;
    Pulse &p = at(0);
    uint32_t lag = now - p.cap;
    if (lag < HZ / 50 || lag > HZ / 100 * 95) return;  // too close to a pulse to be sure
    if (p.named) return;
    bool follows = count_ > 1 && at(1).named && goodSecond(p.cap - at(1).cap);
    if (follows && utcSec != at(1).sec + 1) { labelMismatches++; run_ = 0; }
    else if (follows) { if (run_ < 1000) run_++; }
    else run_ = 0;
    p.sec = utcSec; p.named = true;
  }

  // Several consecutive, consistent, named seconds.
  bool locked(uint32_t now) const { return count_ && run_ >= 5 && now - at(0).cap < HZ * 2; }

  Result resolve(uint32_t cap, uint32_t now, Stamp &out) const {
    if (!count_) return now - cap > HZ * 3 ? FAILED : PENDING;
    if (before(at(0).cap, cap)) return now - cap > HZ * 3 ? FAILED : PENDING;
    for (int i = 0; i + 1 < count_; i++) {
      const Pulse &b = at(i), &a = at(i + 1);
      if (before(cap, a.cap)) continue;
      uint32_t period = b.cap - a.cap;
      if (!goodSecond(period)) return FAILED;
      if (a.named && b.named && b.sec != a.sec + 1) return FAILED;
      if (!a.named && !b.named) return FAILED;
      uint64_t ns = ((uint64_t)(cap - a.cap) * 1000000000ull + period / 2) / period;
      uint32_t sec = a.named ? a.sec : b.sec - 1;
      if (ns >= 1000000000ull) { ns -= 1000000000ull; sec++; }
      out = {sec, (uint32_t)ns, period};
      return OK;
    }
    return FAILED;
  }

private:
  struct Pulse { uint32_t cap; uint32_t sec; bool named; };
  Pulse ring_[N] = {};
  int head_ = 0, count_ = 0, run_ = 0;
  Pulse &at(int back) { return ring_[(head_ - back + N) % N]; }
  const Pulse &at(int back) const { return ring_[(head_ - back + N) % N]; }
  static bool goodSecond(uint32_t d) { return d > HZ - TOL && d < HZ + TOL; }
  static bool before(uint32_t a, uint32_t b) { return (int32_t)(a - b) < 0; }  // survives wrap
};

using Timebase = TimebaseT<80000000u>;    // Heltec V4 (ESP32-S3 MCPWM capture)
using Timebase16 = TimebaseT<16000000u>;  // Wio Tracker L1 (nRF52840 TIMER3)
