import {afterEach, expect, spyOn, test, vi} from 'bun:test';
import {mentionAt, mentionEdit, mentionSearch} from '../resource/themes/site/shared/static/comment-mention-search.js';
import {mentionPlacement} from '../resource/themes/site/shared/static/comment-mentions.js';

const viewport = {offsetLeft: 20, offsetTop: 40, width: 390, height: 300};
const menu = {width: 300, height: 100};

test('anchor below the caret until the menu no longer fits, then flip and clamp to the visual viewport', () => {
  const caret = {left: 64, top: 208, bottom: 228};
  expect(mentionPlacement(caret, menu, viewport)).toEqual({left: 64, top: 232, maxHeight: 100});
  expect(mentionPlacement({left: 386, top: 209, bottom: 229}, menu, viewport))
    .toEqual({left: 102, top: 105, maxHeight: 157});
  expect(mentionPlacement({...caret, left: 20}, menu, viewport)?.left).toBe(28);
});

test('when neither side fits use the larger side, never cover the caret or follow it offscreen', () => {
  const large = {...menu, height: 270};
  expect(mentionPlacement({left: 50, top: 160, bottom: 180}, large, viewport))
    .toEqual({left: 50, top: 184, maxHeight: 148});
  expect(mentionPlacement({left: 50, top: 220, bottom: 240}, large, viewport))
    .toEqual({left: 50, top: 48, maxHeight: 168});
  const caret = {left: 64, top: 100, bottom: 120};
  for (const outside of [{top: 20, bottom: 40}, {top: 340, bottom: 360}, {left: 19}, {left: 411}]) {
    expect(mentionPlacement({...caret, ...outside}, menu, viewport)).toBeNull();
  }
  expect(mentionPlacement(caret, menu, {...viewport, height: 0})).toBeNull();
  expect(mentionPlacement(caret, menu, {...viewport, offsetLeft: caret.left, width: 0})).toBeNull();
  expect(mentionPlacement(caret, menu, {...viewport, offsetTop: 99, height: 22})).toBeNull();
});

function query(text: string) {
  return mentionAt(text, text.length)?.query;
}

test('an at sign starts an empty query; a second at sign belongs to the same account', () => {
  for (const prefix of ['', ' ', '\n', '你好', '（', '「', '转发：', '他说“', 'Hi,', 'reply:', '参考；', '@previous ，']) {
    for (const name of ['', '阿明', 'reader_2', 'Renée', 'first.last-1@', 'user@host.example:8443']) {
      expect(query(prefix + '@' + name)).toBe(name);
    }
  }
  expect(mentionAt('@a', 0)).toBeNull();
  expect(mentionAt('@a', 1, 2)).toBeNull();
  expect(mentionAt('@a', 3)).toBeNull();
  expect(mentionAt('@a', -1)).toBeNull();
  const longest = 'a'.repeat(64) + '@' + ('example.test.'.repeat(19) + 'domain') + ':65535';
  expect(query('@' + longest)).toBe(longest);
  expect(query('@a' + longest)).toBeUndefined();
});

test('replace only the current token, reusing one separator and preserving UTF-16 offsets and later text', () => {
  const prefix = '𠮷 @reader 前文';
  for (const suffix of ['后文', ' 后文', '，@other', '\n尾行', '']) {
    const draft = prefix + '@阿' + suffix;
    const token = mentionAt(draft, prefix.length + 2);
    expect(token).toEqual({start: prefix.length, end: prefix.length + 2, query: '阿'});
    const {start, end, text} = mentionEdit(draft, token!, '@reader@example.org');
    expect(text).toBe('@reader@example.org ');
    expect(draft.slice(0, start) + text + draft.slice(end)).toBe(prefix + text + suffix.replace(/^ /, ''));
  }
});

test('addresses, paths, link targets and code never become search terms', () => {
  for (const input of [
    '', 'plain text', '@name ', '@@', '@a@b@c', '\\@name', 'alice@example.org', 'name+tag@host.tld',
    'https://site.test/@account', 'https://example.org/?to=@name', 'www.site.test/中文@a', '/@name',
    '[label](@name', '![alt](<@name', '[ref]: @name', '[a](nested(foo) @name', '[link](url "@title',
    '`@code', '``literal ` @code', '    @indented', '\t@code', '```js\n@code', '~~~\n@code',
    '````\n```\n@code', '> ```\n> @code', '```\n~~~\n@code', '`inline\n@code', '[link](\n@target',
  ]) expect(mentionAt(input, input.length)).toBeNull();
  for (const prefix of ['[label](url)', '`@code`', '`` ` ``', '~~~\n@code\n~~~\n', '> ```\n> @code\n> ```\n']) {
    expect(query(prefix + ' @next')).toBe('next');
  }
});

const author = {handle: '@author', name: '作者甲', role: 'author', avatar: '/logo.png'};
const participant = {handle: '@reader@host.test', name: '读者乙', role: 'participant', avatar: '/logo.png'};
const slug = '讨论 / ?&';

afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
});

function discussion(publication = false) {
  vi.useFakeTimers();
  const requests: {url: string; options: RequestInit; respond: (response: Response) => void}[] = [];
  // Complete even an aborted fetch, like a response already waiting for JSON
  // decoding. Outdated results must not update either the list or its cache.
  const http: {fetch: (url: string, options: RequestInit) => Promise<Response>} = globalThis;
  spyOn(http, 'fetch').mockImplementation((url, options) => new Promise<Response>(respond => {
    requests.push({url, options, respond});
  }));
  const show = vi.fn();
  const mentions = mentionSearch(slug, show, publication);
  async function reply(response: Response, index = requests.length - 1) {
    requests[index]!.respond(response);
    await Promise.resolve();
    await Promise.resolve();
  }
  return {mentions, requests, show, reply};
}

test('debounce per editor, encode exactly one query, and reuse only the current reply’s authorized results', async () => {
  const {mentions, requests, show, reply} = discussion();
  mentions.search('abc', 'parent');
  vi.advanceTimersByTime(149);
  mentions.search('', 'parent');
  vi.advanceTimersByTime(149);
  expect(requests).toHaveLength(0);
  vi.advanceTimersByTime(1);
  expect(requests).toHaveLength(1);
  const address = new URL(requests[0]!.url, 'https://site.test');
  expect(address.pathname).toBe('/api/comment/mentions');
  expect(Object.fromEntries(address.searchParams)).toEqual({slug, q: '', reply_to: 'parent'});
  await reply(Response.json({candidates: [author, participant], remote: true}));
  expect(show).toHaveBeenLastCalledWith([author, participant], '', false);
  mentions.search('读者', 'parent');
  expect(show).toHaveBeenLastCalledWith([participant], '', false);
  mentions.search('ReadER@host', 'parent');
  expect(show).toHaveBeenLastCalledWith([participant], '', false);
  expect(requests).toHaveLength(1);
  mentions.search('', 'other');
  expect(show).toHaveBeenLastCalledWith([], '', false);
  mentions.cancel();
  vi.advanceTimersByTime(150);
  expect(requests).toHaveLength(1);
});

test('instant results prioritize exact accounts and match both parts of a qualified prefix independently', async () => {
  const {mentions, requests, show, reply} = discussion();
  const byName = {...author, name: 'Reader'};
  const byPrefix = {...participant, handle: '@reader_group@host.test'};
  const byNickname = {...author, handle: '@local', name: 'also reader@host.test'};
  mentions.search('', '');
  vi.advanceTimersByTime(150);
  await reply(Response.json({candidates: [byName, byPrefix, byNickname, participant], remote: true}));
  mentions.search('Reader', '');
  expect(show).toHaveBeenLastCalledWith([participant, byName, byPrefix, byNickname], '', false);
  mentions.search('rea@HOST', '');
  expect(show).toHaveBeenLastCalledWith([byPrefix, participant], '', false);
  mentions.search('reader@host.test', '');
  expect(show).toHaveBeenLastCalledWith([participant, byPrefix], '', false);
  mentions.search('eader@host', '');
  expect(show).toHaveBeenLastCalledWith([], '', false);
  mentions.search('host', '');
  expect(show).toHaveBeenLastCalledWith([byNickname, byPrefix, participant], '', false);
  mentions.cancel();
  expect(requests).toHaveLength(1);
});

test('a precise local handle ranks above the same username from another server', async () => {
  const {mentions, show, reply} = discussion();
  const local = {...author, handle: '@reader'};
  mentions.search('', '');
  vi.advanceTimersByTime(150);
  await reply(Response.json({candidates: [participant, local], remote: true}));
  mentions.search('ReAdEr', '');
  expect(show).toHaveBeenLastCalledWith([local, participant], '', false);
  mentions.cancel();
});

test('the publication picker sends only its term and cannot use comment discovery', async () => {
  const {mentions, requests, show, reply} = discussion(true);
  mentions.search('name@host.test', 'parent');
  vi.advanceTimersByTime(150);
  expect(requests).toHaveLength(1);
  const url = new URL(requests[0]!.url, 'https://site.test');
  expect(url.pathname).toBe('/account/api/mentions');
  expect([...url.searchParams]).toEqual([['q', 'name@host.test']]);
  await reply(Response.json({candidates: [], remote: true}));
  expect(show).toHaveBeenLastCalledWith([], 'empty', false);
  await mentions.resolve();
  expect(requests).toHaveLength(1);
});

test('cancel in-flight queries immediately, ignore late results and limit distinct accounts to eight', async () => {
  const {mentions, requests, show, reply} = discussion();
  mentions.search('a', '');
  vi.advanceTimersByTime(150);
  mentions.search('b', '');
  expect(requests[0]!.options.signal!.aborted).toBe(true);
  vi.advanceTimersByTime(150);
  const people = Array.from({length: 12}, (_, i) => ({...author, handle: '@b' + i}));
  await reply(Response.json({candidates: [people[0], {...author, handle: '@B0'}, ...people], remote: true}));
  await reply(Response.json({candidates: [author], remote: true}), 0);
  expect(show).toHaveBeenLastCalledWith(people.slice(0, 8), '', false);
  mentions.search('author', '');
  expect(show).toHaveBeenLastCalledWith([], '', false);
  vi.advanceTimersByTime(150);
  await reply(new Response(null, {status: 403}));
  expect(show).toHaveBeenLastCalledWith([], 'failed', false);
  mentions.search('b', '');
  expect(show).toHaveBeenLastCalledWith([], '', false);
  mentions.cancel();
});

test('resolve only a complete unknown federated handle, once, after explicit selection', async () => {
  const {mentions, requests, show, reply} = discussion();
  const account = 'reader@host.test';
  mentions.search(account, 'parent');
  vi.advanceTimersByTime(150);
  expect(new URL(requests[0]!.url, 'https://site.test').searchParams.get('q')).toBe(account);
  await reply(Response.json({candidates: [], remote: true}));
  expect(show).toHaveBeenLastCalledWith([], '', true);
  vi.advanceTimersByTime(1000);
  expect(requests).toHaveLength(1);
  const pending = mentions.resolve();
  mentions.resolve();
  expect(show).toHaveBeenLastCalledWith([], 'resolving', false);
  expect(requests).toHaveLength(2);
  expect(requests[1]!.url).toBe('/api/comment/mentions/resolve');
  expect(requests[1]!.options.method).toBe('POST');
  expect(JSON.parse(String(requests[1]!.options.body))).toEqual({slug, handle: '@' + account});
  await reply(Response.json({candidates: [participant], remote: true}));
  await pending;
  expect(show).toHaveBeenLastCalledWith([participant], '', false);
  mentions.resolve();
  expect(requests).toHaveLength(2);
});

test('a reply change cancels discovery, and malformed responses clear previously authorized suggestions', async () => {
  const {mentions, requests, show, reply} = discussion();
  mentions.search('person@other.test', 'parent');
  vi.advanceTimersByTime(150);
  await reply(Response.json({candidates: [], remote: true}));
  const discovery = mentions.resolve();
  mentions.search('读者', 'other');
  expect(requests[1]!.options.signal!.aborted).toBe(true);
  vi.advanceTimersByTime(150);
  await reply(Response.json({candidates: [participant, {...author, role: ''}], remote: true}));
  await reply(Response.json({candidates: [author], remote: true}), 1);
  await discovery;
  mentions.search('', 'other');
  expect(show).toHaveBeenLastCalledWith([participant], '', false);
  vi.advanceTimersByTime(150);
  await reply(new Response('invalid JSON'));
  expect(show).toHaveBeenLastCalledWith([], 'failed', false);
  mentions.search('', 'other');
  expect(show).toHaveBeenLastCalledWith([], '', false);
  mentions.cancel();
});

test('partial, malformed, known, stale or disabled addresses cannot start discovery', async () => {
  const {mentions, requests, show, reply} = discussion();
  for (const term of ['reader', 'reader@', 'reader@host', 'reader@host.', 'reader@-host.test', 'x@a..b', 'x@a.b:0', 'x@a.b:65536']) {
    mentions.search(term, '');
    vi.advanceTimersByTime(150);
    await reply(Response.json({candidates: [], remote: true}));
    expect(show).toHaveBeenLastCalledWith([], 'empty', false);
    mentions.resolve();
  }
  mentions.search('READER@HOST.test', '');
  vi.advanceTimersByTime(150);
  await reply(Response.json({candidates: [participant], remote: true}));
  expect(show).toHaveBeenLastCalledWith([participant], '', false);
  mentions.resolve();
  mentions.search('other@host.test:8443', '');
  vi.advanceTimersByTime(150);
  await reply(Response.json({candidates: [], remote: true}));
  expect(show).toHaveBeenLastCalledWith([], '', true);
  mentions.search('other@host.test', '');
  mentions.resolve();
  vi.advanceTimersByTime(150);
  await reply(Response.json({candidates: [], remote: false}));
  expect(show).toHaveBeenLastCalledWith([], 'disabled', false);
  mentions.resolve();
  expect(requests.every(request => request.url.startsWith('/api/comment/mentions?'))).toBe(true);
});
