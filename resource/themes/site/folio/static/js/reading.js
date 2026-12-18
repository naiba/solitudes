(function () {
  'use strict';
  const dialog = document.querySelector('#article-share-dialog');
  if (dialog) {
    const url = dialog.dataset.url;
    const status = dialog.querySelector('[role="status"]');
    const input = dialog.querySelector('input');
    const native = dialog.querySelector('[data-share-native]');
    let opener;
    let previousOverflow;
    native.hidden = typeof navigator.share !== 'function';
    document.querySelectorAll('[data-share-open]').forEach(button => {
      button.addEventListener('click', () => {
        if (dialog.open) return;
        opener = button;
        status.textContent = '';
        previousOverflow = document.body.style.overflow;
        document.body.style.overflow = 'hidden';
        dialog.showModal();
        dialog.querySelector('[data-share-copy]').focus();
      });
    });
    dialog.querySelector('[data-share-close]').addEventListener('click', () => dialog.close());
    dialog.addEventListener('keydown', event => {
      if (event.key !== 'Tab') return;
      const controls = Array.from(dialog.querySelectorAll('button:not(:disabled), input, a[href]')).filter(el => el.getClientRects().length);
      const first = controls[0], last = controls[controls.length - 1];
      if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last.focus(); }
      else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first.focus(); }
    });
    dialog.addEventListener('click', event => {
      const rect = dialog.getBoundingClientRect();
      if (event.target === dialog && (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom)) dialog.close();
    });
    dialog.addEventListener('close', () => {
      document.body.style.overflow = previousOverflow || '';
      if (opener && opener.isConnected) opener.focus({ preventScroll: true });
    });
    input.addEventListener('click', () => input.select());
    dialog.querySelector('[data-share-copy]').addEventListener('click', async () => {
      try {
        await navigator.clipboard.writeText(url);
        status.textContent = dialog.dataset.copied;
      } catch (_) {
        status.textContent = dialog.dataset.hint;
        input.focus();
        input.select();
      }
    });
    native.addEventListener('click', async () => {
      native.disabled = true;
      try {
        await navigator.share({ title: dialog.dataset.title, url });
        dialog.close();
      } catch (error) {
        // Cancelling the operating-system sheet is not a failed copy request.
        if (error.name !== 'AbortError') {
          status.textContent = dialog.dataset.hint;
          input.focus();
          input.select();
        }
      } finally {
        native.disabled = false;
      }
    });
  }

  const toc = document.querySelector('.reader-toc');
  const content = document.querySelector('[data-reading-content]');
  if (!toc || !content) return;
  const details = toc.querySelector('details');
  const links = Array.from(toc.querySelectorAll('a[href^="#"]'));
  function headingFor(link) {
    let id = link.hash.slice(1);
    try { id = decodeURIComponent(id); } catch (_) { /* A literal percent is valid in a heading ID. */ }
    return document.getElementById(id);
  }
  const items = links.map(link => ({ link, heading: headingFor(link) })).filter(item => item.heading);
  const wide = window.matchMedia('(min-width: 1300px)'); // the same width at which reading.css moves the contents into the margin
  const progress = toc.querySelector('progress');
  const label = toc.querySelector('.reader-progress-label');
  let scheduled = false;
  function update() {
    scheduled = false;
    const rect = content.getBoundingClientRect();
    const offset = parseFloat(getComputedStyle(toc).getPropertyValue('--reader-offset')) || 96;
    const percent = Math.round(Math.max(0, Math.min(1, (offset - rect.top) / Math.max(1, rect.height - window.innerHeight + offset))) * 100);
    progress.value = percent;
    label.textContent = percent + '%';
    toc.classList.toggle('reader-toc-finished', wide.matches && rect.bottom < offset);
    let current = items[0];
    for (const item of items) {
      if (item.heading.getBoundingClientRect().top <= offset + 40) current = item;
    }
    for (const item of items) {
      if (item === current) item.link.setAttribute('aria-current', 'location');
      else item.link.removeAttribute('aria-current');
    }
  }
  function schedule() { if (!scheduled) { scheduled = true; requestAnimationFrame(update); } }
  function resize() { details.open = wide.matches; schedule(); }
  wide.addEventListener('change', resize);
  window.addEventListener('scroll', schedule, { passive: true });
  window.addEventListener('resize', schedule);
  window.addEventListener('load', schedule);
  if (typeof ResizeObserver !== 'undefined') new ResizeObserver(schedule).observe(content);
  links.forEach(link => link.addEventListener('click', () => {
    if (!wide.matches) details.open = false;
    const heading = headingFor(link);
    if (heading) requestAnimationFrame(() => { heading.tabIndex = -1; heading.focus({ preventScroll: true }); schedule(); });
  }));
  document.addEventListener('keydown', event => {
    if (event.key === 'Escape' && details.open && !wide.matches) {
      details.open = false;
      toc.querySelector('summary').focus();
    }
  });
  resize();
})();

(function () {
  'use strict';
  const dialog = document.querySelector('#article-image-dialog');
  if (!dialog || typeof dialog.showModal !== 'function') return;
  const full = dialog.querySelector('[data-image-full]');
  const caption = dialog.querySelector('[data-image-caption]');
  const original = dialog.querySelector('[data-image-original]');
  const zoom = dialog.querySelector('[data-image-zoom]');
  const close = dialog.querySelector('[data-image-close]');
  const stage = dialog.querySelector('.reader-image-stage');
  const browse = dialog.querySelector('[data-image-browse]');
  const previous = dialog.querySelector('[data-image-previous]');
  const next = dialog.querySelector('[data-image-next]');
  const position = dialog.querySelector('[data-image-position]');
  const pictures = [];
  let opener, previousOverflow, current = 0;
  const showPicture = index => {
    const image = pictures[index];
    let source;
    try { source = new URL(image.currentSrc || image.src, location.href); } catch (_) { return false; }
    if (!['http:', 'https:'].includes(source.protocol)) return false;
    current = index;
    full.src = source.href;
    full.alt = image.alt;
    original.href = source.href;
    caption.textContent = image.closest('figure').querySelector('figcaption')?.textContent || '';
    caption.hidden = !caption.textContent;
    position.textContent = (index + 1) + ' / ' + pictures.length;
    dialog.classList.remove('reader-image-actual');
    zoom.setAttribute('aria-pressed', 'false');
    stage.scrollTo(0, 0);
    return true;
  };
  // Stepping wraps around and skips pictures whose address cannot be shown.
  const step = direction => {
    for (let offset = 1; offset < pictures.length; offset++) {
      if (showPicture((current + direction * offset + pictures.length) % pictures.length)) return;
    }
  };
  document.querySelectorAll('[data-reading-content] figure.article-image img').forEach(image => {
    // Linked illustrations are navigation, not zoom controls. Never hijack them.
    if (image.closest('a, button')) return;
    const index = pictures.push(image) - 1;
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'article-image-open';
    button.setAttribute('aria-label', dialog.dataset.openLabel + (image.alt ? ': ' + image.alt : ''));
    button.setAttribute('aria-haspopup', 'dialog');
    button.setAttribute('aria-controls', dialog.id);
    image.before(button);
    button.append(image);
    button.addEventListener('click', () => {
      if (!showPicture(index)) return;
      opener = button;
      previousOverflow = document.body.style.overflow;
      document.body.style.overflow = 'hidden';
      dialog.showModal();
      close.focus();
    });
  });
  const browsing = pictures.length > 1;
  browse.hidden = !browsing;
  previous.addEventListener('click', () => step(-1));
  next.addEventListener('click', () => step(1));
  zoom.addEventListener('click', () => {
    const actual = dialog.classList.toggle('reader-image-actual');
    zoom.setAttribute('aria-pressed', String(actual));
  });
  close.addEventListener('click', () => dialog.close());
  dialog.addEventListener('click', event => {
    if (event.target !== dialog) return;
    const rect = dialog.getBoundingClientRect();
    if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) dialog.close();
  });
  dialog.addEventListener('keydown', event => {
    if (browsing && (event.key === 'ArrowLeft' || event.key === 'ArrowRight')) { event.preventDefault(); step(event.key === 'ArrowLeft' ? -1 : 1); return; }
    if (event.key !== 'Tab') return;
    const first = browsing ? previous : original;
    if (event.shiftKey && document.activeElement === first) { event.preventDefault(); close.focus(); }
    else if (!event.shiftKey && document.activeElement === close) { event.preventDefault(); first.focus(); }
  });
  dialog.addEventListener('close', () => {
    document.body.style.overflow = previousOverflow || '';
    full.removeAttribute('src');
    opener?.focus({ preventScroll: true });
  });
})();

(function () {
  'use strict';
  // One voice at a time: starting a player with sound pauses the others on the
  // page. Muted loops (videos used as animations) are neither paused nor pausing.
  document.addEventListener('play', event => {
    if (event.target.muted) return;
    document.querySelectorAll('video, audio').forEach(player => {
      if (player !== event.target && !player.muted) player.pause();
    });
  }, true);
})();

/* The Webmention form posts to the site's own endpoint. Without script it is a
   plain form; with script the answer is shown in place instead of a bare page. */
(function () {
  'use strict';
  const form = document.querySelector('[data-testid="webmention-form"]');
  if (!form) return;
  const status = form.querySelector('[role="status"]');
  const button = form.querySelector('button[type="submit"]');
  form.addEventListener('submit', event => {
    event.preventDefault();
    if (!form.reportValidity()) return;
    button.disabled = true;
    fetch(form.action, {method: 'POST', body: new URLSearchParams(new FormData(form))})
      .then(response => {
        if (response.ok) {
          status.textContent = form.dataset.sent;
          form.reset();
          return;
        }
        // Never append a raw server error to the localized message.
        status.textContent = form.dataset.failed;
      })
      .catch(error => { status.textContent = form.dataset.failed; })
      .finally(() => { button.disabled = false; });
  });
})();

/* Copy buttons (the fediverse handle on a profile): copy, then say so briefly.
   The leading semicolon ends the call above: without it the file read as
   ready(...)(function ...) and every later script failed. */
;(function () {
    function bindCopyButtons() {
        document.querySelectorAll('[data-copy-text]').forEach(function (button) {
            var label = button.textContent;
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
    }
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', bindCopyButtons); else bindCopyButtons();
})();
