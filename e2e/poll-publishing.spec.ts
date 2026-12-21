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

test('a plain status excludes a cancelled poll and retains the selected audience and warning', async ({ page }) => {
  await page.goto('/account/statuses');
  const editor = page.locator('#compose');
  const audience = editor.locator('[name=audience]');
  const warning = editor.locator('[name=cw]');
  const poll = editor.locator('[aria-controls=statusPoll]');
  const choices = editor.locator('[name=choices]');
  await expect(audience).toHaveValue('followers');
  await expect(warning).toBeHidden();
  await expect(choices).toBeHidden();
  await expect(choices).toBeDisabled();
  await audience.selectOption('unlisted');
  await expect(editor.locator('#statusAudienceHint span:visible')).toHaveText(/anyone with the link/);
  await editor.locator('[aria-controls=statusWarning]').click();
  await warning.fill('Spoilers');
  await editor.locator('[name=body]').fill('The last scene');
  await poll.click();
  await choices.fill('Yes\nNo');
  await editor.locator('[name=multiple]').check();
  await editor.locator('[name=poll_duration]').fill('0');
  await poll.click();
  await expect(choices).toBeDisabled();
  await poll.click();
  await expect(choices).toHaveValue('Yes\nNo');
  await poll.click();
  const save = page.waitForRequest(r => r.method() === 'POST' && r.url().endsWith('/following/library'));
  await editor.locator('button[value=publish_status]').click();
  const form = new URLSearchParams((await save).postData()!);
  expect(Object.fromEntries(form)).toEqual({
    action: 'publish_status', audience: 'unlisted', cw: 'Spoilers', body: 'The last scene',
  });
  await expect(page).toHaveURL(/\/account\/statuses#statuses$/);
  await page.locator('#statuses details > summary').filter({ hasText: 'Spoilers' }).click();
  await expect(page.locator('#statuses')).toContainText('The last scene');
});

test('library selectors reserve space for the arrow on a narrow screen', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 760 });
  await page.goto('/account');
  await page.getByTestId('admin-nav-toggle').click();
  await page.getByTestId('personal-nav-note').click();
  await page.getByTestId('note-audiences').locator('a[href="/account/statuses"]').click();
  await page.locator('[aria-controls=statusPoll]').click();
  for (const selector of ['#statusAudience', '#statusPollUnit', '#quotes select']) {
    if (selector === '#quotes select') {
      await page.getByTestId('admin-nav-toggle').click();
      await page.locator('#admin-navigation a[href="/account/interactions"]').click();
    }
    const select = page.locator(selector);
    await expect(select).toBeVisible();
    const { padding, inset, right } = await select.evaluate(el => ({
      padding: parseFloat(getComputedStyle(el).paddingInlineEnd),
      inset: parseFloat(getComputedStyle(el.parentElement!, '::after').insetInlineEnd),
      right: el.getBoundingClientRect().right,
    }));
    expect(inset).toBeGreaterThanOrEqual(8);
    expect(padding).toBeGreaterThanOrEqual(inset + 12);
    expect(right).toBeLessThanOrEqual(320);
  }
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(320);
});

test('federated post duration controls submit only the chosen unit and closing retains the results', async ({ page }) => {
  await page.goto('/account/statuses');
  await page.locator('[aria-controls=statusPoll]').click();
  const unit = page.locator('#statusPollUnit');
  const amount = page.locator('#compose [name=poll_duration]');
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
  await page.locator('#compose [name=body]').fill('A walk tomorrow?');
  await page.locator('#compose [name=choices]').fill('Yes\nNo');
  const save = page.waitForRequest(r => r.method() === 'POST');
  await page.locator('#compose button[value=publish_status]').click();
  const form = new URLSearchParams((await save).postData()!);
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
