"use strict";
// Board picker: the board sections and the shared part below them stay hidden until a board is
// chosen (#v4, #l1, ...), then only that board shows. Without JavaScript every board is shown.
(() => {
  const boards = [...document.querySelectorAll("section.board")];
  const picks = [...document.querySelectorAll("a.pick")];
  const hint = document.querySelector(".pick-hint");
  const common = document.querySelector(".common");
  document.documentElement.classList.add("js");
  function show(scroll) {
    const id = decodeURIComponent(location.hash.slice(1));
    const chosen = boards.find((b) => b.id === id);
    document.body.classList.toggle("chosen", !!chosen);
    boards.forEach((b) => { b.hidden = b !== chosen; });
    if (common) common.hidden = !chosen;
    picks.forEach((p) => p.classList.toggle("on", !!chosen && p.dataset.board === id));
    if (hint) hint.textContent = chosen ? "Showing " + chosen.querySelector("h2").textContent + " only. Pick another board to switch."
                                        : "Pick a board to see its firmware and setup steps.";
    if (chosen && scroll) chosen.scrollIntoView({ behavior: "smooth", block: "start" });
    else if (!chosen && id) { const el = document.getElementById(id); if (el) el.scrollIntoView(); }
  }
  addEventListener("hashchange", () => show(true));
  show(false);
})();
