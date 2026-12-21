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
 * Colour scheme: follow the device, or stay light or dark. One header button
 * steps through the three and names the current one. The choice lives in the
 * cross-theme solitudes_theme key, which header.html applies before paint.
 */
ready(function () {
    const button = document.querySelector('[data-theme-cycle]');
    if (!button) return;
    const order = ['auto', 'light', 'dark'];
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
        const label = button.dataset.themeLabel + ': ' + button.dataset['theme' + scheme.charAt(0).toUpperCase() + scheme.slice(1)];
        button.setAttribute('aria-label', label);
        button.setAttribute('title', label);
        button.dataset.themeState = scheme;
    }
    render(current());
    button.addEventListener('click', function () {
        // The painted state survives a rejected storage write.
        const next = order[(order.indexOf(button.dataset.themeState) + 1) % order.length];
        try { localStorage.setItem('solitudes_theme', next); } catch (_) { /* Session-only when storage is blocked. */ }
        // A short cross-fade where the browser supports it; an instant flip of
        // every colour read as a jolt on this quiet page.
        const quiet = window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
        if (document.startViewTransition && !quiet) {
            document.startViewTransition(function () { render(next); });
        } else {
            render(next);
        }
    });
    // Another tab (or the admin workspace) may change the shared preference.
    window.addEventListener('storage', function (event) {
        if (event.key === 'solitudes_theme' || event.key === null) render(current());
    });
    window.addEventListener('pageshow', function (event) {
        if (event.persisted) render(current());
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
                // Never append a raw server error to the localized message.
        status.textContent = form.dataset.failed;
            })
            .catch(function (error) { status.textContent = form.dataset.failed; })
            .finally(function () { button.disabled = false; });
    });
});

/**
 * Copy buttons (the fediverse handle on a profile): copy, then say so briefly.
 */
ready(function () {
    document.querySelectorAll('[data-copy-text]').forEach(function (button) {
        const label = button.textContent;
        let resetLabel;
        button.addEventListener('click', async function () {
            clearTimeout(resetLabel);
            button.disabled = true;
            try {
                await navigator.clipboard.writeText(button.dataset.copyText);
                button.textContent = button.dataset.copiedLabel;
            } catch {
                // Insecure contexts may lack the API. Permission denial rejects the write.
                const selection = window.getSelection();
                if (selection) selection.selectAllChildren(button.previousElementSibling);
                button.textContent = button.dataset.copyFailedLabel;
            } finally {
                button.disabled = false;
                resetLabel = setTimeout(function () { button.textContent = label; }, 3000);
            }
        });
    });
});
