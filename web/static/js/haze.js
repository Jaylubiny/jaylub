// haze.js: cosmetic interaction for the "Haze" design layer (haze.css).
//
//   1. Background field: injects the drifting blur blobs and the cursor light.
//   2. Imperfection: gives every card its own uneven corners and resting tilt.
//   3. Card tilt + spotlight: cards lean toward the pointer, a soft light follows it.
//   4. Magnetic buttons: primary buttons drift a few px toward the pointer.
//   5. Click ink: a blurred ink blot blooms where you press.
//
// Nothing here changes behavior: no listeners call preventDefault or stop propagation.
// The Jaylive game (.survivor-shell) is skipped everywhere. Respects reduced motion.
(() => {
  const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)");
  const finePointer = window.matchMedia("(hover: hover) and (pointer: fine)");
  const GAME = ".survivor-shell";

  // Keep in sync with the card list in haze.css (section 5).
  const HAZE_CARDS = [
    ".cards > *", ".card", ".link-card", ".feature-card", ".section-panel", ".contact-card",
    ".contribution-card", ".about-block", ".about-text", ".about-me", ".skill",
    ".activity-panel", ".project-section", ".wiki-hero", ".wiki-box",
    ".doc-card", ".info-card", ".service-card", ".bot-card", ".note-card",
  ].map((s) => `body > main ${s}`).join(", ");

  const MAGNETIC = [
    ".action-button", ".btn", ".home-button", ".login-submit", ".chat-form button",
    ".card button", 'button[type="submit"]', 'button[type="button"]', ".profile-settings-link",
  ].join(", ");

  const rand = (min, max) => min + Math.random() * (max - min);
  const isGame = (el) => Boolean(el.closest(GAME));

  // 1. Background field --------------------------------------------------------------
  const field = document.createElement("div");
  field.className = "haze-field";
  field.setAttribute("aria-hidden", "true");
  field.innerHTML = '<span class="haze-blob"></span>'.repeat(4);
  const light = document.createElement("div");
  light.className = "haze-light";
  light.setAttribute("aria-hidden", "true");
  document.body.prepend(field, light);

  // 2. Imperfection ------------------------------------------------------------------
  function roughen(card) {
    if (card.dataset.hazeRough || isGame(card)) return;
    card.dataset.hazeRough = "1";
    const r = () => Math.round(rand(14, 30));
    card.style.setProperty("--haze-radius", `${r()}px ${r()}px ${r()}px ${r()}px / ${r()}px ${r()}px ${r()}px ${r()}px`);
    // Big panels stay nearly straight; small cards may lean a bit more.
    const maxTilt = card.offsetWidth > 520 ? 0.25 : 0.9;
    card.style.setProperty("--haze-tilt", `${rand(-maxTilt, maxTilt).toFixed(2)}deg`);
  }

  function roughenAll() {
    document.querySelectorAll(HAZE_CARDS).forEach(roughen);
    document.querySelectorAll("body > main h1, body > main h2").forEach((h) => {
      if (!h.style.getPropertyValue("--haze-h-tilt") && !isGame(h)) {
        h.style.setProperty("--haze-h-tilt", `${rand(-1.1, 0.7).toFixed(2)}deg`);
      }
    });
  }

  roughenAll();
  // Pages render some cards later (chat, email, wiki lists): roughen those too.
  let roughenQueued = false;
  new MutationObserver(() => {
    if (roughenQueued) return;
    roughenQueued = true;
    requestAnimationFrame(() => { roughenQueued = false; roughenAll(); });
  }).observe(document.querySelector("body > main") || document.body, { childList: true, subtree: true });

  // 3–4. Pointer-driven effects (desktop pointers only) -------------------------------
  let activeCard = null;
  let activeButton = null;
  let lightX = innerWidth / 2, lightY = innerHeight / 3, targetX = lightX, targetY = lightY;
  let lightFrame = 0;

  function moveLight() {
    lightX += (targetX - lightX) * 0.12;
    lightY += (targetY - lightY) * 0.12;
    light.style.translate = `${lightX.toFixed(1)}px ${lightY.toFixed(1)}px`;
    lightFrame = Math.abs(targetX - lightX) + Math.abs(targetY - lightY) > 0.5
      ? requestAnimationFrame(moveLight) : 0;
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

  function onPointerMove(event) {
    if (event.pointerType !== "mouse" || reduceMotion.matches) return;
    targetX = event.clientX;
    targetY = event.clientY;
    light.classList.add("is-on");
    if (!lightFrame) lightFrame = requestAnimationFrame(moveLight);

    const target = event.target instanceof Element ? event.target : null;
    const card = target?.closest(HAZE_CARDS);
    if (card !== activeCard) releaseCard();
    if (card && !isGame(card)) {
      const rect = card.getBoundingClientRect();
      const px = (event.clientX - rect.left) / rect.width;
      const py = (event.clientY - rect.top) / rect.height;
      card.style.setProperty("--mx", `${(px * 100).toFixed(1)}%`);
      card.style.setProperty("--my", `${(py * 100).toFixed(1)}%`);
      // Cards holding form fields don't tilt (typing on a moving surface is awful),
      // and wide panels tilt less than small cards.
      if (!card.querySelector("input, textarea, select")) {
        const strength = 6 * Math.min(1, 340 / rect.width);
        card.style.setProperty("--rx", `${((px - 0.5) * strength).toFixed(2)}deg`);
        card.style.setProperty("--ry", `${((0.5 - py) * strength).toFixed(2)}deg`);
        card.classList.add("is-haze-active");
      }
      activeCard = card;
    }

    const button = target?.closest(MAGNETIC);
    if (button !== activeButton) releaseButton();
    if (button && !isGame(button) && !button.classList.contains("profile-button") && !button.disabled) {
      const rect = button.getBoundingClientRect();
      const dx = event.clientX - (rect.left + rect.width / 2);
      const dy = event.clientY - (rect.top + rect.height / 2);
      // Capped so wide buttons (dropdown Settings/Logout) never slide out of their menu.
      const cap = (v, max) => Math.max(-max, Math.min(max, v));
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
      releaseCard();
      releaseButton();
      light.classList.remove("is-on");
    }
  }

  bindPointer();
  finePointer.addEventListener?.("change", bindPointer);
  // The pointer left the window (pointerout with no element to go to).
  document.addEventListener("pointerout", (event) => {
    if (event.relatedTarget) return;
    releaseCard();
    releaseButton();
    light.classList.remove("is-on");
  });
  window.addEventListener("blur", () => { releaseCard(); releaseButton(); });

  // 5. Click ink -----------------------------------------------------------------------
  const INKABLE = `a, button, [role="button"], label, summary, ${HAZE_CARDS}`;
  document.addEventListener("pointerdown", (event) => {
    if (reduceMotion.matches || event.button > 0) return;
    const target = event.target instanceof Element ? event.target : null;
    if (!target || isGame(target) || !target.closest(INKABLE)) return;
    const ink = document.createElement("span");
    ink.className = "haze-ink";
    ink.setAttribute("aria-hidden", "true");
    ink.style.left = `${event.clientX}px`;
    ink.style.top = `${event.clientY}px`;
    ink.style.rotate = `${Math.round(rand(0, 360))}deg`;
    document.body.append(ink);
    ink.addEventListener("animationend", () => ink.remove(), { once: true });
    setTimeout(() => ink.remove(), 1200); // safety net if animations are throttled
  }, { passive: true });
})();
