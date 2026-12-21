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
  const blogReply = document.createElement('li');
  if (field) editor.before(home);
  const reset = () => {
    if (home.nextSibling !== editor) home.after(editor);
    blogReply.remove();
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
  document.querySelectorAll('.comment-reply-btn[data-comment-id], .webmention-reply').forEach(button => {
    button.addEventListener('click', () => {
      if (!field) {
        const signIn = document.querySelector('.comment-auth-login');
        signIn?.scrollIntoView({ block: 'center' });
        signIn?.focus();
        return;
      }
      if (editor.querySelector('[data-testid=comment-submit]').disabled) return;
      reset();
      document.getElementById('comment_form_status').textContent = '';
      if (button.dataset.webmentionId) {
        button.closest('[data-testid=webmention]').after(blogReply);
        blogReply.append(editor);
        selection.dataset.webmentionId = button.dataset.webmentionId;
      } else {
        button.closest('[data-testid=comment-entry]').after(editor);
        local.value = button.dataset.commentId;
        const prefix = '@' + button.dataset.commentNickname + ' ';
        if (!field.value.startsWith(prefix)) {
          selection.dataset.salutation = prefix;
          field.value = prefix + field.value;
          field.dispatchEvent(new Event('input'));
        }
      }
      selection.querySelector('span').textContent = button.dataset.replyLabel;
      selection.hidden = false;
      field.scrollIntoView({ block: 'center' });
      field.focus({ preventScroll: true });
    });
  });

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
