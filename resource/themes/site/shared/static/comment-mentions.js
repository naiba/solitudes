import {mentionAt, mentionEdit, mentionSearch} from './comment-mention-search.js';

function avatarURL(avatar) {
    // Remote avatars are served through the site's image proxy. A local
    // account may instead have the same generated avatar as its profile.
    if (avatar && URL.canParse(avatar, location.origin)) {
        const url = new URL(avatar, location.origin);
        if (url.origin === location.origin || url.origin === 'https://api.dicebear.com') return url.href;
    }
    return '/logo.png';
}

function option(person, index, labels) {
    const item = document.createElement('div');
    item.id = 'comment-mention-' + index;
    item.setAttribute('role', 'option');
    item.dataset.testid = 'comment-mention-option';
    item.dataset.handle = person.handle;
    item.dataset.role = person.role;
    const avatar = document.createElement('img');
    avatar.alt = '';
    avatar.referrerPolicy = 'no-referrer';
    avatar.addEventListener('error', () => { avatar.src = '/logo.png'; }, {once: true});
    avatar.src = avatarURL(person.avatar);
    const name = document.createElement('span');
    name.className = 'comment-mention-name';
    name.textContent = person.name || person.handle;
    const account = document.createElement('span');
    account.className = 'comment-mention-handle';
    account.textContent = person.handle;
    item.append(avatar, name, account);
    if (person.role && labels[person.role]) {
        const badge = document.createElement('span');
        badge.className = 'comment-mention-role';
        badge.textContent = labels[person.role];
        item.append(badge);
    }
    return item;
}

// Textarea selections have UTF-16 offsets but no DOM range. Lay out the
// entire draft, including the suffix that can wrap the word at the caret.
function textareaCaret(field, bounds, offset) {
    const mirror = document.createElement('div');
    const style = getComputedStyle(field);
    mirror.style.cssText = 'position:fixed;visibility:hidden;overflow:hidden;height:0;box-sizing:border-box;margin:0;border:0';
    for (const key of ['padding', 'fontFamily', 'fontSize', 'fontStyle', 'fontWeight', 'fontVariant',
        'fontStretch', 'fontKerning', 'fontFeatureSettings', 'lineHeight', 'letterSpacing', 'wordSpacing',
        'textIndent', 'textTransform', 'textAlign', 'textRendering', 'tabSize', 'direction', 'unicodeBidi',
        'whiteSpace', 'wordBreak', 'overflowWrap', 'lineBreak']) {
        mirror.style[key] = style[key];
    }
    // clientWidth includes padding, but excludes borders and the scrollbar.
    mirror.style.width = field.clientWidth + 'px';
    mirror.style.left = bounds.left + field.clientLeft - field.scrollLeft + 'px';
    mirror.style.top = bounds.top + field.clientTop - field.scrollTop + 'px';
    mirror.textContent = field.value;
    document.body.append(mirror);
    const range = document.createRange();
    range.setStart(mirror.firstChild, offset);
    range.collapse(true);
    const caret = range.getBoundingClientRect();
    mirror.remove();
    return caret;
}

const margin = 8;

export function mentionPlacement(caret, menu, viewport) {
    const {offsetLeft: x, offsetTop: y, width, height} = viewport;
    if (width <= 2 * margin || caret.bottom <= y || caret.top >= y + height || caret.left < x || caret.left > x + width) return null;
    const gap = 4;
    const above = caret.top - gap - y - margin;
    const below = y + height - margin - gap - caret.bottom;
    const flip = below < menu.height && above > below;
    const maxHeight = flip ? above : below;
    if (maxHeight <= 0) return null;
    const left = Math.max(x + margin, Math.min(caret.left, x + width - margin - menu.width));
    const top = flip ? caret.top - gap - Math.min(menu.height, maxHeight) : caret.bottom + gap;
    return {left, top, maxHeight};
}

export function bindMentions(menu, field, publication) {
    const target = document.getElementById('id_reply_to');
    const list = menu.querySelector('[role=listbox]');
    const status = menu.querySelector('[role=status]');
    const resolve = menu.querySelector('button');
    const search = mentionSearch(document.getElementById('id_slug')?.value, show, !!publication);
    let active, selected, frame, composing = false;
    if (menu.showPopover) menu.popover = 'manual';
    field.setAttribute('aria-autocomplete', 'list');
    field.setAttribute('aria-controls', list.id);
    field.setAttribute('aria-haspopup', 'listbox');

    function select(index) {
        selected = index;
        for (const [i, item] of Array.from(list.children).entries()) {
            item.setAttribute('aria-selected', String(i === selected));
        }
        const item = list.children[selected];
        if (item) field.setAttribute('aria-activedescendant', item.id);
        else field.removeAttribute('aria-activedescendant');
    }

    function position() {
        if (menu.hidden) return;
        const state = current();
        if (!state) return close();
        const textarea = state.node instanceof HTMLTextAreaElement;
        const bounds = (textarea ? state.node : field).getBoundingClientRect();
        const caret = textarea ? textareaCaret(state.node, bounds, state.caret)
            : window.getSelection().getRangeAt(0).getBoundingClientRect();
        const viewport = window.visualViewport || {
            offsetLeft: 0, offsetTop: 0, width: document.documentElement.clientWidth, height: window.innerHeight,
        };
        menu.style.maxWidth = Math.max(0, viewport.width - 2 * margin) + 'px';
        menu.style.maxHeight = '';
        const placement = caret.bottom > bounds.top && caret.top < bounds.bottom &&
            caret.left >= bounds.left && caret.left <= bounds.right &&
            mentionPlacement(caret, menu.getBoundingClientRect(), viewport);
        // Scrolling the caret out of view must not leave a selectable orphan.
        menu.style.visibility = placement ? '' : 'hidden';
        if (!placement) return;
        menu.style.left = placement.left + 'px';
        menu.style.top = placement.top + 'px';
        menu.style.maxHeight = placement.maxHeight + 'px';
    }

    function schedule() {
        if (!menu.hidden && !frame) frame = requestAnimationFrame(() => { frame = 0; position(); });
    }
    const resize = new ResizeObserver(schedule);
    document.addEventListener('scroll', event => { if (!menu.contains(event.target)) schedule(); }, true);
    // Sticky headers, a late web font and theme transitions can move the
    // editor without resizing the textarea or its immediate parent.
    document.addEventListener('scrollend', schedule, true);
    document.addEventListener('animationend', schedule);
    document.addEventListener('transitionend', schedule);
    document.fonts?.addEventListener('loadingdone', schedule);
    window.addEventListener('resize', schedule);
    window.visualViewport?.addEventListener('resize', schedule);
    window.visualViewport?.addEventListener('scroll', schedule);

    function show(people, message, canResolve) {
        // Keep an explicit keyboard choice, not the default first match of
        // an earlier prefix if the server found a better match for this one.
        const previous = active?.choice;
        list.replaceChildren(...people.map((person, index) => option(person, index, menu.dataset)));
        if (status) status.textContent = menu.dataset[message] || '';
        if (resolve) resolve.hidden = !canResolve;
        menu.hidden = !people.length && !(status && message) && !canResolve;
        select(Math.max(0, people.findIndex(person => person.handle === previous)));
        menu.togglePopover?.(!menu.hidden);
        if (menu.hidden) return resize.disconnect();
        resize.observe(document.body);
        resize.observe(field.parentElement);
        resize.observe(field);
        if (publication) resize.observe(document.activeElement);
        position();
        if (selected) list.children[selected].scrollIntoView({block: 'nearest'});
        else list.scrollTop = 0;
    }

    function close() {
        if (!active) return;
        active = null;
        search.cancel();
        show([], '', false);
    }

    function snapshot() {
        if (publication) return publication.read();
        if (document.activeElement !== field && document.activeElement !== resolve) return null;
        return {node: field, draft: field.value, caret: field.selectionStart, end: field.selectionEnd, target: target.value};
    }

    function current() {
        const state = snapshot();
        // Moving inside the unchanged token moves the popup, not the end of
        // the replacement. Leaving it or selecting text invalidates the query.
        if (!active || !state || state.caret !== state.end || state.caret <= active.start || state.caret > active.end ||
            active.draft !== state.draft || active.target !== state.target || active.node !== state.node) return null;
        return state;
    }

    function update(event) {
        if (composing || event.isComposing) return close();
        const state = snapshot();
        const token = state && mentionAt(state.draft, state.caret, state.end);
        if (!token) return close();
        active = {...state, ...token};
        search.search(token.query, state.target);
    }

    function insert(item) {
        if (!current() || !list.contains(item)) return close();
        const {start, end, text} = mentionEdit(active.draft, active, item.dataset.handle);
        const node = active.node;
        close();
        if (publication) return publication.insert(node, start, end, text);
        field.focus({preventScroll: true});
        field.setSelectionRange(start, end);
        // As in the Markdown toolbar, keep native undo and notify live preview.
        if (!document.execCommand?.('insertText', false, text)) {
            field.setRangeText(text, start, end, 'end');
            field.dispatchEvent(new Event('input', {bubbles: true}));
        }
    }

    field.addEventListener('input', update);
    field.addEventListener('compositionstart', () => { composing = true; close(); });
    field.addEventListener('compositionend', event => { composing = false; update(event); });
    document.addEventListener('selectionchange', () => {
        if (active && !current()) close();
        else schedule();
    }, true);
    field.addEventListener('comment-reply-change', close);
    field.addEventListener('focusout', event => { if (!resolve || event.relatedTarget !== resolve) close(); });
    field.addEventListener('keydown', event => {
        if (!active || composing || event.isComposing || event.keyCode === 229 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
        if (!current()) return close();
        const count = menu.style.visibility === 'hidden' ? 0 : list.children.length;
        if (event.key === 'Escape') {
            event.preventDefault();
            close();
        } else if (count && (event.key === 'ArrowDown' || event.key === 'ArrowUp')) {
            event.preventDefault();
            select((selected + (event.key === 'ArrowDown' ? 1 : -1) + count) % count);
            active.choice = list.children[selected].dataset.handle;
            list.children[selected].scrollIntoView({block: 'nearest'});
        } else if (count && (event.key === 'Enter' || event.key === 'Tab')) {
            event.preventDefault();
            insert(list.children[selected]);
        }
        if (publication && event.defaultPrevented) event.stopPropagation();
    }, !!publication);
    // Keep the caret and virtual keyboard while tapping. Only a completed
    // click picks an item, so a swipe can scroll through the list instead.
    menu.addEventListener('pointerdown', event => event.preventDefault());
    list.addEventListener('click', event => {
        const item = event.target.closest('[role=option]');
        if (item) insert(item);
    });
    if (!resolve) return;
    resolve.addEventListener('click', () => {
        if (!current()) return close();
        field.focus({preventScroll: true});
        search.resolve();
    });
    resolve.addEventListener('blur', event => { if (event.relatedTarget !== field) close(); });
    resolve.addEventListener('keydown', event => {
        if (event.key === 'Escape') {
            field.focus({preventScroll: true});
            close();
        }
    });
}

const menu = globalThis.document?.querySelector('#reply .comment-editor > .comment-mentions');
if (menu) bindMentions(menu, document.getElementById('id_content'));
