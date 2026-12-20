"use strict";

// haze.js: cosmetic interaction for the music app's Haze layer (styles.css, section 3).
// Music-specific twin of the main site's web/static/js/haze.js.
//
//   1. Background field: drifting blur blobs + a cursor light behind everything.
//   2. Imperfection: playlist/upload cards get their own uneven corners and resting tilt.
//   3. Pointer tilt + spotlight: playlist cards lean toward the pointer; song rows and
//      cards get a soft light where the pointer is.
//   4. Magnetic buttons: buttons drift a few px toward the pointer (capped).
//   5. Click ink: a blurred ink blot blooms where you press.
//
// Nothing here touches playback or app state: listeners are passive and never call
// preventDefault or stopPropagation. Only CSSOM style properties are set, which the
// music CSP (style-src 'self') allows. Respects prefers-reduced-motion.
(() => {
  const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)");
  const finePointer = window.matchMedia("(hover: hover) and (pointer: fine)");
  const CARDS = ".playlist-card, .upload-card";
  const TILT_CARDS = ".playlist-card";
  const SPOT = `.song-row, ${CARDS}`;
  const MAGNETIC = ".primary-button, .secondary-button, .account-button, .profile-settings-link, .user-dropdown form button";
  const rand = (min, max) => min + Math.random() * (max - min);
  const cap = (value, max) => Math.max(-max, Math.min(max, value));

  // 1. Background field -------------------------------------------------------------
  const field = document.createElement("div");
  field.className = "haze-field";
  field.setAttribute("aria-hidden", "true");
  for (let i = 0; i < 4; i++) {
    const blob = document.createElement("span");
    blob.className = "haze-blob";
    field.append(blob);
  }
  const light = document.createElement("div");
  light.className = "haze-light";
  light.setAttribute("aria-hidden", "true");
  document.body.prepend(field, light);

  // 2. Imperfection -----------------------------------------------------------------
  function roughenAll() {
    document.querySelectorAll(CARDS).forEach((card) => {
      if (card.dataset.hazeRough) return;
      card.dataset.hazeRough = "1";
      const r = () => Math.round(rand(12, 26));
      card.style.setProperty("--haze-radius", `${r()}px ${r()}px ${r()}px ${r()}px / ${r()}px ${r()}px ${r()}px ${r()}px`);
      card.style.setProperty("--haze-tilt", `${rand(-0.8, 0.8).toFixed(2)}deg`);
    });
    document.querySelectorAll(".view-heading h1, .view-heading h2").forEach((heading) => {
      if (!heading.style.getPropertyValue("--haze-h-tilt")) {
        heading.style.setProperty("--haze-h-tilt", `${rand(-1.1, 0.7).toFixed(2)}deg`);
      }
    });
  }

  roughenAll();
  // Playlist cards are re-rendered by app.js; roughen new ones once per frame.
  let queued = false;
  const main = document.getElementById("main-content");
  if (main) {
    new MutationObserver(() => {
      if (queued) return;
      queued = true;
      requestAnimationFrame(() => { queued = false; roughenAll(); });
    }).observe(main, { childList: true, subtree: true });
  }

  // 3–4. Pointer effects (mouse only) ------------------------------------------------
  let activeCard = null;
  let activeButton = null;
  let lightX = innerWidth / 2;
  let lightY = innerHeight / 3;
  let targetX = lightX;
  let targetY = lightY;
  let lightFrame = 0;

  function moveLight() {
    lightX += (targetX - lightX) * 0.12;
    lightY += (targetY - lightY) * 0.12;
    light.style.translate = `${lightX.toFixed(1)}px ${lightY.toFixed(1)}px`;
    lightFrame = Math.abs(targetX - lightX) + Math.abs(targetY - lightY) > 0.5 ? requestAnimationFrame(moveLight) : 0;
  }

  function releaseCard() {
    if (!activeCard) return;
    activeCard.classList.remove("is-haze-active");
    activeCard.style.removeProperty("--rx");
    activeCard.style.removeProperty("--ry");
    activeCard = null;
  }

  function releaseButton() {
    if (!activeButton) return;
    activeButton.style.removeProperty("--mag-x");
    activeButton.style.removeProperty("--mag-y");
    activeButton = null;
  }

  function releaseAll() {
    releaseCard();
    releaseButton();
    light.classList.remove("is-on");
  }

  function onPointerMove(event) {
    if (event.pointerType !== "mouse" || reduceMotion.matches) return;
    targetX = event.clientX;
    targetY = event.clientY;
    light.classList.add("is-on");
    if (!lightFrame) lightFrame = requestAnimationFrame(moveLight);

    const target = event.target instanceof Element ? event.target : null;

    const spot = target?.closest(SPOT);
    if (spot) {
      const rect = spot.getBoundingClientRect();
      spot.style.setProperty("--mx", `${(((event.clientX - rect.left) / rect.width) * 100).toFixed(1)}%`);
      spot.style.setProperty("--my", `${(((event.clientY - rect.top) / rect.height) * 100).toFixed(1)}%`);
    }

    const card = target?.closest(TILT_CARDS);
    if (card !== activeCard) releaseCard();
    if (card) {
      const rect = card.getBoundingClientRect();
      const px = (event.clientX - rect.left) / rect.width;
      const py = (event.clientY - rect.top) / rect.height;
      const strength = 7 * Math.min(1, 300 / rect.width);
      card.style.setProperty("--rx", `${((px - 0.5) * strength).toFixed(2)}deg`);
      card.style.setProperty("--ry", `${((0.5 - py) * strength).toFixed(2)}deg`);
      card.classList.add("is-haze-active");
      activeCard = card;
    }

    const button = target?.closest(MAGNETIC);
    if (button !== activeButton) releaseButton();
    if (button && !button.disabled) {
      const rect = button.getBoundingClientRect();
      const dx = event.clientX - (rect.left + rect.width / 2);
      const dy = event.clientY - (rect.top + rect.height / 2);
      button.style.setProperty("--mag-x", `${cap(dx * 0.18, 6).toFixed(1)}px`);
      button.style.setProperty("--mag-y", `${cap(dy * 0.28, 4).toFixed(1)}px`);
      activeButton = button;
    }
  }

  function bindPointer() {
    if (finePointer.matches) {
      document.addEventListener("pointermove", onPointerMove, { passive: true });
    } else {
      document.removeEventListener("pointermove", onPointerMove);
      releaseAll();
    }
  }

  bindPointer();
  finePointer.addEventListener?.("change", bindPointer);
  document.addEventListener("pointerout", (event) => {
    if (!event.relatedTarget) releaseAll();
  });
  window.addEventListener("blur", releaseAll);

  // 5. Click ink --------------------------------------------------------------------
  const INKABLE = `a, button, label, summary, ${SPOT}`;
  document.addEventListener("pointerdown", (event) => {
    if (reduceMotion.matches || event.button > 0) return;
    const target = event.target instanceof Element ? event.target : null;
    // Range sliders (seek/volume) are dragged, not clicked: no ink there.
    if (!target || target.matches('input[type="range"]') || !target.closest(INKABLE)) return;
    const ink = document.createElement("span");
    ink.className = "haze-ink";
    ink.setAttribute("aria-hidden", "true");
    ink.style.left = `${event.clientX}px`;
    ink.style.top = `${event.clientY}px`;
    ink.style.rotate = `${Math.round(rand(0, 360))}deg`;
    document.body.append(ink);
    ink.addEventListener("animationend", () => ink.remove(), { once: true });
    setTimeout(() => ink.remove(), 1200);
  }, { passive: true });
})();
