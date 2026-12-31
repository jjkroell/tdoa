// Setup hotspot: the page and the form handling, with no Arduino or ESP code so
// test/test_portal.cpp can run on a PC. main_v4.cpp does the Wi-Fi and HTTP
// (the Arduino web server parses the form; check() gets its fields).
//
// Rules: passwords are write-only (a blank field keeps the saved one and the page never
// shows them); the page shows health only, never the receiver's GPS position, because
// anyone who joins the open hotspot can read it; everything from the air or the form
// (network names, the id) is HTML-escaped.
#pragma once
#include <cctype>
#include <cstdio>
#include <map>
#include <string>
#include <vector>

namespace portal {

inline std::string esc(const std::string &s) {
  std::string o;
  for (char c : s) {
    switch (c) {
      case '&': o += "&amp;"; break;
      case '<': o += "&lt;"; break;
      case '>': o += "&gt;"; break;
      case '"': o += "&quot;"; break;
      case '\'': o += "&#39;"; break;
      default: if ((unsigned char)c >= 32) o += c;   // control characters never reach the page
    }
  }
  return o;
}

inline bool validId(const std::string &v) {
  if (v.empty() || v.size() > 32 || v.rfind("sim-", 0) == 0) return false;
  for (char c : v) if (!(isalnum((unsigned char)c) || c == '_' || c == '.' || c == '-')) return false;
  return true;
}

// What is saved now (secrets only as "set or not").
struct Current {
  std::string id, ssid, uri;
  bool wifiPassSet = false, mqttPassSet = false;
};

// What to save: only fields with has* true change.
struct Changes {
  std::string id, ssid, wifiPass, uri, mqttPass;
  bool hasWifiPass = false, hasMqttPass = false;
};

// Check a submitted form against what is saved. On success fills ch and returns "".
inline std::string check(const std::map<std::string, std::string> &f, const Current &cur, Changes &ch) {
  auto get = [&](const char *k) { auto it = f.find(k); return it == f.end() ? std::string() : it->second; };
  auto trim = [](std::string s) {
    while (!s.empty() && (s.back() == ' ' || s.back() == '\t')) s.pop_back();
    size_t a = 0; while (a < s.size() && (s[a] == ' ' || s[a] == '\t')) a++;
    return s.substr(a);
  };
  ch = Changes();
  ch.id = trim(get("id"));
  ch.ssid = get("ssid");                    // network names may really start or end with spaces
  ch.uri = trim(get("uri"));
  std::string wp = get("wpass"), mp = get("mpass");
  if (!validId(ch.id)) return "The receiver id must be 1-32 letters, digits, . _ or -, and match its login in the console.";
  if (ch.ssid.empty() || ch.ssid.size() > 32) return "Pick or type the Wi-Fi network name (up to 32 characters).";
  if (!wp.empty()) {
    if (wp.size() < 8 || wp.size() > 63) return "A Wi-Fi password is 8-63 characters. Leave it blank for an open network.";
    ch.wifiPass = wp; ch.hasWifiPass = true;
  } else if (ch.ssid != cur.ssid || !cur.wifiPassSet) {
    ch.wifiPass = ""; ch.hasWifiPass = true;  // new network, no password typed: it is an open network
  }
  const char *schemes[] = {"mqtt://", "mqtts://", "ws://", "wss://"};
  bool okScheme = false;
  for (auto s : schemes) okScheme |= ch.uri.rfind(s, 0) == 0 && ch.uri.size() > std::string(s).size();
  if (!okScheme || ch.uri.size() > 200 || ch.uri.find_first_of(" \t\r\n") != std::string::npos)
    return "The broker address starts with wss:// (or mqtts://), as shown in the console.";
  if (!mp.empty()) {
    if (mp.size() > 128) return "That broker password is too long.";
    ch.mqttPass = mp; ch.hasMqttPass = true;
  } else if (!cur.mqttPassSet || ch.id != cur.id) {
    return "Type the broker password from the console (shown once when the receiver was added).";
  }
  return "";
}

// After a rejected form: show what was typed (never the passwords) so nothing has to be retyped.
inline Current retype(const std::map<std::string, std::string> &f, Current cur) {
  auto get = [&](const char *k) { auto it = f.find(k); return it == f.end() ? std::string() : it->second; };
  cur.id = get("id").substr(0, 32); cur.ssid = get("ssid").substr(0, 32); cur.uri = get("uri").substr(0, 200);
  return cur;
}

struct Health {
  bool wifiUp = false, mqttUp = false, fix = false, locked = false;
  int sats = 0, rssi = 0;
  unsigned pulses = 0, rx = 0, minutesLeft = 0;
  std::string hw, fw, wifiWhy;
};

// Plain words for the ESP32's reason code when it could not join the saved network.
inline std::string wifiWhy(int reason) {
  switch (reason) {
    case 0: return "";
    case 201: return "network not found: out of range, or 5 GHz only";
    case 2: case 15: case 202: case 204: return "network found but refused: check the password";
    default: return "could not join (code " + std::to_string(reason) + ")";
  }
}

// The whole page. message: shown escaped; ok: a "Saved" box over the page, otherwise red above the form.
inline std::string page(const Current &cur, const std::string &defaultUri, const std::vector<std::string> &networks,
                        const Health &h, const std::string &message, bool ok) {
  std::string o;
  o.reserve(6000);
  o += "<!DOCTYPE html><html lang=\"en\"><head><meta charset=\"utf-8\">"
       "<meta name=\"viewport\" content=\"width=device-width,initial-scale=1\"><title>TDOA receiver setup</title><style>"
       "*{box-sizing:border-box}body{margin:0;font:16px/1.5 system-ui,sans-serif;background:#0f1419;color:#e6edf3}"
       "main{max-width:480px;margin:0 auto;padding:20px 16px 40px}h1{font-size:24px;margin:0 0 4px}"
       "p.sub{color:#8b98a5;margin:0 0 18px}label{display:block;margin:14px 0 4px;font-weight:600}"
       "input{width:100%;font-size:16px;padding:11px 12px;border-radius:8px;border:1px solid #33414f;background:#161d26;color:#e6edf3}"
       "input:focus{outline:2px solid #4c9bff;outline-offset:1px}small{color:#8b98a5;display:block;margin-top:4px}"
       "button{margin-top:22px;width:100%;min-height:48px;font-size:17px;font-weight:600;border:0;border-radius:10px;background:#4c9bff;color:#fff}"
       ".msg{padding:10px 12px;border-radius:8px;margin:0 0 14px}.pop{position:fixed;inset:0;display:flex;align-items:center;justify-content:center;padding:20px;background:rgba(0,0,0,.8)}"
       ".pop div{max-width:380px;padding:24px;border-radius:14px;background:#12341f;border:2px solid #8be0a6;text-align:center}"
       ".pop b{font-size:28px;color:#8be0a6}.pop p{margin:10px 0 0;font-size:18px}.bad{background:#3a1717;color:#ff9b9b}"
       "dl{display:grid;grid-template-columns:auto 1fr;gap:4px 12px;margin:20px 0 0;padding:12px;border-radius:10px;background:#161d26}"
       "dt{color:#8b98a5}dd{margin:0}a{color:#7fb6ff}</style></head><body><main>";
  o += "<h1>TDOA receiver setup</h1><p class=\"sub\">" + esc(cur.id.empty() ? std::string("receiver") : cur.id);
  if (!h.hw.empty()) o += " &middot; " + esc(h.hw);
  if (!h.fw.empty()) o += " &middot; firmware " + esc(h.fw);
  o += "</p>";
  // Saved: a box over the whole page (plain CSS, the page allows no scripts). The board restarts, so
  // there is nothing left to do here. Errors stay above the form, which has to be corrected.
  if (!message.empty() && ok) o += "<div class=\"pop\" role=\"alertdialog\" aria-labelledby=\"saved\"><div><b id=\"saved\">&#10003; Saved</b><p>" + esc(message) + "</p></div></div>";
  else if (!message.empty()) o += "<p class=\"msg bad\">" + esc(message) + "</p>";
  o += "<form method=\"post\" action=\"/save\" autocomplete=\"off\">";
  o += "<label for=\"ssid\">Wi-Fi network</label><input id=\"ssid\" name=\"ssid\" list=\"nets\" maxlength=\"32\" required value=\"" + esc(cur.ssid) + "\">";
  o += "<datalist id=\"nets\">";
  for (auto &n : networks) o += "<option value=\"" + esc(n) + "\">";
  o += "</datalist><small>2.4 GHz only. Tap the box to pick a network it can hear";
  o += networks.empty() ? std::string(" (none found yet: <a href=\"/\">refresh</a>).") : std::string(", or type the name.");
  o += "</small>";
  o += "<label for=\"wpass\">Wi-Fi password</label><input id=\"wpass\" name=\"wpass\" type=\"password\" maxlength=\"63\">";
  o += cur.wifiPassSet ? "<small>A password is saved. Leave blank to keep it.</small>" : "<small>Leave blank for an open network.</small>";
  o += "<label for=\"id\">Receiver id</label><input id=\"id\" name=\"id\" maxlength=\"32\" required value=\"" + esc(cur.id) + "\">";
  o += "<small>Must match the receiver's login in the console. It is also the broker username.</small>";
  std::string uri = cur.uri.empty() ? defaultUri : cur.uri;
  o += "<label for=\"uri\">Broker address</label><input id=\"uri\" name=\"uri\" maxlength=\"200\" required value=\"" + esc(uri) + "\">";
  o += "<label for=\"mpass\">Broker password</label><input id=\"mpass\" name=\"mpass\" type=\"password\" maxlength=\"128\">";
  o += cur.mqttPassSet ? "<small>A password is saved. Leave blank to keep it.</small>"
                       : "<small>From the console's Receiver added screen.</small>";
  o += "<button type=\"submit\">Save and restart</button></form>";
  char b[120];
  o += "<dl>";
  o += std::string("<dt>Wi-Fi</dt><dd>") + (h.wifiUp ? "connected" : "not connected") + (h.wifiWhy.empty() ? "" : ", " + esc(h.wifiWhy)) + "</dd>";
  if (h.wifiUp) { snprintf(b, sizeof b, "<dt>Signal</dt><dd>%d dBm</dd>", h.rssi); o += b; }
  o += std::string("<dt>Broker</dt><dd>") + (h.mqttUp ? "connected" : "not connected") + "</dd>";
  snprintf(b, sizeof b, "<dt>GPS</dt><dd>%s, %d satellites</dd>", h.locked ? "time locked" : h.fix ? "fix, not locked yet" : "no fix yet", h.sats); o += b;
  snprintf(b, sizeof b, "<dt>Timing pulses</dt><dd>%u</dd><dt>Packets heard</dt><dd>%u</dd>", h.pulses, h.rx); o += b;
  o += "</dl>";
  snprintf(b, sizeof b, "<p class=\"sub\">This hotspot closes in about %u minute%s. To open it again later, hold the BOOT button for 3 seconds.</p>",
           h.minutesLeft, h.minutesLeft == 1 ? "" : "s");
  o += b;
  o += "</main></body></html>";
  return o;
}

}  // namespace portal
