import { test, expect, type Page } from '@playwright/test';
import { readFileSync } from 'node:fs';
import path from 'node:path';

// Exercise the shared workspace picker with its real submission guard.
const kaiser = { value: 'https://r.example/users/kaiser', label: '@kaiser@r.example', name: 'Kaiser', avatar: '' };

function pickerFixture() {
  const template = readFileSync(path.resolve(import.meta.dirname, '../resource/themes/admin/default/templates/recipient_picker.html'), 'utf8');
  const fill = (markup: string) => markup
    .replace(/{{\.Tr\.T "([a-z_]+)"}}/g, '$1')
    .replace('{{.Data.max_recipients}}', '3')
    .replace('{{.Data.compose_recipients_json}}', '[]')
    .replace('{{.Data.compose_text}}', '');
  const picker = template.match(/<div class="recipient-picker"[\s\S]*?<\/div>/)?.[0];
  const script = template.match(/<script>([\s\S]*?)<\/script>/)?.[1];
  if (!picker || !script) throw new Error('the picker template must hold its markup and script');
  const footer = readFileSync(path.resolve(import.meta.dirname, '../resource/themes/admin/default/templates/footer.html'), 'utf8');
  const guard = readFileSync(path.resolve(import.meta.dirname, '../resource/themes/site/shared/static/submit-once.js'), 'utf8');
  if (!footer.includes('/static/site/shared/submit-once.js') || !guard) throw new Error('missing submit guard');
  return { form: '<form data-submit-once action="/sent" method="post">' + fill(picker) + '<fieldset class="private-mode"></fieldset><textarea name="content">Hi</textarea><button type="submit">send</button></form>', script: script + '\n' + guard };
}

async function openPicker(page: Page, suggestionReady?: Promise<void>) {
  const { form, script } = pickerFixture();
  const state = { sent: 0, searches: [] as string[] };
  await page.route('https://picker.test/compose', route => route.fulfill({ contentType: 'text/html; charset=utf-8', body: form }));
  await page.route('https://picker.test/following/private/recipients*', async route => {
    state.searches.push(new URL(route.request().url()).searchParams.get('q')!);
    await suggestionReady;
    await route.fulfill({ contentType: 'application/json', body: JSON.stringify([kaiser]) }).catch(() => {});
  });
  await page.route('https://picker.test/sent', route => { state.sent++; return route.fulfill({ body: 'sent' }); });
  await page.goto('https://picker.test/compose');
  await page.addScriptTag({ content: script });
  return { field: page.getByTestId('private-recipient'), chips: page.getByTestId('private-recipient-chip'), state };
}

test('Enter takes a typed address as typed, not a suggestion beginning the same way', async ({ page }) => {
  const { field, chips } = await openPicker(page);
  await field.pressSequentially('@kai@r.example', { delay: 20 });
  await expect(page.getByTestId('private-recipient-option')).toHaveCount(1);
  await expect(page.getByTestId('private-recipient-option')).toHaveAttribute('aria-selected', 'false');
  await field.press('Enter');
  await expect(chips).toHaveText(['@kai@r.example×']);
});

test('a suggestion is taken once moved to, shown by its full address', async ({ page }) => {
  const { field, chips, state } = await openPicker(page);
  await page.clock.install({ time: 0 });
  await page.clock.pauseAt(10_000);
  await field.pressSequentially('kai', { delay: 20 });
  await page.clock.fastForward(200);
  const option = page.getByTestId('private-recipient-option');
  await expect(option).toHaveAttribute('aria-selected', 'false');
  await field.press('Enter');
  await expect(chips).toHaveCount(0);
  await expect(field).toHaveValue('kai');
  await field.press('ArrowDown');
  await expect(option).toHaveAttribute('aria-selected', 'true');
  // The user can pause before confirming. An unchanged query must not
  // schedule a second search that resets the keyboard selection.
  await page.clock.fastForward(500);
  await expect(field).toHaveAttribute('aria-activedescendant', 'private-recipient-option-0');
  await field.press('Enter');
  await expect(chips).toHaveText(['@kaiser@r.example×']);
  await expect(chips).toHaveAttribute('title', 'Kaiser @kaiser@r.example');
  expect(state.searches).toEqual(['kai']);
});

test('names typed among addresses, and addresses past the limit, stay in the field', async ({ page }) => {
  const { field, chips } = await openPicker(page);
  await field.fill('kai @lin@x.example');
  await field.press('Enter');
  await expect(chips).toHaveText(['@lin@x.example×']);
  await expect(field).toHaveValue('kai');
  await field.fill('@a@x.example @b@x.example @c@x.example');
  await field.press('Enter');
  await expect(chips).toHaveCount(3);
  await expect(field).toHaveValue('@c@x.example');
  expect(await field.evaluate(input => (input as HTMLInputElement).validationMessage)).toBe('private_error_too_many');
});

test('a search answering after the list was closed does not open it again', async ({ page }) => {
  let release!: () => void;
  const { field } = await openPicker(page, new Promise<void>(resolve => { release = resolve; }));
  const pending = page.waitForRequest('**/recipients*');
  await field.fill('kai');
  await pending;
  await field.press('Escape');
  const done = page.waitForResponse('**/recipients*');
  release();
  await (await done).finished();
  await page.evaluate(() => new Promise(requestAnimationFrame));
  await expect(page.getByTestId('private-recipient-suggestions')).toBeHidden();
});

test('changing the address invalidates old options immediately', async ({ page }) => {
  const { field, chips } = await openPicker(page);
  await field.fill('kai');
  await expect(page.getByTestId('private-recipient-option')).toHaveCount(1);
  await field.press('ArrowDown');
  await field.fill('@lin@r.example');
  await field.press('Enter');
  await expect(chips).toHaveText(['@lin@r.example×']);
});

test('submitting twice sends once', async ({ page }) => {
  const { field } = await openPicker(page);
  await field.fill('@lin@r.example');
  await field.press('Enter');
  const sent = await page.evaluate(() => {
    let sent = 0;
    document.addEventListener('submit', e => { if (!e.defaultPrevented) sent++; e.preventDefault(); });
    const form = document.forms.item(0);
    if (!form) throw new Error('Missing private message form');
    form.requestSubmit();
    form.requestSubmit();
    return sent;
  });
  expect(sent).toBe(1);
});

test('a message with nobody to send it to, or a name not chosen, says so and is not sent', async ({ page }) => {
  const { field, state } = await openPicker(page);
  await page.getByRole('button', { name: 'send' }).click();
  expect(await field.evaluate(input => (input as HTMLInputElement).validationMessage)).toBe('private_error_no_recipient');
  await field.fill('kai');
  await page.getByRole('button', { name: 'send' }).click();
  expect(await field.evaluate(input => (input as HTMLInputElement).validationMessage)).toBe('private_error_pick_recipient');
  await page.waitForTimeout(300);
  expect(state.sent).toBe(0);
});

test('mixed URL and handle match the plain form', async ({ page }) => {
  const { field } = await openPicker(page);
  await field.fill('https://r.example/A,b;c, @kai@r.example');
  await field.press('Enter');
  expect(await page.evaluate(() => new FormData(document.forms[0]).getAll('recipient'))).toEqual(['https://r.example/A,b;c', '@kai@r.example']);
});
test('pasted recipients reveal mode and actor paths remain opaque', async ({ page }) => {
  const { field, chips } = await openPicker(page);
  const ids = ['https://r.example/A,b;c', 'https://r.example/a,b;c'];
  await field.fill(ids.join(' '));
  await expect(page.locator('.private-mode')).toBeVisible({ timeout: 1200 });
  await field.press('Enter');
  await expect(chips).toHaveCount(2);
  expect(await page.evaluate(() => new FormData(document.forms[0]).getAll('recipient'))).toEqual(ids);
});
test('explicit keyboard selection wins and removing clears overflow', async ({ page }) => {
  const { field, chips } = await openPicker(page);
  await field.fill('@kai');
  await expect(page.getByTestId('private-recipient-option')).toHaveCount(1);
  await field.press('ArrowDown');
  await field.press('Enter');
  await expect(chips).toHaveText(['@kaiser@r.example×'], { timeout: 1200 });
  await field.fill('@b@r.example @c@r.example @d@r.example');
  await field.press('Enter');
  await chips.first().getByRole('button').click();
  expect(await field.evaluate(el => (el as HTMLInputElement).validationMessage)).toBe('');
});
