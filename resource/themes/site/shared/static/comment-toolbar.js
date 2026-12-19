import {formatSelection, linkMarkdown} from './comment-format.js';

const icons = {
    emoji: 'M22 12a10 10 0 1 1-20 0 10 10 0 1 1 20 0M8.5 9h.1m6.8 0h.1M8 14q4 5 8 0',
    bold: 'M6 4h7a4 4 0 0 1 0 8H6m7 0h1a4 4 0 0 1 0 8H6V4',
    quote: 'M4 13q0-6 6-8M4 13h6v6H4zM14 13q0-6 6-8M14 13h6v6h-6z',
    link: 'M10 14l4-4M9 8l3-3a5 5 0 0 1 7 7l-3 3M15 16l-3 3a5 5 0 0 1-7-7l3-3',
    more: 'M5 12h.1m6.9 0h.1m6.9 0h.1',
    preview: 'M2 12Q12-4 22 12Q12 28 2 12zM15 12a3 3 0 1 1-6 0 3 3 0 1 1 6 0',
    italic: 'M10 4h10M4 20h10M15 4 9 20',
    strike: 'M18 7C17 2 6 3 7 8q0 2 5 4m2 0c10 6-5 12-8 5M3 12h18',
    unordered: 'M4 6h.1M4 12h.1M4 18h.1M9 6h12M9 12h12M9 18h12',
    ordered: 'M3 5l2-1v6M3 15a2 2 0 1 1 4 0l-4 5h4M11 7h10M11 17h10',
    code: 'M7 7l-5 5 5 5m10-10 5 5-5 5M14 4l-4 16',
    block: 'M3 4h18v16H3zM7 9l3 3-3 3m6 0h4',
    image: 'M3 4h18v16H3zM3 17l6-6 4 4 3-3 5 5M16 8h.1',
};

function decorate(button, icon) {
    const label = document.createElement('span');
    label.textContent = button.title = button.textContent;
    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    svg.setAttribute('viewBox', '0 0 24 24');
    svg.setAttribute('aria-hidden', 'true');
    const path = document.createElementNS(svg.namespaceURI, 'path');
    path.setAttribute('d', icons[icon]);
    svg.append(path);
    button.replaceChildren(svg, label);
}

// A new edit must invalidate the previous response immediately, including
// during the debounce interval, or clearing a draft can resurrect its preview.
function bindPreview(field, button, preview) {
    const label = button.querySelector('span');
    const show = label.textContent;
    let request, timer;
    async function render() {
        const content = field.value;
        if (!content.trim()) {
            preview.textContent = button.dataset.empty;
            return;
        }
        request = new AbortController();
        const {signal} = request;
        try {
            const response = await fetch('/api/comment/preview', {
                method: 'POST', headers: {'Content-Type': 'application/json'},
                body: JSON.stringify({content}), signal,
            });
            if (!response.ok) throw new Error();
            const result = await response.json();
            if (!signal.aborted) preview.innerHTML = result.html;
        } catch {
            if (!signal.aborted) preview.textContent = button.dataset.failed;
        }
    }
    function invalidate() {
        clearTimeout(timer);
        request?.abort();
    }
    button.addEventListener('click', () => {
        invalidate();
        preview.hidden = !preview.hidden;
        label.textContent = button.title = preview.hidden ? show : button.dataset.hide;
        button.setAttribute('aria-expanded', String(!preview.hidden));
        if (!preview.hidden) render();
    });
    field.addEventListener('input', () => {
        invalidate();
        if (!preview.hidden) {
            if (field.value.trim()) timer = setTimeout(render, 400);
            else render();
        }
    });
}

function bindToolbar(tools) {
    const field = tools.parentElement.querySelector('textarea#id_content');
    if (!field) return;
    const bar = tools.querySelector('.comment-toolbar');
    const more = tools.querySelector('[aria-controls="comment-extra-formats"]');
    const extras = tools.querySelector('#comment-extra-formats');
    const toggle = tools.querySelector('.comment-preview-toggle');
    const error = tools.closest('form, #reply').querySelector('.comment-format-error');
    const emoji = bar.querySelector('.emoji-trigger');
    if (emoji) decorate(emoji, 'emoji');
    decorate(toggle, 'preview');
    decorate(more, 'more');
    // The preview follows the text field, outside the toolbar.
    bindPreview(field, toggle, document.getElementById(toggle.getAttribute('aria-controls')));

    function expand(open) {
        extras.hidden = !open;
        more.setAttribute('aria-expanded', String(open));
    }
    more.addEventListener('click', () => expand(extras.hidden));
    tools.addEventListener('keydown', event => {
        if (event.key === 'Escape' && !extras.hidden) {
            expand(false);
            more.focus();
        }
    });

    field.addEventListener('input', () => { error.hidden = true; });
    function apply({start, end, text, from, to}) {
        field.focus({preventScroll: true});
        if (field.maxLength >= 0 && field.value.length - (end - start) + text.length > field.maxLength) {
            error.hidden = false;
            return;
        }
        field.setSelectionRange(start, end);
        // Native insertion keeps the user's undo stack. setRangeText needs
        // its own input event for the preview in browsers without insertText.
        if (!document.execCommand?.('insertText', false, text)) {
            field.setRangeText(text, start, end, 'end');
            field.dispatchEvent(new Event('input', {bubbles: true}));
        }
        field.setSelectionRange(start + from, start + to);
    }

    const dialog = tools.querySelector('template').content.querySelector('dialog');
    document.body.append(dialog);
    const caption = dialog.querySelector('span');
    const label = dialog.querySelector('input[type=text]');
    const url = dialog.querySelector('input[type=url]');
    dialog.querySelector('button[type=button]').onclick = () => dialog.close();
    url.oninput = () => url.setCustomValidity('');
    function openLink(button, start, end) {
        const image = button.dataset.format === 'image';
        const selected = field.value.slice(start, end);
        const isAddress = linkMarkdown(image, '', selected) !== null;
        dialog.querySelector('strong').textContent = button.textContent;
        caption.textContent = image ? caption.dataset.image : caption.dataset.link;
        label.value = isAddress ? '' : selected;
        url.value = isAddress ? selected.trim() : '';
        url.setCustomValidity('');
        dialog.onclose = () => field.focus({preventScroll: true});
        dialog.onsubmit = event => {
            event.preventDefault();
            const text = linkMarkdown(image, label.value, url.value);
            if (text === null) {
                url.setCustomValidity(url.dataset.error);
                url.reportValidity();
                return;
            }
            dialog.close();
            apply({start, end, text, from: text.length, to: text.length});
        };
        dialog.showModal();
        (isAddress ? label : url).focus();
    }

    for (const button of tools.querySelectorAll('[data-format]')) {
        const action = button.dataset.format;
        decorate(button, action);
        button.addEventListener('click', () => {
            if (field.readOnly || field.disabled) return;
            const {selectionStart, selectionEnd} = field;
            if (action === 'link' || action === 'image') openLink(button, selectionStart, selectionEnd);
            else apply(formatSelection(action, field.value, selectionStart, selectionEnd));
        });
    }
    // Use one binding for the tooltip, assistive technology and key handler.
    const shortcuts = new Map();
    for (const [key, action] of Object.entries({B: 'bold', I: 'italic', K: 'link'})) {
        const button = tools.querySelector('[data-format="' + action + '"]');
        button.title += ` (Ctrl+${key} / ⌘${key})`;
        button.setAttribute('aria-keyshortcuts', `Control+${key} Meta+${key}`);
        shortcuts.set(key, button);
    }
    field.addEventListener('keydown', event => {
        if (!(event.metaKey || event.ctrlKey) || event.altKey || event.shiftKey || event.isComposing) return;
        const button = shortcuts.get(event.key.toUpperCase());
        if (!button) return;
        event.preventDefault();
        button.click();
    });
    bar.hidden = false;
}

document.querySelectorAll('.comment-markdown-tools').forEach(bindToolbar);
