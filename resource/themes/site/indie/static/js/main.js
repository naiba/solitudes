function ready(fn) {
    if (document.readyState != 'loading') {
        fn();
    } else {
        document.addEventListener('DOMContentLoaded', fn);
    }
}

/**
 * Whether the painted palette is dark. Reads the resolved page background so it
 * holds for the device preference and for a visitor's choice alike.
 */
function isDarkPalette() {
    const channels = getComputedStyle(document.body).backgroundColor.match(/\d+(\.\d+)?/g) || [];
    if (channels.length < 3) return false;
    return 0.2126 * channels[0] + 0.7152 * channels[1] + 0.0722 * channels[2] < 128;
}

/**
 * Colour scheme: follow the device, or stay light or dark. The choice lives in
 * the cross-theme solitudes_theme key, which header.html applies before paint.
 */
ready(function () {
    const choices = document.querySelectorAll('[data-theme-choice]');
    if (!choices.length) return;
    function current() {
        try {
            const stored = localStorage.getItem('solitudes_theme');
            return stored === 'light' || stored === 'dark' ? stored : 'auto';
        } catch (_) { return 'auto'; }
    }
    function render(scheme) {
        const root = document.documentElement;
        root.classList.toggle('dark', scheme === 'dark');
        root.classList.toggle('light', scheme === 'light');
        choices.forEach(function (choice) {
            choice.setAttribute('aria-pressed', String(choice.dataset.themeChoice === scheme));
        });
    }
    render(current());
    choices.forEach(function (choice) {
        choice.addEventListener('click', function () {
            try { localStorage.setItem('solitudes_theme', choice.dataset.themeChoice); } catch (_) { /* Session-only when storage is blocked. */ }
            render(choice.dataset.themeChoice);
        });
    });
    // Another tab (or the admin workspace) may change the shared preference.
    window.addEventListener('storage', function (event) {
        if (event.key === 'solitudes_theme') render(current());
    });
});

/**
 * The Webmention form posts to the site's own endpoint. Without script it is a
 * plain form; with script the answer is shown in place instead of a bare page.
 */
ready(function () {
    const form = document.querySelector('[data-testid="webmention-form"]');
    if (!form) return;
    const status = form.querySelector('[role="status"]');
    const button = form.querySelector('button[type="submit"]');
    form.addEventListener('submit', function (event) {
        event.preventDefault();
        if (!form.reportValidity()) return;
        button.disabled = true;
        fetch(form.action, { method: 'POST', body: new URLSearchParams(new FormData(form)) })
            .then(function (response) {
                if (response.status === 202 || response.ok) {
                    status.textContent = form.dataset.sent;
                    form.reset();
                    return;
                }
                return response.text().then(function (text) { status.textContent = form.dataset.failed + ' ' + text; });
            })
            .catch(function (error) { status.textContent = form.dataset.failed + ' ' + error; })
            .finally(function () { button.disabled = false; });
    });
});
