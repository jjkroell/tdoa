"use strict";
(() => {
  const $ = (id) => document.getElementById(id);
  let csrf = "";
  const msg = (t) => { $("msg").textContent = t || ""; };

  async function post(url, body) {
    const r = await fetch(url, {
      method: "POST", credentials: "same-origin",
      headers: { "Content-Type": "application/json", "X-CSRF": csrf },
      body: JSON.stringify(body),
    });
    let j = {};
    try { j = await r.json(); } catch (_) {}
    if (!r.ok) throw new Error(j.error || ("error " + r.status));
    return j;
  }

  function show(id) {
    for (const f of ["f-pass", "f-totp", "f-enroll"]) $(f).hidden = f !== id;
    const first = $(id).querySelector("input");
    if (first) first.focus();
  }

  async function enroll() {
    const r = await fetch("/api/auth/enroll", { credentials: "same-origin" });
    const j = await r.json();
    if (!r.ok) throw new Error(j.error || "could not start setup");
    $("secret").textContent = j.secret.replace(/(.{4})/g, "$1 ").trim();
    if (window.qrcode) {
      const q = window.qrcode(0, "M");
      q.addData(j.uri);
      q.make();
      // Whole-pixel squares and a 4-square white border: scaled or cramped
      // codes are what phone cameras fail on.
      const n = q.getModuleCount();
      const cell = Math.max(3, Math.floor(260 / (n + 8)));
      const img = $("qr");
      img.src = q.createDataURL(cell, cell * 4);
      img.width = img.height = (n + 8) * cell;
    }
    show("f-enroll");
  }

  $("f-pass").addEventListener("submit", async (e) => {
    e.preventDefault();
    msg("");
    const btn = e.submitter; if (btn) btn.disabled = true;
    try {
      const j = await post("/api/auth/login", { username: $("u").value.trim(), password: $("p").value });
      csrf = j.csrf || "";
      $("p").value = "";
      if (j.next === "enroll") await enroll(); else show("f-totp");
    } catch (err) { msg(err.message); }
    finally { if (btn) btn.disabled = false; }
  });

  async function code(input, e) {
    e.preventDefault();
    msg("");
    const btn = e.submitter; if (btn) btn.disabled = true;
    try {
      await post("/api/auth/totp", { code: input.value.replace(/\s/g, "") });
      location.replace("/app/");
    } catch (err) {
      msg(err.message);
      input.value = "";
      if (/sign in again/.test(err.message)) setTimeout(() => location.reload(), 1200);
    } finally { if (btn) btn.disabled = false; }
  }
  $("f-totp").addEventListener("submit", (e) => code($("c"), e));
  $("f-enroll").addEventListener("submit", (e) => code($("c2"), e));

  // Already signed in?
  fetch("/api/auth/me", { credentials: "same-origin" }).then((r) => r.ok ? r.json() : null).then((j) => {
    if (j && j.stage === "full") location.replace("/app/");
  }).catch(() => {});

  // Background: slow expanding wavefronts from a few fixed points.
  const cv = $("bg"), ctx = cv.getContext("2d");
  const reduce = matchMedia("(prefers-reduced-motion: reduce)").matches;
  const pts = [[0.18, 0.3], [0.8, 0.22], [0.66, 0.78], [0.3, 0.82]];
  function frame(t) {
    const w = cv.width = innerWidth * devicePixelRatio, h = cv.height = innerHeight * devicePixelRatio;
    ctx.clearRect(0, 0, w, h);
    const R = Math.hypot(w, h);
    pts.forEach(([x, y], i) => {
      for (let k = 0; k < 4; k++) {
        const ph = ((t / 9000 + i * 0.27 + k / 4) % 1);
        ctx.beginPath();
        ctx.arc(x * w, y * h, ph * R * 0.6, 0, Math.PI * 2);
        ctx.strokeStyle = `rgba(255,181,71,${0.12 * (1 - ph)})`;
        ctx.lineWidth = devicePixelRatio;
        ctx.stroke();
      }
      ctx.beginPath(); ctx.arc(x * w, y * h, 2.5 * devicePixelRatio, 0, Math.PI * 2);
      ctx.fillStyle = "rgba(79,209,197,0.7)"; ctx.fill();
    });
    if (!reduce) requestAnimationFrame(frame);
  }
  requestAnimationFrame(frame);
})();
