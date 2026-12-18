import { test, expect } from '@playwright/test';
import { readFileSync } from 'node:fs';
import path from 'node:path';

for (const theme of ['cactus', 'folio', 'indie']) {
  for (const width of [1280, 390]) {
    test(`${theme} image captions and viewer at ${width}px`, async ({ page }) => {
      await page.setViewportSize({ width, height: 900 });
      const root = path.resolve(import.meta.dirname, '../resource/themes/site', theme);
      const tools = readFileSync(path.join(root, 'templates/reading_tools.html'), 'utf8');
      // Fail explicitly if the production template changes instead of silently testing an empty dialog.
      const dialogTemplate = tools.match(/{{define "site\/image_dialog"}}([\s\S]*?){{end}}/)?.[1];
      if (!dialogTemplate) throw new Error('Missing image dialog template');
      const dialog = dialogTemplate.replace(/{{\.Tr\.T "([^"]+)"}}/g, '$1');
      await page.route('https://images.example/**', route => route.fulfill({ contentType: 'image/svg+xml', body: '<svg xmlns="http://www.w3.org/2000/svg" width="1800" height="1200"><rect width="1800" height="1200" fill="teal"/></svg>' }));
      await page.setContent(`<style>body{margin:20px} [data-reading-content]{max-width:700px;margin:auto} :root{--reader-bg:white;--reader-text:black;--reader-border:gray;--reader-accent:teal}</style>
        <div data-reading-content><figure class="article-image"><img src="https://images.example/photo.svg" alt="Accessible description"><figcaption>Visible caption &amp; source</figcaption></figure>
        <figure class="article-image"><a href="https://images.example/source"><img src="https://images.example/linked.svg" alt="Linked image"></a></figure>
        <figure class="article-image"><img src="https://images.example/uncaptioned.svg" alt="Only alt"></figure></div>${dialog}`);
      // Indie keeps all of its rules in one stylesheet.
      const sheets = ({cactus: ['main.css', 'reading.css'], folio: ['style.css', 'reading.css'], indie: ['indie.css']} as Record<string, string[]>)[theme]!;
      for (const css of sheets) await page.addStyleTag({ path: path.join(root, 'static/css', css) });
      await page.addScriptTag({ path: path.join(root, 'static/js/reading.js') });
      const image = page.locator('.article-image img').first();
      await expect.poll(() => image.evaluate((img: HTMLImageElement) => img.naturalWidth)).toBe(1800);
      const contentWidth = await page.locator('[data-reading-content]').evaluate(el => el.getBoundingClientRect().width);
      const imageWidth = (await image.boundingBox())!.width;
      expect(imageWidth / contentWidth).toBeCloseTo(width === 390 ? 1 : .88, 2);
      await expect(page.locator('figcaption')).toHaveCount(1);
      await expect(page.locator('figcaption')).toHaveText('Visible caption & source');
      await expect(page.locator('.article-image-open')).toHaveCount(2);
      await expect(page.locator('figure a')).toHaveAttribute('href', 'https://images.example/source');
      const opener = page.locator('.article-image-open').first();
      await opener.focus();
      await page.keyboard.press('Enter');
      const viewer = page.locator('#article-image-dialog');
      await expect(viewer).toBeVisible();
      await expect(page.locator('[data-image-caption]')).toHaveText('Visible caption & source');
      await expect(page.locator('[data-image-full]')).toHaveAttribute('src', 'https://images.example/photo.svg');
      await expect(page.locator('[data-image-full]')).toHaveAttribute('alt', 'Accessible description');
      await expect(page.locator('[data-image-close]')).toBeFocused();
      // Two pictures open in the viewer, so the focus cycle starts at stepping.
      await page.keyboard.press('Tab');
      await expect(page.locator('[data-image-previous]')).toBeFocused();
      await expect(page.locator('[data-image-position]')).toHaveText('1 / 2');
      await page.locator('[data-image-next]').click();
      await expect(page.locator('[data-image-full]')).toHaveAttribute('src', 'https://images.example/uncaptioned.svg');
      await expect(page.locator('[data-image-position]')).toHaveText('2 / 2');
      await expect(page.locator('[data-image-caption]')).toBeHidden();
      await page.keyboard.press('ArrowRight');
      await expect(page.locator('[data-image-full]')).toHaveAttribute('src', 'https://images.example/photo.svg');
      await page.keyboard.press('ArrowLeft');
      await expect(page.locator('[data-image-position]')).toHaveText('2 / 2');
      await page.keyboard.press('ArrowRight');
      await expect(page.locator('[data-image-caption]')).toHaveText('Visible caption & source');
      await page.locator('[data-image-original]').focus();
      await page.locator('[data-image-zoom]').click();
      await expect(page.locator('[data-image-zoom]')).toHaveAttribute('aria-pressed', 'true');
      await expect.poll(() => page.locator('[data-image-full]').evaluate(el => el.getBoundingClientRect().width)).toBe(1800);
      await page.keyboard.press('Escape');
      await expect(viewer).not.toBeVisible();
      await expect(opener).toBeFocused();
      // Native dialog dismissal restores focus before its queued close event
      // runs our scroll-lock cleanup; visibility alone is not completion.
      await expect.poll(() => page.evaluate(() => document.body.style.overflow)).toBe('');
      await expect(page.locator('[data-image-full]')).not.toHaveAttribute('src');
      await page.locator('.article-image-open').last().click();
      await expect(page.locator('[data-image-caption]')).toBeHidden();
      await page.locator('[data-image-close]').click();
      await expect(viewer).not.toBeVisible();
      await opener.click();
      await page.mouse.click(1, 1);
      await expect(viewer).not.toBeVisible();
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    });
  }
}

for (const theme of ['cactus', 'folio', 'indie']) {
  test(`${theme} media players fill the column and play one at a time`, async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 900 });
    const root = path.resolve(import.meta.dirname, '../resource/themes/site', theme);
    // The markup is what Vditor.mediaRender leaves behind: players inside the link's paragraph.
    await page.setContent(`<style>body{margin:20px} [data-reading-content]{max-width:700px;margin:auto}</style>
      <div data-reading-content><p><iframe class="iframe__video" src="about:blank"></iframe></p>
      <p><video controls></video></p><p><audio controls></audio></p></div>`);
    const sheets = ({cactus: ['main.css', 'reading.css'], folio: ['style.css', 'reading.css'], indie: ['indie.css']} as Record<string, string[]>)[theme]!;
    for (const css of sheets) await page.addStyleTag({ path: path.join(root, 'static/css', css) });
    await page.addScriptTag({ path: path.join(root, 'static/js/reading.js') });
    const column = page.locator('[data-reading-content]');
    const boxes = async () => page.evaluate(() => ['iframe', 'video', 'audio'].map(tag => {
      const box = document.querySelector(tag)!.getBoundingClientRect();
      return { width: box.width, height: box.height };
    }));
    for (const columnWidth of [700, 360]) {
      await column.evaluate((el, value) => { el.style.width = value + 'px'; }, columnWidth);
      const measured = await boxes();
      const [frame, video, audio] = [measured[0]!, measured[1]!, measured[2]!];
      expect(frame.width).toBeCloseTo(columnWidth, 0);
      expect(frame.height).toBeCloseTo(columnWidth * 9 / 16, 0);
      expect(video.width).toBeCloseTo(columnWidth, 0);
      expect(video.height).toBeCloseTo(columnWidth * 9 / 16, 0);
      expect(audio.width).toBeCloseTo(columnWidth, 0);
    }
    const paused = await page.evaluate(() => {
      const [video, audio] = [document.querySelector('video')!, document.querySelector('audio')!];
      const pausedPlayers: string[] = [];
      for (const player of [video, audio]) {
        Object.defineProperty(player, 'pause', { value: () => pausedPlayers.push(player.tagName) });
      }
      audio.dispatchEvent(new Event('play'));
      video.muted = true;
      video.dispatchEvent(new Event('play'));
      return pausedPlayers;
    });
    // Audio pauses the sounding video; a muted video starting pauses nothing.
    expect(paused).toEqual(['VIDEO']);
  });
}
