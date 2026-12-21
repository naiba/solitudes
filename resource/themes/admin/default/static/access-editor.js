/* Native Markdown fences survive all Vditor modes without custom HTML nodes. */
window.SolitudesAccessEditor = (() => {
    let editor;
    let savedRange, savedTextSelection;
    const dialog = () => document.getElementById('accessDialog');
    function fence(content, level) {
        // A longer outer fence safely contains code examples and nested blocks.
        const runs = content.match(/`+/g) || [];
        const marker = '`'.repeat(Math.max(3, ...runs.map(run => run.length + 1)));
        return '\n\n' + marker + (level === 'spoiler' ? level : 'access:' + level) + '\n' + content.trim() + '\n' + marker + '\n\n';
    }
    function open(vditor, rootID, spoiler = false, tip) {
        const title = document.getElementById('accessDialogTitle');
        title.dataset.accessTitle ||= title.textContent;
        title.textContent = spoiler ? tip : title.dataset.accessTitle;
        document.getElementById('insertAccess').textContent = title.textContent;
        dialog().querySelector('label[for=accessLevel]').hidden = spoiler;
        document.getElementById('accessLevel').hidden = spoiler;
        document.getElementById('accessHelp').hidden = spoiler;
        document.getElementById('spoilerHelp').hidden = !spoiler;
        editor = vditor;
        savedRange = null;
        savedTextSelection = null;
        const root = document.getElementById(rootID);
        const selection = window.getSelection();
        if (selection.rangeCount && root.contains(selection.getRangeAt(0).startContainer)) {
            savedRange = selection.getRangeAt(0).cloneRange();
        }
        const source = root.querySelector('textarea.vditor-sv');
        if (source && source.getClientRects().length) {
            savedTextSelection = {source, start:source.selectionStart, end:source.selectionEnd};
        }
        // In source mode the toolbar has focus by now. Window selection no
        // longer includes the textarea, but its selection offsets are intact.
        document.getElementById('accessContent').value = savedTextSelection
            ? source.value.slice(source.selectionStart, source.selectionEnd)
            : savedRange?.toString() || vditor.getSelection() || '';
        dialog().showModal();
    }
    document.addEventListener('DOMContentLoaded', () => {
        document.getElementById('insertAccess').addEventListener('click', () => {
            const access = document.getElementById('accessLevel');
            const level = access.hidden ? 'spoiler' : access.value;
            const content = document.getElementById('accessContent').value;
            if (!content.trim()) { document.getElementById('accessContent').focus(); return; }
            dialog().close();
            editor.focus();
            if (savedTextSelection) {
                savedTextSelection.source.setSelectionRange(savedTextSelection.start, savedTextSelection.end);
            } else if (savedRange) {
                const selection = window.getSelection();
                selection.removeAllRanges();
                selection.addRange(savedRange);
            }
            // insertValue treats input as HTML and collapses the selection,
            // leaving the original text public. insertMD replaces it safely.
            editor.insertMD(fence(content, level));
        });
    });
    function tool(getEditor, rootID, tip) {
        return {
            name: 'restricted-content', tip,
            icon: '<svg viewBox="0 0 24 24"><path d="M6 10V6a6 6 0 0 1 12 0v4h2v14H4V10zm2 0h8V6a4 4 0 0 0-8 0z"/></svg>',
            click() { open(getEditor(), rootID); }
        };
    }
    function spoilerTool(getEditor, rootID, tip) {
        return {
            name: 'spoiler', tip, className: 'spoiler-tool',
            icon: '<svg viewBox="0 0 24 24"><path d="m2 4 2-2 18 18-2 2-4-4A13 13 0 0 1 1 12a18 18 0 0 1 5-5zm6 6a5 5 0 0 0 6 6zm3-5a13 13 0 0 1 12 7l-3 4-4-4a5 5 0 0 0-5-5z"/></svg>',
            click() { open(getEditor(), rootID, true, tip); }
        };
    }
    return {open, fence, tool, spoilerTool};
})();
