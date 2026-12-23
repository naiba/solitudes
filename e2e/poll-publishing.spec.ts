import { expect, test, type Page } from '@playwright/test';
import path from 'node:path';

declare const vditor: { getValue(): string; setValue(value: string): void; vditor: { lute: unknown } };
declare const SolitudesPublishGuard: { changed(): boolean };

// TestBrowserPollPublishing owns the server, accounts and PostgreSQL schema.
async function signIn(page: Page, role: 'author' | 'reader') {
  await page.context().addCookies([{
    name: process.env.E2E_POLL_COOKIE!, value: `poll-${role}`, url: process.env.E2E_BASE_URL!,
  }]);
}

test.beforeEach(async ({ page }) => {
  await signIn(page, 'author');
  // Serve the real editor and form library locally. Only the isolated
  // application's requests may go to the network during this workflow.
  await page.route('**/*', route => {
    const url = new URL(route.request().url());
    if (url.origin === process.env.E2E_BASE_URL) return route.continue();
    const headers = { 'access-control-allow-origin': '*' };
    if (url.pathname.endsWith('/jquery.min.js')) {
      return route.fulfill({ path: path.resolve('node_modules/jquery/dist/jquery.min.js'), headers });
    }
    const editor = url.pathname.match(/\/vditor@4\.0\.1\/dist\/(.+)$/);
    if (editor) return route.fulfill({ path: path.resolve('node_modules/vditor/dist', editor[1]!), headers });
    return route.abort();
  });
});

async function openEditor(page: Page, route = '/account/publish') {
  const response = await page.goto(route);
  expect(response?.status()).toBe(200);
  await page.waitForFunction(() => typeof vditor !== 'undefined' && !!vditor.vditor?.lute);
}

for (const [route, selector] of [['/account/publish', '#editSection textarea.vditor-sv'], ['/account/note', '#noteContent .vditor-ir [contenteditable=true]']] as const) {
  test(`author can pick a complete federated address on ${route}`, async ({page}) => {
    await openEditor(page, route);
    const field = page.locator(selector).first();
    await field.click();
    const search = page.waitForResponse(response => response.url().includes('/account/api/mentions?') && new URL(response.url()).searchParams.get('q') === 'garden', {timeout: 5000});
    await page.keyboard.type('Hi @garden');
    expect((await search).status()).toBe(200);
    const menu = page.getByTestId('publication-mentions');
    const option = menu.getByRole('option');
    await expect(option).toHaveCount(1);
    await expect(option).toHaveText(/Garden writer@gardener@garden.example/);
    await expect(option).toBeInViewport();
    await page.keyboard.press('Enter');
    await expect(menu).toBeHidden();
    await expect.poll(() => page.evaluate(() => vditor.getValue().trim())).toBe('Hi @gardener@garden.example');
    if (route === '/account/publish') expect(await page.evaluate(() => SolitudesPublishGuard.changed())).toBe(true);
  });
}

async function beginArticle(page: Page) {
  await openEditor(page);
  await page.evaluate(() => vditor.setValue('Introduction.\n\nAfterword.'));
}

test('select across pages, embed in order, then vote as a reader without changing the article tags', async ({ page }) => {
  await beginArticle(page);
  await page.locator('#inputTitle').fill('Travel survey');
  await page.locator('#inputSlug').fill('travel-survey');
  await page.locator('#inputTags').fill('Travel');
  await page.locator('#editSection textarea.vditor-sv').evaluate((el: HTMLTextAreaElement) => {
    el.focus();
    el.setSelectionRange(0, 'Introduction.'.length);
  });
  const picker = page.locator('[data-type=embed-polls]');
  await picker.click();
  const rows = page.locator('.poll-reference-row');
  const selected = page.locator('#selectedPolls button');
  const search = page.locator('#pollReferenceSearch');
  const filter = page.locator('#pollReferenceFilter');
  await expect(rows).toHaveCount(10);
  await expect(page.locator('#pollReferencePage')).toHaveText('1 / 11');
  await expect(page.locator('#previousPollPage')).toBeDisabled();
  await expect(page.locator('#pollReferenceStatus')).toContainText('106');
  await rows.nth(1).click();
  const first = await rows.nth(1).getAttribute('value');
  await page.locator('#nextPollPage').click();
  await expect(page.locator('#pollReferencePage')).toHaveText('2 / 11');
  await rows.first().click();
  await page.locator('#previousPollPage').click();
  await expect(rows.nth(1)).toHaveAttribute('aria-pressed', 'true');
  await expect(selected).toHaveCount(2);
  await selected.last().click();
  await search.fill('旅行');
  await search.press('Enter');
  await expect(rows).toHaveCount(2);
  await filter.selectOption('open');
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText('/survey-104');
  await filter.selectOption('closed');
  await expect(rows.first()).toContainText('/survey-105');
  const second = await rows.first().getAttribute('value');
  await rows.first().click();
  await expect(selected.nth(1)).toContainText('2. 旅行');
  await page.locator('#insertPollReferences').click();
  const markdown = await page.evaluate(() => vditor.getValue());
  expect(markdown.trim().split(/\n{2,}/)).toEqual([
    'Introduction.', `[Poll](/read/${first}/poll)`, `[Poll](/read/${second}/poll)`, 'Afterword.',
  ]);
  await picker.click();
  await expect(search).toHaveValue('');
  await expect(filter).toHaveValue('');
  await expect(selected).toHaveCount(0);
  await expect(page.locator('#insertPollReferences')).toBeDisabled();
  await page.locator('#cancelPollReferences').click();
  const sent = page.waitForRequest(r => r.method() === 'POST' && r.url().endsWith('/account/publish'));
  await page.getByTestId('publish-submit').click();
  const form = new URLSearchParams((await sent).postData()!);
  expect(form.get('tags')).toBe('Travel');
  expect(form.has('poll_choices')).toBe(false);
  await expect(page).toHaveURL(/\/travel-survey$/);
  await signIn(page, 'reader');
  await page.reload();
  const cards = page.locator('#article-body .note-poll');
  await expect(cards).toHaveCount(2);
  await expect(cards.last().locator('form, a[href^="/login"]')).toHaveCount(0);
  await expect(cards.last().locator('progress[aria-label=Coffee]')).toHaveAttribute('value', '1');
  await cards.first().locator('input[value=Tea]').check();
  await cards.first().locator('button[type=submit]').click();
  await expect(page).toHaveURL(new RegExp(`/travel-survey#note-poll-${first}-[0-9]+$`));
  await expect(cards.locator('form')).toHaveCount(0);
  await expect(cards.first().locator('progress[aria-label=Tea]')).toHaveAttribute('value', '1');
  await page.goto('/survey-1');
  await expect(page.locator('.note-poll form')).toHaveCount(0);
  await expect(page.locator('.note-poll progress[aria-label=Tea]')).toHaveAttribute('value', '1');
});

test('poll dialog cancellation, validation and removal respect the unsaved article guard', async ({ page }) => {
  await openEditor(page);
  const tool = page.locator('[data-type=note-poll]');
  const fields = page.locator('.note-poll-options input');
  const apply = page.locator('#applyNotePoll');
  const unit = page.locator('#notePollDuration');
  const amount = page.locator('#notePollLength');
  const warnsBeforeLeaving = () => page.evaluate(() => {
    const event = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(event);
    return event.defaultPrevented;
  });
  await tool.click();
  await expect(fields).toHaveCount(2);
  await expect(unit).toHaveValue('hours');
  await expect(amount).toHaveValue('24');
  await fields.first().fill('Cancelled');
  await page.locator('#cancelNotePoll').click();
  expect(await warnsBeforeLeaving()).toBe(false);
  await tool.click();
  await expect(fields.first()).toHaveValue('');
  await fields.first().fill('Tea');
  await fields.last().fill(' Tea ');
  await apply.click();
  const error = page.locator('#notePollDialog [role=alert]');
  await expect(error).toBeVisible();
  await expect(page.locator('#notePollDialog')).toBeVisible();
  await fields.last().fill('Coffee');
  await unit.selectOption('minutes');
  await amount.fill('4');
  await apply.click();
  await expect(page.locator('#notePollDialog')).toBeVisible();
  expect(await amount.evaluate((el: HTMLInputElement) => el.validity.rangeUnderflow)).toBe(true);
  await amount.fill('5');
  await fields.first().fill('👩🏽‍💻'.repeat(51));
  await apply.click();
  await expect(error).toBeVisible();
  await expect(page.locator('#notePollDialog')).toBeVisible();
  await fields.first().fill('👩🏽‍💻'.repeat(50));
  await apply.click();
  await expect(page.locator('#notePollDialog')).toBeHidden();
  expect(await warnsBeforeLeaving()).toBe(true);
  await page.locator('#editNotePoll').click();
  await expect(amount).toHaveValue('5');
  await expect(fields.first()).toHaveValue('👩🏽‍💻'.repeat(50));
  await unit.selectOption('month');
  await expect(amount).toBeDisabled();
  await apply.click();
  await expect(page.locator('#notePollSummary')).toContainText(/month/i);
  await page.locator('#removeNotePoll').click();
  expect(await warnsBeforeLeaving()).toBe(false);
});

test('quick post keeps the ballot after a rejected save and publishes it exactly once on retry', async ({ page }) => {
  await page.goto('/admin');
  await expect(page.getByTestId('health-database')).toBeVisible();
  await expect(page.locator('#noteContent')).toHaveCount(0);
  await expect(page.locator('.admin-container a[href="/account/note"]')).toHaveCount(0);
  if (await page.getByTestId('admin-nav-toggle').isVisible()) await page.getByTestId('admin-nav-toggle').click();
  await expect(page.locator('#admin-navigation .sidebar-compose')).toHaveCount(0);
  await page.getByTestId('admin-account-nav').click();
  await page.waitForURL('/account');
  if (await page.getByTestId('admin-nav-toggle').isVisible()) await page.getByTestId('admin-nav-toggle').click();
  await page.getByTestId('personal-nav-note').click();
  await expect(page).toHaveURL(/\/account\/note$/);
  await page.waitForFunction(() => typeof vditor !== 'undefined' && !!vditor.vditor?.lute);
  await page.evaluate(() => vditor.setValue('Choose a hiking trail'));
  await page.locator('[data-type=note-poll]').click();
  const choices = ['Lake', 'Hill', 'Orchard', 'River', 'Coast'];
  const fields = page.locator('.note-poll-options input');
  for (const [i, name] of choices.entries()) {
    if (i >= 2) await page.locator('#addPollChoice').click();
    await fields.nth(i).fill(name);
  }
  await page.locator('#notePollDuration').selectOption('unlimited');
  await expect(page.locator('#notePollLength')).toBeHidden();
  await page.locator('#notePollMultiple').selectOption('multiple');
  await page.locator('#applyNotePoll').click();
  const submit = page.getByTestId('note-publish-submit');
  const attempts: string[] = [];
  await page.route('**/account/publish', async route => {
    attempts.push(route.request().postData()!);
    if (attempts.length === 1) return route.fulfill({ status: 409, body: 'conflict' });
    return route.continue();
  });
  await submit.click();
  await expect(page.locator('#editNotePoll')).toBeEnabled();
  await page.locator('#editNotePoll').click();
  expect(await fields.evaluateAll(els => els.map(el => (el as HTMLInputElement).value))).toEqual(choices);
  await page.locator('#cancelNotePoll').click();
  await submit.click();
  const card = page.getByTestId('note-poll');
  await expect(card.locator('input[type=checkbox]')).toHaveCount(5);
  await expect(card.locator('time')).toHaveCount(0);
  for (const name of choices) await expect(card).toContainText(name);
  expect(attempts).toHaveLength(2);
  expect(attempts[1]).toBe(attempts[0]);
  const form = new URLSearchParams(attempts[0]);
  expect(form.get('object_type')).toBe('Question');
  expect(form.get('tags') || '').toBe('');
  expect(form.get('poll_choices')).toBe(choices.join('\n'));
  expect(form.get('poll_multiple')).toBe('true');
  expect(form.get('poll_unit')).toBe('unlimited');
  expect(form.has('poll_duration')).toBe(false);
});

test('IME search ignores an older response and preserves selections through an error and empty result', async ({ page }) => {
  await beginArticle(page);
  await page.locator('[data-type=embed-polls]').click();
  const rows = page.locator('.poll-reference-row');
  const chips = page.locator('#selectedPolls button');
  const search = page.locator('#pollReferenceSearch');
  const status = page.locator('#pollReferenceStatus');
  await rows.first().click();
  const selected = await chips.first().innerText();
  // Control only these responses. Ignoring AbortSignal emulates a response
  // already received when the user started a different query.
  await page.evaluate(() => {
    window.fetch = new Proxy(window.fetch, {
      apply(original, receiver, args) {
        const [input] = args;
        const query = new URL(String(input), location.href).searchParams.get('q');
        if (query === 'error') return Promise.resolve(new Response(null, { status: 503 }));
        if (query !== 'older') return Reflect.apply(original, receiver, args);
        return new Promise<Response>(resolve => {
          document.addEventListener('release-search', () => resolve(Response.json({
            pages: 1, total: 1, polls: [{ id: 'stale', question: 'Stale answer' }],
          })), { once: true });
          document.documentElement.dataset.searchPending = 'yes';
        });
      },
    });
  });
  await search.evaluate((el: HTMLInputElement) => {
    el.dispatchEvent(new CompositionEvent('compositionstart'));
    el.value = 'older';
    el.dispatchEvent(new InputEvent('input', { isComposing: true }));
    el.dispatchEvent(new CompositionEvent('compositionend'));
  });
  await expect(page.locator('html')).toHaveAttribute('data-search-pending', 'yes');
  await search.fill('旅行');
  await expect(rows).toHaveCount(2);
  await page.evaluate(async () => {
    document.dispatchEvent(new Event('release-search'));
    await new Promise(requestAnimationFrame);
  });
  await expect(rows).toHaveCount(2);
  await expect(rows.first()).toContainText('旅行');
  await search.fill('error');
  await expect(status).toContainText(/error/i);
  await expect(rows).toHaveCount(0);
  await expect(chips).toHaveText([selected]);
  await search.fill('NoSuchSurvey');
  await expect(status).toContainText('No matches');
  await expect(page.locator('#pollReferencePagination')).toBeHidden();
  await expect(chips).toHaveText([selected]);
  await search.fill('survey-105');
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText('/survey-105');
});

for (const mode of ['ir', 'wysiwyg']) {
  test(`${mode} insertion keeps the selected text and each reference in its own paragraph`, async ({ page }) => {
    await beginArticle(page);
    await page.locator('[data-type=edit-mode]').click();
    await page.locator(`[data-mode="${mode}"]`).click();
    const editor = page.locator(`#editSection .vditor-${mode} [contenteditable=true]`).first();
    await editor.evaluate(el => {
      el.focus();
      const range = document.createRange();
      range.selectNodeContents(el.querySelector('p')!);
      const selection = window.getSelection()!;
      selection.removeAllRanges();
      selection.addRange(range);
    });
    await page.locator('[data-type=embed-polls]').click();
    const rows = page.locator('.poll-reference-row');
    const links = [];
    for (const index of [1, 0]) {
      await rows.nth(index).click();
      links.push(`[Poll](/read/${await rows.nth(index).getAttribute('value')}/poll)`);
    }
    await page.locator('#insertPollReferences').click();
    const markdown = await page.evaluate(() => vditor.getValue());
    expect(markdown.trim().split(/\n{2,}/)).toEqual(['Introduction.', ...links, 'Afterword.']);
  });
}

test('edits during a save survive a conflict and a successful close cannot be submitted twice', async ({ page }) => {
  await openEditor(page, '/account/publish?id=' + process.env.E2E_POLL_EDIT_ID);
  const close = page.locator('#closeNotePoll');
  const title = page.locator('#inputTitle');
  const button = page.getByTestId('publish-submit');
  await title.fill('First draft');
  const save = async (nextTitle: string, closing: boolean, fail: boolean) => {
    const submitted = await title.inputValue();
    const pending = Promise.withResolvers<URLSearchParams>();
    const release = Promise.withResolvers<void>();
    await page.route('**/account/publish?*', async route => {
      pending.resolve(new URLSearchParams(route.request().postData()!));
      await release.promise;
      if (fail) return route.fulfill({ status: 409, body: 'conflict' });
      return route.continue();
    }, { times: 1 });
    const response = page.waitForResponse(r => r.request().method() === 'POST' && r.url().includes('/account/publish'));
    await button.click();
    const form = await pending.promise;
    try {
      expect(form.get('close_poll')).toBe(closing ? '1' : null);
      expect(form.get('title')).toBe(submitted);
      await expect(close).toBeDisabled();
      await title.fill(nextTitle);
    } finally {
      release.resolve();
    }
    expect((await response).status()).toBe(fail ? 409 : 200);
    await expect(button).not.toHaveClass(/disabled/);
    await expect(title).toHaveValue(nextTitle);
    expect(await page.evaluate(() => SolitudesPublishGuard.changed())).toBe(true);
    if (!fail) await expect(page.locator('#publishStatus')).toContainText('unsaved');
  };
  await save('Closing draft', false, false);
  await expect(close).toBeEnabled();
  await close.selectOption('1');
  await save('Retry draft', true, true);
  await expect(close).toBeEnabled();
  await expect(close).toHaveValue('1');
  await save('Still editing', true, false);
  await expect(close).toBeDisabled();
  await save('Last edit', false, false);
  await expect(close).toBeDisabled();
});

for (const mode of ['sv', 'ir', 'wysiwyg']) {
  test(`${mode} spoiler replaces the selection once and leaves replies outside the warning`, async ({ page }) => {
    await openEditor(page, '/account/note');
    await page.locator('#statusWarning').fill('Story spoilers');
    await page.evaluate(() => vditor.setValue('Start\n\nThe ending\n\nCredits'));
    await page.locator('[data-type=edit-mode]').click();
    await page.locator(`[data-mode="${mode}"]`).click();
    if (mode === 'sv') {
      const source = page.locator('#noteContent textarea.vditor-sv');
      await expect(source).toBeVisible();
      await source.evaluate((el: HTMLTextAreaElement) => {
        el.focus();
        const start = el.value.indexOf('The ending');
        el.setSelectionRange(start, start + 'The ending'.length);
      });
    } else {
      const editor = page.locator(`#noteContent .vditor-${mode} [contenteditable=true]`).first();
      await expect(editor).toBeVisible();
      await editor.evaluate(el => {
        el.focus();
        const range = document.createRange();
        range.selectNodeContents(el.querySelectorAll('p')[1]!);
        const selection = window.getSelection()!;
        selection.removeAllRanges();
        selection.addRange(range);
      });
    }
    await page.locator('[data-type=spoiler]').click();
    await expect(page.locator('#accessLevel')).toBeHidden();
    await expect(page.locator('#accessContent')).toHaveValue('The ending');
    await page.locator('#insertAccess').click();
    const md = await page.evaluate(() => vditor.getValue());
    expect(md.split('The ending')).toHaveLength(2);
    expect(md).toContain('```spoiler\nThe ending\n```');
    await page.getByTestId('note-publish-submit').click();
    const warning = page.locator('article details.content-warning');
    await expect(warning.locator('#article-body')).toBeHidden();
    await expect(page.locator('#article-like')).toBeVisible();
    await expect(page.locator('.remote-object-link')).toHaveCount(1);
    const remote = page.locator('#article-like .remote-like');
    const entry = remote.locator('summary');
    await expect(entry).toBeVisible();
    await expect(entry).toHaveText(/like or comment on Mastodon/i);
    await expect.poll(() => entry.locator('svg use').evaluate(icon => (icon as SVGUseElement).getBBox().width)).toBeGreaterThan(0);
    await entry.click();
    const address = await remote.locator('code').textContent();
    expect(address).toBeTruthy();
    await expect(remote.locator('button')).toHaveAttribute('data-copy-text', address!);
    await expect(remote.locator('code')).toBeVisible();
    await entry.click();
    await expect(page.locator('#article-like a[href="#reply"]')).toHaveCount(0);
    await expect(page.locator('.article-actions [data-testid=article-share]')).toBeVisible();
    await expect(page.locator('#reply-list > #reply + #comment-list')).toHaveCount(1);
    await expect(page.locator('.discussion-heading button[value=mute]')).toBeVisible();
    await expect(page.locator('button[data-report-kind=note]')).toHaveCount(0);
    await expect(warning.locator('#article-body')).toBeHidden();
    await expect(page.locator('#article-like a[href="#webmention-source"]')).toHaveCount(0);
    await expect(page.getByTestId('webmention-source')).toBeVisible();
    await warning.locator(':scope > summary').click();
    await expect(warning.locator('#article-body')).toContainText('Start');
    await expect(warning.locator('.spoiler p')).toBeHidden();
    await warning.locator('.spoiler > summary').click();
    await expect(warning.locator('.spoiler p')).toHaveText('The ending');
  });
}

test('a plain status excludes a cancelled poll and retains the selected audience and warning', async ({ page }) => {
  await openEditor(page, '/account/note');
  const audience = page.locator('#statusAudience');
  await expect(audience).toHaveValue('public');
  await audience.selectOption('unlisted');
  await expect(page.locator('#statusAudienceHint')).toContainText(/anyone with the link/);
  await expect(page.locator('[data-type=restricted-content]')).toBeHidden();
  await page.locator('#statusWarning').fill('Spoilers');
  await page.evaluate(() => vditor.setValue('The last scene'));
  await page.locator('[data-type=note-poll]').click();
  const choices = page.locator('.note-poll-options input');
  await choices.first().fill('Yes');
  await choices.last().fill('No');
  await page.locator('#notePollMultiple').selectOption('multiple');
  await page.locator('#applyNotePoll').click();
  await page.locator('#removeNotePoll').click();
  await expect(page.locator('#notePollSummary')).toBeHidden();
  const save = page.waitForRequest(r => r.method() === 'POST' && r.url().endsWith('/following/library'));
  await page.getByTestId('note-publish-submit').click();
  const form = new URLSearchParams((await save).postData()!);
  expect(Object.fromEntries(form)).toEqual({
    action: 'publish_status', format: 'markdown', audience: 'unlisted', cw: 'Spoilers', body: 'The last scene',
  });
  await expect(page).toHaveURL(/\/account\/statuses#statuses$/);
  await page.locator('#statuses details > summary').filter({ hasText: 'Spoilers' }).click();
  await expect(page.locator('#statuses')).toContainText('The last scene');
});

test('library selectors reserve space for the arrow on a narrow screen', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 760 });
  await openEditor(page, '/account/note');
  for (const selector of ['#statusAudience', '#notePollDuration', '#quotes select']) {
    if (selector === '#notePollDuration') await page.locator('[data-type=note-poll]').click();
    if (selector === '#quotes select') {
      await page.locator('#cancelNotePoll').click();
      await page.getByTestId('admin-nav-toggle').click();
      await page.locator('#admin-navigation a[href="/account/interactions"]').click();
    }
    const select = page.locator(selector);
    await expect(select).toBeVisible();
    const { padding, inset, right } = await select.evaluate(el => {
      const style = getComputedStyle(el);
      const background = style.backgroundPositionX.match(/- (\d+)px\)$/);
      return {
        padding: parseFloat(style.paddingInlineEnd),
        inset: background ? Number(background[1]) : parseFloat(getComputedStyle(el.parentElement!, '::after').insetInlineEnd),
        right: el.getBoundingClientRect().right,
      };
    });
    expect(inset).toBeGreaterThanOrEqual(8);
    expect(padding).toBeGreaterThanOrEqual(inset + 12);
    expect(right).toBeLessThanOrEqual(320);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(320);
  }
});

test('federated post duration controls submit only the chosen unit and closing retains the results', async ({ page }) => {
  await openEditor(page, '/account/note');
  await page.locator('#statusAudience').selectOption('followers');
  await page.evaluate(() => vditor.setValue('A walk tomorrow?'));
  await page.locator('[data-type=note-poll]').click();
  const unit = page.locator('#notePollDuration');
  const amount = page.locator('#notePollLength');
  await expect(unit).toHaveValue('hours');
  await expect(amount).toHaveValue('24');
  for (const [name, min, max] of [['minutes', 5, 43829], ['hours', 1, 730], ['days', 1, 30]] as const) {
    await unit.selectOption(name);
    await amount.fill('');
    expect(await amount.evaluate((el: HTMLInputElement) => el.validity.valueMissing)).toBe(true);
    for (const n of [min - 1, min, max, max + 1]) {
      await amount.fill(String(n));
      expect(await amount.evaluate((el: HTMLInputElement) => el.checkValidity())).toBe(n >= min && n <= max);
    }
  }
  for (const name of ['month', 'unlimited']) {
    await unit.selectOption(name);
    await expect(amount).toBeDisabled();
    await expect(amount).toBeHidden();
    expect(await amount.evaluate((el: HTMLInputElement) => el.checkValidity())).toBe(true);
  }
  const choices = page.locator('.note-poll-options input');
  await choices.first().fill('Yes');
  await choices.last().fill('No');
  await page.locator('#applyNotePoll').click();
  const save = page.waitForRequest(r => r.method() === 'POST');
  await page.getByTestId('note-publish-submit').click();
  const form = new URLSearchParams((await save).postData()!);
  expect(form.get('audience')).toBe('followers');
  expect(form.get('poll_unit')).toBe('unlimited');
  expect(form.has('poll_duration')).toBe(false);
  await expect(page).toHaveURL(/\/account\/statuses#statuses$/);
  const close = page.locator('#statuses button[value=close_poll]');
  await expect(close).toBeVisible();
  page.once('dialog', dialog => dialog.accept());
  await close.click();
  await expect(close).toHaveCount(0);
  await expect(page.locator('#statuses')).toContainText('A walk tomorrow?');
  await expect(page.locator('#statuses')).toContainText('Yes · 0');
  await expect(page.locator('#statuses')).toContainText('No · 0');
});

test('Indie shows all desktop actions on one row above the open panel', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 840 });
  await page.goto('/survey-1');
  const bar = page.locator('#article-like');
  const controls = bar.locator('button[value=like], button[value=save], button[value=announce], .article-quote summary, [data-testid=article-share], .remote-like summary');
  await expect(controls).toHaveCount(6);
  const row = () => controls.evaluateAll(items => {
    const bounds = items.map(item => item.getBoundingClientRect());
    return {
      singleLine: Math.max(...bounds.map(box => box.top)) < Math.min(...bounds.map(box => box.bottom)),
      bottom: Math.max(...bounds.map(box => box.bottom)),
    };
  });
  expect((await row()).singleLine).toBe(true);
  for (const action of ['.remote-like', '.article-quote']) {
    const summary = bar.locator(action + ' summary');
    await summary.click();
    const panel = bar.locator(action + ' .interaction-panel');
    await expect(panel).toBeVisible();
    const opened = await row();
    const box = (await panel.boundingBox())!;
    expect(opened.singleLine).toBe(true);
    expect(box.y).toBeGreaterThanOrEqual(opened.bottom);
    expect(box.width).toBeCloseTo((await bar.boundingBox())!.width, 0);
    await summary.click();
    await expect(panel).toBeHidden();
  }
});

test('Indie keeps the current section in reach while reading past a poll', async ({ page }) => {
  await page.setViewportSize({ width: 1360, height: 840 });
  await openEditor(page);
  await page.locator('#inputTitle').fill('Walking the coast');
  await page.locator('#inputSlug').fill('coastal-walk');
  const paragraph = 'The path follows the coastline. '.repeat(65);
  const article = [
    'A winter walk.', '## Departure', paragraph,
    `[Poll](/read/${process.env.E2E_POLL_EDIT_ID}/poll)`, '### 海边退潮时的近路', paragraph, '#### High tide', '##### Hidden from outline', '## 2. Lighthouse', paragraph,
  ].join('\n\n');
  await page.evaluate(text => vditor.setValue(text), article);
  await page.getByTestId('publish-submit').click();
  await expect(page).toHaveURL(/\/coastal-walk$/);
  const toc = page.getByTestId('article-toc');
  const body = page.locator('#article-body');
  await expect(body.locator('.note-poll')).toHaveCount(1);
  const links = toc.getByRole('link');
  await expect(links).toHaveText(['Departure', '海边退潮时的近路', 'High tide', '2. Lighthouse']);
  await expect(body.getByRole('heading', { name: 'Hidden from outline' })).toBeVisible();
  const prose = (await body.boundingBox())!;
  expect((await toc.boundingBox())!.x).toBeGreaterThan(prose.x + prose.width);
  expect((await links.nth(1).boundingBox())!.x).toBeGreaterThan((await links.first().boundingBox())!.x);
  await expect(toc.locator('.toc-number')).toHaveCount(0);
  const current = toc.locator('[aria-current="location"] .toc-text');
  const heading = body.getByRole('heading', { name: /海边/ });
  await heading.evaluate(node => node.scrollIntoView());
  await expect(current).toHaveText('海边退潮时的近路');
  await expect(toc).toBeInViewport();
  await page.setViewportSize({ width: 390, height: 780 });
  const toggle = toc.locator('summary');
  await expect(toggle).toBeInViewport();
  await expect(toc.locator('ol.toc')).toBeHidden();
  await toggle.click();
  await expect(links).toHaveCount(4);
  await page.keyboard.press('Escape');
  await expect(toggle).toBeFocused();
  await expect(toc.locator('ol.toc')).toBeHidden();
  await page.keyboard.press('Tab');
  // Tab can move back to the first heading. Start inside the prose,
  // past the point where the contents bar sticks to the viewport.
  await body.locator('h2').first().evaluate(node => node.scrollIntoView());
  await expect(current).toHaveText('Departure');
  await page.evaluate(() => window.scrollBy(0, 320));
  await expect(toggle).not.toBeInViewport();
  await page.evaluate(() => window.scrollBy(0, -100));
  await expect(toggle).toBeInViewport();
  for (const [index, title] of [[3, '2. Lighthouse'], [1, '海边退潮时的近路']] as const) {
    await toggle.click();
    await links.nth(index).click();
    await expect(toc.locator('ol.toc')).toBeHidden();
    await expect(toggle).toContainText(title);
    await expect(current).toHaveText(title);
    const target = body.getByRole('heading', { name: new RegExp(title) });
    await expect(target).toBeInViewport();
    expect(decodeURIComponent(new URL(page.url()).hash.slice(1))).toBe(await target.getAttribute('id'));
    await expect(toggle).toBeInViewport();
    const bar = (await toggle.boundingBox())!;
    expect((await target.boundingBox())!.y).toBeGreaterThanOrEqual(bar.y + bar.height);
  }
  const interactions = page.locator('#article-like');
  const mastodon = interactions.locator('.remote-like');
  await interactions.evaluate(node => node.scrollIntoView());
  await mastodon.locator('summary').click();
  const instructions = (await mastodon.locator('.interaction-panel').boundingBox())!;
  const webmentions = (await page.getByTestId('webmentions').boundingBox())!;
  expect(webmentions.y).toBeGreaterThanOrEqual(instructions.y + instructions.height);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
  await expect(toggle).not.toBeInViewport();
  await page.goto('/survey-1');
  await expect(toc).toHaveCount(0);
});

test('answer a verified blog reply on a poll and switch destinations without losing the draft', async ({page}) => {
  await signIn(page, 'reader');
  await page.goto('/survey-1');
  const reply = page.locator('#comment-list .webmention-reply');
  const parent = await reply.getAttribute('data-webmention-id');
  const field = page.getByTestId('comment-content');
  const choice = page.locator('#comment_reply_target');
  await reply.click();
  await expect(field).toBeFocused();
  await expect(choice).toContainText('Tea journal');
  await expect(page.locator('[data-testid=comment-entry]:has(.webmention-reply) + #reply')).toBeVisible();
  await field.fill('Would you like lemon?');
  const request = page.waitForRequest(r => r.url().endsWith('/api/comment'));
  await page.getByTestId('comment-submit').click();
  const sent = (await request).postDataJSON();
  expect(sent.webmention_id).toBe(parent);
  expect(sent.reply_to).toBeUndefined();
  await expect(page).toHaveURL(/\?thread=.*#comment-/);
  const answer = page.getByTestId('comment-entry').filter({hasText: 'Would you like lemon?'});
  await field.fill('One more thought');
  await answer.getByTestId('comment-reply').click();
  await expect(page.locator('#id_reply_to')).not.toHaveValue('');
  await expect(page.locator('[data-testid=comment-entry] + #reply')).toBeVisible();
  await expect(field).toBeFocused();
  // A reader without a public handle is a valid reply target, not an @nickname.
  await expect(answer.getByTestId('comment-reply')).toHaveAttribute('data-comment-handle', '');
  await expect(field).toHaveValue('One more thought');
  await reply.click();
  await expect(page.locator('#id_reply_to')).toHaveValue('');
  await expect(field).toHaveValue('One more thought');
  await choice.locator('button').click();
  await expect(choice).toBeHidden();
  await expect(page.getByTestId('comment-form')).toHaveCount(1);
  await expect(page.locator('#reply-list > #reply + #comment-list')).toBeVisible();
  await expect(choice).not.toHaveAttribute('data-webmention-id');
  await expect(field).toHaveValue('One more thought');
  await expect(answer.getByTestId('comment-parent-link')).toHaveText('@Tea journal');
  await expect(answer.getByTestId('comment-parent-link')).toHaveAttribute('href','/survey-1#comment-'+parent);
  await expect(answer.locator('.comment-reply-context')).toHaveCount(0);
  const replyID = (await answer.getAttribute('id'))!.slice('comment-'.length);
  await page.goto('/replies/'+replyID);
  await expect(page.getByTestId('site-article')).toContainText('Drinks survey 1');
  await expect(page.locator('.h-entry')).toHaveCount(1);
  await expect(page.locator('.h-entry .u-in-reply-to')).toHaveAttribute('href', 'https://writer.example/tea');
  await expect(page.locator('.h-entry .e-content')).toHaveText('@Tea journal Would you like lemon?');
});

test('readers report a public poll privately and only administrators record a decision', async ({page}) => {
  await signIn(page, 'reader');
  await page.goto('/survey-2');
  const trigger = page.locator('.article-byline button[data-report-kind=note]');
  const menu = page.locator('#report-menu');
  const dialog = page.locator('#report-dialog');
  await trigger.click();
  await expect(menu).toHaveText('Report this note');
  await trigger.click();
  await expect(menu).toBeHidden();
  await expect(trigger).toHaveAttribute('aria-expanded', 'false');
  await trigger.click();
  await expect(menu).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(menu).toBeHidden();
  await expect(trigger).toBeFocused();
  for (const status of [201, 200]) {
    await trigger.click();
    await menu.locator('button').click();
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Only this site');
    const reason = dialog.locator('textarea');
    await expect(reason).toBeFocused();
    await reason.fill('  ');
    await dialog.locator('[type=submit]').click();
    await expect(dialog.locator('[role=alert]')).toBeVisible();
    await reason.fill(status === 201 ? 'Suspicious outbound link' : 'Duplicate message');
    const response = page.waitForResponse(r => r.url().endsWith('/api/reports'));
    await dialog.locator('[type=submit]').click();
    expect((await response).status()).toBe(status);
    await expect(dialog.locator('[role=status]')).toContainText(status === 201 ? 'Report sent' : 'still awaiting review');
    await dialog.locator('[data-confirmation] button').click();
    await expect(trigger).toBeFocused();
  }
  await signIn(page, 'author');
  await page.goto('/admin/reports');
  const record = page.locator('[data-report-record=note]');
  await expect(record).toHaveCount(1);
  await expect(record).toContainText('Suspicious outbound link');
  await expect(record.locator('header a')).toHaveAttribute('href', '/survey-2');
  await expect(record).not.toContainText('Duplicate message');
  await record.locator('summary').click();
  await record.locator('textarea').fill('Checked the destination');
  await record.locator('button[value=handled]').click();
  await expect(record).toHaveCount(0);
  await page.locator('a[href="?status=resolved"]').click();
  await expect(record.locator('.report-decision')).toContainText('Checked the destination');
  await page.goto('/survey-2');
  await expect(page.locator('body')).not.toContainText('Suspicious outbound link');
  await expect(page.locator('body')).not.toContainText('Checked the destination');
});

test('save a comment privately, undo a boost and quote the comment in a public note', async ({page}) => {
  await signIn(page, 'reader');
  await page.goto('/survey-3');
  const entry = page.getByTestId('comment-entry').filter({hasText: 'A comment on the poll'});
  const actions = entry.locator('.comment-actions');
  await expect(actions.locator('button[value=announce_comment], details.comment-quote')).toHaveCount(0);
  await actions.locator('button[value=save_comment]').click();
  await expect(actions.locator('button[value=unsave_comment]')).toHaveAttribute('aria-pressed', 'true');
  const target = new URL(page.url());
  await page.goto('/following/saved');
  const saved = page.getByTestId('saved-comment');
  await expect(saved.locator('a')).toHaveAttribute('href', target.pathname + target.hash);
  await saved.locator('button[value=unsave_comment]').click();
  await expect(page).toHaveURL(/\/following\/saved$/);
  await expect(saved).toHaveCount(0);
  await signIn(page, 'author');
  await page.goto(target.href);
  await actions.locator('button[value=announce_comment]').click();
  await expect(actions.getByTestId('comment-share-count')).toHaveText('1');
  await actions.locator('button[value=unannounce_comment]').click();
  await expect(actions.locator('button[value=announce_comment]')).toHaveAttribute('aria-pressed','false');
  await actions.locator('.comment-quote summary').click();
  const compose = actions.locator('.comment-quote textarea');
  await compose.fill('Here is my public response');
  const reply = actions.getByTestId('comment-reply');
  expect((await compose.boundingBox())!.y).toBeGreaterThan((await reply.boundingBox())!.y);
  await actions.locator('button[value=quote_comment]').click();
  await expect(page.locator('#article-body')).toContainText('Here is my public response');
  await expect(page.locator('.quoted-post')).toContainText('A comment on the poll');
  await expect(page.locator('.quoted-post a').last()).toHaveAttribute('href', target.pathname + target.hash);
  await page.goto(target.href);
  await expect(actions.getByTestId('comment-quote-count')).toHaveText('1');
});
