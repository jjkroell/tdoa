const { chromium } = require("playwright-core");
const crypto = require("crypto"), fs = require("fs");
const T = process.argv[2], OUT = process.argv[3], B = "http://127.0.0.1:18150";
function totp(secret) {
  const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"; let bits = "";
  for (const c of secret.replace(/\s/g, "")) bits += alpha.indexOf(c).toString(2).padStart(5, "0");
  const key = Buffer.from(bits.match(/.{8}/g).map((b) => parseInt(b, 2)));
  const msg = Buffer.alloc(8); msg.writeBigUInt64BE(BigInt(Math.floor(Date.now() / 30000)));
  const h = crypto.createHmac("sha1", key).update(msg).digest(); const o = h[19] & 15;
  return String((h.readUInt32BE(o) & 0x7fffffff) % 1000000).padStart(6, "0");
}
(async () => {
  const browser = await chromium.launch({ executablePath: "/usr/bin/google-chrome", args: ["--no-sandbox"] });
  const page = await browser.newPage({ viewport: { width: 1500, height: 920 } });
  const errs = [];
  page.on("console", (m) => { if (m.type() === "error" || m.type() === "warning") errs.push(m.type() + ": " + m.text()); });
  page.on("pageerror", (e) => errs.push("pageerror: " + e.message));
  await page.goto(B + "/app/");
  await page.screenshot({ path: OUT + "/01-login.png" });
  const pw = fs.readFileSync(T + "/one-time-password-browser.txt", "utf8").trim();
  await page.fill("#u", "browser"); await page.fill("#p", pw); await page.click("#f-pass button");
  await page.waitForSelector("#f-enroll:not([hidden])");
  await page.waitForFunction(() => document.querySelector("#qr").src.startsWith("data:"));
  await page.screenshot({ path: OUT + "/02-enroll.png" });
  const secret = await page.textContent("#secret");
  await page.fill("#c2", totp(secret)); await page.click("#f-enroll button");
  await page.waitForURL(B + "/app/");
  await page.waitForSelector(".modal-card input");
  await page.screenshot({ path: OUT + "/03-force-password.png" });
  const inputs = await page.$$(".modal-card input");
  const np = "Console-check-" + crypto.randomBytes(6).toString("hex");
  await inputs[0].fill(pw); await inputs[1].fill(np); await inputs[2].fill(np);
  await page.click(".modal-card button[type=submit]");
  await page.waitForSelector("#modal", { state: "hidden" });
  await page.goto(B + "/app/#/admin"); await page.waitForTimeout(1200);
  const start = await page.$("button:text-is('Start')"); if (start) { await start.click(); await page.waitForTimeout(800); }
  await page.screenshot({ path: OUT + "/04-admin.png" });
  await page.goto(B + "/app/#/map"); await page.waitForTimeout(25000);
  await page.screenshot({ path: OUT + "/05-map-sim.png" });
  const dot = await page.$(".node-dot");
  if (dot) {
    await dot.click({ force: true }); await page.waitForTimeout(2500); await page.screenshot({ path: OUT + "/06-node.png" });
    const rows = await page.$$(".ev-row");
    for (const row of rows) { const n = await row.$eval(".n", (e) => +e.textContent); if (n >= 3) { await row.click(); break; } }
    await page.waitForTimeout(2000); await page.screenshot({ path: OUT + "/07-event.png" });
  }
  await page.goto(B + "/app/#/nodes"); await page.waitForTimeout(1500); await page.screenshot({ path: OUT + "/08-nodes.png" });
  await page.goto(B + "/app/#/receivers"); await page.waitForTimeout(1500); await page.screenshot({ path: OUT + "/09-receivers.png" });
  await page.goto(B + "/app/#/events"); await page.waitForTimeout(4000); await page.screenshot({ path: OUT + "/10-timing.png" });
  await page.goto(B + "/app/#/calibrate"); await page.waitForTimeout(1000);
  const run = await page.$("text=Work out offsets"); if (run) { await run.click(); await page.waitForTimeout(1500); }
  await page.screenshot({ path: OUT + "/11-calibrate.png" });
  await page.setViewportSize({ width: 400, height: 820 });
  await page.goto(B + "/app/#/map"); await page.waitForTimeout(3000); await page.screenshot({ path: OUT + "/12-mobile.png" });
  console.log("ERRORS:\n" + errs.join("\n"));
  await browser.close();
})().catch((e) => { console.error("FAILED", e); process.exit(1); });
