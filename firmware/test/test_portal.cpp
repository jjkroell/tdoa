// Checks the setup hotspot's form rules and page: g++ -std=c++17 -Isrc test/test_portal.cpp
#include "portal.h"
#include <cassert>
#include <cstdio>
#include <fstream>

using namespace portal;
using Form = std::map<std::string, std::string>;
static int fails;
#define CHECK(c) do { if (!(c)) { printf("FAIL line %d: %s\n", __LINE__, #c); fails++; } } while (0)

int main() {
  Changes ch;
  Current fresh;   // nothing saved
  Form good{{"id", "rx-A1B2C3"}, {"ssid", "Home Wi-Fi"}, {"wpass", "hunter22"}, {"uri", "wss://mqtt6.ve7kod.ca:443/mqtt"}, {"mpass", "secret-from-console"}};
  CHECK(check(good, fresh, ch) == "");
  CHECK(ch.id == "rx-A1B2C3" && ch.hasWifiPass && ch.wifiPass == "hunter22" && ch.hasMqttPass);

  // a fresh board needs the broker password
  Form f = good; f["mpass"] = ""; CHECK(check(f, fresh, ch) != "");
  // ids follow the console's rule
  for (const char *bad : {"", "rx/1", "rx#1", "rx+1", "sim-rx1", "has space", "abcdefghijabcdefghijabcdefghijabc"}) { f = good; f["id"] = bad; CHECK(check(f, fresh, ch) != ""); }
  f = good; f["id"] = "  rx-A1B2C3 "; CHECK(check(f, fresh, ch) == "" && ch.id == "rx-A1B2C3");
  // Wi-Fi rules
  f = good; f["ssid"] = ""; CHECK(check(f, fresh, ch) != "");
  f = good; f["wpass"] = "short"; CHECK(check(f, fresh, ch) != "");
  f = good; f["wpass"] = ""; CHECK(check(f, fresh, ch) == "" && ch.hasWifiPass && ch.wifiPass.empty());   // open network
  f = good; f["ssid"] = " spaced "; CHECK(check(f, fresh, ch) == "" && ch.ssid == " spaced ");
  // broker address
  for (const char *bad : {"", "mqtt6.ve7kod.ca", "https://x", "wss://", "wss://a b"}) { f = good; f["uri"] = bad; CHECK(check(f, fresh, ch) != ""); }
  for (const char *ok : {"mqtt://10.0.0.2:1883", "mqtts://x:8883", "ws://x/mqtt"}) { f = good; f["uri"] = ok; CHECK(check(f, fresh, ch) == ""); }

  // already set up: blank passwords keep the saved ones
  Current saved; saved.id = "rx-A1B2C3"; saved.ssid = "Home Wi-Fi"; saved.uri = good["uri"]; saved.wifiPassSet = saved.mqttPassSet = true;
  f = good; f["wpass"] = ""; f["mpass"] = "";
  CHECK(check(f, saved, ch) == "" && !ch.hasWifiPass && !ch.hasMqttPass);
  // a new network with no password typed means an open network, not the old password
  f["ssid"] = "Cabin"; CHECK(check(f, saved, ch) == "" && ch.hasWifiPass && ch.wifiPass.empty());
  // a new id needs its own broker password
  f = good; f["id"] = "rx-OTHER"; f["mpass"] = ""; CHECK(check(f, saved, ch) != "");

  // the page: escaped, and never shows passwords or position
  Current evil; evil.id = "rx-1"; evil.ssid = "\"><script>x()</script>"; evil.wifiPassSet = evil.mqttPassSet = true;
  Health h; h.locked = true; h.sats = 12; h.pulses = 99; h.minutesLeft = 7; h.hw = "V4.3 KCT8103L"; h.fw = "0.1.3";
  std::string pg = page(evil, "wss://mqtt6.ve7kod.ca:443/mqtt", {"<b>net</b>", "Neighbour's"}, h, "<i>msg</i>", false);
  CHECK(pg.find("<script>") == std::string::npos && pg.find("<b>net") == std::string::npos && pg.find("<i>msg") == std::string::npos);
  CHECK(pg.find("&lt;script&gt;") != std::string::npos && pg.find("Neighbour&#39;s") != std::string::npos);
  CHECK(pg.find("hunter22") == std::string::npos && pg.find("Leave blank to keep it") != std::string::npos);
  { std::string text = pg; size_t a = text.find("<style>"), b = text.find("</style>");   // CSS has its own "position"
    CHECK(a != std::string::npos && b != std::string::npos); text.erase(a, b - a);
    CHECK(text.find("atitude") == std::string::npos && text.find("ongitude") == std::string::npos && text.find("osition") == std::string::npos); }   // Health has no position at all
  CHECK(pg.find("about 7 minutes") != std::string::npos && pg.find("time locked, 12 satellites") != std::string::npos);
  Current back = retype(Form{{"id", "rx-9"}, {"ssid", "Cabin"}, {"wpass", "typed-secret"}, {"uri", "wss://x"}}, saved);
  CHECK(back.id == "rx-9" && back.ssid == "Cabin" && back.wifiPassSet);
  CHECK(page(back, "", {}, h, "bad", false).find("typed-secret") == std::string::npos);
  CHECK(esc(std::string("a\x01" "b\n")) == "ab");

  std::string done = page(back, "", {}, h, "joins <x>", true), bad = page(back, "", {}, h, "bad", false);
  CHECK(done.find("class=\"pop\"") != std::string::npos && done.find("joins &lt;x&gt;") != std::string::npos);
  CHECK(bad.find("class=\"pop\"") == std::string::npos && page(back, "", {}, h, "", true).find("class=\"pop\"") == std::string::npos);
  CHECK(wifiWhy(0) == "" && wifiWhy(201).find("not found") != std::string::npos);

  if (getenv("PORTAL_HTML")) {
    std::ofstream(std::string(getenv("PORTAL_HTML")) + "/saved.html") << page(saved, "", {}, h, "The receiver restarts now and joins My Phone. This hotspot will close. Check the console in a minute.", true);   // write example pages to look at in a browser
    std::ofstream(std::string(getenv("PORTAL_HTML")) + "/new.html") << page(Current{"rx-A1B2C3", "", "", false, false}, "wss://mqtt6.ve7kod.ca:443/mqtt",
      {"Home Wi-Fi", "Shaw-5G-Guest", "Neighbour's"}, Health{false, false, true, false, 6, 0, 0, 41, 10, "V4.3 KCT8103L", "0.1.3"}, "", true);
    std::ofstream(std::string(getenv("PORTAL_HTML")) + "/error.html") << page(saved, "", {}, h,
      "A Wi-Fi password is 8-63 characters. Leave it blank for an open network.", false);
  }
  printf(fails ? "%d FAILED\n" : "portal: all checks passed\n", fails);
  return fails != 0;
}
