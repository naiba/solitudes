(() => {
    const form = document.querySelector('#compose .status-composer');
    const tools = form.querySelector('.status-tools');
    const { choices, poll_duration: amount, poll_unit: unit } = form.elements;

    // The plain HTML form exposes both optional sections. Once the toolbar is
    // active, turning one off keeps its draft but excludes it from validation
    // and submission, including an invalid duration left in a cancelled poll.
    for (const button of tools.querySelectorAll('[aria-controls]')) {
        const section = document.getElementById(button.getAttribute('aria-controls'));
        const field = section === form.elements.cw ? section : choices;
        function setActive(active) {
            section.hidden = section.disabled = !active;
            field.required = active;
            button.setAttribute('aria-expanded', String(active));
        }
        setActive(Boolean(field.value));
        button.addEventListener('click', () => {
            setActive(section.hidden);
            if (!section.hidden) field.focus();
        });
    }
    tools.hidden = false;

    function updateDuration() {
        const { min, max } = unit.selectedOptions[0].dataset;
        amount.hidden = amount.disabled = !min;
        amount.required = Boolean(min);
        if (min) {
            amount.min = min;
            amount.max = max;
        }
    }
    unit.addEventListener('change', updateDuration);
    updateDuration();
})();
