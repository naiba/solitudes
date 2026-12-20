(() => {
    const all = document.getElementById('source-select-all');
    if (all) {
        const items = Array.from(document.querySelectorAll('input[form="move-sources"]'));
        const move = document.querySelector('#move-sources button');
        const update = () => {
            const count = items.filter(item => item.checked).length;
            move.disabled = count === 0;
            all.checked = count === items.length;
            all.indeterminate = count > 0 && !all.checked;
        };
        all.parentElement.hidden = false;
        all.onchange = () => {
            items.forEach(item => item.checked = all.checked);
            update();
        };
        items.forEach(item => item.onchange = update);
        window.addEventListener('pageshow', update);
        update();
    }
    // Keep the draft and point to the offending field on duplicate names.
    const groups = document.querySelectorAll('.source-folder input[name=name]');
    for (const field of document.querySelectorAll('.source-group input[name=name]')) {
        field.oninput = () => field.setCustomValidity('');
        field.form.onsubmit = event => {
            if (event.submitter?.formNoValidate) return;
            if (Array.from(groups).some(other => other !== field && other.defaultValue === field.value.trim())) {
                event.preventDefault();
                field.setCustomValidity(field.closest('.following-list').dataset.duplicate);
                field.reportValidity();
            }
        };
    }
})();
