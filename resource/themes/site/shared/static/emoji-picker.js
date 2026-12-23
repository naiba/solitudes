(() => {
    // A failed 20px image cannot fit its alt text. Keep the shortcode readable
    // even for cached errors that fired before the footer loaded.
    function showShortcode(image) {
        if (image instanceof HTMLImageElement && image.matches('img.custom-emoji') && image.alt) {
            image.replaceWith(document.createTextNode(image.alt));
        }
    }
    document.addEventListener('error', event => showShortcode(event.target), true);
    for (const image of document.querySelectorAll('img.custom-emoji')) {
        if (image.complete && !image.naturalWidth) showShortcode(image);
    }
    const labels = document.currentScript.dataset;
    const fields = document.querySelectorAll('textarea#id_content, textarea[name="body"]');
    if (!fields.length && !('editor' in labels)) return;
    const dialog = document.createElement('dialog');
    dialog.className = 'emoji-picker';
    dialog.setAttribute('aria-labelledby', 'emoji-picker-title');
    dialog.innerHTML = `
        <div class="emoji-heading"><strong id="emoji-picker-title"></strong><button type="button">×</button></div>
        <input type="search" autofocus>
        <div class="emoji-options" aria-live="polite"></div>
        <div class="emoji-attribution">
            <a href="/static/site/shared/blobfox-license.txt">Blobfox · Volpeon (Apache 2.0)</a> ·
            <a href="/static/site/shared/blobhaj-license.txt">Blobhaj · Heatherhorns (CC BY-SA 4.0)</a>
        </div>`;
    document.body.append(dialog);
    const search = dialog.querySelector('input');
    const list = dialog.querySelector('.emoji-options');
    const close = dialog.querySelector('button');
    dialog.querySelector('strong').textContent = labels.picker;
    close.setAttribute('aria-label', labels.close);
    close.onclick = () => dialog.close();
    search.placeholder = labels.search;
    search.setAttribute('aria-label', labels.search);
    let catalog, insert, request;
    function render() {
        if (!catalog) return;
        const term = search.value.trim().toLowerCase();
        list.replaceChildren();
        let category;
        for (const entry of catalog) {
            // Keep colons in category names and match a pasted :shortcode: exactly.
            const code = ':' + entry.shortcode + ':';
            if (!entry.visible_in_picker || ![code, entry.category].some(s => s.toLowerCase().includes(term))) continue;
            if (category !== entry.category) {
                category = entry.category;
                const heading = document.createElement('strong');
                heading.textContent = category || labels.other;
                list.append(heading);
            }
            const button = document.createElement('button');
            button.type = 'button';
            button.title = code;
            const img = new Image(36, 36);
            img.loading = 'lazy';
            img.alt = code;
            const src = matchMedia('(prefers-reduced-motion: reduce)').matches ? entry.static_url : entry.url;
            const url = new URL(src);
            img.src = url.pathname + url.search;
            button.append(img);
            button.onclick = () => {
                dialog.close();
                insert(code);
            };
            list.append(button);
        }
        if (!list.childElementCount) list.textContent = labels.empty;
        list.scrollTop = 0;
    }
    search.oninput = render;
    dialog.addEventListener('close', () => request?.abort());
    async function open(callback) {
        insert = callback;
        catalog = null;
        search.value = '';
        list.textContent = labels.loading;
        dialog.showModal();
        request = new AbortController();
        const { signal } = request;
        try {
            const response = await fetch('/api/v1/custom_emojis', { signal });
            if (!response.ok) throw new Error();
            const data = await response.json();
            if (signal.aborted) return;
            catalog = data;
            render();
        } catch {
            if (!signal.aborted) list.textContent = labels.failed;
        }
    }
    // Mastodon needs a boundary on both sides of a shortcode. Reuse
    // whitespace, including line breaks, without joining the next word.
    function spacedCode(code, before, after) {
        return (/\s$/.test(before) ? '' : ' ') + code + (/^\s/.test(after) ? '' : ' ');
    }
    function insertField(field, start, end, code, editor) {
        const text = spacedCode(code, field.value.slice(0, start), field.value.slice(end));
        field.focus();
        if (field.maxLength >= 0 && field.value.length + text.length - (end - start) > field.maxLength) {
            alert(labels.length);
            return;
        }
        const caret = start + text.length + (field.value[end] === ' ' ? 1 : 0);
        if (editor) {
            field.setSelectionRange(start, end);
            editor.insertMD(text);
        } else {
            field.setRangeText(text, start, end, 'end');
        }
        field.setSelectionRange(caret, caret);
        if (!editor) field.dispatchEvent(new Event('input', { bubbles: true }));
    }
    fields.forEach(field => {
        // The quote and reply editors can coexist. Bind each field to its own
        // toolbar so the picker stays above the input and respects an empty catalog.
        const tools = field.parentElement.querySelector('.comment-markdown-tools, .status-tools');
        const trigger = tools?.querySelector('.emoji-trigger');
        if (!trigger) return;
        if (tools.closest('.post-quote')) tools.hidden = false;
        trigger.onclick = () => {
            const { selectionStart, selectionEnd } = field;
            open(code => insertField(field, selectionStart, selectionEnd, code));
        };
    });

    // The dialog takes focus. Keep the editor's insertion point at the
    // end of the selection without replacing the selected passage.
    window.instanceEmojiTool = (editor, id) => ({
        name: 'instance-emoji', tip: labels.picker,
        icon: '<svg viewBox="0 0 24 24"><path d="M2 3l6 3a13 13 0 0 1 8 0l6-3v10C22 24 2 24 2 13zm5 7a1.5 1.5 0 1 0 .01 0zm10 0a1.5 1.5 0 1 0 .01 0zm-8 5 3 3 3-3z" fill-rule="evenodd"/></svg>',
        click() {
            const container = document.getElementById(id);
            const source = container.querySelector('textarea.vditor-sv');
            if (source?.getClientRects().length) {
                const offset = source.selectionEnd;
                open(code => insertField(source, offset, offset, code, editor()));
                return;
            }
            const selection = window.getSelection();
            const range = selection.rangeCount && container.contains(selection.getRangeAt(0).commonAncestorContainer)
                ? selection.getRangeAt(0).cloneRange() : null;
            open(code => {
                editor().focus();
                const surface = document.activeElement;
                if (range && surface.contains(range.commonAncestorContainer)) {
                    range.collapse(false);
                    selection.removeAllRanges();
                    selection.addRange(range);
                }
                // Read across inline formatting in the active editing surface.
                // Parsing this as a Markdown fragment would strip the spaces.
                if (!selection.rangeCount || !surface.contains(selection.getRangeAt(0).commonAncestorContainer)) {
                    editor().insertMD(spacedCode(code, '', ''));
                    return;
                }
                const active = selection.getRangeAt(0);
                const before = document.createRange(), after = document.createRange();
                before.selectNodeContents(surface);
                after.selectNodeContents(surface);
                before.setEnd(active.startContainer, active.startOffset);
                after.setStart(active.endContainer, active.endOffset);
                const next = after.toString();
                const text = spacedCode(code, before.toString(), next);
                if (!document.execCommand?.('insertText', false, text)) editor().insertMD(text);
                if (next.startsWith(' ')) selection.modify?.('move', 'forward', 'character');
            });
        },
    });
})();
