import { test, expect, type Page } from '@playwright/test';
import { readFileSync } from 'node:fs';
import path from 'node:path';

// Each site theme's page for leaving the site (/r/go) shows and follows
// the address externalLink encoded (base64url of its UTF-8 bytes). This
// isolated fixture runs each theme's real markup and script, without a
// server. The browser theme matrix covers the rendered pages.
const themes = ['indie', 'cactus', 'folio'];

function redirectFixture(theme: string) {
  const template = readFileSync(path.resolve(import.meta.dirname, '../resource/themes/site', theme, 'templates/redirect.html'), 'utf8');
  const fill = (markup: string) => markup.replace(/{{\.Data\.([a-z_]+)}}/g, '$1');
  const container = template.match(/<div id="redirect-container">[\s\S]*?<p id="countdown"[^>]*><\/p>\s*<\/div>/)?.[0];
  const script = template.match(/<script>([\s\S]*?)<\/script>/)?.[1];
  if (!container || !script) throw new Error(theme + ': the redirect template must hold its container and script');
  return { container: fill(container), script: fill(script) };
}

async function openRedirect(page: Page, theme: string, target: string | Buffer) {
  const { container, script } = redirectFixture(theme);
  await page.route('https://redirect-page.test/r/go*', route => route.fulfill({ contentType: 'text/html; charset=utf-8', body: container }));
  const encoded = typeof target === 'string' ? Buffer.from(target).toString('base64url') : target.toString('latin1');
  await page.goto('https://redirect-page.test/r/go?url=' + encodeURIComponent(encoded));
  await page.addScriptTag({ content: script });
}

for (const theme of themes) {
  test(theme + ': an address with characters other than ASCII is shown and followed as written', async ({ page }) => {
    for (const [target, shown] of [
      ['https://zh.wikipedia.org/wiki/中文?q=搜索#段落', 'https://zh.wikipedia.org/wiki/中文?q=搜索#段落'],
      // A domain in other than ASCII is followed by its punycode.
      ['https://例子.测试/路径', 'https://例子.测试/路径 (xn--fsqu00a.xn--0zwm56d)'],
    ] as const) {
      await openRedirect(page, theme, target);
      await expect(page.locator('#target-url')).toHaveText(shown);
      expect(await page.locator('#continue-link').evaluate(link => (link as HTMLAnchorElement).href)).toBe(new URL(target).href);
    }
  });

  test(theme + ': a domain imitating another shows its punycode', async ({ page }) => {
    // "аpple.com" with a Cyrillic а: it looks like apple.com as written.
    await openRedirect(page, theme, 'https://\u0430pple.com/login');
    await expect(page.locator('#target-url .target-host')).toHaveText('xn--pple-43d.com');
  });

  test(theme + ': an address that reads as another shows the server it goes to', async ({ page }) => {
    // A user name before the server reads as the server.
    await openRedirect(page, theme, 'https://trusted.example@evil.example/login');
    await expect(page.locator('#target-url .target-host')).toHaveText('evil.example');
    // A right-to-left override reverses what follows it: shown as its code.
    await openRedirect(page, theme, 'https://evil.example/\u202Egpj.exe');
    await expect(page.locator('#target-url code').first()).toHaveText('https://evil.example/%E2%80%AEgpj.exe');
    await expect(page.locator('#target-url .target-host')).toHaveText('evil.example');
    expect(await page.locator('#continue-link').evaluate(link => (link as HTMLAnchorElement).href)).toBe(new URL('https://evil.example/\u202Egpj.exe').href);
    // An ordinary address shows nothing more.
    await openRedirect(page, theme, 'https://example.org/page');
    await expect(page.locator('#target-url .target-host')).toHaveCount(0);
  });

  test(theme + ': an address that is not a web address is refused', async ({ page }) => {
    for (const target of ['javascript:alert(1)', Buffer.from('not base64!*', 'latin1'), Buffer.from(Buffer.from([0x68, 0x74, 0xff, 0xfe]).toString('base64url'), 'latin1')]) {
      await openRedirect(page, theme, target);
      await expect(page.locator('#redirect-container')).toHaveText('error_invalid_url');
      await expect(page.locator('#continue-link')).toHaveCount(0);
    }
  });
}
