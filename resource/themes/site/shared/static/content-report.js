// The same menu and dialog serve every item on a page. Bind the target to
// the trigger, never to the current URL or to text supplied by another user.
(() => {
  const menu = document.getElementById('report-menu');
  const dialog = document.getElementById('report-dialog');
  if (!menu || !dialog || !dialog.showModal) return;
  const open = menu.querySelector('button');
  const form = dialog.querySelector('form');
  const reason = form.elements.reason;
  const submit = form.querySelector('[type=submit]');
  const error = form.querySelector('[role=alert]');
  const confirmation = dialog.querySelector('[data-confirmation]');
  let trigger;
  const showDialog = () => {
    if (popover && menu.matches(':popover-open')) menu.hidePopover();
    trigger.focus({preventScroll:true});
    dialog.querySelector('h2').textContent = trigger.dataset.reportLabel;
    dialog.querySelector('#report-context').textContent = trigger.dataset.reportContext;
    confirmation.hidden = true;
    form.hidden = false;
    error.textContent = '';
    form.reset();
    dialog.showModal();
  };
  const position = () => {
    const box = trigger.getBoundingClientRect();
    menu.style.left = Math.max(8, Math.min(innerWidth - menu.offsetWidth - 8, box.right - menu.offsetWidth)) + 'px';
    menu.style.top = (box.bottom + menu.offsetHeight + 8 < innerHeight ? box.bottom + 2 : box.top - menu.offsetHeight - 2) + 'px';
  };
  const popover = typeof menu.showPopover === 'function';
  if (popover) {
    menu.hidden = false;
    menu.addEventListener('beforetoggle', event => {
      const active = event.newState === 'open';
      trigger.setAttribute('aria-expanded', String(active));
      if (active) {
        window.addEventListener('resize', position);
        window.addEventListener('scroll', position, true);
      } else {
        window.removeEventListener('resize', position);
        window.removeEventListener('scroll', position, true);
      }
    });
    menu.addEventListener('keydown', event => {
      if (event.key === 'Escape') trigger.focus({preventScroll:true});
    });
  }
  const bindControl = control => {
    control.hidden = false;
    // Associate the trigger so the browser doesn't dismiss the popover on
    // pointerdown and reopen it when the same click reaches this handler.
    if (popover) control.popoverTargetElement = menu;
    control.addEventListener('click', event => {
      event.preventDefault();
      if (!popover) {
        trigger = control;
        showDialog();
        return;
      }
      if (menu.matches(':popover-open')) {
        menu.hidePopover();
        if (trigger === control) return;
      }
      trigger = control;
      open.querySelector('span').textContent = trigger.dataset.reportLabel;
      menu.showPopover({source:control});
      position();
      open.focus({preventScroll:true});
    });
  };
  const bindControls = root => root.querySelectorAll('button[data-report-kind]').forEach(bindControl);
  bindControls(document);
  document.addEventListener('discussion-loaded', event => bindControls(event.target));
  open.addEventListener('click', showDialog);
  dialog.querySelectorAll('[data-dismiss]').forEach(button => button.addEventListener('click', () => dialog.close()));
  dialog.addEventListener('close', () => {
    form.reset();
    trigger.focus({preventScroll:true});
  });
  form.addEventListener('submit', async event => {
    event.preventDefault();
    if (submit.disabled) return;
    if (!reason.value.trim()) {
      error.textContent = dialog.dataset.invalid;
      reason.focus();
      return;
    }
    const {reportKind:kind, reportId:id, generation = ''} = trigger.dataset;
    const body = new URLSearchParams({kind, id, generation, reason:reason.value});
    submit.disabled = true;
    error.textContent = '';
    // Closing the dialog must not show a late result against another item.
    const controller = new AbortController();
    const cancel = () => controller.abort();
    dialog.addEventListener('close', cancel, {once:true});
    try {
      const result = await fetch(form.action, {method:'POST', body, signal:controller.signal, redirect:'error', headers:{Accept:'application/json'}});
      if (controller.signal.aborted || !dialog.open) return;
      if (result.status !== 200 && result.status !== 201) {
        error.textContent = result.status === 400 ? dialog.dataset.invalid :
          [403,404].includes(result.status) ? dialog.dataset.unavailable : dialog.dataset.error;
        return;
      }
      form.hidden = true;
      confirmation.hidden = false;
      confirmation.querySelector('[role=status]').textContent = result.status === 201 ? dialog.dataset.sent : dialog.dataset.duplicate;
      confirmation.querySelector('button').focus();
    } catch {
      if (!controller.signal.aborted) error.textContent = dialog.dataset.error;
    } finally {
      dialog.removeEventListener('close', cancel);
      submit.disabled = false;
    }
  });
})();
