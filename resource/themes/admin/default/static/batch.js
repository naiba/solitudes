// Batch actions on admin lists: the bar (admin/batch_bar) and the item
// check boxes (admin/batch_check) on one page. The selected items go to
// /admin/batch/{kind} in one request; the page reloads with the result.
(function () {
    const bar = document.querySelector('[data-batch]');
    if (!bar) return;
    const items = () => Array.from(document.querySelectorAll('[data-batch-item]'));
    const all = bar.querySelector('[data-batch-all]');
    const count = bar.querySelector('[data-batch-count]');
    const buttons = Array.from(bar.querySelectorAll('[data-batch-action]'));
    function update() {
        const list = items();
        const selected = list.filter(item => item.checked);
        count.textContent = selected.length ? bar.dataset.selectedLabel.replace('{0}', selected.length) : bar.dataset.noneLabel;
        buttons.forEach(button => { button.disabled = selected.length === 0; });
        all.checked = list.length > 0 && selected.length === list.length;
        all.indeterminate = selected.length > 0 && selected.length < list.length;
        all.disabled = list.length === 0;
        list.forEach(item => {
            const row = item.closest('tr, li, [data-batch-row]');
            if (row) row.classList.toggle('is-selected', item.checked);
        });
    }
    all.addEventListener('change', () => {
        items().forEach(item => { item.checked = all.checked; });
        update();
    });
    document.addEventListener('change', event => {
        if (event.target.matches('[data-batch-item]')) update();
    });
    buttons.forEach(button => button.addEventListener('click', () => {
        const ids = items().filter(item => item.checked).map(item => item.value);
        if (!ids.length) return;
        if (!confirm(button.dataset.confirm.replace('{0}', ids.length))) return;
        window.showLoading && showLoading();
        fetch('/admin/batch/' + bar.dataset.batch, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ action: button.dataset.batchAction, ids: ids }),
        }).then(async response => {
            const text = await response.text();
            if (!response.ok) throw new Error(text || response.statusText);
            return JSON.parse(text);
        }).then(result => {
            if (result.failed && result.failed.length) alert(bar.dataset.failedLabel.replace('{0}', result.failed.length));
            location.reload();
        }).catch(error => {
            window.hideLoading && hideLoading();
            alert(error.message);
        });
    }));
    update();
})();
