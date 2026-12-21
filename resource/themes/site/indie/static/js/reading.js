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
})();

(function () {
  'use strict';
  const toc = document.querySelector('.indie-toc');
  if (!toc) return;
  const details = toc.querySelector('details');
  const toggle = toc.querySelector('summary');
  const section = toc.querySelector('.toc-section');
  const count = section.textContent;
  const list = toc.querySelector('.toc');
  const content = document.getElementById('article-body');
  // Use only the headings already included for this reader by the server.
  const items = Array.from(list.querySelectorAll('a[href^="#"]'), link => {
    let id = link.hash.slice(1);
    try { id = decodeURIComponent(id); } catch (_) { /* Literal percent in a heading. */ }
    return { link, heading: document.getElementById(id) };
  }).filter(item => item.heading && content.contains(item.heading));
  if (!items.length) return;

  const wide = matchMedia('(min-width: 85rem)');
  let current;
  function revealCurrent() {
    if (!current || !details.open || list.contains(document.activeElement)) return;
    // scrollIntoView would also move the article while the reader scrolls.
    const { offsetTop, offsetHeight } = current.link;
    if (offsetTop < list.scrollTop || offsetTop + offsetHeight > list.scrollTop + list.clientHeight) {
      list.scrollTop = offsetTop - list.clientHeight / 2;
    }
  }
  // Ignore small trackpad reversals. A section jump keeps the control
  // visible so the reader can choose another heading immediately.
  let lastScroll = window.scrollY;
  let jumping = false;
  function updateBar() {
    const y = window.scrollY;
    if (wide.matches || details.open || content.getBoundingClientRect().top > 0 || jumping) {
      toc.classList.remove('reading-down');
    } else if (Math.abs(y - lastScroll) >= 10) {
      toc.classList.toggle('reading-down', y > lastScroll);
    } else return;
    lastScroll = y;
  }
  let scheduled = false;
  function update() {
    scheduled = false;
    if (!wide.matches && details.open && toggle.getBoundingClientRect().top < 0) details.open = false;
    updateBar();
    // Find the last heading past the reading line without measuring every
    // heading on each scroll. Images and embedded polls can change offsets.
    let start = 0, end = items.length;
    const line = wide.matches ? 72 : toggle.offsetHeight + 48;
    while (start < end) {
      const mid = Math.floor((start + end) / 2);
      if (items[mid].heading.getBoundingClientRect().top <= line) start = mid + 1;
      else end = mid;
    }
    if (current === items[start - 1]) return;
    current?.link.removeAttribute('aria-current');
    current = items[start - 1];
    current?.link.setAttribute('aria-current', 'location');
    section.textContent = current ? current.link.querySelector('.toc-text').textContent : count;
    revealCurrent();
  }
  function schedule() {
    if (scheduled) return;
    scheduled = true;
    requestAnimationFrame(update);
  }
  function layout() {
    jumping = false;
    lastScroll = window.scrollY;
    toc.classList.remove('reading-down');
    details.open = wide.matches;
    schedule();
  }
  toc.classList.add('sticky');
  wide.addEventListener('change', layout);
  window.addEventListener('scroll', schedule, { passive: true });
  window.addEventListener('resize', schedule);
  if (typeof ResizeObserver !== 'undefined') new ResizeObserver(schedule).observe(content);
  details.addEventListener('toggle', revealCurrent);
  items.forEach(({link, heading}) => link.addEventListener('click', event => {
    if (event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
    if (!wide.matches) {
      details.open = false;
      jumping = true;
      // A jump near the end may stop short of the usual anchor offset.
      requestAnimationFrame(() => requestAnimationFrame(() => { jumping = false; }));
    }
    // Keep native fragment navigation and move keyboard focus into the text.
    heading.tabIndex = -1;
    heading.focus({ preventScroll: true });
  }));
  function closeOutside(event) {
    if (!wide.matches && details.open && !toc.contains(event.target)) details.open = false;
  }
  document.addEventListener('click', closeOutside);
  document.addEventListener('focusin', closeOutside);
  toc.addEventListener('keydown', event => {
    if (event.key === 'Escape' && details.open) {
      details.open = false;
      toggle.focus({ preventScroll: true });
    }
  });
  layout();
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
