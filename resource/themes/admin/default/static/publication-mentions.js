import {bindMentions} from '/static/site/shared/comment-mentions.js';

const editor = document.querySelector('#editSection, #noteContent');
const menu = document.querySelector('.publication-mentions');
const visibility = document.querySelector('#articleVisibility, #statusAudience');
const template = document.getElementById('selTemplate');

// Vditor has a textarea in source mode, but replaces text nodes while
// editing in rich modes. A response is valid only for the original caret.
function read() {
    if (visibility?.value !== 'public' || (template && template.value !== '1')) return null;
    const field = document.activeElement;
    if (!editor.contains(field)) return null;
    if (field.matches('textarea.vditor-sv')) {
        return {node: field, draft: field.value, caret: field.selectionStart, end: field.selectionEnd};
    }
    const selection = window.getSelection();
    const node = selection?.anchorNode;
    if (!selection?.isCollapsed || !field.isContentEditable || node?.nodeType !== Node.TEXT_NODE ||
        !field.contains(node) || node.parentElement.closest('code, a, [data-type="code-block"]')) return null;
    return {node, draft: node.data, caret: selection.anchorOffset, end: selection.focusOffset};
}

function insert(node, start, end, text) {
    if (node instanceof HTMLTextAreaElement) node.setSelectionRange(start, end);
    else window.getSelection().setBaseAndExtent(node, start, node, end);
    // Plain text only. Keep the active editor's undo and dirty-state handling.
    if (!document.execCommand('insertText', false, text)) vditor.insertMD(text);
}

if (editor && menu) bindMentions(menu, editor, {read, insert});
