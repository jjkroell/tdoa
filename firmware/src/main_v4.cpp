// MeshCore TDOA receiver for ESP32-S3 boards with an SX1262 and a GPS that gives a 1PPS pulse:
//   - Heltec WiFi LoRa 32 V4 + its L76K GPS (default build)
//   - Seeed XIAO ESP32-S3 + Wio-SX1262 kit + any small GPS module with a PPS pin (-D BOARD_XIAO_S3)
//   - B&Q Station G2 + a GPS on its Grove socket, PPS wired by hand (-D BOARD_STATION_G2)
// Receive only: nothing in this program transmits on LoRa.
//
// Two hardware-latched times are taken per packet from DIO1:
//   hdr  = LoRa header decoded,  done = whole packet received.
#include <Arduino.h>
#include <Preferences.h>
#include <RadioLib.h>
#include <SPI.h>
#include <WiFi.h>
#include <deque>
#include <driver/mcpwm.h>
#include <mqtt_client.h>
#include "nmea.h"
#include "timebase.h"

// ESP-IDF's built-in root certificates. Arduino ships a header of the same name that hides this one.
extern "C" esp_err_t esp_crt_bundle_attach(void *conf);

#define FW_VERSION "0.1.2"

#if !defined(BOARD_XIAO_S3) && !defined(BOARD_STATION_G2)
#define BOARD_HELTEC_V4 1
#endif

#ifdef BOARD_STATION_G2
// B&Q Station G2 (radio pins from MeshCore's station_g2 and Meshtastic's station-common, which
// agree). The GPS goes on the Grove socket: the GPS's TX to GPIO7, its RX to GPIO15. The Grove
// socket has no PPS line, so PPS is one extra wire to a free GPIO, GPIO16 unless pps.pin says
// otherwise. GPIO35-37 belong to the PSRAM. The G2 has its own receive amplifier, so the
// SX1262's boosted receive gain stays OFF (MeshCore: must be off on this board).
constexpr int LORA_NSS = 11, LORA_SCK = 12, LORA_MOSI = 13, LORA_MISO = 14, LORA_RST = 21, LORA_BUSY = 47, LORA_DIO1 = 48;
constexpr int GPS_RX = 7, GPS_TX = 15, GPS_PPS = 16;   // RX/TX: ESP32 side; GPS_PPS is the default for pps.pin
constexpr int STATUS_LED = -1;
constexpr bool RX_BOOSTED = false;
constexpr int PPS_PINS[] = {1, 2, 8, 9, 10, 16, 17, 18, 39, 40, 41, 42};   // free on the G2 and safe as inputs
#elif defined(BOARD_XIAO_S3)
// XIAO ESP32-S3 + Wio-SX1262 (radio pins from MeshCore's xiao_s3_wio variant). The GPS is
// added by hand: PPS to D0 (GPIO1), the GPS's TX to D7 (GPIO44), its RX to D6 (GPIO43,
// optional), power from 3V3. No status LED: GPIO21 is shared with the kit's button.
constexpr int LORA_NSS = 41, LORA_SCK = 7, LORA_MOSI = 9, LORA_MISO = 8, LORA_RST = 42, LORA_BUSY = 40, LORA_DIO1 = 39;
constexpr int LORA_RXEN = 38;   // receive-path enable on the Wio-SX1262; DIO2 drives the RF switch
constexpr int GPS_RX = 44, GPS_TX = 43, GPS_PPS = 1;   // RX/TX: ESP32 side
constexpr int STATUS_LED = -1;
constexpr bool RX_BOOSTED = true;
#else
// Heltec V4 pins
constexpr int LORA_NSS = 8, LORA_SCK = 9, LORA_MOSI = 10, LORA_MISO = 11, LORA_RST = 12, LORA_BUSY = 13, LORA_DIO1 = 14;
constexpr int FEM_POWER = 7, FEM_CSD = 2, FEM_CTX_43 = 5, FEM_CPS_42 = 46;
constexpr int GPS_EN = 34, GPS_RST = 42, GPS_WAKE = 40, GPS_RX = 39, GPS_TX = 38, GPS_PPS = 41;  // RX/TX: ESP32 side
constexpr int STATUS_LED = 35;
constexpr bool RX_BOOSTED = true;
#endif

// ---------- settings (kept in flash, set over USB) ----------
struct Setting { const char *key, *nvs, *def; bool secret; String value; };
static Setting settings[] = {
  {"id", "id", "", false, ""},
  {"wifi.ssid", "ssid", "", false, ""},     {"wifi.pass", "wpass", "", true, ""},
  {"mqtt.uri", "uri", "", false, ""},       {"mqtt.user", "muser", "", false, ""},
  {"mqtt.pass", "mpass", "", true, ""},     {"mqtt.prefix", "prefix", "tdoa", false, ""},
  {"radio.freq", "freq", "909.0", false, ""}, {"radio.bw", "bw", "62.5", false, ""},
  {"radio.sf", "sf", "7", false, ""},       {"radio.cr", "cr", "5", false, ""},
  {"radio.lna", "lna", "1", false, ""},
#ifdef BOARD_STATION_G2
  {"pps.pin", "ppspin", "16", false, ""},
#endif
};
static Preferences prefs;
static Setting *findSetting(const String &k) { for (auto &s : settings) if (k == s.key) return &s; return nullptr; }
static const String &cfg(const char *k) { return findSetting(k)->value; }

// ---------- hardware edge capture ----------
struct Edge { uint32_t cap; uint32_t seq; };
static QueueHandle_t pulseQ, packetQ, readyQ;
static TaskHandle_t radioTask;
static portMUX_TYPE mux = portMUX_INITIALIZER_UNLOCKED;
static volatile uint32_t dioCap, dioSeq, refCap;
static volatile int64_t refUs;

static bool IRAM_ATTR onCapture(mcpwm_unit_t, mcpwm_capture_channel_id_t ch, const cap_event_data_t *e, void *) {
  BaseType_t woken = pdFALSE;
  uint32_t cap = e->cap_value;
  portENTER_CRITICAL_ISR(&mux);
  refCap = cap; refUs = esp_timer_get_time();
  if (ch == MCPWM_SELECT_CAP1) { dioCap = cap; dioSeq++; }
  portEXIT_CRITICAL_ISR(&mux);
  if (ch == MCPWM_SELECT_CAP0) xQueueSendFromISR(pulseQ, &cap, &woken);
  else vTaskNotifyGiveFromISR(radioTask, &woken);
  return woken == pdTRUE;
}

static Edge lastDio() { portENTER_CRITICAL(&mux); Edge e{dioCap, dioSeq}; portEXIT_CRITICAL(&mux); return e; }
// The capture counter "now", good to a few microseconds. Used only for ages, never for timestamps.
static uint32_t nowCap() {
  portENTER_CRITICAL(&mux); uint32_t c = refCap; int64_t u = refUs; portEXIT_CRITICAL(&mux);
  return c + (uint32_t)((uint64_t)(esp_timer_get_time() - u) * 80u);
}

static int ppsPin() {
#ifdef BOARD_STATION_G2
  int p = cfg("pps.pin").toInt();
  for (int ok : PPS_PINS) if (p == ok) return p;
#endif
  return GPS_PPS;
}

static void startCapture() {
  mcpwm_gpio_init(MCPWM_UNIT_0, MCPWM_CAP_0, ppsPin());
  mcpwm_gpio_init(MCPWM_UNIT_0, MCPWM_CAP_1, LORA_DIO1);
  mcpwm_capture_config_t c = {};
  c.cap_edge = MCPWM_POS_EDGE; c.cap_prescale = 1; c.capture_cb = onCapture;
  ESP_ERROR_CHECK(mcpwm_capture_enable_channel(MCPWM_UNIT_0, MCPWM_SELECT_CAP0, &c));
  ESP_ERROR_CHECK(mcpwm_capture_enable_channel(MCPWM_UNIT_0, MCPWM_SELECT_CAP1, &c));
}

// ---------- counters ----------
static volatile uint32_t nRx, nCrc, nNoEdge, nNoHdr, nDropped, nUntimed, nRadioRestarts, nPublished;
static const char *femName = "?";

// ---------- radio ----------
struct Packet {
  uint32_t doneCap, hdrCap; bool hasHdr;
  float fe, snr, rssi, temp;
  uint8_t len, raw[255];
  Stamp done, hdr;
};
static SPIClass loraSpi(FSPI);
static SX1262 radio = new Module(LORA_NSS, LORA_DIO1, LORA_RST, LORA_BUSY, loraSpi);

#ifdef BOARD_STATION_G2
static void startFrontEnd(bool) { femName = "Station G2"; }   // its amplifiers need no pins from us
#elif defined(BOARD_XIAO_S3)
static void startFrontEnd(bool) {   // no external amplifier; just enable the receive path
  femName = "XIAO ESP32-S3 + Wio-SX1262";
  pinMode(LORA_RXEN, OUTPUT); digitalWrite(LORA_RXEN, HIGH);
}
#else
static void startFrontEnd(bool lna) {   // receive path only; see MeshCore LoRaFEMControl
  pinMode(FEM_POWER, OUTPUT); digitalWrite(FEM_POWER, HIGH); delay(2);
  pinMode(FEM_CSD, INPUT); delay(1);
  bool v43 = digitalRead(FEM_CSD) == HIGH;
  femName = v43 ? "V4.3 KCT8103L" : "V4.2 GC1109";
  pinMode(FEM_CSD, OUTPUT); digitalWrite(FEM_CSD, HIGH);
  if (v43) { pinMode(FEM_CTX_43, OUTPUT); digitalWrite(FEM_CTX_43, lna ? LOW : HIGH); }
  else { pinMode(FEM_CPS_42, OUTPUT); digitalWrite(FEM_CPS_42, LOW); }
}
#endif

static int16_t listen() {
  return radio.startReceive(RADIOLIB_SX126X_RX_TIMEOUT_INF, RADIOLIB_IRQ_RX_DEFAULT_FLAGS,
                            (1UL << RADIOLIB_IRQ_RX_DONE) | (1UL << RADIOLIB_IRQ_HEADER_VALID), 0);
}

static int16_t startRadio() {
  startFrontEnd(cfg("radio.lna") == "1");
  loraSpi.begin(LORA_SCK, LORA_MISO, LORA_MOSI);
  int16_t st = radio.begin(cfg("radio.freq").toFloat(), cfg("radio.bw").toFloat(), cfg("radio.sf").toInt(), cfg("radio.cr").toInt(),
                           RADIOLIB_SX126X_SYNC_WORD_PRIVATE, -9, cfg("radio.sf").toInt() <= 8 ? 32 : 16, 1.8, false);
  if (st != RADIOLIB_ERR_NONE) return st;
  radio.setCRC(1); radio.setDio2AsRfSwitch(true); radio.setRxBoostedGainMode(RX_BOOSTED);
#ifdef BOARD_HELTEC_V4
  uint8_t r = 0; radio.readRegister(0x8B5, &r, 1); r |= 1; radio.writeRegister(0x8B5, &r, 1);  // MeshCore's V4 receive patch
#endif
  return RADIOLIB_ERR_NONE;
}

static void radioLoop(void *) {
  Edge hdr{0, 0}; bool haveHdr = false; uint32_t handled = lastDio().seq, lastRx = millis();
  listen();
  for (;;) {
    ulTaskNotifyTake(pdTRUE, pdMS_TO_TICKS(1000));
    uint32_t irq = radio.getIrqFlags();
    Edge e = lastDio();
    bool fresh = e.seq != handled;

    if ((irq & RADIOLIB_SX126X_IRQ_HEADER_VALID) && !(irq & RADIOLIB_SX126X_IRQ_RX_DONE)) {
      // Drop DIO1 straight away so the end of the packet makes its own edge.
      radio.clearIrqStatus(RADIOLIB_SX126X_IRQ_HEADER_VALID | RADIOLIB_SX126X_IRQ_HEADER_ERR | RADIOLIB_SX126X_IRQ_PREAMBLE_DETECTED);
      haveHdr = fresh; hdr = e; handled = e.seq;
      // If the packet ended in between, DIO1 never dropped and there is no second edge.
      // The next pass sees RX_DONE without a fresh edge and counts it as untimed.
      if (radio.getIrqFlags() & RADIOLIB_SX126X_IRQ_RX_DONE) xTaskNotifyGive(radioTask);
      continue;
    }
    if (irq & RADIOLIB_SX126X_IRQ_RX_DONE) {
      lastRx = millis();
      // Both flags at once means the one edge belonged to the header, not the end.
      bool timed = fresh && !(irq & RADIOLIB_SX126X_IRQ_HEADER_VALID);
      handled = e.seq;
      static Packet p; p = Packet();
      p.fe = radio.getFrequencyError(); p.snr = radio.getSNR(); p.rssi = radio.getRSSI();
      size_t len = radio.getPacketLength();
      radio.readData(p.raw, len);       // also clears the flags; the radio keeps receiving
      nRx++;
      if (irq & RADIOLIB_SX126X_IRQ_CRC_ERR) nCrc++;
      else if (!timed) nNoEdge++;
      else if (len) {
        p.len = len; p.doneCap = e.cap; p.temp = temperatureRead();
        p.hasHdr = haveHdr && e.cap - hdr.cap < Timebase::HZ * 5; p.hdrCap = hdr.cap;
        if (!p.hasHdr) nNoHdr++;
        if (xQueueSend(packetQ, &p, 0) != pdTRUE) nDropped++;
      }
      haveHdr = false;
      continue;
    }
    if (millis() - lastRx > 600000) {   // 10 quiet minutes: restart reception in case the radio is stuck
      radio.standby(); listen(); lastRx = millis(); nRadioRestarts++; haveHdr = false; handled = lastDio().seq;
    }
  }
}

// ---------- GPS and time ----------
struct TimeState { bool locked, fix; int sats; float hdop; double lat, lon, alt; uint32_t posCount, utc, bad, mismatch, pulses; };
static TimeState ts;

static void gpsCommand(const char *body) {
  uint8_t x = 0; for (const char *p = body; *p; p++) x ^= *p;
  Serial1.printf("$%s*%02X\r\n", body, x);
}

static void timingLoop(void *) {
  Timebase tb; Nmea gps; std::deque<Packet> waiting;
  double sLat = 0, sLon = 0, sAlt = 0; uint32_t n = 0, pulses = 0, sentAt = 0, ledAt = 0;
  for (;;) {
    uint32_t cap;
    while (xQueueReceive(pulseQ, &cap, 0) == pdTRUE) {
      tb.addPulse(cap); pulses++;
      if (STATUS_LED >= 0 && tb.locked(nowCap())) { digitalWrite(STATUS_LED, HIGH); ledAt = millis(); }   // one blink a second = time is good
    }
    while (Serial1.available()) {
      auto got = gps.feed(Serial1.read());
      if (got == Nmea::RMC && gps.valid) tb.label(gps.utc, nowCap());
      if (got == Nmea::GGA && gps.quality && gps.hdop < 3) { sLat += gps.lat; sLon += gps.lon; sAlt += gps.alt; n++; }
    }
    if (STATUS_LED >= 0 && millis() - ledAt > 100) digitalWrite(STATUS_LED, LOW);
    if (millis() - sentAt > 60000 || !sentAt) {   // only GGA + RMC, so the time arrives early in each second
      gpsCommand("PCAS03,1,0,0,0,1,0,0,0,0,0,,,0,0"); sentAt = millis() | 1;
    }
    Packet p;
    while (waiting.size() < 32 && xQueueReceive(packetQ, &p, 0) == pdTRUE) waiting.push_back(p);
    while (!waiting.empty()) {
      Packet &w = waiting.front(); uint32_t now = nowCap();
      auto r = tb.resolve(w.doneCap, now, w.done);
      if (r == Timebase::PENDING) break;
      if (r == Timebase::OK && tb.locked(now)) {
        if (w.hasHdr && tb.resolve(w.hdrCap, now, w.hdr) != Timebase::OK) w.hasHdr = false;
        if (xQueueSend(readyQ, &w, 0) != pdTRUE) nDropped++;
      } else nUntimed++;
      waiting.pop_front();
    }
    TimeState t{tb.locked(nowCap()), gps.valid, gps.sats, gps.hdop, n ? sLat / n : 0, n ? sLon / n : 0, n ? sAlt / n : 0,
                n, gps.utc, tb.badPeriods, tb.labelMismatches, pulses};
    portENTER_CRITICAL(&mux); ts = t; portEXIT_CRITICAL(&mux);
    vTaskDelay(pdMS_TO_TICKS(5));
  }
}

// ---------- output ----------
static esp_mqtt_client_handle_t mqtt; static volatile bool mqttUp;
static std::deque<String> outbox;
static String base, statusTopic, mqttId;

static void onMqtt(void *, esp_event_base_t, int32_t id, void *) {
  if (id == MQTT_EVENT_CONNECTED) mqttUp = true;
  if (id == MQTT_EVENT_DISCONNECTED) mqttUp = false;
}

static String jsonText(const String &s) {
  String o; for (char c : s) { if (c == '"' || c == '\\') o += '\\'; if ((uint8_t)c >= 32) o += c; } return o;
}

static void startNetwork() {
  if (cfg("wifi.ssid").isEmpty()) return;
  WiFi.mode(WIFI_STA); WiFi.setSleep(false); WiFi.setAutoReconnect(true);
  WiFi.begin(cfg("wifi.ssid").c_str(), cfg("wifi.pass").c_str());
  configTime(0, 0, "pool.ntp.org");      // TLS needs a rough clock; timestamps never use it
  if (cfg("mqtt.uri").isEmpty()) return;
  esp_mqtt_client_config_t c = {};
  c.uri = cfg("mqtt.uri").c_str(); c.username = cfg("mqtt.user").c_str(); c.password = cfg("mqtt.pass").c_str();
  mqttId = "tdoa-" + cfg("id"); c.client_id = mqttId.c_str(); c.buffer_size = 2048; c.keepalive = 45;
  if (cfg("mqtt.uri").startsWith("mqtts") || cfg("mqtt.uri").startsWith("wss")) c.crt_bundle_attach = esp_crt_bundle_attach;
  mqtt = esp_mqtt_client_init(&c);
  if (!mqtt) { Serial.println("# mqtt.uri not understood"); return; }
  esp_mqtt_client_register_event(mqtt, MQTT_EVENT_ANY, onMqtt, nullptr);
  esp_mqtt_client_start(mqtt);
}

static void emitPacket(const Packet &p) {
  char b[900]; int n = snprintf(b, sizeof b,
    "{\"t\":\"pkt\",\"id\":\"%s\",\"sec\":%u,\"ns\":%u,\"per\":%u,", jsonText(cfg("id")).c_str(), p.done.sec, p.done.ns, p.done.period);
  if (p.hasHdr) n += snprintf(b + n, sizeof b - n, "\"hsec\":%u,\"hns\":%u,", p.hdr.sec, p.hdr.ns);
  n += snprintf(b + n, sizeof b - n, "\"fe\":%.1f,\"snr\":%.2f,\"rssi\":%.1f,\"tc\":%.1f,\"raw\":\"", p.fe, p.snr, p.rssi, p.temp);
  for (int i = 0; i < p.len; i++) n += snprintf(b + n, sizeof b - n, "%02X", p.raw[i]);
  snprintf(b + n, sizeof b - n, "\"}");
  Serial.println(b);
  if (mqtt) { if (outbox.size() >= 100) { outbox.pop_front(); nDropped++; } outbox.push_back(b); }
}

static String statusJson() {
  portENTER_CRITICAL(&mux); TimeState t = ts; portEXIT_CRITICAL(&mux);
  char b[900]; snprintf(b, sizeof b,
    "{\"t\":\"status\",\"id\":\"%s\",\"fw\":\"" FW_VERSION "\",\"hw\":\"%s\",\"radio\":\"%s,%s,%s,%s\",\"up\":%lu,\"utc\":%u,\"locked\":%s,\"fix\":%s,"
    "\"sats\":%d,\"hdop\":%.1f,\"lat\":%.7f,\"lon\":%.7f,\"alt\":%.1f,\"npos\":%u,\"pulses\":%u,\"badpps\":%u,\"badsec\":%u,"
    "\"rx\":%u,\"crc\":%u,\"noedge\":%u,\"nohdr\":%u,\"untimed\":%u,\"dropped\":%u,\"restarts\":%u,\"sent\":%u,\"tc\":%.1f,\"wifi\":%d,\"mqtt\":%s,\"heap\":%u}",
    jsonText(cfg("id")).c_str(), femName, cfg("radio.freq").c_str(), cfg("radio.bw").c_str(), cfg("radio.sf").c_str(), cfg("radio.cr").c_str(),
    millis() / 1000, t.utc, t.locked ? "true" : "false", t.fix ? "true" : "false", t.sats, t.hdop, t.lat, t.lon, t.alt, t.posCount, t.pulses, t.bad, t.mismatch,
    nRx, nCrc, nNoEdge, nNoHdr, nUntimed, nDropped, nRadioRestarts, nPublished, temperatureRead(),
    WiFi.status() == WL_CONNECTED ? WiFi.RSSI() : 0, mqttUp ? "true" : "false", ESP.getFreeHeap());
  return b;
}

// ---------- USB console ----------
static void command(String l) {
  l.trim(); if (l.isEmpty()) return;
  if (l == "status") { Serial.println(statusJson()); return; }
  if (l == "reboot") { Serial.println("# rebooting"); delay(200); ESP.restart(); }
  if (l == "show") {
    for (auto &s : settings) Serial.printf("# %s = %s\n", s.key, s.secret ? (s.value.isEmpty() ? "(not set)" : "(set, hidden)") : s.value.c_str());
    return;
  }
  if (l.startsWith("set ")) {
    int sp = l.indexOf(' ', 4); String k = sp < 0 ? l.substring(4) : l.substring(4, sp), v = sp < 0 ? "" : l.substring(sp + 1);
    Setting *s = findSetting(k);
    if (!s) { Serial.println("# unknown setting; try: show"); return; }
#ifdef BOARD_STATION_G2
    if (k == "pps.pin") {
      bool ok = false; for (int p : PPS_PINS) ok |= v.toInt() == p && String(p) == v;
      if (!ok) { Serial.println("# pps.pin: one of 1 2 8 9 10 16 17 18 39 40 41 42"); return; }
    }
#endif
    if (k == "id" && (v.isEmpty() || v.length() > 32 || v.indexOf('/') >= 0 || v.indexOf('#') >= 0 || v.indexOf('+') >= 0)) { Serial.println("# id: 1-32 characters, no / # +"); return; }
    prefs.putString(s->nvs, v); Serial.printf("# %s saved; type reboot to apply\n", k.c_str());   // live value stays put: MQTT holds pointers to it
    return;
  }
  Serial.println("# commands: show | set <name> <value> | status | reboot");
}

void setup() {
  Serial.begin(115200); Serial.setTxTimeoutMs(20);   // never stall when no computer is attached
  if (STATUS_LED >= 0) pinMode(STATUS_LED, OUTPUT);
  prefs.begin("tdoa");
  for (auto &s : settings) s.value = prefs.getString(s.nvs, s.def);
  if (cfg("id").isEmpty()) { char m[16]; uint64_t mac = ESP.getEfuseMac(); snprintf(m, sizeof m, "rx-%02X%02X%02X", (int)(mac >> 24 & 255), (int)(mac >> 32 & 255), (int)(mac >> 40 & 255)); findSetting("id")->value = m; }
  base = cfg("mqtt.prefix") + "/" + cfg("id"); statusTopic = base + "/status";

  pulseQ = xQueueCreate(8, sizeof(uint32_t)); packetQ = xQueueCreate(16, sizeof(Packet)); readyQ = xQueueCreate(32, sizeof(Packet));

#ifdef BOARD_HELTEC_V4   // the V4 powers and resets its own GPS; elsewhere the module just runs from 3V3
  pinMode(GPS_EN, OUTPUT); digitalWrite(GPS_EN, LOW);
  pinMode(GPS_WAKE, OUTPUT); digitalWrite(GPS_WAKE, HIGH);
  pinMode(GPS_RST, OUTPUT); digitalWrite(GPS_RST, LOW); delay(20); digitalWrite(GPS_RST, HIGH);
#endif
  Serial1.setRxBufferSize(1024); Serial1.begin(9600, SERIAL_8N1, GPS_RX, GPS_TX);

  int16_t st;
  while ((st = startRadio()) != RADIOLIB_ERR_NONE) { Serial.printf("# radio did not start, error %d; retrying\n", st); delay(3000); while (Serial.available()) command(Serial.readStringUntil('\n')); }
  xTaskCreatePinnedToCore(radioLoop, "radio", 8192, nullptr, 20, &radioTask, 1);
  startCapture();
  xTaskCreatePinnedToCore(timingLoop, "timing", 8192, nullptr, 10, nullptr, 1);
  startNetwork();
  Serial.println("# MeshCore TDOA receiver " FW_VERSION ", receive only. Type show or status.");
}

void loop() {
  static uint32_t lastStatus; static String line; static Packet p;
  while (xQueueReceive(readyQ, &p, 0) == pdTRUE) emitPacket(p);
  while (mqttUp && !outbox.empty()) {
    if (esp_mqtt_client_publish(mqtt, (base + "/packets").c_str(), outbox.front().c_str(), 0, 0, 0) < 0) break;
    outbox.pop_front(); nPublished++;
  }
  if (millis() - lastStatus > 30000) {
    lastStatus = millis(); String s = statusJson(); Serial.println(s);
    if (mqttUp) esp_mqtt_client_publish(mqtt, statusTopic.c_str(), s.c_str(), 0, 0, 0);   // never retained: it carries the GPS position
  }
  while (Serial.available()) { char c = Serial.read(); if (c == '\n' || c == '\r') { command(line); line = ""; } else if (line.length() < 300) line += c; }
  delay(5);
}
