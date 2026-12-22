// Keep the native disclosure usable with a keyboard and near the viewport edge.
(() => {
  const selector = 'details.connection-menu';
  const current = () => document.querySelector(selector + '[open]');
  function positionMenu(menu) {
    if (!menu) return;
    const trigger = menu.querySelector('summary').getBoundingClientRect();
    const options = menu.querySelector('.connection-options');
    const below = window.innerHeight - trigger.bottom - 12;
    const above = trigger.top - 76;
    const up = below < options.scrollHeight && above > below;
    menu.classList.toggle('open-above', up);
    options.style.maxHeight = Math.max(100, up ? above : below) + 'px';
  }
  document.addEventListener('toggle', event => {
    if (event.target.matches?.(selector) && event.target.open) positionMenu(event.target);
  }, true);
  function closeOutside(event) {
    const menu = current();
    if (menu && !menu.contains(event.target)) menu.open = false;
  }
  document.addEventListener('click', closeOutside);
  document.addEventListener('focusin', closeOutside);
  document.addEventListener('keydown', event => {
    if (event.key !== 'Escape') return;
    const menu = current();
    if (menu) {
      menu.open = false;
      menu.querySelector('summary').focus();
    }
  });
  window.addEventListener('resize', () => positionMenu(current()));
})();
