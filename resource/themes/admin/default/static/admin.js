(() => {
  'use strict';
  const sidebar = document.getElementById('admin-sidebar');
  const workspace = document.getElementById('admin-workspace');
  if (!sidebar || !workspace) return;
  const toggle = document.querySelector('[data-testid="admin-nav-toggle"]');
  const close = document.querySelector('[data-testid="admin-nav-close"]');
  const backdrop = document.querySelector('.sidebar-backdrop');
  const mobile = matchMedia('(max-width: 1023px)');
  let opened = false;
  function setNavigation(open, restoreFocus = false) {
    opened = open && mobile.matches;
    sidebar.classList.toggle('is-open', opened);
    sidebar.inert = mobile.matches && !opened;
    if (opened) {
      sidebar.setAttribute('aria-modal', 'true');
      sidebar.setAttribute('role', 'dialog');
    } else {
      sidebar.removeAttribute('aria-modal');
      sidebar.removeAttribute('role');
    }
    workspace.inert = opened;
    backdrop.hidden = !opened;
    document.body.classList.toggle('navigation-open', opened);
    toggle.setAttribute('aria-expanded', String(opened));
    if (opened) close.focus();
    else if (restoreFocus) toggle.focus();
  }
  toggle.addEventListener('click', () => setNavigation(!opened));
  close.addEventListener('click', () => setNavigation(false, true));
  backdrop.addEventListener('click', () => setNavigation(false, true));
  sidebar.addEventListener('click', event => {
    if (event.target.closest('a')) setNavigation(false);
  });
  document.addEventListener('keydown', event => {
    if (!opened) return;
    if (event.key === 'Escape') {
      event.preventDefault();
      setNavigation(false, true);
    }
    if (event.key === 'Tab') {
      const items = [...sidebar.querySelectorAll('a[href], button, input, select, [tabindex="0"]')].filter(el => !el.disabled && el.getClientRects().length);
      const first = items[0], last = items[items.length - 1];
      if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last.focus(); }
      else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first.focus(); }
    }
  });
  mobile.addEventListener('change', () => setNavigation(false));
  setNavigation(false);
  const heading = document.querySelector('main h1');
  if (heading) document.getElementById('admin-current-page').textContent = heading.textContent;

  const themeButton = document.querySelector('[data-testid="admin-theme-toggle"]');
  const systemTheme = matchMedia('(prefers-color-scheme: dark)');
  const schemes = ['auto', 'light', 'dark'];
  let choice = 'auto';
  function updateTheme(value) {
    choice = schemes.includes(value) ? value : 'auto';
    const theme = choice === 'auto' ? (systemTheme.matches ? 'dark' : 'light') : choice;
    const previous = document.documentElement.dataset.theme;
    document.documentElement.dataset.theme = theme;
    themeButton.dataset.themeState = choice;
    const label = themeButton.dataset.themeLabel + ': ' + themeButton.getAttribute('data-theme-' + choice);
    themeButton.setAttribute('aria-label', label);
    themeButton.title = label;
    themeButton.querySelector('i').className = {
      auto: 'fa-solid fa-circle-half-stroke', light: 'fa-regular fa-sun', dark: 'fa-regular fa-moon',
    }[choice];
    if (previous !== theme) document.dispatchEvent(new CustomEvent('solitudes:theme', { detail: theme }));
  }
  function readTheme() {
    try { updateTheme(localStorage.getItem('solitudes_theme')); } catch (_) { updateTheme(choice); }
  }
  readTheme();
  themeButton.addEventListener('click', () => {
    updateTheme(schemes[(schemes.indexOf(choice) + 1) % schemes.length]);
    try { localStorage.setItem('solitudes_theme', choice); } catch (_) {}
  });
  systemTheme.addEventListener('change', () => { if (choice === 'auto') updateTheme(choice); });
  window.addEventListener('storage', event => {
    if (event.key === 'solitudes_theme' || event.key === null) readTheme();
  });
  window.addEventListener('pageshow', event => { if (event.persisted) readTheme(); });
})();
