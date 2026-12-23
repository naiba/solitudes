import { expect, test, type Page } from '@playwright/test';
import path from 'node:path';

declare const vditor: { getValue(): string; setValue(value: string): void; vditor: { lute: unknown } };
const theme = process.env.E2E_EMOJI_THEME!;
const screenshots = process.env.E2E_EMOJI_SCREENSHOTS;
const profiles = screenshots ? ['desktop', 'mobile'] : ['desktop'];
const colors = screenshots ? ['light', 'dark'] : ['light'];
test.use({ locale: 'zh-CN' });

async function login(page: Page, role: 'author' | 'reader') {
  await page.context().addCookies([{
    name: process.env.E2E_EMOJI_COOKIE!, value: 'emoji-' + role, url: process.env.E2E_BASE_URL!,
  }]);
}

test.beforeEach(async ({ page }) => {
  await page.route('**/*', route => {
    const url = new URL(route.request().url());
    if (url.origin === process.env.E2E_BASE_URL) return route.continue();
    const headers = { 'access-control-allow-origin': '*' };
    // Keep third-party avatars offline. Emoji images always come from the
    // running application and must decode without interception.
    if (url.hostname === 'api.dicebear.com') {
      return route.fulfill({ path: path.resolve('../resource/themes/site', theme, 'static/images/logo.png'), headers });
    }
    if (url.pathname.endsWith('/jquery.min.js')) {
      return route.fulfill({ path: path.resolve('node_modules/jquery/dist/jquery.min.js'), headers });
    }
    const editor = url.pathname.match(/\/vditor@4\.0\.1\/dist\/(.+)$/);
    if (editor) return route.fulfill({ path: path.resolve('node_modules/vditor/dist', editor[1]!), headers });
    return route.abort();
  });
});

// The admin theme is shared across the three sites. Exercise it once.
if (theme === 'indie') {
  test('admin category index, picker order and cross-category search', async ({ page }) => {
    await login(page, 'author');
    await page.setViewportSize({width: 320, height: 740});
    await page.goto('/admin/emojis');
    const folders = page.locator('.emoji-folder[data-name]');
    const fox = page.locator('.emoji-folder[data-name=Blobfox]');
    const input = fox.locator('input[name=name]');
    await expect(folders).toHaveCount(2);
    await expect(fox).toHaveAttribute('data-count', '24');
    await expect(page.locator('.emoji-entry,.emoji-create')).toHaveCount(0);
    await fox.locator('summary').press('Enter');
    const category = 'A:B&"' + '界'.repeat(43);
    await input.fill(category);
    // A rejected edit leaves the draft intact, with all mutations locked in flight.
    const pending = Promise.withResolvers<void>();
    await page.route('**/admin/emojis', async route => {
      await pending.promise;
      await route.fulfill({status: 400});
    }, {times: 1});
    const rejected = page.waitForEvent('dialog').then(async dialog => {
      await dialog.accept();
      return dialog.message();
    });
    await input.press('Enter');
    await expect(page.locator('.emoji-new button')).toBeDisabled();
    pending.resolve();
    expect(await rejected).toContain('48');
    await expect(input).toHaveValue(category);
    await expect(fox.locator('[value=group_rename]')).toBeEnabled();
    await input.press('Enter');
    await expect(folders.first()).toHaveAttribute('data-name', category);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    await folders.first().locator('summary').click();
    await folders.first().locator('[value=group_down]').click();
    await expect(folders.last()).toHaveAttribute('data-name', category);
    await page.locator('#emoji-search').fill(':blobfoxwave:');
    await page.locator('#emoji-search').press('Enter');
    const entry = page.locator('.emoji-entry[data-code=blobfoxwave]');
    await expect(page.locator('.emoji-entry')).toHaveCount(1);
    await expect(entry).toHaveAttribute('data-category', category);
    await entry.click();
    await expect(page.locator('[value=delete]')).toBeDisabled();
    await page.locator('[value=disable]').click();
    await expect(entry.locator('.emoji-off')).toBeVisible();
    await expect(page.locator('#emoji-search')).toHaveValue(':blobfoxwave:');
    await entry.click();
    await page.locator('[value=enable]').click();
    await expect(entry.locator('.emoji-off')).toHaveCount(0);
    await login(page, 'reader');
    await page.goto('/field-notes-indie-desktop-light');
    await page.locator('.emoji-trigger').click();
    const picker = page.locator('dialog.emoji-picker');
    await expect(picker.locator('.emoji-options strong')).toHaveText(['Blobhaj',category]);
    await picker.getByRole('searchbox').fill('A:B');
    await expect(picker.locator('img')).toHaveCount(24);
    await picker.getByRole('searchbox').fill(':blobfoxwave:');
    await expect(picker.locator('img')).toHaveCount(1);
    await picker.getByRole('button', {name: ':blobfoxwave:'}).click();
    await expect(page.locator('#id_content')).toHaveValue(' :blobfoxwave: ');
    await login(page, 'author');
    await page.goto('/admin/emojis');
    await folders.last().locator('summary').click();
    await folders.last().locator('input[name=name]').fill('Blobfox');
    await folders.last().locator('[value=group_rename]').click();
    await fox.locator('summary').click();
    await fox.locator('[value=group_up]').click();
    await expect(folders.first()).toHaveAttribute('data-name', 'Blobfox');
  });

  test('shortcode boundaries survive typing, selections and the reply length limit', async ({ page }) => {
    await login(page, 'author');
    await page.goto('/following/posts/' + process.env.E2E_EMOJI_POST);
    const reply = page.locator('#id_content');
    const shortcode = ':blobhaj_pat:';
    async function insert(value: string, start: number, end = start) {
      await reply.fill(value);
      await reply.evaluate((field: HTMLTextAreaElement, [a,b]) => field.setSelectionRange(a,b), [start,end] as const);
      await page.locator('.comment-toolbar .emoji-trigger').click();
      await page.locator('.emoji-picker').getByRole('button', {name: shortcode, exact: true}).click();
      await expect(reply).toBeFocused();
    }
    await insert('文字后面', 2);
    await expect(reply).toHaveValue('文字 :blobhaj_pat: 后面');
    await insert('文字 待替换 后面', 3, 6);
    await expect(reply).toHaveValue('文字 :blobhaj_pat: 后面');
    await page.keyboard.insertText('继续');
    await expect(reply).toHaveValue('文字 :blobhaj_pat: 继续后面');
    await insert('上面\n\n下面', 3);
    await expect(reply).toHaveValue('上面\n:blobhaj_pat:\n下面');
    await insert('读完了', 3);
    await expect(reply).toHaveValue('读完了 :blobhaj_pat: ');
    await insert(await reply.inputValue(), '读完了 :blobhaj_pat: '.length);
    await expect(reply).toHaveValue('读完了 :blobhaj_pat: :blobhaj_pat: ');
    const fits = '字'.repeat(5000 - shortcode.length - 2);
    await insert(fits, fits.length);
    await expect(reply).toHaveValue(fits + ' ' + shortcode + ' ');
    const warning = page.waitForEvent('dialog').then(async dialog => {
      await dialog.accept();
      return dialog.message();
    });
    await insert(fits + '字', fits.length + 1);
    expect(await warning).toContain('字数限制');
    await expect(reply).toHaveValue(fits + '字');
  });

  test('publication editor separates shortcodes from Chinese text in every mode', async ({ page }) => {
    await login(page, 'author');
    await page.goto('/account/publish');
    await page.waitForFunction(() => typeof vditor !== 'undefined' && !!vditor.vditor?.lute);
    await page.locator('#editSection textarea.vditor-sv').focus();
    for (const [mode, key] of [['sv', '9'], ['ir', '8'], ['wysiwyg', '7']] as const) {
      await page.keyboard.press('Control+Alt+' + key);
      await expect(page.locator(`#editSection [data-mode="${mode}"]`)).toHaveClass(/vditor-menu--current/);
      const surface = page.locator(mode === 'sv' ? '#editSection textarea.vditor-sv' : `#editSection .vditor-${mode} [contenteditable="true"]`).first();
      for (const [prefix, suffix, selected] of [['读完了', '新书', 0], ['想读', ' 新书', 2]] as const) {
        await page.evaluate(value => vditor.setValue(value), mode + prefix + suffix);
        const end = mode.length + prefix.length;
        await surface.evaluate((node, [start, end]) => {
          (node as HTMLElement).focus();
          if (node instanceof HTMLTextAreaElement) node.setSelectionRange(start, end);
          else {
            const text = document.createTreeWalker(node, NodeFilter.SHOW_TEXT).nextNode()!;
            window.getSelection()!.setBaseAndExtent(text, start, text, end);
          }
        }, [end - selected, end] as const);
        await page.locator('[data-type=instance-emoji]').click();
        await page.locator('.emoji-picker').getByRole('button', {name: ':blobhaj_pat:', exact: true}).click();
        await expect(surface).toBeFocused();
        await page.keyboard.insertText('一本');
        await expect.poll(() => page.evaluate(() => vditor.getValue().trim())).toBe(mode + prefix + ' :blobhaj_pat: 一本新书');
      }
    }
  });

  test('admin category creation, uploads, batch edits and mixed deletion protection', async ({ page }) => {
    await login(page, 'author');
    await page.goto('/admin/emojis');
    await page.locator('.emoji-new input').fill('Animals');
    await page.locator('.emoji-new button').click();
    const folder = page.locator('.emoji-folder[data-name=Animals]');
    await expect(folder).toHaveAttribute('data-count', '0');
    await folder.locator('a').click();
    await expect(page.locator('#emoji-empty')).toBeVisible();
    const create = page.locator('.emoji-create');
    const entries = page.locator('.emoji-entry');
    const selectAll = page.locator('#emoji-select-all');
    for (const code of ['library_fox','library_cat']) {
      await create.locator('[name=code]').fill(code);
      await create.locator('[name=image]').setInputFiles(path.resolve('../internal/model/blobfox/blobfox.png'));
      await create.locator('[value=create]').click();
      await expect(page.locator('.emoji-entry[data-code=' + code + ']')).toHaveAttribute('data-category','Animals');
    }
    await selectAll.check();
    await page.locator('[value=disable]').click();
    await expect(entries.locator('.emoji-off')).toHaveCount(2);
    await selectAll.check();
    await page.locator('[value=enable]').click();
    await expect(entries.locator('.emoji-off')).toHaveCount(0);
    await selectAll.check();
    await page.locator('select[name=category]').selectOption({label:'Blobfox'});
    await page.locator('[value=category]').click();
    await expect(entries).toHaveCount(0);
    await page.goto('/admin/emojis');
    await folder.locator('summary').click();
    page.once('dialog', dialog => dialog.accept());
    await folder.locator('[value=group_delete]').click();
    await expect(folder).toHaveCount(0);
    await page.locator('.emoji-folder[data-name=Blobfox] a').click();
    await expect(entries).toHaveCount(26);
    await selectAll.check();
    const remove = page.locator('[value=delete]');
    await expect(remove).toBeDisabled();
    await selectAll.uncheck();
    for (const item of await page.locator('.emoji-entry[data-code^=library_] input').all()) await item.check();
    await expect(remove).toBeEnabled();
    page.once('dialog', dialog => dialog.dismiss());
    await remove.click();
    await expect(entries).toHaveCount(26);
    page.once('dialog', dialog => dialog.accept());
    await remove.click();
    await expect(entries).toHaveCount(24);
    await page.reload();
    await expect(entries).toHaveCount(24);
  });

  test('admin select arrows leave room for labels and keep native keyboard control', async ({ page }) => {
    await login(page, 'author');
    await page.setViewportSize({width: 390, height: 844});
    for (const [url, count] of [['/admin/users', 2], ['/admin/audit', 2], ['/admin/oidc/clients', 1],
      ['/account/publish', 6], ['/account/note', 2], ['/admin/emojis?category=all', 1]] as const) {
      expect((await page.goto(url))?.status()).toBe(200);
      const selects = page.locator('main select');
      expect(await selects.count(), url).toBeGreaterThanOrEqual(count);
      for (const select of await selects.all()) {
        const space = await select.evaluate(el => parseFloat(getComputedStyle(el).paddingInlineEnd));
        expect(space, url).toBeGreaterThanOrEqual(30);
      }
      if (url === '/admin/users') {
        const role = page.locator('.identity-filters select');
        await role.press('ArrowDown');
        await expect(role).toHaveValue('admin');
        await page.emulateMedia({forcedColors: 'active'});
        await expect(role).toHaveCSS('appearance', 'auto');
        await page.emulateMedia({forcedColors: 'none'});
      }
    }
  });
}

for (const profile of profiles) for (const color of colors) {
  test(`${theme} ${profile} ${color} emoji library and composers`, async ({ page }) => {
    test.setTimeout(90000);
    page.setDefaultTimeout(8000);
    await page.setViewportSize(profile === 'mobile' ? {width: 390, height: 844} : {width: 1366, height: 880});
    await page.addInitScript(value => localStorage.setItem('solitudes_theme', value), color);
    async function visit(url: string) {
      const response = await page.goto(url);
      expect(response?.status(), url).toBe(200);
    }
    async function capture(name: string) {
      if (!screenshots) return;
      await page.evaluate(async () => {
        // A filtered lazy image has a zero-sized box and never starts
        // loading. Only wait for images actually visible in this frame.
        await Promise.all(Array.from(document.images).filter(img => {
          const rect = img.getBoundingClientRect();
          return rect.width > 0 && rect.height > 0 && rect.top < innerHeight && rect.bottom > 0;
        }).map(img => img.decode().catch(() => undefined)));
      });
      await page.screenshot({
        animations: 'disabled',
        path: path.join(screenshots, [theme, profile, color, name].join('-') + '.png'),
      });
    }
    const picker = page.locator('dialog.emoji-picker');
    async function choose(trigger: string, name: string) {
      await page.locator(trigger).click();
      await expect(picker.locator('img')).toHaveCount(48);
      await expect(picker.getByRole('button', {name: ':blobfox:', exact: true})).toBeVisible();
      expect(await picker.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
      await capture(name);
      const search = picker.getByRole('searchbox');
      await search.fill('unknown_shortcode');
      await expect(picker.locator('img')).toHaveCount(0);
      await search.fill('foxwave');
      await expect(picker.locator('img')).toHaveCount(1);
      await picker.getByRole('button', {name: ':blobfoxwave:'}).click();
      await expect(picker).toBeHidden();
    }
    await login(page, 'author');
    if (theme === 'indie') {
      await visit('/admin/emojis');
      await expect(page.locator('.emoji-folder[data-name]')).toHaveCount(2);
      await capture('management');
      // The two packs ship different resolutions. Check known shortcodes
      // so changing category order cannot change which artwork we test.
      for (const [pack, code, size] of [['Blobfox', 'blobfox', 128], ['Blobhaj', 'blobhaj_blanket', 512]] as const) {
        await page.locator(`.emoji-folder[data-name="${pack}"] a`).click();
        await expect(page.locator('.emoji-entry:visible')).toHaveCount(24);
        await expect(page.locator(`.emoji-entry[data-category="${pack}"]`)).toHaveCount(24);
        const preview = page.locator(`.emoji-entry[data-code="${code}"] img`);
        await preview.scrollIntoViewIfNeeded();
        await expect(preview).toHaveJSProperty('naturalWidth', size);
        await expect(preview).toHaveJSProperty('naturalHeight', size);
        if (pack === 'Blobfox') await page.locator('.emoji-breadcrumb a').click();
      }
      await page.locator('.emoji-entry:visible').first().scrollIntoViewIfNeeded();
      await capture('management-list');
      for (const [url, name] of [['/account/note', 'note'], ['/account/publish', 'publish']] as const) {
        await visit(url);
        await page.waitForFunction(() => typeof vditor !== 'undefined' && !!vditor.vditor?.lute);
        if (name === 'publish') {
          await page.evaluate(() => vditor.setValue('Hello world'));
          await page.locator('#editSection textarea.vditor-sv').evaluate((el: HTMLTextAreaElement) => {
            el.focus();
            el.setSelectionRange(6, 6);
          });
        }
        await choose('[data-type=instance-emoji]', name);
        expect(await page.evaluate(() => vditor.getValue().trim())).toBe(name === 'publish' ? 'Hello :blobfoxwave: world' : ':blobfoxwave:');
      }
    }
    await visit('/account/note');
    await page.waitForFunction(() => typeof vditor !== 'undefined' && !!vditor.vditor?.lute);
    await page.locator('#statusAudience').selectOption('followers');
    await choose('[data-type=instance-emoji]', 'status');
    expect(await page.evaluate(() => vditor.getValue().trim())).toBe(':blobfoxwave:');
    await capture('status-composer');
    await visit('/replies/' + process.env.E2E_EMOJI_REPLY);
    await expect(page.getByTestId('reply-content').locator('img.custom-emoji')).toHaveCount(1);
    await expect(page.getByTestId('reply-content').locator('img.custom-emoji')).toHaveCSS('display', 'inline-block');
    await capture('reply');
    const field = page.locator('#id_content');
    const action = (format: string) => page.locator(`button[data-format="${format}"]`);
    const more = page.locator('[aria-controls="comment-extra-formats"]');
    const extras = page.locator('#comment-extra-formats');
    async function checkEditorFrame(name: string) {
      const edges = await field.evaluate(el => {
        const toolbar = document.querySelector('.comment-toolbar')!;
        const extra = document.querySelector('#comment-extra-formats')!;
        const bar = toolbar.getBoundingClientRect();
        const input = el.getBoundingClientRect();
        const frame = el.parentElement!.getBoundingClientRect();
        const expanded = extra.getBoundingClientRect().height > 0;
        const lastRow = expanded ? extra.getBoundingClientRect() : bar;
        return {
          gap: input.top - lastRow.bottom,
          left: input.left - lastRow.left,
          right: input.right - lastRow.right,
          topInset: bar.top - frame.top,
          bottomInset: frame.bottom - input.bottom,
          fieldBorder: getComputedStyle(el).borderTopWidth,
          separator: getComputedStyle(expanded ? extra : toolbar).borderBottomWidth,
        };
      });
      // A shared outline encloses both rows even when a form uses grid gaps.
      expect(edges, name).toEqual({
        gap: 0, left: 0, right: 0, topInset: 1, bottomInset: 1, fieldBorder: '0px', separator: '1px',
      });
    }
    async function select(text: string, start = 0, end = text.length) {
      await field.fill(text);
      await field.evaluate((el: HTMLTextAreaElement, range) => {
        el.focus();
        el.setSelectionRange(range.start, range.end);
      }, {start, end});
    }
    async function checkToolbar(name: string, purpose: '评论' | '回复' | '私信', description: string | null) {
      const toolbar = page.locator('.comment-toolbar');
      await expect(action('bold')).toBeVisible();
      await toolbar.evaluate(el => el.scrollIntoView({block: 'center', behavior: 'instant'}));
      // Tab order must match the visual order, including on narrow screens.
      expect(await field.evaluate(el => {
        const bar = document.querySelector('.comment-toolbar')!;
        return !!(bar.compareDocumentPosition(el) & Node.DOCUMENT_POSITION_FOLLOWING)
          && bar.getBoundingClientRect().bottom <= el.getBoundingClientRect().top;
      }), name + ' toolbar precedes the editor').toBe(true);
      await checkEditorFrame(name);
      await expect(field).toHaveAttribute('placeholder', '写下你的' + purpose + '，支持 Markdown');
      expect(await field.getAttribute('aria-describedby')).toBe(description);
      for (const id of description?.split(' ') ?? []) await expect(page.locator('#' + id)).toHaveCount(1);
      await expect(page.locator('#comment-format-hint, .comment-format-help, [data-emoji-example]')).toHaveCount(0);
      await expect(toolbar.locator('.emoji-trigger')).toBeVisible();
      for (const [format, label, key] of [['bold', '加粗', 'B'], ['italic', '斜体', 'I'], ['link', '链接', 'K']] as const) {
        await expect(action(format)).toHaveAttribute('title', label + ' (Ctrl+' + key + ' / ⌘' + key + ')');
        await expect(action(format)).toHaveAttribute('aria-keyshortcuts', 'Control+' + key + ' Meta+' + key);
      }
      await expect(action('quote')).toHaveAttribute('title', '引用');
      await expect(action('quote')).not.toHaveAttribute('aria-keyshortcuts');
      expect(await toolbar.evaluate(el => {
        const buttons = Array.from(el.querySelectorAll('button'));
        return el.scrollWidth <= el.clientWidth + 1 && buttons.every(button => {
          const rect = button.getBoundingClientRect();
          return rect.left >= 0 && rect.right <= innerWidth && rect.width >= 36 && rect.height >= 40;
        });
      }), name).toBe(true);
      await capture(name);
      await field.focus();
      await expect(field).toHaveCSS('outline-style', 'none');
      await expect(page.locator('.comment-editor')).toHaveCSS('outline-style', 'solid');
      if (name === 'field-notes-tools') await capture('editor-focus');
      const toggle = page.getByTestId('comment-preview-toggle');
      const preview = page.getByTestId('comment-preview');
      await expect(preview).toBeHidden();
      await toggle.click();
      await expect(preview).toHaveText('还没有内容可以预览。');
      expect(await preview.evaluate(el => {
        const field = document.querySelector('#id_content')!;
        return !!(field.compareDocumentPosition(el) & Node.DOCUMENT_POSITION_FOLLOWING)
          && field.getBoundingClientRect().bottom <= el.getBoundingClientRect().top;
      }), name + ' preview follows the editor').toBe(true);
      await toggle.click();
      await expect(preview).toBeHidden();
    }
    await checkToolbar('reply-tools', '回复', null);
    await visit('/following/posts/' + process.env.E2E_EMOJI_POST);
    await checkToolbar('discussion', '回复', 'following-reply-hint');
    // Quote text and a reply coexist on this page. Each picker must edit only its own field.
    const quote = '.remote-post .post-quote';
    await page.locator(quote + ' summary').first().click();
    await choose(quote + '[open] .emoji-trigger', 'quote-picker');
    await expect(page.locator(quote + '[open] textarea')).toHaveValue(' :blobfoxwave: ');
    expect(await page.locator(quote + '[open] .emoji-trigger').evaluate(button =>
      button.getBoundingClientRect().bottom <= button.closest('form')!.querySelector('textarea')!.getBoundingClientRect().top
    )).toBe(true);
    await expect(field).toHaveValue('');
    await page.locator(quote + '[open] summary').click();
    await select('段落一\n段落二', 1, 6);
    await action('quote').click();
    await expect(field).toHaveValue('> 段落一\n> 段落二');
    await visit('/following/private');
    if (!await page.locator('#private-compose').evaluate((el: HTMLDetailsElement) => el.open)) {
      await page.getByTestId('private-compose-toggle').click();
    }
    await expect(page.locator('#private-compose .emoji-trigger')).toBeVisible();
    await checkToolbar('private', '私信', 'private-compose-hint');
    await select('字'.repeat(4997));
    await action('bold').click();
    await expect(page.locator('.comment-format-error')).toContainText('限制');
    await checkEditorFrame('length warning');
    expect(await page.locator('.comment-format-error').evaluate(el =>
      el.getBoundingClientRect().top >= document.querySelector('#id_content')!.getBoundingClientRect().bottom)).toBe(true);
    await capture('length-warning');
    await expect(field).toHaveValue('字'.repeat(4997));
    await select('字'.repeat(4996));
    await action('bold').click();
    await expect(field).toHaveValue('**' + '字'.repeat(4996) + '**');
    await expect(page.locator('.comment-format-error')).toBeHidden();
    await page.getByTestId('private-conversation').first().locator('a.private-conversation-link').click();
    await checkToolbar('private-conversation', '私信', 'private-conversation-hint');
    await login(page, 'reader');
    await visit('/notes/');
    await expect(page.getByTestId('note-content').locator('img.custom-emoji')).toHaveCount(2);
    await expect(page.getByTestId('note-content').locator('img.custom-emoji').first()).toHaveCSS('display', 'inline-block');
    await capture('notes');
    // Announce the reply target before the persistent hint and any validation error.
    const commentDescription = 'comment_reply_target_text comment-reply-hint'
      + (theme === 'folio' ? ' comment_content_error' : '');
    for (const slug of ['about-the-site', 'field-notes']) {
      await visit('/' + [slug, theme, profile, color].join('-'));
      await expect(page.locator('[data-author-markdown] img.custom-emoji')).toHaveCount(2);
      await expect(page.locator('[data-author-markdown] img.custom-emoji').first()).toHaveCSS('display', 'inline-block');
      await expect(page.locator('[data-author-markdown] code')).toHaveText(':blobfox:');
      await capture(slug);
      await checkToolbar(slug + '-tools', '评论', commentDescription);
      await expect(page.locator('#comment_reply_target_text')).toHaveAttribute('aria-live', 'polite');
      if (slug === 'field-notes') {
        await select('读书\n旅行');
        await more.click();
        await expect(more).toHaveAttribute('aria-expanded', 'true');
        await expect(extras).toBeVisible();
        await checkEditorFrame('more formats');
        expect(await extras.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true);
        await capture('more-formats');
        await action('ordered').click();
        await expect(field).toHaveValue('1. 读书\n2. 旅行');
        await expect(field).toBeFocused();
        const toggle = page.getByTestId('comment-preview-toggle');
        await toggle.click();
        const preview = page.getByTestId('comment-preview');
        await expect(preview.locator('ol li')).toHaveText(['读书', '旅行']);
        await action('unordered').click();
        await expect(preview.locator('ul li')).toHaveText(['读书', '旅行']);
        await select('看看这里', 2);
        if (profile === 'desktop') await field.press('Meta+k');
        else await action('link').click();
        const dialog = page.locator('dialog.comment-link');
        await expect(dialog).toHaveAccessibleName('链接');
        await expect(dialog.getByRole('textbox').first()).toHaveValue('这里');
        const url = dialog.locator('input[type=url]');
        await url.fill('https://example.com/notes');
        await capture('insert-link');
        await url.press('Enter');
        await expect(field).toHaveValue('看看[这里](https://example.com/notes)');
        await expect(preview.locator('a')).toHaveText('这里');
        await expect(preview.locator('a')).toHaveAttribute('href', /^\/r\/go/);
        await select('图片说明');
        await action('image').click();
        await url.fill('https://example.com/photo.jpg');
        await capture('insert-image');
        await page.keyboard.press('Escape');
        await expect(field).toBeFocused();
        await expect(field).toHaveValue('图片说明');
        await expect(field).toHaveJSProperty('selectionStart', 0);
        await expect(field).toHaveJSProperty('selectionEnd', 4);
        // Keep image delivery offline, but let the real preview endpoint
        // generate the signed address. A raw third-party src is a failure.
        await page.route('**/r/img?*', route => route.fulfill({path: path.resolve('../resource/themes/site', theme, 'static/images/logo.png')}), {times: 1});
        await action('image').click();
        await url.fill('file:///image.jpg');
        await url.press('Enter');
        await expect(dialog).toBeVisible();
        await expect(url).toHaveJSProperty('validationMessage', '请输入以 http:// 或 https:// 开头的完整网址。');
        await expect(field).toHaveValue('图片说明');
        await url.fill('https://example.com/photo.jpg');
        await dialog.getByRole('button', {name: '插入'}).click();
        await expect(field).toHaveValue('![图片说明](https://example.com/photo.jpg)');
        await expect(preview.locator('img')).toHaveAttribute('alt', '图片说明');
        await expect(preview.locator('img')).toHaveAttribute('src', /^\/r\/img\?u=.+&s=/);
        await select('带格式');
        await field.press('Control+i');
        await expect(field).toHaveValue('*带格式*');
        await field.press('Control+z');
        await expect(field).toHaveValue('带格式');
        await action('strike').click();
        await expect(preview.locator('del')).toHaveText('带格式');
        await select('示例', 1, 1);
        await action('code').click();
        await field.pressSequentially('x');
        await expect(field).toHaveValue('示`x`例');
        await expect(preview.locator('p code')).toHaveText('x');
        await select('a\n```\nb');
        await action('block').click();
        await expect(preview.locator('pre code')).toHaveText('a\n```\nb');
        await toggle.click();
        await more.click();
        await expect(extras).toBeHidden();
      }
      await select('喜欢 这篇文章！', 0, 2);
      await action('bold').click();
      await expect(field).toHaveValue('**喜欢** 这篇文章！');
      await field.evaluate((el: HTMLTextAreaElement) => el.setSelectionRange(7, 7));
      await choose('.emoji-trigger', slug + '-picker');
      await expect(field).toHaveValue('**喜欢** :blobfoxwave: 这篇文章！');
      await page.getByTestId('comment-preview-toggle').click();
      const preview = page.getByTestId('comment-preview');
      await expect(preview.locator('strong')).toHaveText('喜欢');
      await preview.scrollIntoViewIfNeeded();
      const emoji = preview.locator('img.custom-emoji');
      await expect(emoji).toHaveJSProperty('naturalWidth', 128);
      await expect(emoji).toHaveCSS('display', 'inline-block');
      const src = await emoji.getAttribute('src');
      expect(src).toMatch(/^\/api\/emoji\//);
      await capture(slug + '-comment');
      await page.getByTestId('comment-submit').click();
      await expect(page).toHaveURL(/#comment-[\da-f-]+$/);
      const posted = page.locator(new URL(page.url()).hash).getByTestId('comment-markdown');
      await expect(posted.locator('strong')).toHaveText('喜欢');
      await expect(posted.locator('img.custom-emoji')).toHaveAttribute('src', src!);
      await expect(posted.locator('img.custom-emoji')).toHaveCSS('display', 'inline-block');
      if (slug === 'field-notes' && screenshots) {
        // A theme may still be scrolling to the fragment after navigation.
        await posted.evaluate(el => el.scrollIntoView({ block: 'center', behavior: 'instant' }));
        await expect(posted).toBeInViewport();
        await expect(posted.locator('img.custom-emoji')).toHaveJSProperty('naturalWidth', 128);
        await capture('published-comment');
      }
    }
  });
}

test('a cleared comment cannot be replaced by a late preview', async ({page}) => {
  await login(page, 'reader');
  await page.goto('/field-notes-' + theme + '-desktop-light');
  const field = page.locator('#id_content');
  const preview = page.getByTestId('comment-preview');
  // Hold the first response after it has been decoded. Aborting fetch alone
  // can no longer stop this callback from running.
  await page.evaluate(() => {
    const decode = Response.prototype.json;
    Response.prototype.json = async function () {
      const result = await decode.call(this);
      if (this.url.endsWith('/api/comment/preview')) {
        Response.prototype.json = decode;
        document.body.dataset.previewPending = 'yes';
        await new Promise(resolve => window.addEventListener('release-preview', resolve, {once: true}));
      }
      return result;
    };
  });
  await field.fill('旧内容');
  await page.getByTestId('comment-preview-toggle').click();
  await expect(page.locator('body')).toHaveAttribute('data-preview-pending', 'yes');
  await field.fill('');
  await expect(preview).toHaveText('还没有内容可以预览。');
  await page.evaluate(() => window.dispatchEvent(new Event('release-preview')));
  await expect(preview).toHaveText('还没有内容可以预览。');
  await field.fill('新内容');
  await field.selectText();
  await field.press('Control+b');
  await expect(preview.locator('strong')).toHaveText('新内容');
});
