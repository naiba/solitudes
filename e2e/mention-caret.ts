import {expect, type Page} from '@playwright/test';

export async function checkMentionCaret(page: Page) {
  const field = page.getByTestId('comment-content');
  const menu = page.getByTestId('comment-mentions');
  const choice = menu.locator('[role=option][data-handle="@follower_reader"]');
  const viewport = page.viewportSize();
  const original = await field.evaluate((el: HTMLTextAreaElement) => ({
    field: el.getAttribute('style'), editor: el.parentElement!.getAttribute('style'), value: el.value, scrollY,
  }));
  const position = () => field.evaluate((el: HTMLTextAreaElement) => {
    const input = el.getBoundingClientRect();
    const popup = document.querySelector('[data-testid="comment-mentions"]')!;
    const box = popup.getBoundingClientRect();
    return {
      x: box.left - input.left, y: box.top - input.top, width: box.width, height: input.height,
      belowEditor: box.bottom > input.bottom, aboveCaret: box.bottom < input.bottom - 20,
      inside: box.left >= 7 && box.right <= innerWidth - 7 && box.top >= 0 && box.bottom <= innerHeight,
      hittable: popup.contains(document.elementFromPoint(box.left + box.width / 2, box.bottom - 10)),
    };
  });
  try {
    await page.setViewportSize({width: 1200, height: 760});
    await field.fill('你好@foll');
    await field.evaluate(el => el.scrollIntoView({block: 'center', behavior: 'instant'}));
    await expect(choice).toBeInViewport();
    const first = await position();
    expect(first.x).toBeGreaterThan(35);
    expect(first.y).toBeGreaterThan(10);
    expect(first.y).toBeLessThan(first.height / 2);
    expect(first.width).toBeLessThanOrEqual(320);
    const item = (await choice.boundingBox())!;
    expect(item.height).toBeGreaterThanOrEqual(44);
    expect(item.height).toBeLessThanOrEqual(60);
    await page.keyboard.insertText('ower_reader');
    await expect.poll(async () => (await position()).x - first.x).toBeGreaterThan(40);
    const end = await position();
    await field.press('ArrowLeft');
    await expect.poll(async () => (await position()).x).toBeLessThan(end.x - 2);
    await field.press('Enter');
    await expect(field).toHaveValue('你好@follower_reader ');
    await expect(menu).toBeHidden();

    // Make the line count predictable without mirroring the production layout algorithm.
    await field.evaluate((el: HTMLTextAreaElement) => {
      el.style.cssText += ';font:16px/24px monospace;letter-spacing:normal;width:300px;height:160px;min-height:0;padding:8px;box-sizing:border-box';
      el.parentElement!.style.cssText += ';transform:translateZ(0);overflow:hidden';
    });
    await field.fill('中文中文中文中文 @follower_');
    await expect(choice).toBeInViewport();
    const wide = await position();
    await field.evaluate(el => { el.style.width = '156px'; });
    await expect.poll(async () => Math.round((await position()).y - wide.y)).toBe(24);
    expect((await position()).x).toBeLessThan(wide.x - 30);

    // Two trailing lines let the caret move within the scrollport without editing.
    await field.fill('行\n'.repeat(16) + '中文\n后文\n末行');
    await field.evaluate((el: HTMLTextAreaElement) => {
      const offset = el.value.indexOf('\n后文');
      el.setSelectionRange(offset, offset);
    });
    await page.keyboard.insertText('@follower_');
    await field.evaluate(el => { el.scrollTop = el.scrollHeight; });
    await expect(choice).toBeInViewport();
    // Six visible lines, two of them after the mention. Wait for scroll layout,
    // not just the previously visible popup left by the insertion event.
    await expect.poll(async () => Math.abs((await position()).y - (8 + 4 * 24))).toBeLessThan(8);
    const scrolled = await position();
    await field.evaluate(el => { el.scrollTop -= 48; });
    await expect.poll(async () => Math.round((await position()).y - scrolled.y)).toBe(48);
    expect(await position()).toMatchObject({belowEditor: true, hittable: true});
    await field.evaluate(el => { el.scrollTop = 0; });
    await expect(menu).toBeHidden();
    await field.evaluate(el => { el.scrollTop = el.scrollHeight - el.clientHeight - 48; });
    await expect(choice).toBeInViewport();

    await page.setViewportSize({width: 320, height: 540});
    await field.evaluate(el => el.scrollIntoView({block: 'center', behavior: 'instant'}));
    await expect.poll(position).toMatchObject({belowEditor: true, inside: true, hittable: true});
    await field.evaluate(el => window.scrollBy({top: el.getBoundingClientRect().bottom - innerHeight + 8, behavior: 'instant'}));
    await expect.poll(position).toMatchObject({aboveCaret: true, inside: true, hittable: true});
    await field.dispatchEvent('compositionstart');
    await expect(menu).toBeHidden();
    await field.dispatchEvent('compositionend');
    await expect(choice).toBeInViewport();
    await choice.click();
    await expect(field).toHaveValue('行\n'.repeat(16) + '中文@follower_reader \n后文\n末行');
    await expect(field).toBeFocused();
    await expect(menu).toBeHidden();
  } finally {
    if (viewport) await page.setViewportSize(viewport);
    await field.fill(original.value);
    await field.evaluate((el, saved) => {
      if (saved.field === null) el.removeAttribute('style'); else el.setAttribute('style', saved.field);
      if (saved.editor === null) el.parentElement!.removeAttribute('style'); else el.parentElement!.setAttribute('style', saved.editor);
      el.blur();
      window.scrollTo({top: saved.scrollY, behavior: 'instant'});
    }, original);
  }
}
