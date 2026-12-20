// A form marked data-submit-once (a private message, a reply) goes once:
// clicked twice, it went out twice. Its buttons are disabled once it is on
// its way (its own checks, run before, may stop it), after its data is
// taken; the page shown again from the history enables them.
document.addEventListener('submit', function (event) {
    var form = event.target;
    if (event.defaultPrevented || !form.matches || !form.matches('[data-submit-once]')) return;
    if (form.dataset.sending) { event.preventDefault(); return; }
    form.dataset.sending = '1';
    setTimeout(function () {
        form.querySelectorAll('button').forEach(function (button) { button.disabled = true; button.setAttribute('aria-busy', 'true'); });
    }, 0);
});
window.addEventListener('pageshow', function () {
    document.querySelectorAll('form[data-sending]').forEach(function (form) {
        delete form.dataset.sending;
        form.querySelectorAll('button[aria-busy]').forEach(function (button) { button.disabled = false; button.removeAttribute('aria-busy'); });
    });
});
