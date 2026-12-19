(() => {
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
        const term = search.value.trim().toLowerCase().replaceAll(':', '');
        list.replaceChildren();
        let category;
        for (const entry of catalog) {
            if (!entry.visible_in_picker || ![entry.shortcode, entry.category].some(s => s.toLowerCase().includes(term))) continue;
            if (category !== entry.category) {
                category = entry.category;
                const heading = document.createElement('strong');
                heading.textContent = category || labels.other;
                list.append(heading);
            }
            const code = ':' + entry.shortcode + ':';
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
    fields.forEach(field => {
        // Comments, replies and messages share the toolbar above the field.
        // The short post composer has its own standalone button.
        const tools = field.parentElement.querySelector('.comment-markdown-tools');
        // The comment toolbar omits its button for an empty catalog.
        const trigger = tools ? tools.querySelector('.emoji-trigger') : document.createElement('button');
        if (!trigger) return;
        if (!tools) {
            trigger.type = 'button';
            trigger.className = 'emoji-trigger';
            trigger.textContent = '☺ ' + labels.picker;
            trigger.setAttribute('aria-haspopup', 'dialog');
            field.after(trigger);
        }
        trigger.onclick = () => {
            const { selectionStart, selectionEnd } = field;
            open(code => {
                field.focus();
                if (field.maxLength >= 0 && field.value.length + code.length - (selectionEnd - selectionStart) > field.maxLength) {
                    alert(labels.length);
                    return;
                }
                field.setRangeText(code, selectionStart, selectionEnd, 'end');
                field.dispatchEvent(new Event('input', { bubbles: true }));
            });
        };
    });

    // The dialog takes focus. Capture the selection in source, instant
    // rendering or WYSIWYG mode before opening it.
    window.instanceEmojiTool = (editor, id) => ({
        name: 'instance-emoji', tip: labels.picker,
        icon: '<svg viewBox="0 0 24 24"><path d="M2 3l6 3a13 13 0 0 1 8 0l6-3v10C22 24 2 24 2 13zm5 7a1.5 1.5 0 1 0 .01 0zm10 0a1.5 1.5 0 1 0 .01 0zm-8 5 3 3 3-3z" fill-rule="evenodd"/></svg>',
        click() {
            const container = document.getElementById(id);
            const source = container.querySelector('textarea.vditor-sv');
            const offset = source?.getClientRects().length ? source.selectionEnd : null;
            const selection = window.getSelection();
            const range = selection.rangeCount && container.contains(selection.anchorNode)
                ? selection.getRangeAt(0).cloneRange() : null;
            open(code => {
                editor().focus();
                if (offset !== null) {
                    source.setSelectionRange(offset, offset);
                } else if (range) {
                    range.collapse(false);
                    selection.removeAllRanges();
                    selection.addRange(range);
                }
                editor().insertMD(code);
            });
        },
    });
})();
