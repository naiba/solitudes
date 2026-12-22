// Articles and standalone pages have one editor. Selecting a different reply
// replaces the destination without sending a reader-supplied URL to the API.
(() => {
  const selection = document.getElementById('comment_reply_target');
  const local = document.getElementById('id_reply_to');
  const field = document.getElementById('id_content');
  const editor = document.getElementById('reply');
  // Move the actual editor so the draft, preview and toolbar stay in sync.
  // Keep it outside the h-cite that describes a remote response.
  const home = document.createComment('Comment editor');
  if (field) editor.before(home);
  const reset = () => {
    field.dispatchEvent(new Event('comment-reply-change'));
    if (home.nextSibling !== editor) home.after(editor);
    // Remove only the automatic salutation. Switching to a blog reply
    // must not accidentally address a previous local recipient.
    const prefix = selection.dataset.salutation;
    if (prefix && field.value.startsWith(prefix)) {
      field.value = field.value.slice(prefix.length);
      field.dispatchEvent(new Event('input'));
    }
    delete selection.dataset.salutation;
    selection.querySelector('span').textContent = '';
    local.value = '';
    delete selection.dataset.webmentionId;
    selection.hidden = true;
  };
  field?.addEventListener('comment-pending', () => {
    field.value = '';
    reset();
    editor.scrollIntoView({ block: 'center' });
    field.dispatchEvent(new Event('input'));
  });
  selection?.querySelector('button').addEventListener('click', () => {
    reset();
    field.focus();
  });
  const list = document.getElementById('comment-list');
  list?.addEventListener('click', event => {
    const button = event.target.closest('.comment-reply-btn[data-comment-id], .webmention-reply');
    if (!button) return;
    if (!field) {
      const signIn = document.querySelector('.comment-auth-login');
      signIn?.scrollIntoView({ block: 'center' });
      signIn?.focus();
      return;
    }
    if (editor.querySelector('[data-testid=comment-submit]').disabled) return;
    reset();
    document.getElementById('comment_form_status').textContent = '';
    button.closest('[data-testid=comment-entry]').after(editor);
    if (button.dataset.webmentionId) {
      selection.dataset.webmentionId = button.dataset.webmentionId;
    } else {
      local.value = button.dataset.commentId;
      // A nickname may belong to a different account. A reply needs
      // only the comment ID when no verified handle is available.
      const handle = button.dataset.commentHandle || '';
      const prefix = handle + ' ';
      if (handle && !field.value.startsWith(prefix)) {
        selection.dataset.salutation = prefix;
        field.value = prefix + field.value;
        field.dispatchEvent(new Event('input'));
      }
    }
    const label = selection.querySelector('span');
    // Keep the target in the accessible description without repeating the
    // salutation above the draft. Blog replies still explain the notification.
    label.classList.toggle('sr-only', !button.dataset.webmentionId);
    label.textContent = button.dataset.replyLabel;
    selection.hidden = false;
    field.scrollIntoView({ block: 'center' });
    field.focus({ preventScroll: true });
  });

  // A fragment is not sent to the server. Locate an off-page entry by ID,
  // not by a page number that changes when new replies arrive. Keep the
  // current draft and the article in place; never fetch a URL from the hash.
  if (list?.dataset.articlePath) {
    let pending;
    const article = list.dataset.articlePath;
    const idPattern = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i;
    const findEntry = (root, id) => root.querySelector(`:scope > [data-testid="comment-entry"][id="comment-${id}"]`);
    const locate = async () => {
      pending?.abort();
      const id = location.hash ? location.hash.slice('#comment-'.length) : list.dataset.commentFocus;
      const previous = list.querySelector('.comment-focused');
      previous?.classList.remove('comment-focused');
      const label = list.querySelector('.comment-location');
      if (label) label.hidden = true;
      if ((location.hash && !location.hash.startsWith('#comment-')) || !idPattern.test(id)) return;
      let entry = findEntry(list, id);
      if (!entry) {
        const url = new URL(article, location.origin);
        if (url.origin !== location.origin) return;
        url.searchParams.set('thread', id);
        pending = new AbortController();
        const {signal} = pending;
        try {
          const response = await fetch(url, {signal, cache: 'no-store', redirect: 'error'});
          if (!response.ok) return;
          const html = await response.text();
          if (signal.aborted) return;
          const parsed = new DOMParser().parseFromString(html, 'text/html');
          const other = parsed.querySelector('#comments #reply-list > #comment-list');
          if (other?.dataset.articlePath !== article) return;
          entry = findEntry(other, id);
          if (!entry) return;
          if (field && list.contains(editor)) home.after(editor);
          list.replaceChildren(...other.childNodes);
          list.dispatchEvent(new Event('discussion-loaded', {bubbles: true}));
        } catch {
          // A cancelled navigation or an unavailable comment must never
          // replace the article, expose a hidden target or lose a draft.
          return;
        }
      }
      const context = list.querySelector('.comment-location');
      if (context) {
        entry.before(context);
        context.hidden = false;
      }
      entry.classList.add('comment-focused');
      (context || entry).scrollIntoView({block: 'start', behavior: 'instant'});
    };
    window.addEventListener('hashchange', locate);
    // Native fragment scrolling runs after deferred scripts and can cover
    // the first line with a sticky header. Align after layout has settled.
    const initial = () => requestAnimationFrame(locate);
    if (document.readyState === 'complete') initial();
    else window.addEventListener('load', initial, {once: true});
    window.addEventListener('pagehide', () => pending?.abort());
  }

  // A browser can follow a fragment before the disclosure has opened.
  const source = document.getElementById('webmention-source');
  const disclosure = source?.closest('details');
  if (disclosure) {
    const open = () => {
      disclosure.open = true;
      source.focus();
    };
    document.querySelector('a[href="#webmention-source"]')?.addEventListener('click', open);
    if (location.hash === '#webmention-source') open();
  }
})();
