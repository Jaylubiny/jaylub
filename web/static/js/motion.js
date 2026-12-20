// motion.js: site-wide motion (styles in motion.css). Two parts:
//
// A. window.JaylubMotion: a tiny API page scripts call for interaction animations:
//      JaylubMotion.play(element, "slide-from-right")  -> plays a preset once
//      JaylubMotion.show(element, "pop")              -> unhides with an entrance
//      JaylubMotion.hide(element, "pop-out")          -> exit animation, then hidden=true
//      JaylubMotion.isClosing(element)                -> true while a hide is animating
//    Presets are defined once below (PRESETS). With reduced motion every call is instant.
//    Page scripts should call it as window.JaylubMotion?.play(...) so they keep working
//    if this file is missing.
//
// B. Scroll reveal. How it works:
// 1. Collects reveal targets: known card components, plus top-level content blocks
//    that contain no cards (so nothing animates twice).
// 2. Marks them [data-reveal] and adds html.motion-ready, which hides them until revealed.
// 3. An IntersectionObserver adds .is-revealed when each one scrolls into view, with a
//    small stagger for elements that appear together.
//
// Opt out: put [data-motion-skip] on an element to exclude it and everything inside it.
// Opt in:  put [data-reveal] (or data-reveal="pop") on any element in a template.
(() => {
  const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)");

  // ---------- A. Interaction animation API ----------
  const EASE_OUT = "cubic-bezier(0.2, 0.8, 0.2, 1)";
  const EASE_IN = "cubic-bezier(0.4, 0, 1, 1)";
  // Individual transform properties (translate/scale) so element transforms are untouched.
  const PRESETS = {
    "fade-in": { frames: [{ opacity: 0 }, { opacity: 1 }], duration: 220, easing: EASE_OUT },
    "fade-up": { frames: [{ opacity: 0, translate: "0 12px" }, { opacity: 1, translate: "0 0" }], duration: 320, easing: EASE_OUT },
    "slide-from-right": { frames: [{ opacity: 0, translate: "28px 0" }, { opacity: 1, translate: "0 0" }], duration: 320, easing: EASE_OUT },
    "slide-from-left": { frames: [{ opacity: 0, translate: "-28px 0" }, { opacity: 1, translate: "0 0" }], duration: 320, easing: EASE_OUT },
    pop: { frames: [{ opacity: 0, scale: 0.94 }, { opacity: 1, scale: 1 }], duration: 220, easing: "cubic-bezier(0.34, 1.4, 0.64, 1)" },
    "pop-out": { frames: [{ opacity: 1, scale: 1 }, { opacity: 0, scale: 0.95 }], duration: 150, easing: EASE_IN },
    "fade-out": { frames: [{ opacity: 1 }, { opacity: 0 }], duration: 150, easing: EASE_IN },
  };
  const closing = new WeakMap();

  function canAnimate(element) {
    return Boolean(element && typeof element.animate === "function" && !reduceMotion.matches);
  }

  function play(element, presetName, options = {}) {
    const preset = PRESETS[presetName];
    if (!preset || !canAnimate(element)) return null;
    return element.animate(preset.frames, {
      duration: options.duration ?? preset.duration,
      delay: options.delay ?? 0,
      easing: options.easing ?? preset.easing,
      fill: options.fill ?? "none",
    });
  }

  function cancelHide(element) {
    const animation = closing.get(element);
    if (!animation) return;
    closing.delete(element);
    animation.cancel();
  }

  function show(element, presetName = "pop", options = {}) {
    if (!element) return null;
    cancelHide(element);
    element.hidden = false;
    return play(element, presetName, options);
  }

  function hide(element, presetName = "pop-out", options = {}) {
    if (!element || element.hidden) return Promise.resolve();
    if (closing.has(element)) return closing.get(element).finished.catch(() => {});
    // Hold the last frame so the element can't flash back before `hidden` applies.
    const animation = play(element, presetName, { ...options, fill: "forwards" });
    if (!animation) {
      element.hidden = true;
      return Promise.resolve();
    }
    closing.set(element, animation);
    return animation.finished.then(() => {
      // Only hide if nothing re-opened the element while it was animating out.
      if (closing.get(element) !== animation) return;
      closing.delete(element);
      element.hidden = true;
      animation.cancel(); // drop the held frame so the next show starts clean
    }, () => {});
  }

  window.JaylubMotion = {
    play,
    show,
    hide,
    isClosing: (element) => closing.has(element),
    presets: Object.keys(PRESETS),
  };

  // ---------- B. Scroll reveal ----------
  if (reduceMotion.matches || !("IntersectionObserver" in window)) return;

  // Card-like components used across pages; they reveal individually and stagger.
  const CARD_SELECTOR = [
    ".cards > *",
    ".card",
    ".link-card",
    ".feature-card",
    ".section-panel",
    ".contact-card",
    ".contribution-card",
    ".about-block",
    ".about-text",
    ".about-me",
    ".skill",
    ".activity-panel",
    ".project-section",
    ".warning-box",
    ".wiki-hero",
    ".wiki-box",
    ".doc-card",
    ".info-card",
    ".service-card",
    ".bot-card",
    ".note-card",
  ].join(", ");

  // Interactive app UIs: never hide or re-animate their insides.
  const APP_SELECTOR = ".survivor-shell, .chat-shell, .email-app, .typing-settings, .user-dropdown";

  const STAGGER_MS = 70;
  const MAX_STAGGER_MS = 420;

  function isExcluded(element) {
    return Boolean(element.closest("[data-motion-skip]") || element.parentElement?.closest(APP_SELECTOR));
  }

  function collectTargets(root) {
    const targets = new Set(root.querySelectorAll("[data-reveal]"));

    for (const card of root.querySelectorAll(CARD_SELECTOR)) {
      if (isExcluded(card)) continue;
      // Skip cards nested inside another card; the outer one carries the motion.
      if (card.parentElement?.closest(CARD_SELECTOR)) continue;
      targets.add(card);
    }

    // Top-level content blocks (headings, intros, sections) that hold no cards.
    const container = root.querySelector("body > main > .container") || root.querySelector("body > main");
    if (container) {
      for (const block of container.children) {
        if (block.matches("script, style, template") || isExcluded(block)) continue;
        if (block.matches(CARD_SELECTOR) || block.querySelector(CARD_SELECTOR)) continue;
        targets.add(block);
      }
    }

    const footer = root.querySelector("body > main > .footer");
    if (footer) targets.add(footer);
    return targets;
  }

  function reveal(entries, observer) {
    let batchIndex = 0;
    const visible = entries
      .filter((entry) => entry.isIntersecting)
      // Reading order: group into ~row-sized bands first (tilted cards report slightly
      // different tops), then left to right.
      .sort((a, b) => {
        const rowA = Math.round(a.boundingClientRect.top / 48);
        const rowB = Math.round(b.boundingClientRect.top / 48);
        return rowA - rowB || a.boundingClientRect.left - b.boundingClientRect.left;
      });

    for (const entry of visible) {
      const element = entry.target;
      const delay = Math.min(batchIndex * STAGGER_MS, MAX_STAGGER_MS);
      element.style.setProperty("--reveal-delay", `${delay}ms`);
      element.classList.add("is-revealed");
      observer.unobserve(element);
      batchIndex += 1;
    }
  }

  function init() {
    const targets = collectTargets(document);
    if (!targets.size) return;

    const observer = new IntersectionObserver(reveal, {
      rootMargin: "0px 0px -8% 0px",
      // Any visible pixel counts, so very tall blocks can never get stuck hidden.
      threshold: 0,
    });

    for (const element of targets) {
      if (!element.hasAttribute("data-reveal")) element.setAttribute("data-reveal", "");
      observer.observe(element);
    }
    document.documentElement.classList.add("motion-ready");

    // If the user switches to reduced motion mid-visit, show everything at once.
    reduceMotion.addEventListener("change", (event) => {
      if (!event.matches) return;
      observer.disconnect();
      for (const element of targets) element.classList.add("is-revealed");
    });
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init, { once: true });
  } else {
    init();
  }
})();
