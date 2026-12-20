document.addEventListener("DOMContentLoaded", () => {

    let pendingCursorFrame = 0;
    document.addEventListener("mousemove", (e) => {
        const x = `${e.clientX}px`;
        const y = `${e.clientY}px`;

        if (pendingCursorFrame) {
            cancelAnimationFrame(pendingCursorFrame);
        }
        pendingCursorFrame = requestAnimationFrame(() => {
            document.documentElement.style.setProperty("--cursor-x", x);
            document.documentElement.style.setProperty("--cursor-y", y);
            pendingCursorFrame = 0;
        });
    });

    const menu = document.querySelector("[data-user-menu]");
    const button = document.querySelector("[data-user-menu-button]");
    const dropdown = document.querySelector("[data-user-dropdown]");

    if (menu && button && dropdown) {
        // Animations come from motion.js (window.JaylubMotion); without it this is instant.
        const isOpen = () => !dropdown.hidden && !window.JaylubMotion?.isClosing(dropdown);

        const openDropdown = () => {
            if (window.JaylubMotion) window.JaylubMotion.show(dropdown, "pop");
            else dropdown.hidden = false;
            button.setAttribute("aria-expanded", "true");
        };

        const closeDropdown = () => {
            if (!isOpen()) return;
            if (window.JaylubMotion) window.JaylubMotion.hide(dropdown, "pop-out");
            else dropdown.hidden = true;
            button.setAttribute("aria-expanded", "false");
        };

        button.addEventListener("click", () => {
            if (isOpen()) closeDropdown();
            else openDropdown();
        });

        document.addEventListener("click", (event) => {
            if (!menu.contains(event.target)) closeDropdown();
        });

        document.addEventListener("keydown", (event) => {
            if (event.key === "Escape") closeDropdown();
        });
    }
});







// smooth scroll for internal links (optional)
document.querySelectorAll('a[href^="/"]').forEach(link => {
    link.addEventListener("click", () => {
        window.scrollTo({ top: 0, behavior: "smooth" });
    });
});
