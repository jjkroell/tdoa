// MeshCore TDOA receiver for ESP32-S3 boards with an SX1262 and a GPS that gives a 1PPS pulse:
//   - Heltec WiFi LoRa 32 V4 + its L76K GPS (default build)
//   - Seeed XIAO ESP32-S3 + Wio-SX1262 kit + any small GPS module with a PPS pin (-D BOARD_XIAO_S3)
//   - B&Q Station G2 + a GPS on its Grove socket, PPS wired by hand (-D BOARD_STATION_G2)
//   - Heltec WiFi LoRa 32 V3 + a GPS module wired by hand, PPS included (-D BOARD_HELTEC_V3)
// Receive only: nothing in this program transmits on LoRa.
//
// Two hardware-latched times are taken per packet from DIO1:
//   hdr  = LoRa header decoded,  done = whole packet received.
#include <Arduino.h>
#include <Preferences.h>
#include <RadioLib.h>
#include <SPI.h>
#include <WiFi.h>
#include <DNSServer.h>
#include <WebServer.h>
#include <algorithm>
#include <vector>
#include <deque>
#include <driver/mcpwm.h>
#include <mqtt_client.h>
#include "nmea.h"
#include "portal.h"
#include "timebase.h"

// ESP-IDF's built-in root certificates. Arduino ships a header of the same name that hides this one.
extern "C" esp_err_t esp_crt_bundle_attach(void *conf);

#include "version.h"

#if !defined(BOARD_XIAO_S3) && !defined(BOARD_STATION_G2) && !defined(BOARD_HELTEC_V3)
#define BOARD_HELTEC_V4 1
#endif
#if defined(BOARD_STATION_G2) || defined(BOARD_HELTEC_V3)
#define PPS_SETTABLE 1   // PPS is a hand-wired GPIO: set pps.pin to the one used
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
#define PPS_DEFAULT "16"
#elif defined(BOARD_HELTEC_V3)
// Heltec WiFi LoRa 32 V3 (radio pins from MeshCore's heltec_v3 variant; same as the V4, without the V4's
// front-end chip). No GNSS connector: wire a GPS module by hand. Its TX to GPIO47, its RX to GPIO48 (the
// pins MeshCore uses for a V3 GPS), power from Ve (switched 3.3 V, turned on below) or 3V3, and PPS to a
// free GPIO, GPIO33 unless pps.pin says otherwise. Not offered: strapping pins (0 3 45 46), USB (19 20),
// UART0 (43 44), the OLED (17 18 21), LED 35, Vext 36, the battery divider (1 37).
constexpr int LORA_NSS = 8, LORA_SCK = 9, LORA_MOSI = 10, LORA_MISO = 11, LORA_RST = 12, LORA_BUSY = 13, LORA_DIO1 = 14;
constexpr int VEXT_EN = 36;   // LOW = Ve header pin powered
constexpr int GPS_RX = 47, GPS_TX = 48, GPS_PPS = 33;   // RX/TX: ESP32 side; GPS_PPS is the default for pps.pin
constexpr int STATUS_LED = 35;
constexpr bool RX_BOOSTED = true;
constexpr int PPS_PINS[] = {2, 4, 5, 6, 7, 26, 33, 34, 38, 39, 40, 41, 42};
#define PPS_DEFAULT "33"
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
#ifdef PPS_SETTABLE
  {"pps.pin", "ppspin", PPS_DEFAULT, false, ""},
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
#ifdef PPS_SETTABLE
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
#elif defined(BOARD_HELTEC_V3)
static void startFrontEnd(bool) { femName = "Heltec V3"; }    // SX1262 straight to the antenna; DIO2 drives the RF switch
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
static volatile uint32_t gpsBytes, nmeaOk, nmeaBad;   // is the GPS talking at all? (no bytes = no power or wiring, bytes but no fix = no sky)
static volatile uint32_t lastPer;   // timer ticks between the last two pulses: the console's crystal figure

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
      static uint32_t prevCap; if (prevCap) lastPer = cap - prevCap; prevCap = cap;
      tb.addPulse(cap); pulses++;
      if (STATUS_LED >= 0 && tb.locked(nowCap())) { digitalWrite(STATUS_LED, HIGH); ledAt = millis(); }   // one blink a second = time is good
    }
    while (Serial1.available()) {
      auto got = gps.feed(Serial1.read()); gpsBytes++;
      if (got == Nmea::RMC && gps.valid) tb.label(gps.utc, nowCap());
      if (got == Nmea::GGA && gps.quality && gps.hdop < 3) { sLat += gps.lat; sLon += gps.lon; sAlt += gps.alt; n++; }
    }
    nmeaOk = gps.sentences; nmeaBad = gps.badChecksums;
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

static volatile uint8_t wifiFail;                // why the last try to join failed (0 = no failure since it last joined)

static void startNetwork() {
  if (cfg("wifi.ssid").isEmpty()) return;
  WiFi.onEvent([](WiFiEvent_t, WiFiEventInfo_t i) {
    uint8_t why = i.wifi_sta_disconnected.reason;
    if (why == WIFI_REASON_ASSOC_LEAVE) return;            // we left on purpose
    if (why != wifiFail) Serial.printf("# Wi-Fi: not joined, reason %u (%s)\n", why, WiFi.disconnectReasonName((wifi_err_reason_t)why));
    wifiFail = why; }, ARDUINO_EVENT_WIFI_STA_DISCONNECTED);
  WiFi.onEvent([](WiFiEvent_t, WiFiEventInfo_t) { wifiFail = 0; }, ARDUINO_EVENT_WIFI_STA_GOT_IP);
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

// ---------- board health ----------
static uint32_t bootCount;
static const char *resetReason() {
  switch (esp_reset_reason()) {
    case ESP_RST_POWERON: return "power on";
    case ESP_RST_EXT: return "reset pin";
    case ESP_RST_SW: return "restart";            // settings saved, or the reboot command
    case ESP_RST_PANIC: return "crash";
    case ESP_RST_INT_WDT: case ESP_RST_TASK_WDT: case ESP_RST_WDT: return "watchdog";
    case ESP_RST_BROWNOUT: return "brownout";     // supply dipped too low: weak battery or cable
    case ESP_RST_DEEPSLEEP: return "deep sleep";
    default: return "other";                      // includes a reset over USB
  }
}

#if defined(BOARD_HELTEC_V4) || defined(BOARD_HELTEC_V3)
// Battery through the board's 390k/100k divider on GPIO1, which GPIO37 switches on (pins from MeshCore's
// heltec_v4 and heltec_v3 variants). The V4 switches on HIGH; V3 revisions differ, so read the idle level first.
constexpr int BATT_ADC = 1, BATT_CTRL = 37;
static bool battOn = true;
static void startBattery() {
#ifdef BOARD_HELTEC_V3
  pinMode(BATT_CTRL, INPUT); delay(2); battOn = !digitalRead(BATT_CTRL);
#endif
  pinMode(BATT_CTRL, OUTPUT); digitalWrite(BATT_CTRL, !battOn);
}
static float batteryVolts() {
  digitalWrite(BATT_CTRL, battOn); delay(10);
  uint32_t mv = 0; for (int i = 0; i < 8; i++) mv += analogReadMilliVolts(BATT_ADC);
  digitalWrite(BATT_CTRL, !battOn);
  return mv / 8 * 4.9f / 1000;
}
static String batteryJson() { return ",\"batt\":" + String(batteryVolts(), 2); }
#else
static void startBattery() {}                     // no battery measurement on the XIAO kit or the Station G2
static String batteryJson() { return ""; }
#endif

static String statusJson() {
  portENTER_CRITICAL(&mux); TimeState t = ts; portEXIT_CRITICAL(&mux);
  char b[1100]; snprintf(b, sizeof b,
    "{\"t\":\"status\",\"id\":\"%s\",\"fw\":\"" FW_VERSION "\",\"hw\":\"%s\",\"radio\":\"%s,%s,%s,%s\",\"up\":%lu,\"utc\":%u,\"locked\":%s,\"fix\":%s,"
    "\"sats\":%d,\"hdop\":%.1f,\"lat\":%.7f,\"lon\":%.7f,\"alt\":%.1f,\"npos\":%u,\"pulses\":%u,\"badpps\":%u,\"badsec\":%u,"
    "\"rx\":%u,\"crc\":%u,\"noedge\":%u,\"nohdr\":%u,\"untimed\":%u,\"dropped\":%u,\"restarts\":%u,\"sent\":%u,\"tc\":%.1f,\"wifi\":%d,\"mqtt\":%s,\"heap\":%u,\"hz\":%lu,\"lastper\":%lu,"
    "\"gpsbytes\":%u,\"nmea\":%u,\"nmeabad\":%u,\"reset\":\"%s\",\"boots\":%u%s}",
    jsonText(cfg("id")).c_str(), femName, cfg("radio.freq").c_str(), cfg("radio.bw").c_str(), cfg("radio.sf").c_str(), cfg("radio.cr").c_str(),
    millis() / 1000, t.utc, t.locked ? "true" : "false", t.fix ? "true" : "false", t.sats, t.hdop, t.lat, t.lon, t.alt, t.posCount, t.pulses, t.bad, t.mismatch,
    nRx, nCrc, nNoEdge, nNoHdr, nUntimed, nDropped, nRadioRestarts, nPublished, temperatureRead(),
    WiFi.status() == WL_CONNECTED ? WiFi.RSSI() : 0, mqttUp ? "true" : "false", ESP.getFreeHeap(),
    (unsigned long)Timebase::HZ, (unsigned long)lastPer, gpsBytes, nmeaOk, nmeaBad, resetReason(), bootCount, batteryJson().c_str());
  return b;
}

// ---------- setup hotspot (Wi-Fi only; nothing here touches LoRa) ----------
// Opens when no Wi-Fi is saved, when BOOT is held for 3 s, on the USB command "setup", or once
// per boot when the saved Wi-Fi can't be reached: 1 minute after power-up if it has not joined yet
// (field use, away from home), or 10 minutes after losing a network it had joined. Open network, closes after
// 10 minutes. The page never shows passwords or the GPS position (see portal.h).
constexpr int SETUP_BUTTON = 0;                  // BOOT on every ESP32-S3 board (held at power-up it means "flash")
constexpr uint32_t PORTAL_MS = 600000, WIFI_LOST_MS = 600000, WIFI_FIRST_MS = 60000;
static const char *DEFAULT_URI = "wss://mqtt6.ve7kod.ca:443/mqtt";
static WebServer web(80); static DNSServer dns;
static bool portalOn, portalOffered; static uint32_t portalAt, restartAt;
static std::vector<std::string> nets;

static portal::Current portalCurrent() {
  portal::Current c; c.id = cfg("id").c_str(); c.ssid = cfg("wifi.ssid").c_str(); c.uri = cfg("mqtt.uri").c_str();
  c.wifiPassSet = !cfg("wifi.pass").isEmpty(); c.mqttPassSet = !cfg("mqtt.pass").isEmpty();
  return c;
}

static void portalSend(int code, const std::string &message, bool ok, const portal::Current &cur) {
  portENTER_CRITICAL(&mux); TimeState t = ts; portEXIT_CRITICAL(&mux);
  portal::Health h;   // health only: no position
  h.wifiUp = WiFi.status() == WL_CONNECTED; h.rssi = h.wifiUp ? WiFi.RSSI() : 0; h.mqttUp = mqttUp;
  if (!h.wifiUp) h.wifiWhy = portal::wifiWhy(wifiFail);
  h.fix = t.fix; h.locked = t.locked; h.sats = t.sats; h.pulses = t.pulses; h.rx = nRx; h.hw = femName; h.fw = FW_VERSION;
  uint32_t used = millis() - portalAt; h.minutesLeft = used >= PORTAL_MS ? 0 : (PORTAL_MS - used + 59999) / 60000;
  web.sendHeader("Cache-Control", "no-store");
  web.sendHeader("X-Frame-Options", "DENY");
  web.sendHeader("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'");
  std::string body = portal::page(cur, DEFAULT_URI, nets, h, message, ok);
  uint32_t t0 = millis();
  web.send(code, "text/html; charset=utf-8", body.c_str());
  Serial.printf("# setup hotspot: sent the page, %u bytes in %lu ms, phone %s\n", (unsigned)body.size(),
                (unsigned long)(millis() - t0), web.client().connected() ? "still connected" : "gone");
}

static bool portalHost() { return web.hostHeader() == WiFi.softAPIP().toString(); }
static void portalRedirect() { web.sendHeader("Location", "http://" + WiFi.softAPIP().toString() + "/"); web.send(302, "text/plain", ""); }

static void portalSave() {
  if (!portalHost()) { portalRedirect(); return; }      // only the page we served may post here
  std::map<std::string, std::string> f;
  for (int i = 0; i < web.args(); i++) f[web.argName(i).c_str()] = web.arg(i).c_str();
  portal::Changes ch; std::string err = portal::check(f, portalCurrent(), ch);
  if (!err.empty()) { portalSend(400, err, false, portal::retype(f, portalCurrent())); return; }
  prefs.putString("id", ch.id.c_str()); prefs.putString("muser", ch.id.c_str());
  prefs.putString("ssid", ch.ssid.c_str()); prefs.putString("uri", ch.uri.c_str());
  if (ch.hasWifiPass) prefs.putString("wpass", ch.wifiPass.c_str());
  if (ch.hasMqttPass) prefs.putString("mpass", ch.mqttPass.c_str());
  Serial.printf("# setup hotspot: settings saved (Wi-Fi %s); restarting\n", ch.ssid.c_str());
  portalSend(200, "The receiver restarts now and joins " + ch.ssid + ". This hotspot will close. Check the console in a minute.", true, portal::retype(f, portalCurrent()));
  restartAt = millis() | 1;
}

// Networks from a finished scan, strongest first, names once, at most 20.
static void collectNets(int n) {
  if (n < 0) return;
  std::vector<std::pair<int, std::string>> found;
  for (int i = 0; i < n; i++) {
    std::string s = WiFi.SSID(i).c_str(); if (s.empty()) continue;
    auto it = std::find_if(found.begin(), found.end(), [&](const std::pair<int, std::string> &x) { return x.second == s; });
    if (it == found.end()) found.push_back({WiFi.RSSI(i), s}); else it->first = std::max(it->first, (int)WiFi.RSSI(i));
  }
  std::sort(found.begin(), found.end(), [](const std::pair<int, std::string> &a, const std::pair<int, std::string> &b) { return a.first > b.first; });
  nets.clear(); for (auto &x : found) if (nets.size() < 20) nets.push_back(x.second);
  WiFi.scanDelete();
}

static void openPortal(const char *why) {
  if (restartAt) return;
  if (portalOn) { portalAt = millis(); Serial.println("# setup hotspot: another 10 minutes"); return; }
  String name = "TDOA-" + cfg("id"); if (name.length() > 32) name = name.substring(0, 32);
  // List the networks BEFORE the hotspot starts: a scan hops channels and, with the hotspot up,
  // knocks the phone off it or stops it getting an address (first V4, 23 Dec: page never loaded).
  if (WiFi.getMode() == WIFI_OFF) WiFi.mode(WIFI_STA);
  WiFi.mode(WiFi.getMode() == WIFI_AP ? WIFI_AP_STA : WiFi.getMode());
  // While the saved network is missing, stop trying to join it until the hotspot closes: a scan is
  // refused during a join (the list came up empty), and the retries would pull the hotspot off its channel.
  if (WiFi.status() != WL_CONNECTED) { WiFi.setAutoReconnect(false); WiFi.disconnect(); delay(100); }
  int found = WiFi.scanNetworks(false);
  if (found < 0) { delay(500); found = WiFi.scanNetworks(false); }
  Serial.printf("# setup hotspot: scan found %d networks\n", found);
  collectNets(found);
  WiFi.mode(cfg("wifi.ssid").isEmpty() ? WIFI_AP : WIFI_AP_STA);
  WiFi.softAPConfig(IPAddress(192, 168, 4, 1), IPAddress(192, 168, 4, 1), IPAddress(255, 255, 255, 0));
  if (!WiFi.softAP(name.c_str())) { Serial.println("# setup hotspot did not start"); return; }
  dns.setErrorReplyCode(DNSReplyCode::NoError); dns.start(53, "*", WiFi.softAPIP());   // every name -> this page
  static bool routes;
  if (!routes) { routes = true;
    web.on("/", HTTP_GET, [] { if (!portalHost()) { portalRedirect(); return; }
                               Serial.println("# setup hotspot: page opened");
                               portalSend(200, "", true, portalCurrent()); });
    web.on("/save", HTTP_POST, portalSave);
    web.onNotFound([] {                                   // phones' captive-portal checks land here and open the page
      Serial.printf("# setup hotspot: %s%s -> setup page\n", web.hostHeader().c_str(), web.uri().c_str());
      portalRedirect(); });
    WiFi.onEvent([](WiFiEvent_t, WiFiEventInfo_t) { Serial.println("# setup hotspot: a phone joined"); }, ARDUINO_EVENT_WIFI_AP_STACONNECTED);
    WiFi.onEvent([](WiFiEvent_t, WiFiEventInfo_t i) {
      Serial.printf("# setup hotspot: gave the phone %s\n", IPAddress(i.wifi_ap_staipassigned.ip.addr).toString().c_str()); }, ARDUINO_EVENT_WIFI_AP_STAIPASSIGNED);
  }
  web.begin();
  portalOn = true; portalOffered = true; portalAt = millis();
  Serial.printf("# setup hotspot %s open for 10 minutes (%s): join it, then open http://%s\n", name.c_str(), why, WiFi.softAPIP().toString().c_str());
}

static void closePortal() {
  web.stop(); dns.stop(); WiFi.softAPdisconnect(true);
  WiFi.mode(cfg("wifi.ssid").isEmpty() ? WIFI_OFF : WIFI_STA);
  if (!cfg("wifi.ssid").isEmpty()) {
    WiFi.setAutoReconnect(true);
    if (WiFi.status() != WL_CONNECTED) WiFi.begin(cfg("wifi.ssid").c_str(), cfg("wifi.pass").c_str());
  }
  portalOn = false; nets.clear();
  Serial.println("# setup hotspot closed (hold BOOT 3 s or type setup to open it again)");
}

static void portalLoop() {
  static uint32_t downSince, heldSince; static bool joined;
  if (digitalRead(SETUP_BUTTON) == LOW) { if (!heldSince) heldSince = millis() | 1; else if (heldSince != 1 && millis() - heldSince > 3000) { openPortal("BOOT held"); heldSince = 1; } }
  else heldSince = 0;                                   // 1 = already acted on this press
  if (!cfg("wifi.ssid").isEmpty() && WiFi.status() != WL_CONNECTED) {
    if (!downSince) downSince = millis() | 1;
    else if (!portalOffered && millis() - downSince > (joined ? WIFI_LOST_MS : WIFI_FIRST_MS)) openPortal(joined ? "Wi-Fi lost for 10 minutes" : "saved Wi-Fi not found");
  } else { downSince = 0; if (WiFi.status() == WL_CONNECTED) joined = true; }
  if (portalOn) {
    dns.processNextRequest(); web.handleClient();
    if (!restartAt && millis() - portalAt > PORTAL_MS) closePortal();
  }
  if (restartAt && millis() - restartAt > 1500) ESP.restart();   // time for the reply to reach the phone
}

// ---------- USB console ----------
static void command(String l) {
  l.trim(); if (l.isEmpty()) return;
  if (l == "status") { Serial.println(statusJson()); return; }
  if (l == "setup") { openPortal("USB command"); return; }
  if (l == "reboot") { Serial.println("# rebooting"); delay(200); ESP.restart(); }
  if (l == "webtest") {   // fetch our own setup page from a separate task (the loop keeps serving)
    xTaskCreate([](void *) {
      WiFiClient c; uint32_t t0 = millis(); size_t n = 0; String first;
      if (!c.connect(WiFi.softAPIP(), 80, 3000)) Serial.println("# webtest: could not connect to port 80");
      else {
        c.print("GET / HTTP/1.1\r\nHost: 192.168.4.1\r\nConnection: close\r\n\r\n");
        while ((c.connected() || c.available()) && millis() - t0 < 8000) {
          while (c.available()) { char ch = c.read(); if (n < 40 && ch != '\r' && ch != '\n') first += ch; n++; }
          delay(5);
        }
        Serial.printf("# webtest: %u bytes in %lu ms, starts \"%s\"\n", (unsigned)n, (unsigned long)(millis() - t0), first.c_str());
      }
      vTaskDelete(nullptr);
    }, "webtest", 6144, nullptr, 1, nullptr);
    return;
  }
  if (l == "show") {
    for (auto &s : settings) Serial.printf("# %s = %s\n", s.key, s.secret ? (s.value.isEmpty() ? "(not set)" : "(set, hidden)") : s.value.c_str());
    return;
  }
  if (l.startsWith("set ")) {
    int sp = l.indexOf(' ', 4); String k = sp < 0 ? l.substring(4) : l.substring(4, sp), v = sp < 0 ? "" : l.substring(sp + 1);
    Setting *s = findSetting(k);
    if (!s) { Serial.println("# unknown setting; try: show"); return; }
#ifdef PPS_SETTABLE
    if (k == "pps.pin") {
      bool ok = false; for (int p : PPS_PINS) ok |= v.toInt() == p && String(p) == v;
      if (!ok) { Serial.print("# pps.pin: one of"); for (int p : PPS_PINS) Serial.printf(" %d", p); Serial.println(); return; }
    }
#endif
    if (k == "id" && (v.isEmpty() || v.length() > 32 || v.indexOf('/') >= 0 || v.indexOf('#') >= 0 || v.indexOf('+') >= 0)) { Serial.println("# id: 1-32 characters, no / # +"); return; }
    prefs.putString(s->nvs, v); Serial.printf("# %s saved; type reboot to apply\n", k.c_str());   // live value stays put: MQTT holds pointers to it
    return;
  }
  Serial.println("# commands: show | set <name> <value> | status | setup | webtest | reboot");
}

void setup() {
  Serial.begin(115200);
#if ARDUINO_USB_CDC_ON_BOOT
  Serial.setTxTimeoutMs(20);   // native USB: never stall when no computer is attached (the V3's USB-serial chip never does)
#endif
  if (STATUS_LED >= 0) pinMode(STATUS_LED, OUTPUT);
  pinMode(SETUP_BUTTON, INPUT_PULLUP);
  prefs.begin("tdoa");
  bootCount = prefs.getUInt("boots", 0) + 1; prefs.putUInt("boots", bootCount);
  startBattery();
  for (auto &s : settings) s.value = prefs.getString(s.nvs, s.def);
  if (cfg("id").isEmpty()) { char m[16]; uint64_t mac = ESP.getEfuseMac(); snprintf(m, sizeof m, "rx-%02X%02X%02X", (int)(mac >> 24 & 255), (int)(mac >> 32 & 255), (int)(mac >> 40 & 255)); findSetting("id")->value = m; }
  base = cfg("mqtt.prefix") + "/" + cfg("id"); statusTopic = base + "/status";

  pulseQ = xQueueCreate(8, sizeof(uint32_t)); packetQ = xQueueCreate(16, sizeof(Packet)); readyQ = xQueueCreate(32, sizeof(Packet));

#ifdef BOARD_HELTEC_V4   // the V4 powers and resets its own GPS; elsewhere the module just runs from 3V3
  pinMode(GPS_EN, OUTPUT); digitalWrite(GPS_EN, LOW);
  pinMode(GPS_WAKE, OUTPUT); digitalWrite(GPS_WAKE, HIGH);
  pinMode(GPS_RST, OUTPUT); digitalWrite(GPS_RST, LOW); delay(20); digitalWrite(GPS_RST, HIGH);
#endif
#ifdef BOARD_HELTEC_V3
  pinMode(VEXT_EN, OUTPUT); digitalWrite(VEXT_EN, LOW); delay(20);   // power the Ve pin, in case the GPS runs from it
#endif
  Serial1.setRxBufferSize(1024); Serial1.begin(9600, SERIAL_8N1, GPS_RX, GPS_TX);

  int16_t st;
  while ((st = startRadio()) != RADIOLIB_ERR_NONE) { Serial.printf("# radio did not start, error %d; retrying\n", st); delay(3000); while (Serial.available()) command(Serial.readStringUntil('\n')); }
  xTaskCreatePinnedToCore(radioLoop, "radio", 8192, nullptr, 20, &radioTask, 1);
  startCapture();
  xTaskCreatePinnedToCore(timingLoop, "timing", 8192, nullptr, 10, nullptr, 1);
  startNetwork();
  Serial.println("# MeshCore TDOA receiver " FW_VERSION ", receive only. Type show or status.");
  if (cfg("wifi.ssid").isEmpty()) openPortal("no Wi-Fi saved");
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
  portalLoop();
  while (Serial.available()) { char c = Serial.read(); if (c == '\n' || c == '\r') { command(line); line = ""; } else if (line.length() < 300) line += c; }
  delay(5);
}
