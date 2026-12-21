"use strict";
// Expand / collapse every question, and open the one a link points at.
(() => {
  const all = () => document.querySelectorAll("details");
  document.getElementById("open-all").addEventListener("click", () => all().forEach((d) => { d.open = true; }));
  document.getElementById("close-all").addEventListener("click", () => document.querySelectorAll("details.q").forEach((d) => { d.open = false; }));
  function openTarget() {
    const id = decodeURIComponent(location.hash.slice(1));
    const el = id && document.getElementById(id);
    if (!el) return;
    for (let d = el.closest("details"); d; d = d.parentElement.closest("details")) d.open = true;
    el.scrollIntoView();
  }
  addEventListener("hashchange", openTarget);
  openTarget();
})();
