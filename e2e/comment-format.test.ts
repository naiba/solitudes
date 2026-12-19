import { expect, test } from 'bun:test';
import { formatSelection, linkMarkdown } from '../resource/themes/site/shared/static/comment-format.js';

// The edit contains only the replacement, so a selection in a long draft can
// be undone without replacing or losing focus on the entire textarea.
function edit(action: string, draft: string, start = 0, end = draft.length) {
  const change = formatSelection(action, draft, start, end);
  return {
    draft: draft.slice(0, change.start) + change.text + draft.slice(change.end),
    selected: change.text.slice(change.from, change.to),
    cursor: change.start + change.from,
  };
}

test('inline formatting preserves neighboring text and whitespace, and a second click unwraps it', () => {
  for (const [action, marker] of [['bold', '**'], ['italic', '*'], ['strike', '~~'], ['code', '`']] as const) {
    const marked = edit(action, '😀 示例 !', 2, 6);
    expect(marked).toEqual({ draft: '😀 ' + marker + '示例' + marker + ' !', selected: '示例', cursor: 3 + marker.length });
    expect(edit(action, marked.draft, marked.cursor, marked.cursor + 2)).toEqual({draft: '😀 示例 !', selected: '示例', cursor: 3});
    expect(edit(action, '头尾', 1, 1)).toEqual({draft: '头' + marker + marker + '尾', selected: '', cursor: 1 + marker.length});
  }
  expect(edit('italic', '**词**', 2, 3).draft).toBe('***词***');
});

test('quote, ordered and unordered lists use whole lines, omit a trailing unselected line and toggle cleanly', () => {
  for (const [action, expected, prefix] of [
    ['quote', '> 第一\n> 第二', '> '],
    ['ordered', '1. 第一\n2. 第二', '1. '],
    ['unordered', '- 第一\n- 第二', '- '],
  ] as const) {
    const changed = edit(action, '第一\n第二\n尾行', 1, 6);
    expect(changed.draft).toBe(expected + '\n\n尾行');
    expect(changed.selected).toBe(expected);
    expect(edit(action, expected).draft).toBe('第一\n第二');
    expect(edit(action, '')).toEqual({draft: prefix, selected: '', cursor: prefix.length});
  }
  expect(edit('ordered', '- 甲\n- 乙').draft).toBe('1. 甲\n2. 乙');
  expect(edit('unordered', '1. 甲\n2. 乙').draft).toBe('- 甲\n- 乙');
  expect(edit('ordered', '甲\n\n乙').draft).toBe('1. 甲\n\n2. 乙');
  expect(edit('quote', '前文\n正文\n后文', 4, 4).draft).toBe('前文\n\n> 正文\n\n后文');
  expect(edit('unordered', '换行\n', 3, 3).draft).toBe('换行\n\n- ');
});

test('literal code delimiters survive inline code and fenced blocks with surrounding prose', () => {
  expect(edit('code', '`x`').draft).toBe('`` `x` ``');
  expect(edit('code', 'a`b').draft).toBe('``a`b``');
  const sample = 'foo\n```\nbar';
  const result = edit('block', '前' + sample + '后', 1, 1 + sample.length);
  expect(result.draft).toBe('前\n\n````\n' + sample + '\n````\n\n后');
  expect(result.selected).toBe(sample);
  expect(edit('block', '')).toEqual({draft: '```\n\n```', selected: '', cursor: 4});
});

test('link and image syntax escapes label delimiters and accepts only complete web addresses', () => {
  for (const address of ['', '/relative', 'example.org', 'javascript:alert(1)', 'https://', 'https://host.test/\nx', 'data:,text']) {
    expect(linkMarkdown(false, 'x', address)).toBeNull();
    expect(linkMarkdown(true, 'x', address)).toBeNull();
  }
  expect(linkMarkdown(false, '见[图]', ' https://example.org/a?q=1&b=2 ')).toBe('[见\\[图\\]](https://example.org/a?q=1&b=2)');
  expect(linkMarkdown(true, '山', 'http://example.org/山 图.jpg')).toBe('![山](http://example.org/山%20图.jpg)');
  expect(linkMarkdown(false, '', 'https://example.org')).toBe('[](https://example.org)');
});
