// MeshCore TDOA receiver for the Seeed Wio Tracker L1 Pro (nRF52840 + SX1262 + L76KB GPS).
// Receive only: nothing in this program transmits on LoRa.
//
// Hardware mod: one wire from test pad TP14 (the L76KB's 1PPS) to a spare pin on the
// J6 header, P0.29 by default (set pps.pin 2 for P0.02).
//
// Timing: TIMER3 runs free at 16 MHz from the 32 MHz crystal. PPI connects the GPS pulse
// and the radio's DIO1 pin straight to TIMER3 capture registers, so the time is latched in
// hardware with no software delay. The same PPI channels also trigger EGU3, whose
// interrupt only reads the latched values afterwards. Two times per packet, as on the V4:
//   hdr  = LoRa header decoded,  done = whole packet received.
//
// Output is JSON lines on USB only (the board has no Wi-Fi). tools/forward.py on a small
// computer at the site passes them on to MQTT.
#include <Arduino.h>
#include <Adafruit_LittleFS.h>
#include <InternalFileSystem.h>
#include <RadioLib.h>
#include <SPI.h>
#include "nmea.h"
#include "timebase.h"
using namespace Adafruit_LittleFS_Namespace;
using TB = Timebase16;

#define FW_VERSION "0.1.1"

// Wio Tracker L1 pins (Arduino numbers from the variant, except where noted)
constexpr int LORA_NSS = 4, LORA_DIO1 = 1, LORA_RST = 2, LORA_BUSY = 3, LORA_RXEN = 5;
constexpr uint32_t DIO1_GPIO = 7;          // nRF pin P0.07
constexpr int GPS_WAKE = 0;                // P1.09, high = running
constexpr int STATUS_LED = PIN_LED;
// Hardware we take for ourselves. TIMER2 holds the bootloader version, the SoftDevice
// (never started here) would own TIMER0, RTC0 and EGU1/2/5; Arduino's attachInterrupt
// hands out GPIOTE channels from 0 upward and skips ones that are already set up.
constexpr int GPIOTE_PPS = 7, GPIOTE_DIO = 6, PPI_PPS = 0, PPI_DIO = 1;
#define CAP_TIMER NRF_TIMER3
#define CAP_EGU NRF_EGU3

// ---------- settings (a small file in internal flash, set over USB) ----------
struct Setting { const char *key, *def; String value; };
static Setting settings[] = {
  {"id", "", ""},
  {"radio.freq", "909.0", ""}, {"radio.bw", "62.5", ""}, {"radio.sf", "7", ""}, {"radio.cr", "5", ""},
  {"radio.lna", "1", ""}, {"pps.pin", "29", ""},
};
static const char *CFG_FILE = "/tdoa.cfg";
static Setting *findSetting(const String &k) { for (auto &s : settings) if (k == s.key) return &s; return nullptr; }
static const String &cfg(const char *k) { return findSetting(k)->value; }

static void loadSettings() {
  for (auto &s : settings) s.value = s.def;
  File f = InternalFS.open(CFG_FILE, FILE_O_READ);
  if (!f) return;
  while (f.available()) {
    String l = f.readStringUntil('\n'); int eq = l.indexOf('=');
    if (eq < 0) continue;
    Setting *s = findSetting(l.substring(0, eq));
    if (s) s->value = l.substring(eq + 1);
  }
  f.close();
}

static bool saveSetting(Setting *changed, const String &v) {
  String old = changed->value; changed->value = v;   // write the whole file with the new value...
  InternalFS.remove(CFG_FILE);
  File f = InternalFS.open(CFG_FILE, FILE_O_WRITE);
  bool ok = (bool)f;
  if (ok) { for (auto &s : settings) { f.print(s.key); f.print('='); f.print(s.value); f.print('\n'); } f.close(); }
  changed->value = old;                              // ...but keep running on the old one until reboot
  return ok;
}

// ---------- hardware edge capture ----------
struct Edge { uint32_t cap; uint32_t seq; };
static QueueHandle_t pulseQ, packetQ, readyQ;
static TaskHandle_t radioTask;
static volatile uint32_t dioCap, dioSeq;
static volatile uint32_t nHfxoRestarts;

extern "C" void SWI3_EGU3_IRQHandler(void) {
  BaseType_t woken = pdFALSE;
  if (CAP_EGU->EVENTS_TRIGGERED[0]) {
    CAP_EGU->EVENTS_TRIGGERED[0] = 0;
    uint32_t cap = CAP_TIMER->CC[0];
    xQueueSendFromISR(pulseQ, &cap, &woken);
  }
  if (CAP_EGU->EVENTS_TRIGGERED[1]) {
    CAP_EGU->EVENTS_TRIGGERED[1] = 0;
    dioCap = CAP_TIMER->CC[1]; dioSeq++;
    if (radioTask) vTaskNotifyGiveFromISR(radioTask, &woken);
  }
  (void)CAP_EGU->EVENTS_TRIGGERED[1];   // make sure the clears land before returning
  portYIELD_FROM_ISR(woken);
}

static Edge lastDio() { taskENTER_CRITICAL(); Edge e{dioCap, dioSeq}; taskEXIT_CRITICAL(); return e; }
// The capture counter "now", read by latching it into a third register.
static uint32_t nowCap() {
  taskENTER_CRITICAL(); CAP_TIMER->TASKS_CAPTURE[2] = 1; uint32_t c = CAP_TIMER->CC[2]; taskEXIT_CRITICAL();
  return c;
}

static bool hfxoRunning() {
  return (NRF_CLOCK->HFCLKSTAT & (CLOCK_HFCLKSTAT_SRC_Msk | CLOCK_HFCLKSTAT_STATE_Msk)) ==
         ((CLOCK_HFCLKSTAT_SRC_Xtal << CLOCK_HFCLKSTAT_SRC_Pos) | (CLOCK_HFCLKSTAT_STATE_Running << CLOCK_HFCLKSTAT_STATE_Pos));
}
// The timer must run from the crystal: the internal RC clock is off by up to 1%.
static void startHfxo() {
  NRF_CLOCK->EVENTS_HFCLKSTARTED = 0; NRF_CLOCK->TASKS_HFCLKSTART = 1;
  for (uint32_t t = millis(); !NRF_CLOCK->EVENTS_HFCLKSTARTED && millis() - t < 50;) {}
}

static void gpioteIn(int ch, uint32_t pin) {
  NRF_GPIOTE->INTENCLR = 1u << ch;    // no GPIOTE interrupt: Arduino's handler must never see these
  NRF_GPIOTE->CONFIG[ch] = (GPIOTE_CONFIG_MODE_Event << GPIOTE_CONFIG_MODE_Pos) |
                           ((pin & 31) << GPIOTE_CONFIG_PSEL_Pos) | ((pin >> 5) << GPIOTE_CONFIG_PORT_Pos) |
                           (GPIOTE_CONFIG_POLARITY_LoToHi << GPIOTE_CONFIG_POLARITY_Pos);
  NRF_GPIOTE->EVENTS_IN[ch] = 0;
}

static void startCapture(uint32_t ppsPin) {
  startHfxo();
  CAP_TIMER->TASKS_STOP = 1;
  CAP_TIMER->MODE = TIMER_MODE_MODE_Timer;
  CAP_TIMER->BITMODE = TIMER_BITMODE_BITMODE_32Bit;
  CAP_TIMER->PRESCALER = 0;                            // 16 MHz, 62.5 ns a tick
  CAP_TIMER->SHORTS = 0; CAP_TIMER->INTENCLR = 0xFFFFFFFF;
  CAP_TIMER->TASKS_CLEAR = 1; CAP_TIMER->TASKS_START = 1;

  // The PPS pin floats when the wire is missing; a weak pull-down keeps it quiet.
  NRF_P0->PIN_CNF[ppsPin] = (GPIO_PIN_CNF_DIR_Input << GPIO_PIN_CNF_DIR_Pos) | (GPIO_PIN_CNF_INPUT_Connect << GPIO_PIN_CNF_INPUT_Pos) |
                            (GPIO_PIN_CNF_PULL_Pulldown << GPIO_PIN_CNF_PULL_Pos);
  gpioteIn(GPIOTE_PPS, ppsPin);
  gpioteIn(GPIOTE_DIO, DIO1_GPIO);

  CAP_EGU->INTENCLR = 0xFFFFFFFF;
  CAP_EGU->EVENTS_TRIGGERED[0] = 0; CAP_EGU->EVENTS_TRIGGERED[1] = 0;
  CAP_EGU->INTENSET = 0b11;
  NVIC_SetPriority(SWI3_EGU3_IRQn, 3);                 // below the FreeRTOS syscall limit (2), so it may notify tasks
  NVIC_ClearPendingIRQ(SWI3_EGU3_IRQn); NVIC_EnableIRQ(SWI3_EGU3_IRQn);

  NRF_PPI->CH[PPI_PPS].EEP = (uint32_t)&NRF_GPIOTE->EVENTS_IN[GPIOTE_PPS];
  NRF_PPI->CH[PPI_PPS].TEP = (uint32_t)&CAP_TIMER->TASKS_CAPTURE[0];
  NRF_PPI->FORK[PPI_PPS].TEP = (uint32_t)&CAP_EGU->TASKS_TRIGGER[0];
  NRF_PPI->CH[PPI_DIO].EEP = (uint32_t)&NRF_GPIOTE->EVENTS_IN[GPIOTE_DIO];
  NRF_PPI->CH[PPI_DIO].TEP = (uint32_t)&CAP_TIMER->TASKS_CAPTURE[1];
  NRF_PPI->FORK[PPI_DIO].TEP = (uint32_t)&CAP_EGU->TASKS_TRIGGER[1];
  NRF_PPI->CHENSET = (1u << PPI_PPS) | (1u << PPI_DIO);
}

// ---------- counters ----------
static volatile uint32_t nRx, nCrc, nNoEdge, nNoHdr, nDropped, nUntimed, nRadioRestarts, nSent, nUnsent;
static volatile float dieTemp;
static volatile uint32_t gpsBytes, lastPer, echoUntil, nmeaOk, nmeaBad, gpsHoldUntil;
static char gpsPending[80];   // a command typed on USB, sent by the timing task   // diagnostics

// ---------- radio ----------
struct Packet {
  uint32_t doneCap, hdrCap; bool hasHdr;
  float fe, snr, rssi, temp;
  uint8_t len, raw[255];
  Stamp done, hdr;
};
static SX1262 radio = new Module(LORA_NSS, LORA_DIO1, LORA_RST, LORA_BUSY, SPI);

static int16_t listen() {
  return radio.startReceive(RADIOLIB_SX126X_RX_TIMEOUT_INF, RADIOLIB_IRQ_RX_DEFAULT_FLAGS,
                            (1UL << RADIOLIB_IRQ_RX_DONE) | (1UL << RADIOLIB_IRQ_HEADER_VALID), 0);
}

static int16_t startRadio() {
  SPI.begin();
  int16_t st = radio.begin(cfg("radio.freq").toFloat(), cfg("radio.bw").toFloat(), cfg("radio.sf").toInt(), cfg("radio.cr").toInt(),
                           RADIOLIB_SX126X_SYNC_WORD_PRIVATE, -9, cfg("radio.sf").toInt() <= 8 ? 32 : 16, 1.8, false);
  if (st != RADIOLIB_ERR_NONE) return st;
  radio.setRfSwitchPins(LORA_RXEN, RADIOLIB_NC);   // RXEN high while receiving; DIO2 does the rest
  radio.setDio2AsRfSwitch(true);
  radio.setCRC(1);
  radio.setRxBoostedGainMode(cfg("radio.lna") == "1");
  return RADIOLIB_ERR_NONE;
}

// Same logic as the V4 version; see main_v4.cpp for the reasoning behind each step.
static void radioLoop(void *) {
  Edge hdr{0, 0}; bool haveHdr = false; uint32_t handled = lastDio().seq, lastRx = millis();
  listen();
  for (;;) {
    ulTaskNotifyTake(pdTRUE, pdMS_TO_TICKS(1000));
    uint32_t irq = radio.getIrqFlags();
    Edge e = lastDio();
    bool fresh = e.seq != handled;

    if ((irq & RADIOLIB_SX126X_IRQ_HEADER_VALID) && !(irq & RADIOLIB_SX126X_IRQ_RX_DONE)) {
      radio.clearIrqStatus(RADIOLIB_SX126X_IRQ_HEADER_VALID | RADIOLIB_SX126X_IRQ_HEADER_ERR | RADIOLIB_SX126X_IRQ_PREAMBLE_DETECTED);
      haveHdr = fresh; hdr = e; handled = e.seq;
      if (radio.getIrqFlags() & RADIOLIB_SX126X_IRQ_RX_DONE) xTaskNotifyGive(radioTask);
      continue;
    }
    if (irq & RADIOLIB_SX126X_IRQ_RX_DONE) {
      lastRx = millis();
      bool timed = fresh && !(irq & RADIOLIB_SX126X_IRQ_HEADER_VALID);
      handled = e.seq;
      static Packet p; p = Packet();
      p.fe = radio.getFrequencyError(); p.snr = radio.getSNR(); p.rssi = radio.getRSSI();
      size_t len = radio.getPacketLength();
      radio.readData(p.raw, len);
      nRx++;
      if (irq & RADIOLIB_SX126X_IRQ_CRC_ERR) nCrc++;
      else if (!timed) nNoEdge++;
      else if (len) {
        p.len = len; p.doneCap = e.cap; p.temp = dieTemp;
        p.hasHdr = haveHdr && e.cap - hdr.cap < TB::HZ * 5; p.hdrCap = hdr.cap;
        if (!p.hasHdr) nNoHdr++;
        if (xQueueSend(packetQ, &p, 0) != pdTRUE) nDropped++;
      }
      haveHdr = false;
      continue;
    }
    if (millis() - lastRx > 600000) {
      radio.standby(); listen(); lastRx = millis(); nRadioRestarts++; haveHdr = false; handled = lastDio().seq;
    }
  }
}

// ---------- GPS and time ----------
struct TimeState { bool locked, fix; int sats; float hdop; double lat, lon, alt; uint32_t posCount, utc, bad, mismatch, pulses; };
static TimeState ts;

static void gpsCommand(const char *body) {
  uint8_t x = 0; for (const char *p = body; *p; p++) x ^= *p;
  char b[80]; snprintf(b, sizeof b, "$%s*%02X\r\n", body, x); Serial1.print(b);
}

static void timingLoop(void *) {
  static TB tb; static Nmea gps;
  static Packet waiting[16]; int wHead = 0, wCount = 0;   // fixed ring, no heap
  double sLat = 0, sLon = 0, sAlt = 0; uint32_t n = 0, pulses = 0, sentAt = 0, ledAt = 0, tempAt = 0;
  for (;;) {
    uint32_t cap;
    while (xQueueReceive(pulseQ, &cap, 0) == pdTRUE) {
      static uint32_t prevCap; lastPer = cap - prevCap; prevCap = cap;
      tb.addPulse(cap); pulses++;
      if (tb.locked(nowCap())) { digitalWrite(STATUS_LED, HIGH); ledAt = millis(); }
    }
    while (Serial1.available()) {
      int ch = Serial1.read(); gpsBytes++;
      if ((int32_t)(echoUntil - millis()) > 0 && Serial) Serial.write((char)ch);   // "gps" command: raw NMEA
      auto got = gps.feed(ch);
      if (got == Nmea::RMC && gps.valid) tb.label(gps.utc, nowCap());
      if (got == Nmea::GGA && gps.quality && gps.hdop < 3) { sLat += gps.lat; sLon += gps.lon; sAlt += gps.alt; n++; }
    }
    if (millis() - ledAt > 100) digitalWrite(STATUS_LED, LOW);
    if (gpsPending[0]) { gpsCommand(gpsPending); gpsPending[0] = 0; }
    if ((millis() - sentAt > 60000 || !sentAt) && (int32_t)(gpsHoldUntil - millis()) <= 0) {
      gpsCommand("PCAS03,1,0,0,0,1,0,0,0,0,0,,,0,0"); sentAt = millis() | 1;
    }
    if (millis() - tempAt > 1000) {
      tempAt = millis(); dieTemp = readCPUTemperature();
      if (!hfxoRunning()) { startHfxo(); nHfxoRestarts++; }   // something else stopped the crystal
    }
    Packet p;
    while (wCount < 16 && xQueueReceive(packetQ, &p, 0) == pdTRUE) { waiting[(wHead + wCount) % 16] = p; wCount++; }
    while (wCount) {
      Packet &w = waiting[wHead]; uint32_t now = nowCap();
      auto r = tb.resolve(w.doneCap, now, w.done);
      if (r == TB::PENDING) break;
      if (r == TB::OK && tb.locked(now)) {
        if (w.hasHdr && tb.resolve(w.hdrCap, now, w.hdr) != TB::OK) w.hasHdr = false;
        if (xQueueSend(readyQ, &w, 0) != pdTRUE) nDropped++;
      } else nUntimed++;
      wHead = (wHead + 1) % 16; wCount--;
    }
    nmeaOk = gps.sentences; nmeaBad = gps.badChecksums;
    TimeState t{tb.locked(nowCap()), gps.valid, gps.sats, gps.hdop, n ? sLat / n : 0, n ? sLon / n : 0, n ? sAlt / n : 0,
                n, gps.utc, tb.badPeriods, tb.labelMismatches, pulses};
    taskENTER_CRITICAL(); ts = t; taskEXIT_CRITICAL();
    vTaskDelay(pdMS_TO_TICKS(5));
  }
}

// ---------- output (USB only) ----------
static String jsonText(const String &s) {
  String o; for (unsigned i = 0; i < s.length(); i++) { char c = s[i]; if (c == '"' || c == '\\') o += '\\'; if ((uint8_t)c >= 32) o += c; } return o;
}

// Only write when a program has the port open: an unread USB port must never stall the receiver.
static void out(const char *line) {
  if (!Serial) { nUnsent++; return; }
  Serial.println(line); nSent++;
}

static void emitPacket(const Packet &p) {
  static char b[900]; int n = snprintf(b, sizeof b,
    "{\"t\":\"pkt\",\"id\":\"%s\",\"sec\":%lu,\"ns\":%lu,\"per\":%lu,", jsonText(cfg("id")).c_str(),
    (unsigned long)p.done.sec, (unsigned long)p.done.ns, (unsigned long)p.done.period);
  if (p.hasHdr) n += snprintf(b + n, sizeof b - n, "\"hsec\":%lu,\"hns\":%lu,", (unsigned long)p.hdr.sec, (unsigned long)p.hdr.ns);
  n += snprintf(b + n, sizeof b - n, "\"fe\":%.1f,\"snr\":%.2f,\"rssi\":%.1f,\"tc\":%.1f,\"raw\":\"", p.fe, p.snr, p.rssi, p.temp);
  for (int i = 0; i < p.len; i++) n += snprintf(b + n, sizeof b - n, "%02X", p.raw[i]);
  snprintf(b + n, sizeof b - n, "\"}");
  out(b);
}

static void statusJson(char *b, size_t size) {
  taskENTER_CRITICAL(); TimeState t = ts; taskEXIT_CRITICAL();
  snprintf(b, size,
    "{\"t\":\"status\",\"id\":\"%s\",\"fw\":\"" FW_VERSION "\",\"hw\":\"Wio Tracker L1\",\"hz\":%lu,\"radio\":\"%s,%s,%s,%s\",\"ppspin\":\"P0.%02d\","
    "\"up\":%lu,\"utc\":%lu,\"locked\":%s,\"fix\":%s,\"sats\":%d,\"hdop\":%.1f,\"lat\":%.7f,\"lon\":%.7f,\"alt\":%.1f,\"npos\":%lu,"
    "\"pulses\":%lu,\"badpps\":%lu,\"badsec\":%lu,\"rx\":%lu,\"crc\":%lu,\"noedge\":%lu,\"nohdr\":%lu,\"untimed\":%lu,\"dropped\":%lu,"
    "\"restarts\":%lu,\"sent\":%lu,\"unsent\":%lu,\"tc\":%.1f,\"hfxo\":%s,\"hfxofix\":%lu,\"gpsbytes\":%lu,\"nmea\":%lu,\"nmeabad\":%lu,\"lastper\":%lu}",
    jsonText(cfg("id")).c_str(), (unsigned long)TB::HZ, cfg("radio.freq").c_str(), cfg("radio.bw").c_str(), cfg("radio.sf").c_str(), cfg("radio.cr").c_str(),
    (int)cfg("pps.pin").toInt(), millis() / 1000, (unsigned long)t.utc, t.locked ? "true" : "false", t.fix ? "true" : "false", t.sats, t.hdop,
    t.lat, t.lon, t.alt, (unsigned long)t.posCount, (unsigned long)t.pulses, (unsigned long)t.bad, (unsigned long)t.mismatch,
    (unsigned long)nRx, (unsigned long)nCrc, (unsigned long)nNoEdge, (unsigned long)nNoHdr, (unsigned long)nUntimed, (unsigned long)nDropped,
    (unsigned long)nRadioRestarts, (unsigned long)nSent, (unsigned long)nUnsent, dieTemp, hfxoRunning() ? "true" : "false", (unsigned long)nHfxoRestarts,
    (unsigned long)gpsBytes, (unsigned long)nmeaOk, (unsigned long)nmeaBad, (unsigned long)lastPer);
}

// ---------- USB console ----------
static void command(String l) {
  l.trim(); if (!l.length()) return;
  char b[900];
  if (l == "status") { statusJson(b, sizeof b); out(b); return; }
  if (l == "probe") {   // diagnostics: watch the PPS pin and the GPS data pin for 3 s
    const uint32_t pins[3] = {(uint32_t)cfg("pps.pin").toInt(), 26, 27};   // PPS, GPS TXD (into nRF), nRF TX (into GPS)
    uint32_t edges[3] = {0}, high[3] = {0}, low[3] = {0}, minW[3] = {~0u, ~0u, ~0u}, last[3], since[3];
    uint32_t savedCfg = NRF_GPIOTE->CONFIG[GPIOTE_PPS]; NRF_GPIOTE->CONFIG[GPIOTE_PPS] = 0;   // plain GPIO while we look
    for (int k = 0; k < 6; k++) Serial1.print("$PCAS06,0*1B\r\n");   // ~90 bytes to the GPS (asks its firmware version)
    uint32_t t0 = micros(), samples = 0;
    for (int i = 0; i < 3; i++) { last[i] = (NRF_P0->IN >> pins[i]) & 1; since[i] = t0; }
    while (micros() - t0 < 3000000) {   // interrupts stay on: USB dies without them; gaps only miss a few edges
      uint32_t in = NRF_P0->IN, now = micros(); samples++;
      for (int i = 0; i < 3; i++) {
        uint32_t v = (in >> pins[i]) & 1;
        if (v) high[i]++; else low[i]++;
        if (v != last[i]) { edges[i]++; if (now - since[i] < minW[i]) minW[i] = now - since[i]; since[i] = now; last[i] = v; }
      }
    }
    NRF_GPIOTE->EVENTS_IN[GPIOTE_PPS] = 0; NRF_GPIOTE->CONFIG[GPIOTE_PPS] = savedCfg;
    char b[160];
    for (int i = 0; i < 3; i++) {
      snprintf(b, sizeof b, "# P0.%02lu: %lu edges in 3 s, high %lu%% of the time, shortest level %lu us (%lu samples)",
               (unsigned long)pins[i], (unsigned long)edges[i], (unsigned long)(100ull * high[i] / (high[i] + low[i])),
               (unsigned long)(edges[i] > 1 ? minW[i] : 0), (unsigned long)samples);
      out(b);
    }
    return;
  }
  if (l == "gpsreset") {
    NRF_P1->PIN_CNF[6] = (GPIO_PIN_CNF_DIR_Output << GPIO_PIN_CNF_DIR_Pos) | (GPIO_PIN_CNF_INPUT_Disconnect << GPIO_PIN_CNF_INPUT_Pos);
    digitalWrite(GPS_WAKE, LOW); NRF_P1->OUTSET = 1u << 6; delay(200);
    NRF_P1->OUTCLR = 1u << 6; delay(10);
    NRF_P1->PIN_CNF[6] = (GPIO_PIN_CNF_DIR_Input << GPIO_PIN_CNF_DIR_Pos) | (GPIO_PIN_CNF_INPUT_Disconnect << GPIO_PIN_CNF_INPUT_Pos);
    digitalWrite(GPS_WAKE, HIGH);
    out("# GPS reset pulsed and woken; check gpsbytes in a few seconds"); return;
  }
  if (l == "wake0" || l == "wake1") { digitalWrite(GPS_WAKE, l == "wake1"); out(l == "wake1" ? "# GPS wake pin high" : "# GPS wake pin low"); return; }
  if (l.startsWith("gpscmd ")) {   // e.g. gpscmd PCAS03,1,0,1,1,1,0,0,1,0,0,,,0,0  (checksum added; our own GPS setup pauses 5 min)
    String body = l.substring(7); body.trim();
    if (!body.length() || body.length() >= sizeof gpsPending || body.indexOf('*') >= 0 || body.indexOf('$') >= 0) { out("# gpscmd <body without $ or *checksum>"); return; }
    gpsHoldUntil = millis() + 300000; strncpy(gpsPending, body.c_str(), sizeof gpsPending - 1);
    out("# sent to GPS"); return;
  }
  if (l == "gps") { echoUntil = millis() + 5000; out("# raw GPS output for 5 s:"); return; }
  if (l == "reboot") { out("# rebooting"); delay(200); NVIC_SystemReset(); }
  if (l == "show") {
    for (auto &s : settings) { snprintf(b, sizeof b, "# %s = %s", s.key, s.value.c_str()); out(b); }
    return;
  }
  if (l.startsWith("set ")) {
    int sp = l.indexOf(' ', 4); String k = sp < 0 ? l.substring(4) : l.substring(4, sp), v = sp < 0 ? "" : l.substring(sp + 1);
    v.trim();
    Setting *s = findSetting(k);
    if (!s) { out("# unknown setting; try: show"); return; }
    if (k == "id" && (!v.length() || v.length() > 32 || v.indexOf('/') >= 0 || v.indexOf('#') >= 0 || v.indexOf('+') >= 0 || v.indexOf('=') >= 0)) {
      out("# id: 1-32 characters, no / # + ="); return;
    }
    if (k == "pps.pin" && v != "29" && v != "2") { out("# pps.pin: 29 (P0.29) or 2 (P0.02), the spare pins on header J6"); return; }
    if (v.indexOf('=') >= 0) { out("# values cannot contain ="); return; }
    snprintf(b, sizeof b, saveSetting(s, v) ? "# %s saved; type reboot to apply" : "# %s NOT saved: flash write failed", k.c_str());
    out(b);
    return;
  }
  out("# commands: show | set <name> <value> | status | gps | reboot");
}

void setup() {
  Serial.begin(115200);
  pinMode(STATUS_LED, OUTPUT); digitalWrite(STATUS_LED, LOW);
  InternalFS.begin();
  loadSettings();
  if (!cfg("id").length()) {
    char m[16]; uint32_t a = NRF_FICR->DEVICEADDR[0];
    snprintf(m, sizeof m, "rx-%02X%02X%02X", (int)(a >> 16 & 255), (int)(a >> 8 & 255), (int)(a & 255));
    findSetting("id")->value = m;
  }
  uint32_t ppsPin = cfg("pps.pin").toInt() == 2 ? 2 : 29;

  pulseQ = xQueueCreate(8, sizeof(uint32_t)); packetQ = xQueueCreate(8, sizeof(Packet)); readyQ = xQueueCreate(16, sizeof(Packet));

  pinMode(GPS_WAKE, OUTPUT); digitalWrite(GPS_WAKE, HIGH);   // GPS on and kept on
  Serial1.begin(9600);

  int16_t st;
  while ((st = startRadio()) != RADIOLIB_ERR_NONE) {
    char b[80]; snprintf(b, sizeof b, "# radio did not start, error %d; retrying", st); out(b); delay(3000);
    while (Serial.available()) command(Serial.readStringUntil('\n'));
  }
  startCapture(ppsPin);
  xTaskCreate(radioLoop, "radio", 1024, nullptr, TASK_PRIO_HIGH, &radioTask);
  xTaskCreate(timingLoop, "timing", 1536, nullptr, TASK_PRIO_NORMAL, nullptr);
  out("# MeshCore TDOA receiver " FW_VERSION " (Wio Tracker L1), receive only. Type show or status.");
}

void loop() {
  static uint32_t lastStatus; static String line; static Packet p; static char b[900];
  while (xQueueReceive(readyQ, &p, 0) == pdTRUE) emitPacket(p);
  if (millis() - lastStatus > 30000) { lastStatus = millis(); statusJson(b, sizeof b); out(b); }
  while (Serial.available()) { char c = Serial.read(); if (c == '\n' || c == '\r') { command(line); line = ""; } else if (line.length() < 300) line += c; }
  delay(5);
}
