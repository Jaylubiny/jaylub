// CTA button action (only if the page has one; about.html currently doesn't, and the
// missing element used to throw on every load).
document.getElementById("cta-btn")?.addEventListener("click", () => {
    alert("Welcome to Jaylub 🚀");
});

// Scroll animation for about blocks
const blocks = document.querySelectorAll(".about-block");

const observer = new IntersectionObserver(entries => {
    entries.forEach(entry => {
        if (entry.isIntersecting) {
            entry.target.classList.add("visible");
        }
    });
}, {
    threshold: 0.2
});

blocks.forEach(block => {
    observer.observe(block);
});