// Textarea offsets are UTF-16 offsets. Return the smallest edit and the range
// to select inside it, so the caller can apply it as one undoable operation.
function edit(start, end, text, from = 0, to = text.length) {
    return {start, end, text, from, to};
}

function block(draft, start, end, text, from, to) {
    // Without a blank line, a following paragraph can be swallowed by a
    // Markdown quote or list. Reuse line breaks the reader already typed.
    const before = draft.slice(0, start);
    const after = draft.slice(end);
    const left = !before || before.endsWith('\n\n') ? '' : before.endsWith('\n') ? '\n' : '\n\n';
    const right = !after || after.startsWith('\n\n') ? '' : after.startsWith('\n') ? '\n' : '\n\n';
    return edit(start, end, left + text + right, left.length + from, left.length + to);
}

const prefixes = {quote: /^> ?/, ordered: /^\d+[.)] +/, unordered: /^[-*+] +/};

function formatLines(action, draft, start, end) {
    const caret = start === end;
    // A selection ending at column zero does not include the next line.
    if (!caret && draft[end - 1] === '\n') end--;
    start = draft.slice(0, start).lastIndexOf('\n') + 1;
    const next = draft.indexOf('\n', end);
    end = next === -1 ? draft.length : next;
    const lines = draft.slice(start, end).split('\n');
    const marker = prefixes[action];
    const remove = lines.some(line => marker.test(line)) && lines.every(line => !line || marker.test(line));
    let number = 0;
    const text = lines.map(line => {
        if (remove) return line.replace(marker, '');
        if (!line && lines.length > 1) return action === 'quote' ? '>' : '';
        if (action === 'quote') return '> ' + line;
        const prefix = action === 'ordered' ? ++number + '. ' : '- ';
        return prefix + line.replace(prefixes.ordered, '').replace(prefixes.unordered, '');
    }).join('\n');
    if (remove) return edit(start, end, text);
    return block(draft, start, end, text, caret ? text.length : 0, text.length);
}

function backticks(text, minimum) {
    let size = minimum;
    for (const match of text.matchAll(/`+/g)) size = Math.max(size, match[0].length + 1);
    return '`'.repeat(size);
}

export function formatSelection(action, draft, start, end) {
    if (Object.hasOwn(prefixes, action)) return formatLines(action, draft, start, end);
    let value = draft.slice(start, end);
    if (action === 'block') {
        const fence = backticks(value, 3);
        const opening = fence + '\n';
        const closing = (value.endsWith('\n') ? '' : '\n') + fence;
        return block(draft, start, end, opening + value + closing, opening.length, opening.length + value.length);
    }
    // A delimiter beside a space is literal in Markdown. Leave spaces
    // outside the emphasis when a double click selected a whole word.
    if (value.trim()) {
        start += value.length - value.trimStart().length;
        end -= value.length - value.trimEnd().length;
        value = draft.slice(start, end);
    }
    const marker = action === 'code' ? backticks(value, 1) : {bold: '**', italic: '*', strike: '~~'}[action];
    const pad = action === 'code' && (value.startsWith('`') || value.endsWith('`')) ? ' ' : '';
    const opening = marker + pad;
    const closing = pad + marker;
    const before = draft.slice(0, start);
    const after = draft.slice(end);
    // Two stars on either side mean bold. Italic should add a third,
    // rather than silently turn off bold.
    const onlyBold = action === 'italic' && /(^|[^*])\*\*$/.test(before) && /^\*\*(?!\*)/.test(after);
    if (!onlyBold && before.endsWith(opening) && after.startsWith(closing)) {
        return edit(start - opening.length, end + closing.length, value);
    }
    return edit(start, end, opening + value + closing, opening.length, opening.length + value.length);
}

export function linkMarkdown(image, label, address) {
    const url = address.trim();
    if (!/^https?:\/\/[^/\s]/i.test(url) || /[\r\n\t\\]/.test(url) || !URL.canParse(url)) return null;
    const text = label.replace(/[\\[\]]/g, '\\$&');
    // An unmatched ')' otherwise terminates the destination early.
    const target = url.replace(/[ <>]/g, encodeURIComponent);
    const destination = /[()]/.test(target) ? '<' + target + '>' : target;
    return (image ? '!' : '') + '[' + text + '](' + destination + ')';
}
