import { checkMentionCaret } from './mention-caret';
import { expect, test, type Locator, type Page, type Route } from '@playwright/test';
import path from 'node:path';
import { readFileSync } from 'node:fs';
import { createHash, createPublicKey, verify } from 'node:crypto';

// App homepages use the outbound interstitial with padded URL-safe Base64.
// OIDC protocol redirects still go directly to the registered callback.
function externalLink(target: string) {
  return '/r/go?url=' + Buffer.from(target).toString('base64').replaceAll('+', '-').replaceAll('/', '_');
}

async function capturePagination(page: Page, name: string) {
  if (!process.env.SOLITUDES_PAGINATION_SCREENSHOTS) return;
  const original=page.viewportSize();
  for (const width of [1440,390]) {
    await page.setViewportSize({width,height:900});
    await page.screenshot({path:path.join(process.env.SOLITUDES_PAGINATION_SCREENSHOTS,`${siteTheme}-${name}-${width}.png`),fullPage:true,animations:'disabled'});
  }
  if(original) await page.setViewportSize(original);
}

// Where the painted content of each matched element ends, in page pixels. A
// stretched grid or flex item always reaches the bottom of its row, so the
// element's own box says nothing about whether one column ran out of content.
// Text and controls clipped away or made inert are not counted.
async function contentBottoms(page: Page, selector: string): Promise<number[]> {
  return page.locator(selector).evaluateAll(columns => columns.map(column => {
    let bottom = column.getBoundingClientRect().top;
    const walker = document.createTreeWalker(column, NodeFilter.SHOW_TEXT | NodeFilter.SHOW_ELEMENT);
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      let rects: DOMRect[] = [];
      if (node.nodeType === Node.TEXT_NODE) {
        if (!(node as Text).data.trim()) continue;
        const range = document.createRange();
        range.selectNodeContents(node);
        rects = Array.from(range.getClientRects());
      } else if (/^(IMG|INPUT|BUTTON|TEXTAREA)$/.test((node as Element).tagName)) rects = [(node as Element).getBoundingClientRect()];
      const owner = node.nodeType === Node.TEXT_NODE ? node.parentElement! : node as Element;
      if (!rects.length || owner.closest('[inert]') || !owner.checkVisibility({ visibilityProperty: true })) continue;
      for (const rect of rects) if (rect.width && rect.height) bottom = Math.max(bottom, rect.bottom);
    }
    return bottom + window.scrollY;
  }));
}

// The bottoms of the columns a multi-column list is poured into.
async function listColumnBottoms(page: Page, rows: string): Promise<number[]> {
  return page.locator(rows).evaluateAll(nodes => {
    const columns = new Map<number, number>();
    for (const node of nodes) {
      const box = node.getBoundingClientRect();
      columns.set(Math.round(box.left), Math.max(columns.get(Math.round(box.left)) ?? 0, box.bottom));
    }
    return Array.from(columns.values());
  });
}
const spread = (values: number[]) => Math.max(...values) - Math.min(...values);

test('public profile lists RSS and ActivityPub and links to personal followers', async ({page}) => {
  const profile = '/@follower_reader';
  const navigation = page.locator('nav.profile-connections');
  const home = navigation.locator(`a[href="${profile}"]`);
  const name = page.locator('.public-profile-identity .p-name a');
  const followingCount = navigation.getByTestId('profile-following-count');
  const followerCount = navigation.getByTestId('profile-follower-count');
  const checkNavigation = async (path: string) => {
    await expect(page).toHaveURL(profile + path);
    await expect(navigation.locator('a[aria-current="page"]')).toHaveAttribute('href', profile + path);
    await expect(home).toBeInViewport({ratio: 1});
    await expect(followingCount).toHaveText('2');
    await expect(followerCount).toHaveText('1');
    await page.evaluate(() => document.fonts.ready);
    const links = await navigation.locator('a').evaluateAll(links => links.map(link => {
      const {x, y, width, height} = link.getBoundingClientRect();
      return {x, y, width, height};
    }));
    expect(links).toHaveLength(3);
    expect(spread(links.map(link => link.y))).toBe(0);
    expect(Math.min(...links.map(link => link.height))).toBeGreaterThanOrEqual(44);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(page.viewportSize()!.width);
    return links;
  };
  for (const width of [1366, 360, 320]) {
    await page.setViewportSize({width, height: 900});
    await page.goto(profile, {waitUntil: 'domcontentloaded'});
    const layout = await checkNavigation('');
    if (siteTheme === 'folio') {
      // The font stylesheet can arrive after fonts.ready on the first visit.
      await page.evaluate(() => {
        document.documentElement.style.setProperty('--font-body', 'monospace');
        document.documentElement.style.setProperty('--font-heading', 'monospace');
      });
      await expect(page.locator('body')).toHaveCSS('font-family', 'monospace');
      expect(await checkNavigation('')).toEqual(layout);
    }
    await followingCount.click();
    expect(await checkNavigation('?tab=following')).toEqual(layout);
    const following = page.locator('.profile-connection-list[data-tab="following"]');
    await expect(following.locator('li')).toHaveCount(2);
    const feed = following.locator('li').filter({hasText: 'Garden Notes'});
    await expect(feed).toContainText('RSS');
    await expect(feed.locator('a')).toHaveAttribute('href', externalLink('https://notes.example/'));
    await expect(following.locator('li').filter({hasText: '@lin@social.example'})).toContainText('ActivityPub');
    await expect(name).toHaveAttribute('href', profile);
    await followerCount.click();
    expect(await checkNavigation('?tab=followers')).toEqual(layout);
    await expect(page.locator('.profile-connection-list[data-tab="followers"]').locator('.connection-note')).toContainText('RSS');
    const followers = page.locator('.profile-connection-list[data-tab="followers"]');
    await expect(followers.locator('li')).toHaveCount(1);
    await expect(followers.locator('li')).toContainText('@follower@remote.example');
    await expect(followers.locator('form')).toHaveCount(0);
    await home.click();
    await expect(page).toHaveURL(profile);
    await expect(page.locator('#profile-articles')).toBeVisible();
    await expect(page.locator('#profile-comments')).toBeVisible();
    await expect(name).toHaveCount(0);
  }
  await page.goto(profile + '?tab=following&page=2', {waitUntil: 'domcontentloaded'});
  await home.focus();
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL(profile);
  await followerCount.click();
  await name.click();
  await expect(page).toHaveURL(profile);
  await signIn(page, followerEmail!, readerPassword!);
  await page.locator('[data-stat="followers"]').click();
  await expect(page.getByTestId('account-followers')).toBeVisible();
  await expect(page.getByTestId('personal-navigation').locator('[aria-current="page"]')).toHaveAttribute('href', '/account/followers');
});

test('workspace connections keep follower actions accessible on desktop and mobile', async ({page}) => {
  await signIn(page, followerEmail!, readerPassword!);
  await page.goto('/account/followers');
  const row = page.locator('.workspace-follower').filter({hasText: 'Remote Follower'});
  const trigger = row.locator('summary');
  const menu = row.locator('.connection-options');
  for (const width of [1366, 360]) {
    await page.setViewportSize({width, height: 700});
    await expect(row.locator('[value=follow_back]')).toBeVisible();
    await trigger.click();
    await expect(menu).toBeVisible();
    await expect(menu).toBeInViewport({ratio: 1});
    await page.keyboard.press('Escape');
    await expect(menu).toBeHidden();
    await expect(trigger).toBeFocused();
    await trigger.click();
    await page.locator('#main-content h1').click();
    await expect(menu).toBeHidden();
  }
  await trigger.click();
  for (const action of ['remove_follower', 'block']) {
    const prompt = page.waitForEvent('dialog');
    const click = menu.locator('button[value=' + action + ']').click();
    const dialog = await prompt;
    expect(dialog.type()).toBe('confirm');
    await dialog.dismiss();
    await click;
    await expect(menu).toBeVisible();
  }
  await menu.locator('button[value=mute]').click();
  await expect(page).toHaveURL(/\/account\/followers\?notice=connection_muted$/);
  await expect(row.locator('.connection-muted')).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(360);
  await trigger.click();
  await menu.locator('button[value=unmute]').click();
  await expect(page).toHaveURL(/\/account\/followers\?notice=connection_unmuted$/);
  await expect(row.locator('.connection-muted')).toHaveCount(0);
  await trigger.click();
  await menu.getByTestId('following-source-message').click();
  await expect(page.getByTestId('private-recipient-chip')).toContainText('@follower@remote.example');
});

test('workspace connections keep the selected group and separate RSS from federated actions', async ({page}) => {
  await signIn(page, followerEmail!, readerPassword!);
  await page.goto('/following/sources?group=all');
  const feed = page.getByTestId('following-source').filter({hasText: 'Garden Notes'});
  const actor = page.getByTestId('following-source').filter({hasText: 'Lin Remote'});
  await expect(feed.getByTestId('following-unfollow')).toBeVisible();
  await expect(feed.locator('.connection-actions')).toHaveCount(0);
  await expect(actor.getByTestId('following-unfollow')).toBeVisible();
  await page.setViewportSize({width: 360, height: 640});
  for (const action of ['mute', 'unmute']) {
    await actor.locator('summary').click();
    await expect(actor.locator('.connection-options')).toBeInViewport({ratio: 1});
    await expect(actor.locator('button[value=block]')).toBeVisible();
    await expect(actor.locator('button[value=remove_follower]')).toHaveCount(0);
    await actor.locator('button[value=' + action + ']').click();
    await expect(page).toHaveURL('/following/sources?group=all&notice=connection_' + action + 'd');
    await expect(actor.locator('.connection-muted')).toHaveCount(action === 'mute' ? 1 : 0);
  }
});

test('readers can save and remove public articles, notes and comments from their workspace', async ({page}) => {
  await signIn(page, readerEmail!, readerPassword!);
  for (const slug of [articleSlug, 'visual-note-discussion']) {
    await page.goto('/' + slug);
    await page.locator('#article-like button[value=save]').click();
    await expect(page.locator('#article-like button[value=unsave]')).toHaveAttribute('aria-pressed', 'true');
  }
  const comment = page.getByTestId('comment-entry').filter({hasText: 'Editor note reply'});
  const id = await comment.getAttribute('id');
  expect(id).toMatch(/^comment-.+/);
  await comment.locator('button[value=save_comment]').click();
  await expect(comment.locator('button[value=unsave_comment]')).toHaveAttribute('aria-pressed', 'true');
  await page.goto('/account');
  const navigation = page.getByTestId('personal-navigation');
  await expect(navigation.locator('a[href="/following"]')).toHaveCount(0);
  await navigation.locator('a[href="/following/saved"]').click();
  await expect(page).toHaveURL('/following/saved');
  const saved = page.locator('#saved');
  const article = saved.locator('form').filter({has: page.locator('a[href="/' + articleSlug + '"]')});
  const note = saved.locator('form').filter({has: page.locator('a[href="/visual-note-discussion"]')});
  const reply = saved.getByTestId('saved-comment').filter({hasText: 'Editor note reply'});
  await expect(article).toBeVisible();
  await expect(note).toBeVisible();
  await expect(reply.locator('a')).toHaveAttribute('href', '/visual-note-discussion#' + id);
  await reply.locator('button[value=unsave_comment]').click();
  await expect(reply).toHaveCount(0);
  await note.locator('button[value=unsave]').click();
  await expect(note).toHaveCount(0);
  await article.locator('button[value=unsave]').click();
  await expect(article).toHaveCount(0);
  await expect(saved.locator('.library-empty')).toBeVisible();
});

test.describe('Telegram administration', () => {
  test.use({locale: 'zh-CN'});

  test('Telegram setup checks the saved webhook and disables repeat setup', async ({page}) => {
    await signIn(page, adminEmail!, adminPassword!);
    const methods: string[] = [];
    page.on('request', request => {
      if (new URL(request.url()).pathname === '/admin/settings/telegram') methods.push(request.method());
    });
    await page.goto('/admin/settings?telegram=connected#telegram');
    const setup = page.locator('button[form=telegramSetup]');
    const link = page.locator('#telegramPreferences');
    await expect(setup).toBeEnabled();
    await expect(setup).toHaveText('启用个人绑定');
    await expect(link).toBeHidden();
    await setup.click();
    await expect(setup).toBeDisabled();
    await expect(link).toBeVisible();
    await expect(link).toHaveAttribute('href', '/account/notifications');
    await expect(page.locator('#telegramStatus')).toContainText('本站已连接 Telegram');
    const label = '已启用个人绑定';
    await expect(setup).toHaveText(label);
    await page.goto('/admin/settings?telegram=failed#telegram');
    await expect(link).toBeVisible();
    await expect(setup).toHaveText(label);
    await expect(setup).toBeDisabled();
    for (const field of ['inputSiteDomain', 'inputTGBotToken', 'inputEgressProxy']) {
      const input = page.locator('#' + field);
      const original = await input.inputValue();
      await input.fill('new.example');
      await expect(setup).toBeDisabled();
      await expect(setup).toHaveText('请先保存设置');
      await expect(link).toBeHidden();
      await input.fill(original);
      await expect(link).toBeVisible();
    }
    expect(methods).toEqual(['GET', 'POST', 'GET']);
  });

  test('Telegram setup rechecks connectivity without overwriting a webhook', async ({page}) => {
    await signIn(page, adminEmail!, adminPassword!);
    const methods: string[] = [];
    await page.route('**/admin/settings/telegram', route => {
      methods.push(route.request().method());
      return route.fulfill({json: {status: methods.length === 1 ? 'network' : 'occupied'}});
    });
    await page.goto('/admin/settings#telegram');
    const setup = page.locator('button[form=telegramSetup]');
    await expect(setup).toHaveText('重新检查');
    await expect(page.locator('#telegramStatus')).toContainText('出站代理');
    await setup.click();
    await expect(page.locator('#telegramStatus')).toContainText('其他站点');
    await expect(setup).toBeDisabled();
    await expect(page.locator('#telegramPreferences')).toBeHidden();
    expect(methods).toEqual(['GET', 'GET']);
  });
});

test('notification history shows members their own records and lets admins retry a failure once', async ({page}) => {
  const history = page.locator('.notification-history');
  const rows = history.locator('tbody tr');
  const destination = rows.locator('.notification-destination bdi');
  const failedAddress = 'previous.delivery.address.with.a.long.mailbox.name@example.test';
  await signIn(page, readerEmail!, readerPassword!);
  await page.goto('/account/notifications');
  await page.locator('.notice-settings a[href="/account/notifications/deliveries"]').click();
  await expect(rows).toHaveCount(1);
  await expect(rows.locator('[data-status=failed]')).toBeVisible();
  await expect(destination).toHaveText(failedAddress);
  await expect(rows).not.toContainText(readerEmail!);
  await expect(rows).not.toContainText('smtp.recipient.550');
  await expect(rows.locator('form')).toHaveCount(0);
  await page.context().clearCookies();
  await signIn(page, adminEmail!, adminPassword!);
  await page.goto('/admin/settings');
  await page.locator('#telegram a[href="/admin/notifications"]').click();
  await expect(history.locator('code')).toHaveText('smtp.recipient.550');
  await page.setViewportSize({width: 390, height: 844});
  await history.locator('select[name=channel]').selectOption('email');
  await history.locator('select[name=kind]').selectOption('reply');
  await history.locator('select[name=status]').selectOption('failed');
  await history.locator('.notification-filters button').click();
  await expect(rows).toHaveCount(1);
  await expect(destination).toHaveText(failedAddress);
  expect(await history.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
  expect(await rows.locator('.notification-recipient').evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
  const retry = page.waitForResponse(r => r.request().method() === 'POST' && r.url().endsWith('/retry'));
  await rows.locator('button').click();
  const result = await retry;
  expect(await result.request().headerValue('origin')).toBe(new URL(page.url()).origin);
  expect(result.status()).toBe(303);
  await expect(history.getByRole('status')).toBeVisible();
  await expect(rows).toHaveCount(0);
  await expect(history.locator('select[name=status]')).toHaveValue('failed');
  await history.locator('select[name=status]').selectOption('pending');
  await history.locator('.notification-filters button').click();
  await expect(rows.locator('[data-status=pending]')).toBeVisible();
  await expect(rows.locator('code')).toHaveText('smtp.recipient.550');
  await expect(destination).toHaveText(failedAddress);
  await expect(rows.locator('form')).toHaveCount(0);
});

test('Telegram binding submits same-origin forms and protects the external link', async ({page}) => {
  await signIn(page, readerEmail!, readerPassword!);
  await page.goto('/account/notifications');
  const origin = new URL(page.url()).origin;
  const submit = async (action: string, status: number) => {
    const response = page.waitForResponse(r => r.request().method() === 'POST' && r.url() === origin + '/account/notifications');
    await page.locator('button[name=action][value=' + action + ']').click();
    const result = await response;
    expect(await result.request().headerValue('origin')).toBe(origin);
    expect(result.status()).toBe(status);
  };
  await submit('link', 200);
  const bot = page.locator('a[href^="https://t.me/browser_test_bot?start="]');
  await expect(bot).toBeVisible();
  await expect(bot).toHaveAttribute('rel', /noreferrer/);
  await submit('unlink', 303);
  await expect(bot).toHaveCount(0);
  await expect(page.locator('button[value=link]')).toBeVisible();
  await submit('save', 303);
  await expect(page.locator('.notice-settings [role=status]')).toBeVisible();
});

test('a public handle can be copied even when clipboard access fails', async ({page}) => {
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  for (const mode of ['missing', 'denied', 'allowed'] as const) {
    await page.goto('/@follower_reader');
    // Isolate the clipboard action from unrelated CDN startup errors.
    errors.length = 0;
    await page.evaluate(mode => {
      Object.defineProperty(navigator, 'clipboard', {configurable: true, value: mode === 'missing' ? undefined : {
        writeText: async (text: string) => {
          if (mode === 'denied') throw new Error('denied');
          document.body.dataset.copied = text;
        }
      }});
    }, mode);
    const button = page.locator('[data-copy-text]');
    const handle = await page.getByTestId('public-profile-handle').innerText();
    expect(handle).toMatch(/^@.+@.+$/);
    await button.click();
    if (mode === 'allowed') {
      await expect(page.locator('body')).toHaveAttribute('data-copied', handle);
      await expect(button).toHaveText((await button.getAttribute('data-copied-label'))!);
    } else {
      await expect.poll(() => page.evaluate(() => window.getSelection()?.toString())).toBe(handle);
      const message = await button.getAttribute('data-copy-failed-label');
      expect(message).toBeTruthy();
      await expect(button).toHaveText(message!);
    }
    expect(errors).toEqual([]);
  }
});

// The home page, reader circle and member pages are composed so that no column
// can trail off beside a longer one. They once paired lists that grow with
// unrelated things (notes with comments, a feed with member lists, articles
// with comments), and whichever was shorter left a strip of empty page.
// Runs on the multi-page fixture: only a populated site shows the difference.
test('pagination contract: community pages are composed of level sections', async ({ page }) => {
  test.skip(!process.env.E2E_PAGING_THREAD, 'Needs the multi-page fixture: a sparse site cannot show a column running out.');
  const settle = async () => {
    await page.evaluate(() => document.fonts.ready);
    await page.evaluate(() => Promise.all(document.getAnimations().map(animation => animation.finished.catch(() => undefined))));
  };
  // Children of a grid or multi-column list, as rows of boxes read left to right.
  const columnsOf = async (rows: string) => new Set(await page.locator(rows).evaluateAll(nodes => nodes.map(node => Math.round(node.getBoundingClientRect().left)))).size;
  const expectStacked = async (...selectors: string[]) => {
    let previous = -Infinity;
    for (const selector of selectors) {
      const box = (await page.locator(selector).first().boundingBox())!;
      expect(box, selector).not.toBeNull();
      expect(box.y, `${selector} follows the section above it`).toBeGreaterThanOrEqual(previous - 1);
      previous = box.y + box.height;
    }
  };

  for (const width of [1440, 1024]) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/', { waitUntil: 'load' });
    await settle();
    if (siteTheme === 'cactus') {
      // The side column's comment list is elastic: it ends the column on the main column's last line.
      const comments = page.locator('.home-secondary .home-comments-list.fill-rows');
      const readRows = () => comments.evaluate(node => {
        const box = node.getBoundingClientRect();
        return Array.from(node.children, row => {
          const rect = row.getBoundingClientRect();
          const shown = rect.left < box.right - 1;
          return { shown, cut: shown && rect.bottom > box.bottom + 1, inert: (row as HTMLElement).inert };
        });
      });
      // The theme script marks hidden rows inert after layout, so allow it a moment.
      const expectWholeRows = () => expect(async () => {
        const rows = await readRows();
        expect(rows.filter(row => row.shown).length, 'at least one comment is always shown').toBeGreaterThan(0);
        for (const row of rows) {
          expect(row.cut, 'a shown comment is never cut off').toBe(false);
          expect(row.inert, 'comments out of view are inert, shown ones are not').toBe(!row.shown);
        }
      }).toPass({ timeout: 5000 });
      await expectWholeRows();
      expect(spread(await contentBottoms(page, '.home-primary, .home-secondary')), `home columns at ${width}px`).toBeLessThanOrEqual(48);
      const members = (await page.getByTestId('reader-circle-home').boundingBox())!;
      const list = (await comments.boundingBox())!;
      expect(members.y - (list.y + list.height), 'no hole between the comments and the block below them').toBeLessThanOrEqual(24);
      // With a short side column the list takes more rows and still closes level.
      await page.locator('.home-most-read-section').evaluate(node => node.remove());
      await expectWholeRows();
      expect(spread(await contentBottoms(page, '.home-primary, .home-secondary')), `home columns with a short side column at ${width}px`).toBeLessThanOrEqual(12);
      // A row can change height while the list keeps its size, as when a web font
      // arrives. Rows that no longer fit must be re-marked: watching only the
      // list once left a visible row inert and a hidden one reachable.
      await comments.evaluate(node => { (node.firstElementChild as HTMLElement).style.minHeight = '12rem'; });
      await expectWholeRows();
      await expect(page.locator('.home-articles-section [data-testid="article-list-link"]')).toHaveCount(6);
    } else if (siteTheme === 'indie') {
      // One column of sections down the page, each starting at the same edge.
      const sections = await page.locator('.home > .home-section').evaluateAll(nodes => nodes.map(node => { const box = node.getBoundingClientRect(); return { left: box.left, top: box.top, bottom: box.bottom }; }));
      expect(sections.length).toBeGreaterThanOrEqual(4);
      sections.forEach((section, index) => {
        expect(Math.abs(section.left - sections[0]!.left), 'sections share one edge').toBeLessThan(1);
        if (index) expect(section.top).toBeGreaterThanOrEqual(sections[index - 1]!.bottom - 1);
      });
      expect(await columnsOf('.home-comments [data-testid="home-recent-comment"]'), 'comments read down one column').toBe(1);
      await expect(page.locator('.home-articles-section [data-testid="article-list-link"]')).toHaveCount(5);
    } else {
      // Departments run the width of the page, one below another.
      const band = (await page.getByTestId('folio-community').boundingBox())!;
      const departments = await page.locator('.journal-community > .journal-department').evaluateAll(nodes => nodes.map(node => { const box = node.getBoundingClientRect(); return { top: box.top, bottom: box.bottom, width: box.width }; }));
      expect(departments.length).toBeGreaterThanOrEqual(2);
      departments.forEach((department, index) => {
        expect(Math.abs(department.width - band.width), 'a department spans the page').toBeLessThan(2);
        if (index) expect(department.top).toBeGreaterThanOrEqual(departments[index - 1]!.bottom - 1);
      });
      expect(await columnsOf('.journal-community [data-testid="home-recent-comment"]'), 'letters set three across').toBe(width >= 1001 ? 3 : 2);
      const label = (await page.locator('.journal-department-label').first().boundingBox())!;
      const content = (await page.locator('.journal-community .home-comments-list').boundingBox())!;
      expect(label.x + label.width, 'a department is named in the left margin').toBeLessThanOrEqual(content.x);
      // The lead story and the two picks beside it close together.
      expect(spread(await contentBottoms(page, '.journal-front > *')), `front page columns at ${width}px`).toBeLessThanOrEqual(96);
      await expect(page.getByTestId('folio-recommendation')).toHaveCount(2);
    }

    await page.goto('/readers/', { waitUntil: 'load' });
    await settle();
    await expectStacked('.reader-circle-intro', '.circle-feed', '.reader-circle-members section:nth-of-type(1)', '.reader-circle-members section:nth-of-type(2)');
    const feed = (await page.locator('.circle-feed').boundingBox())!;
    const members = (await page.locator('.reader-circle-members').boundingBox())!;
    expect(Math.abs(members.width - feed.width), 'the feed and the member lists both span the page').toBeLessThan(2);
    await expect(page.getByTestId('reader-circle-activity')).toHaveCount(12);
    await expect(page.getByTestId('reader-count')).toBeVisible();
    await expect(page.getByTestId('reader-circle-activity').locator('img.reader-avatar')).toHaveCount(12);
    expect(await columnsOf('[data-testid="reader-circle-activity"]'), 'feed columns').toBe(siteTheme === 'folio' ? 2 : 1);
    for (const roster of ['reader-circle-active', 'reader-circle-latest']) {
      // The themes introduce people in their own way: Folio in cards set three
      // across, Cactus in a plain list with one member to a line.
      expect(await columnsOf(`[data-testid="${roster}"]`), `${roster} columns at ${width}px`).toBe(siteTheme === 'folio' ? 3 : 1);
    }
    if (siteTheme === 'cactus') {
      // Name, role and date joined line up down the page like a table.
      for (const roster of ['reader-circle-active', 'reader-circle-latest']) {
        // Registered readers carry no role label, so a roster of readers only
        // has no role column at all.
        expect(await columnsOf(`[data-testid="${roster}"] > .comment-role`), `${roster} role column`).toBeLessThanOrEqual(1);
        expect(await columnsOf(`[data-testid="${roster}"] > .reader-card-since`), `${roster} date column`).toBe(1);
      }
      const rowHeights = await page.locator('.reader-card').evaluateAll(rows => rows.map(row => row.getBoundingClientRect().height));
      expect(Math.max(...rowHeights), 'a member takes one line').toBeLessThan(48);
    }
    const listed = await page.getByTestId('reader-circle-member').evaluateAll(links => links.map(link => link.getAttribute('href')));
    expect(new Set(listed).size, 'a member is listed once, as active or as new').toBe(listed.length);

    // The administrator has a long list of articles, the reader only comments.
    for (const [member, rows] of [[process.env.E2E_ADMIN_ID, 'public-profile-article'], [process.env.E2E_READER_ID, 'public-profile-comment']] as const) {
      await page.goto('/users/' + member, { waitUntil: 'load' });
      await settle();
      await expectStacked('.public-profile-header', '#profile-articles', '#profile-comments');
      const entries = `.public-profile-list li:has([data-testid="${rows}"])`;
      await expect(page.locator(entries)).toHaveCount(12);
      if (siteTheme === 'folio') {
        // A two-column grid like the front page's recent posts; neither column runs on alone for more than an entry.
        expect(await columnsOf(entries), `${rows} columns at ${width}px`).toBe(2);
        expect(spread(await listColumnBottoms(page, entries)), `${rows} columns at ${width}px`).toBeLessThanOrEqual(120);
      } else {
        // One log, a line per entry, with the dates in a gutter like the archive.
        expect(await columnsOf(entries), `${rows} columns at ${width}px`).toBe(1);
        expect(await columnsOf(`${entries} > .post-date`), 'date gutter').toBe(1);
        const heights = await page.locator(entries).evaluateAll(items => items.map(item => item.getBoundingClientRect().height));
        // Indie sets a date line, up to three lines of the comment and the article it answers.
        // The limits were measured at a 16px root. Indie sets an 18px root on wide
        // screens, which made a three-line reply 173px against a fixed 170px limit,
        // so the limit scales with the root size.
        const rootSize = await page.evaluate(() => parseFloat(getComputedStyle(document.documentElement).fontSize));
        expect(Math.max(...heights), `${rows} entries stay compact`).toBeLessThan((siteTheme === 'indie' ? 170 : 70) * rootSize / 16);
      }
    }
    // What the member wrote leads; the article it answers is the caption.
    const reply = await page.getByTestId('public-profile-comment').first().boundingBox();
    const source = await page.getByTestId('public-profile-comment-article').first().boundingBox();
    expect(reply!.y, 'the comment comes before its article').toBeLessThan(source!.y);
  }

  // One column: nothing to level.
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/', { waitUntil: 'load' });
  await settle();
  await expect(page.getByTestId('home-recent-comment').filter({ visible: true })).toHaveCount(siteTheme === 'cactus' ? 5 : 6);
  expect(await columnsOf('[data-testid="home-recent-comment"]:visible')).toBe(1);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(391);
  await page.goto('/readers/', { waitUntil: 'load' });
  expect(await columnsOf('[data-testid="reader-circle-activity"]')).toBe(1);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(391);
});

test('pagination contract public archives, search, tags, profiles and replies', async ({page}) => {
  test.skip(!process.env.E2E_PAGING_THREAD, 'Requires multi-page fixtures.');
  test.setTimeout(90000);
  for (const route of ['/posts/','/books/','/tags/Paging%20%26%20test/']) {
    await page.goto(route);
    const first = await page.getByTestId('article-list-link').allTextContents();
    expect(first.length).toBe(20);
    await page.getByTestId('pagination-next').click();
    await expect(page.getByTestId('article-list-link')).toHaveCount(route === '/books/' ? 2 : 20);
    const second = await page.getByTestId('article-list-link').allTextContents();
    expect(second.length).toBeGreaterThan(0);
    expect(second.some(value => first.includes(value))).toBe(false);
    if (route.includes('tags')) expect(decodeURIComponent(new URL(page.url()).pathname)).toBe('/tags/Paging & test/2/');
    await page.getByTestId('pagination-previous').click();
    await expect(page.getByTestId('article-list-link')).toHaveCount(20);
    expect(await page.getByTestId('article-list-link').allTextContents()).toEqual(first);
  }
  await page.goto('/tags/');
  const firstTags = await page.getByTestId('tag-entry').allTextContents();
  expect(firstTags.length).toBe(50);
  await page.getByTestId('pagination-next').click();
  await expect(page.getByTestId('tag-entry').first()).toBeVisible();
  expect((await page.getByTestId('tag-entry').allTextContents()).some(value => firstTags.includes(value))).toBe(false);
  await expect(page.getByTestId('pagination-next')).toHaveCount(0);
  await expect(page.locator('main')).not.toContainText('private-only-tag');
  await page.goto('/search/?w=pagingneedle');
  const seen = new Set<string>();
  for (let n=1;n<=12;n++) {
    await expect(page.locator('.search-result-title')).toHaveCount(n===12 ? 2 : 10);
    const titles = await page.locator('.search-result-title').allTextContents();
    expect(titles.length).toBe(n===12 ? 2 : 10);
    for (const title of titles) { expect(seen.has(title)).toBe(false); expect(title).not.toContain('private-only'); seen.add(title); }
    if (n<12) { await page.getByTestId('pagination-next').click(); expect(new URL(page.url()).searchParams.get('w')).toBe('pagingneedle'); }
  }
  expect(seen.size).toBe(112);
  await expect(page.getByTestId('pagination-next')).toHaveCount(0);
  // One pagination row for every list: words for the neighbours and the
  // current page in between. The archive drew boxed arrows, search wrote
  // "Page 1" and the reader circle had a lone link.
  await page.goto('/posts/');
  await expect(page.getByTestId('pagination-next')).toHaveText(/\S/);
  await expect(page.getByTestId('pagination-next').locator('i, svg')).toHaveCount(0);
  await expect(page.locator('#main-content [aria-current="page"]')).toBeVisible();
  await page.goto('/readers/');
  const readers = await page.getByTestId('reader-circle-latest').allTextContents();
  await expect(page.getByTestId('reader-circle').locator('[aria-current="page"]')).toHaveText(/1/);
  await expect(page.getByTestId('pagination-next').locator('..'), 'the reader circle turns pages on the centre line like the archive').toHaveCSS('justify-content', 'center');
  await page.getByTestId('pagination-next').click();
  await expect(page.getByTestId('reader-circle').locator('[aria-current="page"]')).toHaveText(/2/);
  await expect(page.getByTestId('reader-circle-latest')).toHaveCount(12);
  expect((await page.getByTestId('reader-circle-latest').allTextContents()).some(value => readers.includes(value))).toBe(false);
  await page.goto('/users/'+process.env.E2E_ADMIN_ID);
  const articles = await page.getByTestId('public-profile-article').allTextContents();
  await page.locator('#profile-articles').getByTestId('pagination-next').click();
  await expect(page.getByTestId('public-profile-article')).toHaveCount(12);
  expect((await page.getByTestId('public-profile-article').allTextContents()).some(value => articles.includes(value))).toBe(false);
  await page.goto('/users/'+process.env.E2E_READER_ID+'?articles_page=2');
  const comments = await page.getByTestId('public-profile-comment').allTextContents();
  await page.locator('#profile-comments').getByTestId('pagination-next').click();
  await expect(page.getByTestId('public-profile-comment')).toHaveCount(12);
  expect(new URL(page.url()).searchParams.get('articles_page')).toBe('2');
  expect((await page.getByTestId('public-profile-comment').allTextContents()).some(value => comments.includes(value))).toBe(false);
  await page.goto('/paging-000');
  const entries = page.getByTestId('comment-entry');
  const ids = () => entries.evaluateAll(nodes => nodes.map(node => node.id));
  // Themes share the same schema. Comments posted by earlier runs belong at the end.
  const total = Number(await page.getByTestId('article-comment-count').textContent());
  const pages: string[][] = [];
  for (const count of [20,20,total-40]) {
    if (pages.length) await page.getByTestId('pagination-next').click();
    await expect(entries).toHaveCount(count);
    await expect(page.getByTestId('article-comment-count')).toHaveText(String(total));
    pages.push(await ids());
  }
  await capturePagination(page,'replies');
  await expect(page.getByTestId('pagination-next')).toHaveCount(0);
  expect(total).toBe(46 + await entries.filter({hasText:'New comment remains reachable after pagination'}).count());
  expect(new Set(pages.flat()).size).toBe(total);
  const simultaneous = pages.flat().slice(0, 46);
  expect(simultaneous).toEqual([...simultaneous].sort());
  const target = 'comment-'+process.env.E2E_PAGING_THREAD;
  const located = pages.findIndex(rows => rows.includes(target));
  expect(located).toBeGreaterThanOrEqual(0);
  const last = pages[2]![0]!;
  await page.goto('/paging-000#'+last);
  await expect(page.locator('#'+last)).toHaveClass(/comment-focused/);
  await expect(page.getByTestId('comment-location')).toBeInViewport();
  await expect(page).toHaveURL(new RegExp('/paging-000#'+last+'$'));
  expect(await ids()).toEqual(pages[2]);
  await page.locator('#'+last).getByTestId('comment-reply').click();
  await expect(page.getByTestId('comment-sign-in')).toBeFocused();
  await page.goto('/paging-000?thread='+process.env.E2E_PAGING_THREAD+'#'+target);
  await expect(page.locator('#'+target)).toBeVisible();
  expect(await ids()).toEqual(pages[located]);
  const jump = page.getByTestId('pagination-jump-input');
  await expect(jump).toHaveValue(String(located+1));
  await jump.fill(located===0 ? '3' : '1');
  await jump.press('Enter');
  await expect(page).toHaveURL(/\?comment_page=[13]#comments$/);
  expect(await ids()).toEqual(pages[located===0 ? 2 : 0]);
  await signIn(page, readerEmail!, readerPassword!);
  await page.goto('/paging-000?thread='+process.env.E2E_PAGING_THREAD);
  expect(await ids()).toEqual(pages[located]);
  await page.getByTestId('comment-content').fill('New comment remains reachable after pagination '+siteTheme);
  let payload!: {id:string};
  // Read the real response before forwarding it: the browser immediately
  // navigates away and may discard its old response-body handle.
  await page.route('**/api/comment',async route=>{
    const response=await route.fetch();
    expect(response.status()).toBe(200);
    payload=await response.json();
    await route.fulfill({response});
  },{times:1});
  await page.getByTestId('comment-submit').click();
  await expect(page).toHaveURL(/\?thread=[^#]+#comment-/);
  expect(Object.keys(payload)).toEqual(['id']);
  await expect(page).toHaveURL(new RegExp('thread='+payload.id+'#comment-'+payload.id+'$'));
  await expect(page.locator('#comment-'+payload.id)).toContainText('New comment remains reachable');
  expect(await ids()).toEqual([...pages[2]!, 'comment-'+payload.id]);
  await expect(page.getByTestId('article-comment-count')).toHaveText(String(total+1));
});

test('pagination contract account applications, passkeys and administrative lists', async ({page}) => {
  test.skip(!process.env.E2E_PAGING_THREAD, 'Requires multi-page fixtures.');
  test.setTimeout(90000);
  await signIn(page, readerEmail, readerPassword);
  await page.goto('/account/oidc/clients');
  await expect(page.getByTestId('account-client-row')).toHaveCount(20);
  const clients = await page.getByTestId('account-client-row').allTextContents();
  await page.getByTestId('pagination-next').click();
  await expect(page.getByTestId('account-client-row').first()).toBeVisible();
  await capturePagination(page,'clients');
  expect((await page.getByTestId('account-client-row').allTextContents()).some(value => clients.includes(value))).toBe(false);
  await expect(page.getByTestId('pagination-next')).toHaveCount(0);
  expect((await page.request.get('/admin/users?page=2')).status()).toBe(403);
  await page.goto('/account');
  await page.getByTestId('account-logout').click();
  await signIn(page);
  await page.goto('/account/security');
  await expect(page.getByTestId('account-passkey-row')).toHaveCount(10);
  await page.locator('#passkeys').getByTestId('pagination-next').click();
  await expect(page.getByTestId('account-passkey-row')).toHaveCount(2);
  await expect(page.locator('#passkeys').getByTestId('pagination-next')).toHaveCount(0);
  await page.goto('/admin/media');
  await expect(page.locator('a[href^="/upload/"]')).toHaveCount(15);
  await page.getByTestId('pagination-next').click();
  await expect(page.locator('a[href^="/upload/"]')).toHaveCount(15);
  await page.getByTestId('pagination-next').click();
  await expect(page.locator('a[href^="/upload/"]')).toHaveCount(1);
  await expect(page.getByTestId('pagination-next')).toHaveCount(0);
  for (const route of ['/admin/tags','/admin/oidc/clients/paging-client-00']) {
    await page.goto(route);
    await page.getByTestId('pagination-next').click();
    await expect(page.getByTestId('pagination-previous')).toBeVisible();
    await expect(page.getByTestId('pagination-next')).toHaveCount(0);
  }
  for (const route of ['/admin/users?q=Paging&role=user','/admin/oidc/clients?owner_id='+process.env.E2E_READER_ID,'/admin/audit?action=oidc.login&client_id=paging-client-00']) {
    await page.goto(route);
    const before = new URL(page.url());
    await page.getByTestId('identity-next').click();
    const after = new URL(page.url());
    for (const [key,value] of before.searchParams) expect(after.searchParams.get(key)).toBe(value);
    expect(after.searchParams.get('page')).toBe('2');
    await expect(page.getByTestId('identity-next')).toHaveCount(0);
  }
  for (const route of ['/admin/articles','/admin/comments?status=visible']) {
    await page.goto(route);
    const first=await page.locator('tbody tr').allTextContents();
    await page.locator('.admin-pagination a').last().click();
    expect((await page.locator('tbody tr').allTextContents()).some(value=>first.includes(value))).toBe(false);
    if(route.includes('comments')) expect(new URL(page.url()).searchParams.get('status')).toBe('visible');
  }
  for (const route of ['/posts/1001/','/books/-1/','/tags/Paging%20%26%20test/1001/','/admin/media?page=1001','/admin/tags?page=0','/account/security?passkeys_page=-1','/account/oidc/clients?page=1001','/search/?w=pagingneedle&page=1001','/paging-000?comment_page=1001']) {
    expect((await page.request.get(route)).status(),route).toBe(400);
  }
  for (const width of [1440,768,390]) {
    await page.setViewportSize({width,height:900});
    await page.goto('/account/oidc/clients?page=2');
    expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width+1);
  }
  await page.goto('/account');
  await page.getByTestId('account-logout').click();
  await signIn(page,editorEmail);
  expect((await page.request.get('/admin/articles?page=2')).status()).toBe(403);
  const editorArticles=await page.request.get('/account/articles?page=2');
  expect(editorArticles.status()).toBe(200);
  expect(await editorArticles.text()).not.toContain('pagingneedle');
  expect((await page.request.get('/admin/users?page=2')).status()).toBe(403);
  await page.goto('/account/oidc/clients?page=2');
  await expect(page.getByTestId('account-client-row')).toHaveCount(0);
});

test('rendered version comparisons and reader biographies fit both themes', async ({page}) => {
  test.setTimeout(60000);
  await page.emulateMedia({reducedMotion:'reduce'});
  for (const width of [1440,390]) {
    await page.setViewportSize({width,height:1000});
    await page.goto('/visual-revisions');
    await expect(page.getByTestId('article-author-link')).toHaveText('Browser Admin');
    await expect(page.getByTestId('article-updated-by')).toContainText('Browser Editor');
    await page.getByTestId('article-compare-latest').click();
    await expect(page).toHaveURL(/\/visual-revisions\/compare\/v50\.\.\.v51$/);
    await page.getByTestId('compare-from').fill('1');
    await page.getByTestId('compare-to').fill('51');
    await page.getByTestId('compare-submit').click();
    await expect(page).toHaveURL(/\/visual-revisions\/compare\/v1\.\.\.v51$/);
    await expect(page.getByTestId('compare-before-title')).toHaveText('写作最初的想法 · 第1稿');
    await expect(page.getByTestId('compare-after-title')).toHaveText('在修订中，留下思考的轨迹');
    await expect(page.locator('link[rel="canonical"]')).toHaveAttribute('href', /\/visual-revisions$/);
    await expect(page.locator('meta[name="robots"]')).toHaveAttribute('content','noindex');
    expect(await page.getByTestId('compare-row').count()).toBeGreaterThan(0);
    expect(await page.locator('.compare-prose h2').count()).toBeGreaterThan(0);
    await expect(page.locator('.compare-prose script, .compare-prose iframe, .compare-prose [onclick]')).toHaveCount(0);
    expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    if (process.env.SOLITUDES_COMPARE_SCREENSHOTS) await page.screenshot({path:path.join(process.env.SOLITUDES_COMPARE_SCREENSHOTS,`${siteTheme}-compare-${width}.png`),fullPage:true,animations:'disabled'});
    await page.goto('/readers/');
    const bio=page.getByTestId('reader-circle-bio').first();
    await expect(bio).toBeVisible();
    const fonts=await bio.evaluate(el=>({bio:parseFloat(getComputedStyle(el).fontSize),name:parseFloat(getComputedStyle(el.closest('.reader-card')!.querySelector('.reader-card-name')!).fontSize),bioColor:getComputedStyle(el).color,nameColor:getComputedStyle(el.closest('.reader-card')!.querySelector('.reader-card-name')!).color}));
    expect(fonts.bio).toBeLessThan(fonts.name);
    expect(fonts.bioColor).not.toBe(fonts.nameColor);
    expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    if (process.env.SOLITUDES_COMPARE_SCREENSHOTS) await page.screenshot({path:path.join(process.env.SOLITUDES_COMPARE_SCREENSHOTS,`${siteTheme}-readers-${width}.png`),fullPage:true,animations:'disabled'});
  }
});

for (const locale of ['zh-CN','en']) test.describe(`revision language ${locale}`, () => {
  test.use({locale});
  test('revision controls are separate from prose and accessible across layouts', async ({page}) => {
    test.skip(!process.env.E2E_ADMIN_EMAIL, 'Requires isolated fixtures.');
    test.setTimeout(60000);
    const capture = async (name: string) => {
      if (process.env.SOLITUDES_REVISION_SCREENSHOTS) await page.screenshot({path:path.join(process.env.SOLITUDES_REVISION_SCREENSHOTS, `${siteTheme}-${name}.png`),animations:'disabled'});
    };
    const checkRevisionUnderline = async (link: Locator, name: string) => {
      if (siteTheme !== 'folio') return;
      await page.mouse.move(0, 0);
      await expect(link).toHaveCSS('background-image', 'none');
      await expect(link).toHaveCSS('text-decoration-line', 'none');
      await link.hover();
      await expect(link).toHaveCSS('text-decoration-line', 'underline');
      await expect(link).toHaveCSS('background-image', 'none');
      if (locale === 'zh-CN') await capture(name);
      await page.mouse.move(0, 0);
    };
    for (const [width, scheme] of [[1440,'light'],[390,'light'],[320,'dark']] as const) {
      await page.setViewportSize({width,height:900});
      await page.emulateMedia({colorScheme:scheme});
      await page.goto('/visual-revisions', {waitUntil:'domcontentloaded'});
      const history = page.getByTestId('article-history');
      const prefix = `${locale}-${width}-${scheme}`;
      const label = locale === 'zh-CN' ? '历史版本' : 'Revision history';
      await expect(page.locator('[data-reading-content] [data-testid="article-history"]')).toHaveCount(0);
      const header = page.locator('.article-header');
      await expect(header.locator('details')).toHaveCount(0);
      await expect(header.getByText(label, {exact:true})).toHaveCount(1);
      await expect(history.getByRole('navigation', {name:label})).toBeVisible();
      await expect(header.locator('.dt-updated')).toBeVisible();
      await expect(header.locator('.article-version')).toContainText('v51');
      await expect(header.getByTestId('article-compare-latest')).toBeVisible();
      await expect(header.getByTestId('article-updated-by')).toBeVisible();
      await expect(history.locator('nav a')).toHaveCount(50);
      await expect(history.locator('nav a').first()).toBeVisible();
      await expect(history.locator('nav a').first()).toHaveText('v50');
      const list = history.locator('nav');
      const listSize = await list.evaluate(el => ({height:el.clientHeight, fullHeight:el.scrollHeight, width:el.clientWidth, fullWidth:el.scrollWidth}));
      expect(listSize.height).toBeLessThanOrEqual(152);
      expect(listSize.fullWidth).toBeLessThanOrEqual(listSize.width);
      if (width <= 390) expect(listSize.fullHeight).toBeGreaterThan(listSize.height);
      expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width+1);
      if (locale === 'zh-CN') await capture(prefix+'-expanded');
      await checkRevisionUnderline(history.locator('nav a').first(), prefix+'-history-hover');
      // Tab to an off-screen revision: native focus must scroll the list,
      // without increasing the space reserved above the article body.
      // Measured in the document: focus may scroll the page to the revision,
      // which moves the body on screen without moving it in the page.
      const documentTop = () => page.locator('[data-reading-content]').evaluate(el => el.getBoundingClientRect().top + window.scrollY);
      const bodyTop = await documentTop();
      await history.locator('a[href="/visual-revisions/v2"]').focus();
      await page.keyboard.press('Tab');
      await expect(history.locator('a[href="/visual-revisions/v1"]')).toBeFocused();
      await expect(history.locator('nav a').last()).toHaveCSS('outline-style', 'solid');
      await expect(history.locator('nav a').last()).toHaveCSS('outline-width', '2px');
      if (width <= 390) expect(await list.evaluate(el => el.scrollTop)).toBeGreaterThan(0);
      const lastLink = await history.locator('nav a').last().boundingBox();
      const listBox = await list.boundingBox();
      expect(lastLink!.y).toBeGreaterThanOrEqual(listBox!.y);
      expect(lastLink!.y + lastLink!.height).toBeLessThanOrEqual(listBox!.y + listBox!.height + 1);
      expect(await documentTop()).toBeCloseTo(bodyTop, 0);
      if (locale === 'zh-CN') await capture(prefix+'-scrolled');
      await page.keyboard.press('Enter');
      await expect(page).toHaveURL(/\/visual-revisions\/v1$/);
      await expect(page.getByTestId('site-article').locator('h1')).toHaveText('写作最初的想法 · 第1稿');
      await expect(page).toHaveTitle(/写作最初的想法 · 第1稿 v1/);
      await expect(page.locator('meta[property="og:title"]')).toHaveAttribute('content', /写作最初的想法 · 第1稿 v1/);
      await expect(page.locator('meta[name="twitter:title"]')).toHaveAttribute('content', /写作最初的想法 · 第1稿 v1/);
      const notice = page.getByTestId('article-revision-notice');
      await expect(notice).toBeVisible();
      await expect(notice).toContainText(locale === 'zh-CN' ? '正在阅读历史版本 v1' : 'You’re reading an earlier version, v1');
      await expect(page.locator('[data-reading-content] [data-testid="article-revision-notice"]')).toHaveCount(0);
      expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width+1);
      if (locale === 'zh-CN') await capture(prefix+'-old');
      await checkRevisionUnderline(page.getByTestId('article-latest-version'), prefix+'-latest-hover');
      await page.getByTestId('article-latest-version').click();
      await expect(page).toHaveURL(/\/visual-revisions$/);
      await expect(page.getByTestId('site-article').locator('h1')).toHaveText('在修订中，留下思考的轨迹');
      await expect(page.getByTestId('article-revision-notice')).toHaveCount(0);
    }
    await page.goto('/e2e-theme-article');
    await expect(page.getByTestId('article-history')).toHaveCount(0);
    await expect(page.getByTestId('article-revision-notice')).toHaveCount(0);
    await expect(page.getByTestId('article-reactions')).toBeVisible();
    await expect(page.locator('.article-header .article-versions')).toHaveCount(0);
    if (siteTheme === 'indie') await expect(page.getByTestId('article-facts')).toHaveCount(0);
  });
});

for (const role of ['guest', 'member', 'editor', 'admin'] as const) {
  test(`article access boundaries for ${role}`, async ({page, context}) => {
    test.skip(!process.env.E2E_ADMIN_EMAIL, 'Requires isolated fixtures.');
    if (role !== 'guest') await signIn(page, role === 'member' ? readerEmail : role === 'editor' ? editorEmail : adminEmail);
    const allowed = {public: true, members: role !== 'guest', editors: role === 'editor' || role === 'admin', private: role === 'admin'};
    for (const [level, canRead] of Object.entries(allowed)) {
      const response = await page.goto('/access-' + level, {waitUntil:'domcontentloaded'});
      expect(response?.status()).toBe(canRead ? 200 : 404);
      const html = await response!.text();
      for (const [token, visible] of [['member-access-secret', allowed.members], ['editor-access-secret', allowed.editors], ['author-access-secret', allowed.private]] as const) {
        expect(html.includes(token)).toBe(canRead && visible);
      }
      expect(html.includes('hidden-attachment.example')).toBe(canRead && allowed.private);
      if (role !== 'guest') expect(response!.headers()['cache-control']).toContain('no-store');
      if (canRead) {
        const historyEntry = page.getByTestId('article-history');
        await expect(historyEntry.locator(`a[href="/access-${level}/v1"]`)).toBeVisible();
      }
      const history = await page.request.get('/access-' + level + '/v1');
      expect(history.status()).toBe(canRead ? 200 : 404);
      const historicalHTML = await history.text();
      expect(historicalHTML.includes('history-public-token')).toBe(canRead);
      for (const [token, visible] of [['history-member-secret', allowed.members], ['history-editor-secret', allowed.editors], ['history-author-secret', allowed.private]] as const) {
        expect(historicalHTML.includes(token)).toBe(canRead && visible);
      }
      expect(historicalHTML.includes('history-hidden-attachment.example')).toBe(canRead && allowed.private);
      const latest = await page.request.get('/access-' + level + '/v2', {maxRedirects:0});
      expect(latest.status()).toBe(canRead ? 301 : 404);
    }
    await page.goto('/access-public/v1', {waitUntil:'domcontentloaded'});
    await expect(page.locator('meta[name="robots"]')).toHaveAttribute('content', /noindex/);
    await expect(page.locator('[data-reading-content]')).toContainText('history-public-token');
    if (role === 'guest') {
      if (siteTheme === 'cactus') {
        await expect(page.locator('#toc .toc-text')).toHaveText(['Historical public heading']);
        await expect(page.locator('#toc-footer .toc-text')).toHaveText(['Historical public heading']);
      } else await expect(page.getByTestId('article-toc')).toHaveCount(0);
    }
    await page.goto('/access-public', {waitUntil:'domcontentloaded'});
    if (role === 'guest') {
      await expect(page.locator('[data-reading-content] a[href^="/login"]')).toBeVisible();
      if (siteTheme === 'cactus') {
        await expect(page.locator('#toc .toc-text')).toHaveText(['Public heading']);
        await expect(page.locator('#toc-footer .toc-text')).toHaveText(['Public heading']);
      } else await expect(page.getByTestId('article-toc')).toHaveCount(0);
    }
    const hiddenTokens = ['member-access-secret','editor-access-secret','author-access-secret','history-public-token'];
    for (const url of ['/', '/posts/', '/tags/Access/', '/feed/rss', '/feed/atom', '/feed/json', '/sitemap.xml']) {
      const response = await page.request.get(url);
      expect(response.status()).toBe(200);
      const body = await response.text();
      if (role === 'guest' || url.startsWith('/feed/') || url.includes('sitemap')) {
        for (const token of hiddenTokens) expect(body).not.toContain(token);
      }
    }
    // The title and input repeat the query. Check the rendered results, including
    // text split by highlight markup, and the audience of every matching title.
    expect((await page.goto('/search/?w=member-access-secret'))?.status()).toBe(200);
    await expect(page.getByTestId('site-search-input')).toHaveValue('member-access-secret');
    const results = page.locator('#search-result');
    await expect(results).toContainText('public-access-token');
    for (const token of hiddenTokens) await expect(results).not.toContainText(token);
    for (const [level, canRead] of Object.entries(allowed)) {
      const title = page.locator(`.search-result-title[href="/access-${level}"]`);
      const matches = results.locator('.search-result-item').filter({has: title});
      await expect(matches).toHaveCount(canRead ? 1 : 0);
      if (canRead && level !== 'public') {
        await expect(matches.locator('.search-result-excerpt')).toHaveCount(0);
      }
    }
    if (role === 'guest' || role === 'member') {
      const response = await page.request.post('/account/publish', {maxRedirects:0, form:{title:'Forbidden',slug:'forbidden-access',content:'not allowed',object_type: 'Article', template:'1',visibility:'public'},headers:{Origin:new URL(page.url()).origin}});
      expect(response.status()).not.toBe(200);
    }
    if (process.env.SOLITUDES_ACCESS_SCREENSHOTS) {
      for (const width of [1280,390]) {
        await page.setViewportSize({width,height:900});
        await page.goto('/access-public', {waitUntil:'domcontentloaded'});
        await page.screenshot({path:path.join(process.env.SOLITUDES_ACCESS_SCREENSHOTS, `${siteTheme}-${role}-${width}.png`),fullPage:true,animations:"disabled"});
      }
    }
  });
}

async function useRealEditor(page: Page) {
  const serveEditorAsset = (route: Route) => {
    const relative = new URL(route.request().url()).pathname.split('/dist/')[1]!;
    return route.fulfill({path:path.resolve('node_modules/vditor/dist',relative)});
  };
  await page.route('https://cdn.jsdelivr.net/npm/vditor@4.0.1/dist/**', serveEditorAsset);
  await page.route('https://unpkg.com/vditor@4.0.1/dist/**', serveEditorAsset);
}

async function waitForEditor(page: Page) {
  await page.waitForFunction(() => {
    try {
      return typeof eval('vditor.getValue()') === 'string'
        && typeof eval('vditor.vditor.preview.render') === 'function';
    } catch { return false; }
  });
}

// Focus and render updates can dismiss the mode menu between clicks.
// Use Vditor's shortcuts with the editor focused and verify the active mode.
async function switchEditorMode(page: Page, mode: 'sv' | 'ir' | 'wysiwyg') {
  const shortcuts = {sv: '9', ir: '8', wysiwyg: '7'};
  await page.keyboard.press(`Control+Alt+${shortcuts[mode]}`);
  await expect(page.locator(`#editSection [data-mode="${mode}"]`)).toHaveClass(/vditor-menu--current/);
}

async function expectUnsavedWarning(page: Page, leave: () => Promise<unknown>) {
  const pendingDialog = page.waitForEvent('dialog');
  const navigation = leave().catch(() => {}); // Chromium aborts a cancelled navigation.
  const dialog = await pendingDialog;
  expect(dialog.type()).toBe('beforeunload');
  await dialog.dismiss();
  await navigation;
  expect(page.isClosed()).toBe(false);
}

// page.reload() waits for a load that intentionally never occurs when the
// beforeunload dialog is cancelled. Trigger the same browser reload without
// waiting for that cancelled document's lifecycle.
async function refreshWithUnsavedChanges(page: Page) {
  return expectUnsavedWarning(page, () => page.evaluate(() => { setTimeout(() => location.reload(), 0); }));
}

for (const role of ['admin', 'editor'] as const) {
  test(`publish unsaved protection covers refresh, navigation and closing for ${role}`, async ({page}) => {
    test.skip(!adminEmail, 'Requires isolated fixtures.');
    await useRealEditor(page);
    await signIn(page, role === 'admin' ? adminEmail : editorEmail);
    const workspace = '/account';
    await page.goto(workspace+'/publish', {waitUntil:'domcontentloaded'});
    await waitForEditor(page);
    await expect(page.locator('#editSection [data-mode="sv"]')).toHaveClass(/vditor-menu--current/);
    // An untouched editor must not warn, including after clicking into it.
    await page.getByTestId('publish-title').click();
    const unexpected: string[] = [];
    const acceptUnexpected = async (dialog: import('@playwright/test').Dialog) => {
      unexpected.push(dialog.type()); await dialog.accept();
    };
    page.on('dialog', acceptUnexpected);
    await page.reload({waitUntil:'domcontentloaded'});
    expect(unexpected).toEqual([]);
    page.off('dialog', acceptUnexpected);
    await waitForEditor(page);
    // Every persisted metadata field participates, and reverting is clean.
    for (const selector of ['#inputTitle','#inputSlug','#inputTags','#inputCID']) {
      const field = page.locator(selector);
      const original = await field.inputValue();
      await field.fill('Unsaved metadata');
      await refreshWithUnsavedChanges(page);
      await expect(field).toHaveValue('Unsaved metadata');
      await field.fill(original);
    }
    for (const selector of ['#cbBook','#cbDisableComment','#cbNewVersion']) {
      await page.locator(selector).check();
      await refreshWithUnsavedChanges(page);
      await page.locator(selector).uncheck();
    }
    for (const selector of ['#selTemplate','#articleVisibility']) {
      const field = page.locator(selector);
      const original = await field.inputValue();
      const other = await field.locator('option').evaluateAll((items, current) =>
        items.map(el => (el as HTMLOptionElement).value).find(value => value !== current)!, original);
      await field.selectOption(other);
      await refreshWithUnsavedChanges(page);
      await field.selectOption(original);
    }
    expect(await page.evaluate(() => (window as any).SolitudesPublishGuard.changed())).toBe(false);
    // Use real keyboard input in all three Vditor editing modes.
    await page.locator('#editSection textarea.vditor-sv').focus();
    for (const mode of ['sv','ir','wysiwyg'] as const) {
      await switchEditorMode(page, mode);
      const surface = page.locator(mode === 'sv' ? '#editSection textarea.vditor-sv' : `#editSection .vditor-${mode} [contenteditable="true"]`).first();
      await surface.click();
      const paragraph = `Do not lose this ${mode} paragraph.`;
      await page.keyboard.type(paragraph);
      await refreshWithUnsavedChanges(page);
      expect(await page.evaluate(() => eval('vditor.getValue()'))).toContain(paragraph);
    }
    await expectUnsavedWarning(page, () => page.locator('#admin-navigation a[href="' + workspace + '/articles"]').click({noWaitAfter:true}));
    expect(new URL(page.url()).pathname).toBe(workspace+'/publish');
    await expectUnsavedWarning(page, () => page.close({runBeforeUnload:true}));
  });
}

test('publish unsaved protection survives delayed editor initialization', async ({page}) => {
  test.skip(!adminEmail, 'Requires isolated fixtures.');
  await useRealEditor(page);
  let release!: () => void;
  const gate = new Promise<void>(resolve => { release = resolve; });
  await page.route('**/dist/js/lute/lute.min.js', async route => {
    await gate;
    await route.fulfill({path:path.resolve('node_modules/vditor/dist/js/lute/lute.min.js')});
  });
  await signIn(page);
  await page.goto('/account/publish', {waitUntil:'domcontentloaded'});
  try { await page.getByTestId('publish-title').fill('Written while the editor loads'); }
  finally { release(); }
  await waitForEditor(page);
  await refreshWithUnsavedChanges(page);
  await expect(page.getByTestId('publish-title')).toHaveValue('Written while the editor loads');
});

test('publish unsaved protection remains active when the editor CDN fails', async ({page}) => {
  test.skip(!adminEmail, 'Requires isolated fixtures.');
  await page.route('https://cdn.jsdelivr.net/npm/vditor@4.0.1/dist/**', route => route.abort());
  await signIn(page);
  await page.goto('/account/publish', {waitUntil:'domcontentloaded'});
  await page.getByTestId('publish-title').fill('Keep my title even without the editor');
  await refreshWithUnsavedChanges(page);
  await expect(page.getByTestId('publish-title')).toHaveValue('Keep my title even without the editor');
  // The user can still explicitly choose to discard changes and leave.
  page.once('dialog', dialog => dialog.accept());
  await page.locator('#admin-navigation a[href="/account/articles"]').click();
  await expect(page).toHaveURL(/\/account\/articles$/);
});

test('publish unsaved protection survives save failure and edits during saving', async ({page}) => {
  test.skip(!adminEmail, 'Requires isolated fixtures.');
  await useRealEditor(page);
  await signIn(page);
  await page.goto('/account/publish', {waitUntil:'domcontentloaded'});
  await waitForEditor(page);
  const slug = `unsaved-${siteTheme}-${Date.now()}`;
  await page.getByTestId('publish-title').fill('Unsaved regression');
  await page.getByTestId('publish-slug').fill(slug);
  await page.evaluate(() => eval('vditor.setValue("Submitted paragraph")'));
  await page.route('**/account/publish', route => route.fulfill({status:500,body:'Save failed'}), {times:1});
  const failure = page.waitForEvent('dialog');
  const failedSubmit = page.getByTestId('publish-submit').click();
  const error = await failure;
  expect(error.type()).toBe('alert');
  await error.accept();
  await failedSubmit;
  await refreshWithUnsavedChanges(page);
  // Save the actual request, but delay its response while the author keeps writing.
  let release!: () => void;
  const gate = new Promise<void>(resolve => { release = resolve; });
  let persisted!: () => void;
  const saved = new Promise<void>(resolve => { persisted = resolve; });
  await page.route('**/account/publish', async route => {
    const response = await route.fetch();
    persisted();
    await gate;
    await route.fulfill({response});
  }, {times:1});
  await page.getByTestId('publish-submit').click();
  await saved;
  try { await page.evaluate(() => eval('vditor.setValue("Submitted paragraph\\n\\nNew unsaved paragraph")')); }
  finally { release(); }
  await expect(page.getByTestId('publish-status')).not.toBeEmpty();
  await expect(page).toHaveURL(/\/account\/publish$/);
  await expect(page.locator('#inputID')).not.toHaveValue('');
  const articleID = await page.locator('#inputID').inputValue();
  await refreshWithUnsavedChanges(page);
  // A successful save with no newer changes redirects without a warning.
  const warnings: string[] = [];
  page.on('dialog', async dialog => { warnings.push(dialog.type()); await dialog.accept(); });
  await page.getByTestId('publish-submit').click();
  await expect(page).toHaveURL(new RegExp('/'+slug+'$'));
  expect(warnings).toEqual([]);
  await expect(page.getByTestId('site-article')).toContainText('New unsaved paragraph');
  await page.goto('/account/publish?id='+articleID, {waitUntil:'domcontentloaded'});
  await waitForEditor(page);
  await page.getByTestId('publish-title').click();
  await page.reload({waitUntil:'domcontentloaded'});
  expect(warnings).toEqual([]);
});

test('real Vditor inserts and publishes restricted Markdown', async ({page, browser}) => {
  test.skip(!adminEmail, 'Requires isolated fixtures.');
  // Serve the actual pinned editor distribution locally, including Lute and
  // language assets. No widget stub, and CI does not depend on a CDN request.
  await useRealEditor(page);
  await signIn(page);
  await page.goto('/account/publish', {waitUntil:'domcontentloaded'});
  await waitForEditor(page);
  const tool = page.locator('[data-type="restricted-content"]');
  await expect(tool).toBeVisible({timeout:30000});
  await page.evaluate(() => eval('vditor.setValue("Before\\n\\nselected-secret\\n\\nAfter")'));
  await page.locator('[data-type="edit-mode"]').click();
  await page.locator('[data-mode="sv"]').click();
  const source = page.locator('#editSection textarea.vditor-sv');
  await source.evaluate((el: HTMLTextAreaElement) => {
    el.focus(); const start = el.value.indexOf('selected-secret');
    el.setSelectionRange(start, start+'selected-secret'.length);
  });
  await tool.click();
  await expect(page.getByTestId('access-dialog')).toBeVisible();
  await expect(page.getByTestId('access-content')).toHaveValue('selected-secret');
  await page.getByTestId('access-level').selectOption('members');
  await page.getByTestId('access-content').fill('## UI protected heading\n\nreal-vditor-secret\nselected-secret\n\n```go\nfmt.Println("nested example")\n```');
  if (process.env.SOLITUDES_ACCESS_SCREENSHOTS) await page.screenshot({path:path.join(process.env.SOLITUDES_ACCESS_SCREENSHOTS, `${siteTheme}-access-editor.png`),fullPage:false});
  await page.getByTestId('access-insert').click();
  await expect(page.getByTestId('access-dialog')).not.toBeVisible();
  await source.focus();
  for (const mode of ['wysiwyg', 'ir', 'sv'] as const) {
    await switchEditorMode(page, mode);
    const roundtrip = await page.evaluate(() => eval('vditor.getValue()'));
    expect(roundtrip).toContain('access:members');
    expect(roundtrip.match(/selected-secret/g)).toHaveLength(1);
  }
  const value = await page.evaluate(() => eval('vditor.getValue()'));
  expect(value).toContain('````access:members');
  const slug='real-access-'+siteTheme+'-'+Date.now();
  await page.getByTestId('publish-title').fill('Restricted UI test');
  await page.getByTestId('publish-slug').fill(slug);
  await page.getByTestId('publish-visibility').selectOption('public');
  await page.getByTestId('publish-submit').click();
  await expect(page).toHaveURL(new RegExp('/'+slug+'$'));
  await expect(page.getByTestId('site-article')).toContainText('real-vditor-secret');
  const guest = await browser.newContext();
  const response = await guest.request.get(new URL('/'+slug,page.url()).toString());
  expect(response.status()).toBe(200);
  expect(await response.text()).not.toContain('real-vditor-secret');
  expect(await response.text()).not.toContain('selected-secret');
  await guest.close();
});

test('quick Note real Vditor protects fragments across roles and public surfaces', async ({page, browser}) => {
  test.skip(!adminEmail || !readerEmail || !editorEmail);
  await useRealEditor(page);
  await signIn(page);
  await page.goto('/admin/');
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
  await waitForEditor(page);
  const tool = page.locator('[data-type="restricted-content"]');
  await expect(tool).toBeVisible({timeout:30000});
  await page.evaluate(() => eval('vditor.setValue("Quick public note\\n\\nselected-note-secret")'));
  await page.locator('[data-type="edit-mode"]').click();
  await page.locator('[data-mode="sv"]').click();
  await page.locator('#noteContent textarea.vditor-sv').evaluate((el: HTMLTextAreaElement) => {
    el.focus(); el.setSelectionRange(el.value.indexOf('selected-note-secret'), el.value.length);
  });
  await tool.click();
  await expect(page.getByTestId('access-content')).toHaveValue(/selected-note-secret/);
  await page.getByTestId('access-level').selectOption('members');
  await page.getByTestId('access-content').fill('note-member-secret\n\n```access:editors\nnote-editor-secret\n```\n\n```access:private\nnote-private-secret\n```');
  await page.getByTestId('access-insert').click();
  expect(await page.evaluate(() => eval('vditor.getValue()'))).toContain('````access:members');
  page.once('dialog', dialog => dialog.accept());
  await page.getByTestId('note-publish-submit').click();
  await expect(page.getByTestId('site-article')).toContainText('note-private-secret');
  const slug = new URL(page.url()).pathname;
  const baseURL = new URL(page.url()).origin;
  for (const [role, email, password, visible] of [
    ['guest', '', '', 0], ['member', readerEmail!, readerPassword!, 1],
    ['editor', editorEmail!, readerPassword!, 2], ['admin', adminEmail!, adminPassword!, 3]
  ] as const) {
    const context = await browser.newContext({baseURL});
    const visitor = await context.newPage();
    if (email) await signIn(visitor, email, password);
    for (const route of ['/', '/notes/', slug, '/feed/rss', '/feed/atom', '/feed/json']) {
      const response = await context.request.get(route);
      expect(response.status(), `${role} ${route}`).toBe(200);
      const body = await response.text();
      expect(body, `${role} ${route}`).toContain('Quick public note');
      for (const [i, marker] of ['note-member-secret','note-editor-secret','note-private-secret'].entries()) {
        // Feeds are always public, even with a signed-in browser cookie.
        if (!route.startsWith('/feed') && i < visible) expect(body, `${role} ${route}`).toContain(marker);
        else expect(body, `${role} ${route}`).not.toContain(marker);
      }
    }
    await context.close();
  }
});

test('account columns remain compact across roles and screen widths', async ({page}) => {
  test.skip(!adminEmail || !readerEmail || !editorEmail);
  for (const [role, email, password] of [
    ['member',readerEmail!,readerPassword!],['editor',editorEmail!,readerPassword!],['admin',adminEmail!,adminPassword!]
  ]) {
    await signIn(page, email, password);
    for (const width of [1440,390]) {
      await page.setViewportSize({width,height:1000});
      await page.goto('/account');
      const dashboard = page.getByTestId('personal-dashboard');
      await expect(dashboard).toBeVisible();
      await expect(dashboard.locator('[data-testid=account-profile-form], [data-testid=account-password-form]')).toHaveCount(0);
      await expect(dashboard.locator('#reader-poll-url')).toHaveCount(role === 'member' ? 1 : 0);
      await expect(dashboard.locator('[data-stat=articles]')).toHaveCount(role === 'member' ? 0 : 1);
      await expect(page.getByTestId('personal-navigation')).toHaveCount(1);
      await expect(page.getByTestId('account-admin-dashboard')).toHaveCount(role === 'admin' ? 1 : 0);
      await expect(page.getByTestId('account-workspace')).toHaveCount(role === 'member' ? 0 : 1);
      const checkWidth = async () => expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
      const openSettings = async (path: string) => {
        if (width < 1050) await page.getByTestId('admin-nav-toggle').click();
        const sidebar = page.getByTestId('personal-navigation');
        await expect(sidebar).toBeInViewport();
        await sidebar.locator('a[href="' + path + '"]').click();
        await expect(sidebar.locator('[aria-current="page"]')).toHaveAttribute('href', path);
        if (width < 1050) await expect(page.getByTestId('admin-nav-toggle')).toHaveAttribute('aria-expanded', 'false');
        await checkWidth();
      };
      await checkWidth();
      await openSettings('/account/profile');
      await expect(page.getByTestId('account-profile-form')).toBeVisible();
      await expect(page.getByTestId('account-profile-username')).toHaveCount(role === 'member' ? 0 : 1);
      await expect(page.getByTestId('account-password-form')).toHaveCount(0);
      await openSettings('/account/security');
      const authorizations = page.getByTestId('account-authorizations');
      await expect(authorizations).toBeVisible();
      // Only the action label is underlined. The explanation below it
      // must remain readable on narrow screens when it wraps.
      await expect(authorizations).toHaveCSS('text-decoration-line', 'none');
      await expect(authorizations.locator('strong')).toHaveCSS('text-decoration-line', 'underline');
      await expect(page.getByTestId('account-passkey-add')).toBeVisible();
      await expect(page.getByTestId('account-password-form')).toBeVisible();
      await expect(page.getByTestId('account-profile-form')).toHaveCount(0);
      const columns = page.locator('.account-columns > .account-column');
      await expect(columns).toHaveCount(2);
      const left = await columns.first().boundingBox();
      const right = await columns.last().boundingBox();
      expect(left).not.toBeNull(); expect(right).not.toBeNull();
      if (width > 1050) {
        expect(Math.abs(left!.y-right!.y)).toBeLessThan(2);
        expect(right!.x).toBeGreaterThan(left!.x+left!.width);
      } else {
        expect(right!.y).toBeGreaterThan(left!.y+left!.height);
      }
      for (const column of await columns.all()) {
        const cards = await column.locator('.account-card').all();
        expect(cards.length).toBeGreaterThan(1);
        for (let i=1;i<cards.length;i++) {
          const previous = await cards[i-1]!.boundingBox(); const next = await cards[i]!.boundingBox();
          const gap = next!.y-previous!.y-previous!.height;
          expect(gap).toBeGreaterThan(0);
          expect(gap).toBeLessThan(25);
        }
      }
      if (process.env.SOLITUDES_ACCOUNT_SCREENSHOTS) {
        for (const colorScheme of ['light', 'dark'] as const) {
          await page.emulateMedia({ colorScheme });
          await page.reload({ waitUntil: 'domcontentloaded' });
          await page.screenshot({path:path.join(process.env.SOLITUDES_ACCOUNT_SCREENSHOTS,`${siteTheme}-${role}-${width}-${colorScheme}.png`),fullPage:true,animations:'disabled'});
        }
      }
    }
    await page.getByTestId('account-logout').click();
  }
});

test('member app durable authorization survives credential removal and requires consent after revocation', async ({page}) => {
  expect(readerEmail, 'isolated member account is required').toBeTruthy();
  expect(editorEmail, 'isolated editor account is required').toBeTruthy();
  expect(oidcRedirectURI, 'isolated callback is required').toBeTruthy();
  await signIn(page, readerEmail!, readerPassword!);
  await page.goto('/account/security');
  await page.getByTestId('account-oidc-clients').click();
  const applicationName = `Revocable ${siteTheme} application`;
  if (await page.locator('.client-create:not([open]) > summary').count()) await page.locator('.client-create > summary').click();
  await page.getByTestId('oidc-client-name').fill(applicationName);
  await page.getByTestId('oidc-client-homepage').fill('https://external.example.test/');
  await page.getByTestId('oidc-client-redirects').fill(oidcRedirectURI!);
  await page.getByTestId('oidc-client-public').check();
  await page.getByTestId('oidc-client-submit').click();
  const clientID = (await page.getByTestId('oidc-created-id').innerText()).trim();
  const revokePath = `/account/oidc/authorizations/${clientID}/revoke`;
  const deletePath = `/account/oidc/clients/${clientID}/delete`;
  const mutationPosts: string[] = [];
  page.on('request', request => {
    const pathname = new URL(request.url()).pathname;
    if (request.method() === 'POST' && [revokePath, deletePath].includes(pathname)) mutationPosts.push(pathname);
  });
  const visitBeforeConfirmationLoads = async (target: string, button: Locator) => {
    let releaseAccount!: () => void;
    let releaseFooter!: () => void;
    const accountReady = new Promise<void>(resolve => { releaseAccount = resolve; });
    const footerReady = new Promise<void>(resolve => { releaseFooter = resolve; });
    const script = '**/static/admin/default/account.js?*';
    const footer = 'https://cdn.jsdelivr.net/npm/vditor@4.0.1/dist/method.min.js';
    await page.route(script, async route => { await accountReady; await route.continue(); });
    await page.route(footer, async route => { await footerReady; await route.abort(); });
    try {
      await page.goto(target, {waitUntil:'commit'});
      await expect(button).toBeVisible();
      // Visible destructive controls must not submit while confirmation binding
      // is delayed, and must initialize independently of optional footer scripts.
      await expect(button).toBeDisabled();
      releaseAccount();
      await expect(button).toBeEnabled();
    } finally {
      releaseAccount(); releaseFooter();
      await page.unroute(script); await page.unroute(footer);
    }
  };
  const answerConfirmation = async (button: Locator, pathname: string, accept: boolean) => {
    const before = mutationPosts.length;
    const form = button.locator('..');
    if (!accept) {
      await form.evaluate(node => node.addEventListener('submit', event => {
        queueMicrotask(() => node.setAttribute('data-submit-prevented', String(event.defaultPrevented)));
      }, {once:true}));
    }
    const prompted = page.waitForEvent('dialog');
    const submitted = accept ? page.waitForResponse(response => new URL(response.url()).pathname === pathname && response.request().method() === 'POST') : undefined;
    const clicked = button.click({noWaitAfter:true});
    const dialog = await prompted;
    expect(dialog.type()).toBe('confirm');
    if (accept) await dialog.accept(); else await dialog.dismiss();
    await clicked;
    if (submitted) {
      expect((await submitted).status()).toBe(303);
      expect(mutationPosts.slice(before)).toEqual([pathname]);
    } else {
      await expect(form).toHaveAttribute('data-submit-prevented', 'true');
      expect(mutationPosts).toHaveLength(before);
    }
  };
  await page.goto('/account'); await page.getByTestId('account-logout').click();
  await signIn(page, editorEmail!, readerPassword!);
  const verifier = 'g'.repeat(64);
  const authorize = async (expectConsent = true, scope = 'openid email profile offline_access') => {
    await page.goto('/authorize?'+new URLSearchParams({client_id:clientID,redirect_uri:oidcRedirectURI!,response_type:'code',scope,
      code_challenge:createHash('sha256').update(verifier).digest('base64url'),code_challenge_method:'S256'}));
    if (expectConsent) await page.getByTestId('oidc-consent-allow').click();
    else await expect(page.getByTestId('oidc-consent-allow')).toHaveCount(0);
    await expect(page).toHaveURL(/callback\?code=/);
    return new URL(page.url()).searchParams.get('code')!;
  };
  const exchange = (code: string) => page.request.post('/oauth/token',{form:{grant_type:'authorization_code',client_id:clientID,redirect_uri:oidcRedirectURI!,code,code_verifier:verifier}});
  const tokensResponse = await exchange(await authorize());
  expect(tokensResponse.status()).toBe(200);
  let tokens = await tokensResponse.json();
  expect(tokens.refresh_token).toBeTruthy();
  const narrowResponse = await exchange(await authorize(false, 'openid'));
  expect(narrowResponse.status()).toBe(200);
  const narrow = await narrowResponse.json();
  expect(narrow.scope.split(' ')).toEqual(['openid']);
  expect(narrow.refresh_token).toBeUndefined();
  const narrowInfo = await page.request.get('/userinfo', {headers:{Authorization:'Bearer '+narrow.access_token}});
  expect(narrowInfo.status()).toBe(200);
  expect(await narrowInfo.json()).toEqual({sub:process.env.E2E_EDITOR_ID});
  const broadInfo = await page.request.get('/userinfo', {headers:{Authorization:'Bearer '+tokens.access_token}});
  expect(broadInfo.status()).toBe(200);
  expect(await broadInfo.json()).toMatchObject({sub:process.env.E2E_EDITOR_ID, email:editorEmail, email_verified:true});
  const revoked = await page.request.post('/revoke', {form:{client_id:clientID,token:narrow.access_token,token_type_hint:'access_token'}});
  expect(revoked.status()).toBe(200);
  expect((await page.request.get('/userinfo', {headers:{Authorization:'Bearer '+narrow.access_token}})).status()).toBe(403);
  const refreshRevoked = await page.request.post('/revoke', {form:{client_id:clientID,token:tokens.refresh_token,token_type_hint:'refresh_token'}});
  expect(refreshRevoked.status()).toBe(200);
  expect((await page.request.post('/oauth/token', {form:{grant_type:'refresh_token',client_id:clientID,refresh_token:tokens.refresh_token}})).status()).toBe(400);
  expect((await page.request.get('/userinfo', {headers:{Authorization:'Bearer '+tokens.access_token}})).status()).toBe(403);
  // Issue a separate grant so RP logout still proves removal of live credentials.
  const logoutResponse = await exchange(await authorize(false));
  expect(logoutResponse.status()).toBe(200);
  tokens = await logoutResponse.json();
  expect(tokens.refresh_token).toBeTruthy();
  const ended = await page.request.get('/end_session?'+new URLSearchParams({id_token_hint:tokens.id_token}), {maxRedirects:0});
  expect(ended.status()).toBe(302);
  expect((await page.request.post('/oauth/token', {form:{grant_type:'refresh_token',client_id:clientID,refresh_token:tokens.refresh_token}})).status()).toBe(400);
  for (const access of [tokens.access_token, narrow.access_token]) {
    expect((await page.request.get('/userinfo', {headers:{Authorization:'Bearer '+access}})).status()).toBe(403);
  }
  // No tokens remain, and logging out must not erase the cumulative permission.
  await page.goto('/account'); await page.getByTestId('account-logout').click();
  await signIn(page, editorEmail!, readerPassword!);
  await page.goto('/account/security');
  await page.getByTestId('account-authorizations').click();
  const durable = page.locator(`[data-testid="authorization-row"][data-client-id="${clientID}"]`);
  await expect(durable).toBeVisible();
  await expect(durable).toContainText('Authorized until you revoke access.');
  await expect(durable.locator('time')).toHaveCount(0);
  await expect(durable.locator('.authorization-scopes li')).toHaveCount(4);
  await expect(durable).toContainText('email');
  const restoredResponse = await exchange(await authorize(false));
  expect(restoredResponse.status()).toBe(200);
  tokens = await restoredResponse.json();
  expect(tokens.refresh_token).toBeTruthy();
  const pendingCode = await authorize(false);
  const row = page.locator(`[data-testid="authorization-row"][data-client-id="${clientID}"]`);
  await visitBeforeConfirmationLoads('/account/oidc/authorizations', row.getByTestId('authorization-revoke'));
  await expect(row).toContainText(applicationName);
  await expect(row.locator(`a[href="${readerProfile}"]`)).toBeVisible();
  await expect(row).toContainText('email');
  for (const width of [1440,390]) {
    await page.setViewportSize({width,height:900});
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
    if (process.env.SOLITUDES_ACCOUNT_SCREENSHOTS) await page.screenshot({path:path.join(process.env.SOLITUDES_ACCOUNT_SCREENSHOTS,`${siteTheme}-authorizations-${width}.png`),fullPage:true,animations:'disabled'});
  }
  await answerConfirmation(row.getByTestId('authorization-revoke'), revokePath, false);
  await expect(row).toBeVisible();
  const retained = await page.request.get('/account/oidc/authorizations');
  expect(retained.status()).toBe(200);
  expect(await retained.text()).toContain(`data-client-id="${clientID}"`);
  expect(mutationPosts).toEqual([]);
  await answerConfirmation(row.getByTestId('authorization-revoke'), revokePath, true);
  await expect(page.getByTestId('authorization-revoked')).toBeVisible();
  await expect(row).toHaveCount(0);
  expect((await exchange(pendingCode)).status()).toBe(400);
  expect((await page.request.get('/userinfo',{headers:{Authorization:'Bearer '+tokens.access_token}})).status()).toBe(403);
  expect((await page.request.post('/oauth/token',{form:{grant_type:'refresh_token',client_id:clientID,refresh_token:tokens.refresh_token}})).status()).toBe(400);
  const freshResponse = await exchange(await authorize());
  expect(freshResponse.status()).toBe(200);
  const fresh = await freshResponse.json();
  expect((await page.request.get('/userinfo',{headers:{Authorization:'Bearer '+fresh.access_token}})).status()).toBe(200);
  await page.goto('/account'); await page.getByTestId('account-logout').click();
  await signIn(page, readerEmail!, readerPassword!);
  const owned = page.getByTestId('account-client-row').filter({has:page.locator(`form[action="${deletePath}"]`)});
  await visitBeforeConfirmationLoads('/account/oidc/clients', owned.getByTestId('oidc-client-delete'));
  await answerConfirmation(owned.getByTestId('oidc-client-delete'), deletePath, false);
  await expect(owned).toBeVisible();
  const retainedClient = await page.request.get('/account/oidc/clients');
  expect(retainedClient.status()).toBe(200);
  expect(await retainedClient.text()).toContain(`action="${deletePath}"`);
  expect(mutationPosts).toEqual([revokePath]);
  await answerConfirmation(owned.getByTestId('oidc-client-delete'), deletePath, true);
  expect(mutationPosts).toEqual([revokePath, deletePath]);
  await expect(owned).toHaveCount(0);
  expect((await page.request.get('/userinfo',{headers:{Authorization:'Bearer '+fresh.access_token}})).status()).toBe(403);
  const deletedClientRefresh = await page.request.post('/oauth/token',{form:{grant_type:'refresh_token',client_id:clientID,refresh_token:fresh.refresh_token}});
  // A deleted application is invalid_client (RFC 6749 section 5.2); this once
  // came back as a 500 server_error from the missing client lookup.
  expect(deletedClientRefresh.status()).toBe(401);
  const deletedClientError = await deletedClientRefresh.json();
  expect(deletedClientError).toMatchObject({error:'invalid_client'});
  expect(deletedClientError.access_token).toBeUndefined();
  expect(deletedClientError.refresh_token).toBeUndefined();
  await page.goto('/account'); await page.getByTestId('account-logout').click();
  await signIn(page, editorEmail!, readerPassword!);
  await page.goto('/account/security');
  await page.getByTestId('account-authorizations').click();
  await expect(page.locator(`[data-testid="authorization-row"][data-client-id="${clientID}"]`)).toHaveCount(0);
});

const siteTheme = process.env.E2E_SITE_THEME || 'cactus';
const adminTheme = process.env.E2E_ADMIN_THEME || 'default';
const adminEmail = process.env.E2E_ADMIN_EMAIL;
const adminPassword = process.env.E2E_ADMIN_PASSWORD;
const readerEmail = process.env.E2E_READER_EMAIL;
const readerProfile = '/@' + process.env.E2E_READER_USERNAME;
const roleReaderEmail = process.env.E2E_ROLE_READER_EMAIL;
const readerPassword = process.env.E2E_READER_PASSWORD;
const editorEmail = process.env.E2E_EDITOR_EMAIL;
const oidcClientID = process.env.E2E_OIDC_CLIENT_ID;
const oidcRedirectURI = process.env.E2E_OIDC_REDIRECT_URI;
const articleSlug = process.env.E2E_ARTICLE_SLUG;
const articleTitle = process.env.E2E_ARTICLE_TITLE;

// No request interception for every page. A beforeEach page.route (it served a
// local jQuery) put every request behind Playwright's interception, and Vditor
// loads scripts with synchronous XHR: now and then a paused synchronous request
// was never released, the old page's main thread stayed blocked and a link
// click never committed its navigation (about 1 in 10 runs of the mobile admin
// navigation case; 0 in 120 without interception). Pages load jQuery from the
// same CDN host as their other assets. Route only inside the case that needs it.

function articleShareTrigger(page: Page) {
  // Cactus moves sharing into the header menu only where that menu starts open.
  return page.getByTestId(siteTheme === 'cactus' && page.viewportSize()!.width >= 900 ? 'article-share-menu' : 'article-share');
}

async function signIn(page: Page, email = adminEmail!, password = adminPassword!, destination = /\/account(?:\/|\?|$)/) {
  await page.goto('/login', { waitUntil: 'domcontentloaded' });
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  await page.getByTestId('auth-email').fill(email);
  await page.getByTestId('auth-password').fill(password);
  await page.getByTestId('auth-captcha').fill('0');
  await expect(page.locator('input[name="captchaId"]')).not.toHaveValue('');
  // The isolated Go browser test enables SOLITUDES_E2E for the captcha.
  await page.getByTestId('auth-submit').click();
  await expect(page).toHaveURL(destination);
}

test('Unicode article URLs survive publishing, metadata, sign-in links and renaming', async ({page}) => {
  test.skip(!adminEmail || !adminPassword, 'Requires isolated administrator fixtures.');
  test.setTimeout(90000);
  await useRealEditor(page);
  await signIn(page);
  await page.goto('/account/publish', {waitUntil:'domcontentloaded'});
  await waitForEditor(page);
  const slug = `中文-${siteTheme} C#? % + &`;
  await page.getByTestId('publish-title').fill('Unicode URL round-trip');
  await page.getByTestId('publish-slug').fill(slug);
  await page.evaluate(() => eval('vditor.setValue("Unicode URL body")'));
  const saved = page.waitForResponse(r => new URL(r.url()).pathname === '/account/publish' && r.request().method() === 'POST');
  const counted = page.waitForRequest(r => new URL(r.url()).pathname === '/api/count' && new URL(r.url()).searchParams.get('slug') === slug);
  await page.getByTestId('publish-submit').click();
  const saveResponse = await saved;
  expect(saveResponse.status()).toBe(200);
  await expect(page).toHaveURL(u => decodeURIComponent(u.pathname) === '/' + slug && !u.search && !u.hash);
  expect((await counted).method()).toBe('POST');
  await expect(page.getByTestId('site-article')).toContainText('Unicode URL body');
  // Navigation can evict Chromium's POST response body; read the persisted ID
  // from the real article page instead of racing Network.getResponseBody.
  const editLink = (await page.getByTestId('article-edit-link').getAttribute('href'))!;
  const articleID = new URL(editLink, page.url()).searchParams.get('id')!;
  expect(articleID).toMatch(/^[a-f0-9-]{36}$/);
  const canonical = (await page.locator('link[rel="canonical"]').getAttribute('href'))!;
  const parsedCanonical = new URL(canonical);
  expect(decodeURIComponent(parsedCanonical.pathname)).toBe('/' + slug);
  expect(parsedCanonical.search).toBe('');
  expect(parsedCanonical.hash).toBe('');
  expect(await page.getByTestId('article-share-dialog').getAttribute('data-url')).toBe(canonical);
  const feed = await (await page.request.get('/feed/json')).json();
  expect(feed.items.find((item:{url:string}) => item.url === canonical)).toBeTruthy();
  await page.context().clearCookies();
  await page.reload({waitUntil:'domcontentloaded'});
  const signInLink = new URL((await page.getByTestId('comment-sign-in').getAttribute('href'))!, page.url());
  expect(signInLink.searchParams.get('return_to')).toBe(parsedCanonical.pathname + '#reply');
  await signIn(page);
  const renamed = `改名-${siteTheme} C#? % + &`;
  const origin = new URL(page.url()).origin;
  const published = await page.request.post('/account/publish', {headers:{Origin:origin}, form:{
    id:articleID, title:'Unicode URL round-trip', slug:renamed, content:'Unicode URL body', object_type: 'Article', template:'1', visibility:'public',
  }});
  expect(published.status()).toBe(200);
  const old = await page.request.get('/' + encodeURIComponent(slug), {maxRedirects:0});
  expect(old.status()).toBe(301);
  expect(decodeURIComponent(new URL(old.headers().location!, origin).pathname)).toBe('/' + renamed);
  expect((await page.goto(old.headers().location!, {waitUntil:'domcontentloaded'}))!.status()).toBe(200);
  const rejected = await page.request.post('/account/publish', {headers:{Origin:origin}, form:{
    id:articleID, title:'Unicode URL round-trip', slug:'POSTS', content:'Unicode URL body', object_type: 'Article', template:'1', visibility:'public',
  }});
  expect(rejected.status()).toBe(400);
  expect((await page.request.get('/' + encodeURIComponent(renamed))).status()).toBe(200);
  const normalized = await page.request.get('/POSTS/001/?utm_source=browser', {maxRedirects:0});
  expect(normalized.status()).toBe(301);
  expect(normalized.headers().location).toBe('/posts/?utm_source=browser');
  expect((await page.request.delete('/admin/articles?id=' + articleID, {headers:{Origin:origin}})).status()).toBe(200);
});

test('redirect management persists rules and deletes selected entries after confirmation', async ({page}) => {
  test.skip(!adminEmail || !adminPassword, 'Requires isolated administrator fixtures.');
  await signIn(page);
  await page.goto('/admin/redirects', {waitUntil:'domcontentloaded'});
  await expect(page.getByTestId('redirect-management')).toBeVisible();
  const prefix = `managed-redirect-${siteTheme}`;
  const saveRule = async (source:string, target:string, expected:number) => {
    await page.getByTestId('redirect-source-input').fill(source);
    await page.getByTestId('redirect-target-input').fill(target);
    const response = page.waitForResponse(r => new URL(r.url()).pathname === '/admin/redirects' && r.request().method() === 'POST');
    const navigation = page.waitForNavigation({waitUntil:'domcontentloaded'});
    await page.getByTestId('redirect-save').click();
    expect((await response).status()).toBe(expected);
    await navigation;
  };
  await saveRule(`/${prefix}-first`, '/posts/', 201);
  await saveRule(`/${prefix}-second`, '/books/', 201);
  const first = page.getByTestId('redirect-rule-row').filter({has:page.getByTestId('redirect-source').filter({hasText:`/${prefix}-first`})});
  await first.getByTestId('redirect-edit').click();
  await saveRule(`/${prefix}-first`, '/tags/', 200);
  const moved = await page.request.get(`/${prefix}-first?utm_source=browser`, {maxRedirects:0});
  expect(moved.status()).toBe(301);
  expect(moved.headers().location).toBe('/tags/?utm_source=browser');
  await page.getByTestId('redirect-search').fill(prefix);
  await page.getByTestId('redirect-search-submit').click();
  await expect(page.getByTestId('redirect-rule-row')).toHaveCount(2);
  await page.getByTestId('redirect-select-page').check();
  page.once('dialog', dialog => dialog.dismiss());
  await page.getByTestId('redirect-delete-selected').click();
  await page.reload({waitUntil:'domcontentloaded'});
  await expect(page.getByTestId('redirect-rule-row')).toHaveCount(2);
  await page.getByTestId('redirect-select-page').check();
  page.once('dialog', dialog => dialog.accept());
  const removed = page.waitForResponse(r => new URL(r.url()).pathname === '/admin/redirects' && r.request().method() === 'DELETE');
  const navigation = page.waitForNavigation({waitUntil:'domcontentloaded'});
  await page.getByTestId('redirect-delete-selected').click();
  expect((await removed).status()).toBe(204);
  await navigation;
  await expect(page.getByTestId('redirect-rule-row')).toHaveCount(0);
  expect((await page.request.get(`/${prefix}-first`, {maxRedirects:0})).status()).toBe(404);
});

test('Folio editorial front page keeps unique stories above compact community', async ({ page }) => {
  test.skip(siteTheme !== 'folio');
  for (const width of [1280, 768, 390, 320]) {
    await page.setViewportSize({ width, height: 900 });
    for (const colorScheme of ['light', 'dark'] as const) {
      await page.emulateMedia({ colorScheme, reducedMotion: 'reduce' });
      expect((await page.goto('/'))?.status()).toBe(200);
      await expect(page.locator('main h1')).toHaveCount(1);
      const stories = page.getByTestId('folio-story');
      const slugs = await stories.evaluateAll(nodes => nodes.map(n => n.getAttribute('data-story-slug')));
      expect(slugs.length).toBeGreaterThan(1);
      expect(new Set(slugs).size).toBe(slugs.length);
      expect(slugs.length).toBeLessThanOrEqual(7);
      const recommendations = await page.getByTestId('folio-recommendation').evaluateAll(nodes => nodes.map(n => n.getAttribute('data-story-slug')));
      // Two picks are guaranteed; up to two more only fill height the lead story leaves beside them.
      await expect(page.locator('.journal-front-secondary > [data-testid="folio-recommendation"]')).toHaveCount(2);
      expect(recommendations.length).toBeGreaterThanOrEqual(2);
      expect(recommendations.length).toBeLessThanOrEqual(4);
      expect(new Set(recommendations).size).toBe(recommendations.length);
      expect(recommendations).not.toContain(slugs[0]);
      expect(await page.getByTestId('folio-latest').getByTestId('folio-story').count()).toBe(slugs.length - 1);
      const front = await page.getByTestId('folio-frontpage').boundingBox();
      const community = await page.getByTestId('folio-community').boundingBox();
      expect(community!.y).toBeGreaterThan(front!.y + front!.height);
      const columns = await page.getByTestId('folio-frontpage').evaluate(el => getComputedStyle(el).gridTemplateColumns.split(' ').length);
      expect(columns).toBe(width >= 768 ? 2 : 1);
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width + 1);
    }
  }
  await page.getByTestId('folio-frontpage').locator('h2 a').first().click();
  await expect(page.getByTestId('site-article')).toBeVisible();
  await page.goto(`/${articleSlug}`);
  await expect(page.getByTestId('article-toc')).toHaveCount(0);
  for (const link of await page.locator('.sibling-nav a').all()) {
    await expect(link.locator('.sibling-title')).not.toBeEmpty();
  }
  await page.goto('/visual-long-article');
  const toc = page.getByTestId('article-toc').locator('details');
  await expect(toc).not.toHaveAttribute('open');
  await toc.locator('summary').click();
  await expect(toc).toHaveAttribute('open', '');
  await expect(toc.locator('a')).toHaveCount(3);
  await expect(page.locator('.reading-content pre')).toHaveCSS('background-color', 'rgb(34, 39, 46)');
  await page.goto('/visual-page');
  await expect(page.getByTestId('comment-sign-in')).toBeVisible();
  await expect(page.getByTestId('comment-register')).toBeVisible();
  expect((await page.getByTestId('comment-sign-in').boundingBox())!.height).toBeGreaterThanOrEqual(44);
});

test('modern admin drawer traps focus, closes predictably and preserves appearance', async ({ page }) => {
  test.skip(!adminEmail, 'Requires isolated administrator.');
  await page.setViewportSize({ width: 390, height: 844 });
  await signIn(page);
  await page.goto('/admin/users');
  const sidebar = page.getByTestId('admin-sidebar');
  const toggle = page.getByTestId('admin-nav-toggle');
  await expect(sidebar).toBeHidden();
  await expect(page.locator('#admin-workspace')).not.toHaveAttribute('inert');
  await toggle.click();
  await expect(sidebar).toHaveAttribute('aria-modal', 'true');
  await expect(page.locator('#admin-workspace')).toHaveAttribute('inert', '');
  await expect(page.getByTestId('admin-nav-close')).toBeFocused();
  await sidebar.locator('button[type="submit"]').focus();
  await page.keyboard.press('Tab');
  await expect(sidebar.locator('.admin-logo')).toBeFocused();
  await page.keyboard.press('Shift+Tab');
  await expect(sidebar.locator('button[type="submit"]')).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(sidebar).toBeHidden();
  await expect(toggle).toBeFocused();
  await toggle.click();
  await page.locator('.sidebar-backdrop').click({ position: { x: 380, y: 400 } });
  await expect(sidebar).toBeHidden();
  await toggle.click();
  await page.getByTestId('admin-nav-providers').click();
  await expect(page).toHaveURL(/\/admin\/auth\/providers$/);
  await expect(sidebar).toBeHidden();
  await page.setViewportSize({ width: 1366, height: 900 });
  await expect(sidebar).toBeVisible();
  await expect(sidebar).not.toHaveAttribute('inert');
  await expect(page.getByTestId('admin-nav-providers')).toHaveAttribute('aria-current', 'page');
  await page.goto('/admin/users');
  await page.evaluate(() => { localStorage.setItem('solitudes_theme', 'light'); });
  await page.reload();
  await page.getByTestId('admin-theme-toggle').click();
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark');
  await expect(page.getByTestId('admin-theme-toggle')).toHaveAttribute('data-theme-state', 'dark');
  await page.reload();
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark');
  await page.getByTestId('admin-theme-toggle').click();
  await expect(page.getByTestId('admin-theme-toggle')).toHaveAttribute('data-theme-state', 'auto');
  await page.emulateMedia({ colorScheme: 'dark' });
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark');
  await page.getByTestId('admin-theme-toggle').click();
  expect(await page.evaluate(() => localStorage.getItem('solitudes_theme'))).toBe('light');
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'light');
});

test('modern admin page layouts stay usable across desktop tablet and phone', async ({ page }) => {
  test.skip(!adminEmail, 'Requires isolated administrator.');
  test.setTimeout(120000);
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  await signIn(page);
  for (const width of [1920, 1440, 1024, 768, 390]) {
    await page.setViewportSize({ width, height: 900 });
    const edges = new Map<string, {left: number; right: number}>();
    for (const route of ['/admin/', '/admin/articles', '/admin/comments', '/admin/reports', '/admin/reports?status=resolved',
      '/admin/media', '/admin/tags', '/admin/notifications', '/account', '/account/articles', '/following/saved',
      '/account/notifications', '/account/notifications/deliveries',
      '/account/publish', '/account/note', '/admin/users', '/admin/oidc/clients', '/admin/auth/providers', '/admin/audit', '/admin/settings']) {
      expect((await page.goto(route, { waitUntil: 'domcontentloaded' }))?.status(), route).toBe(200);
      await expect(page.locator('main h1')).toHaveCount(1);
      await expect(page.locator('#admin-current-page')).toHaveText(await page.locator('main h1').innerText());
      expect(await page.evaluate(() => document.documentElement.scrollWidth), route + ' at ' + width).toBeLessThanOrEqual(width + 1);
      const workspace = route.startsWith('/admin/') ? '/admin' : '/account';
      const content = page.locator('main > :is(.admin-container, .identity-admin, .account-center, .following-page)');
      const {left, right} = await content.evaluate(node => {
        const box = node.getBoundingClientRect(), style = getComputedStyle(node);
        return {left: box.left + parseFloat(style.paddingLeft), right: box.right - parseFloat(style.paddingRight)};
      });
      const reference = edges.get(workspace);
      if (reference) {
        expect(left, route + ' left edge at ' + width).toBeCloseTo(reference.left, 0);
        expect(right, route + ' right edge at ' + width).toBeCloseTo(reference.right, 0);
      } else {
        if (width === 1920) expect(right - left, workspace + ' content width').toBe((workspace === '/admin' ? 1440 : 1080) - 64);
        edges.set(workspace, {left, right});
      }
      if (route === '/admin/comments' && width >= 1200) {
        const author = await page.locator('.comment-table tbody tr').first().locator('td').nth(3).boundingBox();
        expect(author!.width, 'comment author metadata must not collapse into single-character columns').toBeGreaterThan(150);
      }
      if (width >= 1024) {
        const box = await page.locator('main').boundingBox();
        const nav = await page.getByTestId('admin-sidebar').boundingBox();
        expect(box!.x).toBeGreaterThanOrEqual(nav!.width);
      }
    }
    await expect(page.getByTestId('admin-theme-select').locator('input:checked')).toHaveValue(adminTheme);
  }
  expect(errors).toEqual([]);
});

test('admin theme selection remains available and is saved by the settings form', async ({ page }) => {
  test.skip(!adminEmail, 'Requires isolated administrator.');
  await signIn(page);
  await page.goto('/admin/settings');
  for (const id of ['inputNickname','inputEmail','inputOldPassword','inputNewPassword','inputConfirmPassword']) {
    await expect(page.locator('#'+id)).toHaveCount(0);
  }
  const selector = page.getByTestId('admin-theme-select');
  await expect(selector).toHaveAttribute('role', 'radiogroup');
  const choice = selector.locator(`input[value="${adminTheme}"]`);
  await expect(choice).toBeEnabled();
  await expect(choice).toBeChecked();
  await selector.locator(`label[for="theme-admin-${adminTheme}"]`).click();
  const saved = page.waitForResponse(response => response.url().endsWith('/admin/settings') && response.request().method() === 'POST');
  await page.getByTestId('admin-settings-save').click();
  const response = await saved;
  expect(response.status()).toBe(200);
  expect(response.request().postData()).toContain('name="admin_theme"');
  for (const field of ['nickname','email','old_password','new_password']) {
    expect(response.request().postData()).not.toContain(`name="${field}"`);
  }
  await page.waitForLoadState('domcontentloaded');
  await expect(page.getByTestId('admin-theme-select').locator('input:checked')).toHaveValue(adminTheme);
  await page.reload();
  await expect(page.getByTestId('admin-theme-select').locator('input:checked')).toHaveValue(adminTheme);
  await page.getByTestId('admin-account-nav').click();
  await expect(page).toHaveURL(/\/account$/);
  await expect(page.getByTestId('personal-dashboard')).toBeVisible();
  await page.goto('/account/profile');
  await expect(page.getByTestId('account-profile-nickname')).toBeVisible();
  await page.goto('/account/security');
  await expect(page.getByTestId('account-new-password')).toBeVisible();
});

test('theme settings editor deletes obsolete keys across save and reload', async ({page}) => {
  test.skip(!adminEmail, 'Requires isolated administrator.');
  await signIn(page);
  await page.goto('/admin/settings');
  const editor = page.locator('#inputThemeConfig');
  const original = await editor.inputValue();
  const save = async () => {
    const navigation = page.waitForNavigation({waitUntil:'domcontentloaded'});
    const response = page.waitForResponse(response => response.url().endsWith('/admin/settings') && response.request().method() === 'POST');
    await page.getByTestId('admin-settings-save').click();
    expect((await response).status()).toBe(200);
    await navigation;
    await expect(editor).toBeVisible();
  };
  await editor.fill(original+'\nastro-paper.customcode: obsolete-theme-marker\ncustom.retained: retained-setting-marker\n');
  await save();
  await expect(editor).toHaveValue(/astro-paper\.customcode: obsolete-theme-marker/);
  await editor.fill((await editor.inputValue()).replace(/^astro-paper\.customcode:.*\n?/m,''));
  await save();
  await page.reload();
  await expect(editor).not.toHaveValue(/astro-paper/);
  await expect(editor).toHaveValue(/custom\.retained: retained-setting-marker/);
  // Restore the original settings so other browser cases keep their fixtures.
  await editor.fill(original);
  await save();
  await expect(editor).not.toHaveValue(/retained-setting-marker|obsolete-theme-marker/);
});

test('site and admin themes use the same accessible screenshot cards', async ({page}) => {
  test.skip(!adminEmail, 'Requires isolated administrator.');
  await signIn(page);
  if (process.env.SOLITUDES_CAPTURE_ADMIN_THEME === '1' && siteTheme === 'cactus') {
    await page.setViewportSize({width:1440,height:900});
    await page.goto('/admin/', {waitUntil:'networkidle'});
    await page.screenshot({path:path.resolve('../resource/themes/admin/default/screenshot.png'),animations:'disabled'});
  }
  await page.goto('/admin/settings');
  for (const kind of ['site','admin']) {
    const picker=page.getByTestId(`${kind}-theme-select`);
    await expect(picker).toHaveAttribute('role','radiogroup');
    expect(await picker.getByTestId('theme-card').count()).toBeGreaterThan(0);
    await expect(picker.locator('input:checked')).toHaveCount(1);
    for (const card of await picker.getByTestId('theme-card').all()) {
      await expect(card.locator('.theme-name')).not.toBeEmpty();
      await expect(card.locator('.theme-description')).not.toBeEmpty();
      await expect(card.locator('.theme-version')).not.toBeEmpty();
      await expect(card.locator('.theme-author')).not.toBeEmpty();
      await expect(card.getByTestId('theme-preview')).toHaveAttribute('src',new RegExp(`/admin/theme/preview/${kind}/`));
      await expect.poll(()=>card.getByTestId('theme-preview').evaluate((img:HTMLImageElement)=>img.naturalWidth)).toBeGreaterThan(0);
    }
  }
  const site=page.getByTestId('site-theme-select');
  const selected=site.locator('input:checked');
  const original=await selected.inputValue();
  await selected.focus();
  await page.keyboard.press('ArrowRight');
  await expect(site.locator('input:checked')).not.toHaveValue(original);
  await expect(page.getByTestId('admin-theme-select').locator('input:checked')).toHaveValue(adminTheme);
  await page.keyboard.press('ArrowLeft');
  await expect(site.locator('input:checked')).toHaveValue(original);
  // Missing screenshots use a local fallback, never an external image service.
  await page.route('**/admin/theme/preview/admin/**',route=>route.fulfill({status:404,body:''}));
  page.on('dialog',dialog=>dialog.accept());
  await page.reload();
  const admin=page.getByTestId('admin-theme-select');
  await expect(admin.getByTestId('theme-preview')).toBeHidden();
  await expect(admin.locator('.theme-preview-fallback')).toBeVisible();
  await page.unroute('**/admin/theme/preview/admin/**');
  await page.reload();
  for (const width of [1440,768,390]) {
    await page.setViewportSize({width,height:900});
    for (const appearance of ['light','dark']) {
      await page.evaluate(mode=>{
        localStorage.setItem('solitudes_theme',mode);
        document.documentElement.dataset.theme=mode;
      },appearance);
      expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width+1);
      if(process.env.SOLITUDES_THEME_SCREENSHOTS) {
        for (const kind of ['site','admin']) await page.locator(`[data-theme-kind="${kind}"]`).screenshot({path:path.join(process.env.SOLITUDES_THEME_SCREENSHOTS,`${siteTheme}-${kind}-${width}-${appearance}.png`),animations:'disabled'});
      }
    }
  }
});

test('modern admin navigation respects editor and reader roles', async ({ page }) => {
  test.skip(!editorEmail || !readerEmail, 'Requires isolated roles.');
  await useRealEditor(page);
  await signIn(page, editorEmail!, readerPassword!);
  await expect(page.locator('a[href^="/admin"]')).toHaveCount(0);
  await page.getByTestId('account-manage-articles').click();
  await expect(page).toHaveURL(/\/account\/articles$/);
  await expect(page.getByTestId('personal-navigation')).toBeVisible();
  await expect(page.getByTestId('admin-nav-identity-menu')).toHaveCount(0);
  await page.locator('#admin-navigation a[href="/account/note"]').click();
  await waitForEditor(page);
  await page.evaluate(() => eval('vditor.setValue("Written from my personal workspace")'));
  page.once('dialog', dialog => dialog.accept());
  const publish = page.waitForResponse(response => new URL(response.url()).pathname === '/account/publish' && response.request().method() === 'POST');
  await page.getByTestId('note-publish-submit').click();
  expect((await publish).ok()).toBe(true);
  await expect(page.getByTestId('site-article')).toContainText('Written from my personal workspace');
  const edit = page.getByTestId('article-edit-link');
  await expect(edit).toHaveAttribute('href', /^\/account\/publish\?id=.+/);
  const editURL = (await edit.getAttribute('href'))!;
  await edit.click();
  await waitForEditor(page);
  await expect.poll(() => page.evaluate(() => eval('vditor.getValue()'))).toContain('Written from my personal workspace');
  await page.goto('/account/articles');
  const row = page.locator('tbody tr').filter({has: page.locator('a[href="' + editURL + '"]')});
  await expect(row).toHaveCount(1);
  page.once('dialog', dialog => dialog.accept());
  const deletion = page.waitForResponse(response => new URL(response.url()).pathname === '/account/articles' && response.request().method() === 'DELETE');
  await row.getByTestId('article-delete').click();
  expect((await deletion).ok()).toBe(true);
  await expect(row).toHaveCount(0);
  await page.locator('#admin-navigation a[href="/account/publish"]').click();
  await waitForEditor(page);
  for (const path of ['/admin', '/admin/articles', '/admin/note', '/admin/publish', '/admin/api/polls']) {
    expect((await page.request.get(path)).status(), path).toBe(403);
  }
  await page.goto('/account');
  await page.getByTestId('account-logout').click();
  await signIn(page, readerEmail!, readerPassword!);
  expect((await page.goto('/admin/users'))?.status()).toBe(403);
  await expect(page.locator('.sidebar-compose')).toHaveCount(0);
  await expect(page.getByTestId('admin-nav-identity-menu')).toHaveCount(0);
});

test.describe('Chinese administration', () => {
test.use({ locale: 'zh-CN' });
test('modern admin localization and active navigation follow each request', async ({ page }) => {
  test.skip(!adminEmail, 'Requires isolated administrator.');
  await signIn(page);
  for (const route of ['/admin', '/admin/users', '/admin/articles', '/admin/comments']) {
    const response = await page.goto(route);
    expect(response?.status()).toBe(200);
    expect((await response!.request().allHeaders())['accept-language']).toContain('zh');
    expect(await response!.text()).toContain('<html lang="zh"');
    await expect(page.locator('html')).toHaveAttribute('lang', 'zh');
    await expect(page.locator('#admin-navigation [aria-current="page"]')).toHaveAttribute('href', route);
  }
});
});

test('modern admin comments resolve registered authors without a guest nickname snapshot', async ({ page }) => {
  test.skip(!adminEmail, 'Requires isolated comments and accounts.');
  await signIn(page);
  await page.goto('/admin/comments');
  for (const [prefix, name, email] of [
    ['Admin note reply:', 'Browser Admin', adminEmail],
    ['Editor note reply:', 'Browser Editor', editorEmail],
    ['Member note reply:', 'Browser Reader', readerEmail],
  ]) {
    // Every site theme runs against one database, so the cases of earlier
    // themes add newer comments: look further than the first page for the fixture.
    const row = page.locator('.comment-table tbody tr').filter({ hasText: prefix! });
    await page.goto('/admin/comments');
    for (let pageNumber = 2; pageNumber <= 20 && await row.count() === 0; pageNumber++) {
      await page.goto('/admin/comments?status=all&page=' + pageNumber);
    }
    await expect(row.getByTestId('admin-comment-author')).toHaveText(name!);
    await expect(row).toContainText(email!);
    await expect(row.getByTestId('admin-comment-author')).toHaveAttribute('href', /^\/admin\/users\/[^/]+$/);
  }
});

test('public metadata is canonical and private drafts cannot be indexed or cached', async ({ page }) => {
  await page.goto('/?utm_source=seo-check', { waitUntil: 'domcontentloaded' });
  // Custom home HTML and Markdown notes can contain their own headings.
  // Check the site-owned page title, without imposing limits on user content.
  await expect(page.locator(siteTheme === 'folio' ? '.journal-masthead h1' : 'main > h1')).toHaveCount(1);
  await expect(page.locator('link[rel="canonical"]')).toHaveAttribute('href', /^https:\/\/[^/?]+\/$/);
  const structuredData = await page.locator('script[type="application/ld+json"]').allTextContents();
  expect(structuredData.length).toBeGreaterThan(0);
  for (const entry of structuredData) expect(() => JSON.parse(entry)).not.toThrow();
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.goto('/posts/', { waitUntil: 'domcontentloaded' });
  const postList = page.locator(siteTheme === 'folio' ? '.year-group .article-list' : '#posts .post-list').first();
  // Cactus is a dated log and Indie a stream of entries: one column each.
  if (siteTheme !== 'folio') await expect(postList).toHaveCSS('display', 'block');
  else expect((await postList.evaluate(node => getComputedStyle(node).gridTemplateColumns)).split(' ')).toHaveLength(2);
  expect(errors, 'single-page archive must not bind a missing pagination button').toEqual([]);
  await page.goto('/search/?w=article', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('.search-result-list li').first()).toBeVisible();
  {
    // Search is ranked output in both themes: one reading sequence, never a
    // two-column grid whose order zig-zags.
    const results = page.locator('.search-result-list li');
    const first = (await results.nth(0).boundingBox())!;
    const second = (await results.nth(1).boundingBox())!;
    expect(second.y).toBeGreaterThanOrEqual(first.y + first.height);
    expect(Math.abs(second.x - first.x)).toBeLessThan(1);
    if (siteTheme === 'indie') {
      // The results inherited the prose list indent (".content ul") and sat
      // 1.5em right of the search field and the page title.
      const field = (await page.locator('#main-content form input[type="search"], #main-content form input[name="w"]').first().boundingBox())!;
      expect(Math.abs(first.x - field.x), 'results line up with the search field').toBeLessThan(1);
    }
  }
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute('content', 'noindex');
  await page.goto('/visual-editor-post', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('meta[property="article:author"]')).toHaveAttribute('content', /^https:\/\/[^/]+\/users\/[^/]+$/);
  for (const width of [768, 390]) {
    await page.setViewportSize({ width, height: 900 });
    for (const route of ['/', '/readers/']) {
      await page.goto(route, { waitUntil: 'domcontentloaded' });
      expect(await page.evaluate(() => document.documentElement.scrollWidth), `${route} at ${width}px`).toBeLessThanOrEqual(width + 1);
      if (route === '/readers/' && width === 768) {
        // Folio sets member cards several across; Cactus lists one member to a line.
        expect((await listColumnBottoms(page, '.reader-card')).length, 'tablet roster columns').toBe(siteTheme === 'folio' ? 2 : 1);
        const feed = (await page.locator('.circle-feed').boundingBox())!;
        const members = (await page.locator('.reader-circle-members').boundingBox())!;
        expect(members.y, 'tablet member discovery follows the full-width feed').toBeGreaterThanOrEqual(feed.y + feed.height);
      }
      if (route === '/' && width === 768) {
        if (siteTheme === 'indie') {
          // One column of sections: every section starts at the same edge, one below the other.
          const sections = await page.locator('.home > .home-section').evaluateAll(nodes => nodes.map(node => node.getBoundingClientRect()).map(box => ({x: box.x, top: box.top, bottom: box.bottom})));
          expect(new Set(sections.map(box => Math.round(box.x))).size).toBe(1);
          for (let i = 1; i < sections.length; i++) expect(sections[i]!.top).toBeGreaterThanOrEqual(sections[i - 1]!.bottom);
        } else expect((await page.locator(siteTheme === 'cactus' ? '.home-grid-layout' : '.home-grid').evaluate(node => getComputedStyle(node).gridTemplateColumns)).split(' ')).toHaveLength(2);
      }
    }
  }
  test.skip(!adminEmail || !adminPassword, 'Requires isolated private article and administrator fixtures.');
  expect((await page.request.get('/e2e-private-profile-draft')).status()).toBe(404);
  await signIn(page);
  const privateResponse = await page.goto('/e2e-private-profile-draft', { waitUntil: 'domcontentloaded' });
  expect(privateResponse?.status()).toBe(200);
  expect(privateResponse?.headers()['x-robots-tag']).toBe('noindex, nofollow');
  expect(privateResponse?.headers()['cache-control']).toBe('private, no-store');
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute('content', 'noindex');
  await expect(page.locator('link[rel="canonical"]')).toHaveCount(0);
});

test('guest can find login, registration, and resend controls', async ({ page }) => {
  const login = await page.goto('/login', { waitUntil: 'domcontentloaded' });
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  expect(login?.status()).toBe(200);
  await expect(page.getByTestId('site-auth-page')).toBeVisible();
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute('content', 'noindex');
  for (const route of ['/admin/login', '/admin/register', '/admin/verify-email', '/admin/resend-verification']) {
    expect((await page.request.get(route, { maxRedirects: 0 })).status(), `GET ${route}`).toBe(404);
    expect((await page.request.post(route, {
      headers: { Origin: new URL(page.url()).origin }, maxRedirects: 0,
      form: { email: 'unused@example.test', password: 'not-a-password' },
    })).status(), `POST ${route}`).toBe(404);
  }
  await expect(page.getByTestId('oidc-application-info')).toHaveCount(0);
  for (const id of ['auth-login-form', 'auth-email', 'auth-password', 'auth-captcha', 'auth-submit']) {
    await expect(page.getByTestId(id)).toBeVisible();
  }
  await page.goto('/login?return_to=' + encodeURIComponent('/oidc/consent?authRequestID=not-a-real-request'));
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  await expect(page.getByTestId('oidc-application-info')).toHaveCount(0);
  await page.getByTestId('auth-register-link').click();
  await expect(page).toHaveURL(/\/register\?return_to=/);
  await expect(page.getByTestId('register-reader-circle-notice')).toBeVisible();
  expect(new URL(page.url()).searchParams.get('return_to')).toBe('/oidc/consent?authRequestID=not-a-real-request');
  await expect(page.locator('input[name="return_to"]').first()).toHaveValue('/oidc/consent?authRequestID=not-a-real-request');
  await expect(page.getByTestId('site-auth-page')).toBeVisible();
  await page.locator('.auth-resend summary').click();
  for (const id of ['register-form', 'register-email', 'register-nickname', 'register-password',
    'register-captcha', 'register-submit', 'resend-form', 'resend-email', 'resend-captcha', 'resend-submit']) {
    await expect(page.getByTestId(id)).toBeVisible();
  }
});

test('registration delivers a verification email before a new reader can sign in', async ({ page }) => {
  test.skip(!adminEmail || !oidcRedirectURI, 'Requires the in-process SMTP catcher and isolated browser server.');
  const email = `new-reader-${siteTheme}-${adminTheme}-${Date.now()}@example.com`;
  const nickname = `New Browser Reader ${siteTheme}-${adminTheme}`;
  const password = 'browser-registration-password';
  await page.goto('/register?return_to=%2Faccount', { waitUntil: 'domcontentloaded' });
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  await page.getByTestId('register-email').fill(email);
  await page.getByTestId('register-nickname').fill(nickname);
  await page.getByTestId('register-password').fill(password);
  await page.getByTestId('register-captcha').fill('0');
  await expect(page.locator('input[name="captchaId"]').first()).not.toHaveValue('');
  const registered = page.waitForResponse(response => response.url().endsWith('/register') && response.request().method() === 'POST');
  await page.getByTestId('register-submit').click();
  expect((await registered).status()).toBe(202);
  await page.goto('/login', { waitUntil: 'domcontentloaded' });
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  await page.getByTestId('auth-email').fill(email);
  await page.getByTestId('auth-password').fill(password);
  await page.getByTestId('auth-captcha').fill('0');
  await expect(page.locator('input[name="captchaId"]')).not.toHaveValue('');
  const denied = page.waitForResponse(response => response.url().endsWith('/login') && response.request().method() === 'POST');
  await page.getByTestId('auth-submit').click();
  const deniedResponse = await denied;
  expect(deniedResponse.status()).toBe(403);
  let link = '';
  await expect.poll(async () => {
    const response = await page.request.get('/__e2e/verification-mail');
    if (response.status() === 200) link = await response.text();
    return link;
  }).toMatch(/^http:\/\/localhost:\d+\/verify-email\?token=[a-f0-9]{64}&return_to=%2Faccount$/);
  await page.goto(link, { waitUntil: 'domcontentloaded' });
  await expect(page).toHaveURL(/\/login\?verified=1&return_to=%2Faccount$/);
  await signIn(page, email, password, /\/account(?:\?|$)/);
  await expect(page.getByTestId('account-logout')).toBeVisible();
  await page.goto('/account/profile');
  await expect(page.getByTestId('account-directory-listed')).toBeChecked();
  await page.goto('/readers/', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('reader-circle-latest').filter({ has: page.getByRole('link', { name: nickname, exact: true }) })).toHaveCount(1);
  await expect(page.locator('body')).not.toContainText(email);
  await page.goto('/account', { waitUntil: 'domcontentloaded' });
  const ownerProfile = await page.getByTestId('account-public-profile').getAttribute('href');
  const emptyProfile = await page.request.get(ownerProfile!);
  expect(emptyProfile.headers()['x-robots-tag']).toBe('noindex, follow');
  await page.goto(ownerProfile!, { waitUntil: 'domcontentloaded' });
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute('content', 'noindex');
  await expect(page.locator('link[rel="canonical"]')).toHaveCount(0);
  await page.goto('/account/profile', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('account-profile-bio').fill('An introduction, but no public activity yet.');
  await page.getByTestId('account-profile-save').click();
  await page.goto(ownerProfile!, { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('public-profile-bio')).toContainText('An introduction');
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute('content', 'noindex');
  await page.goto('/account/security', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('account-oidc-clients').click();
  const invalidHomepage = await page.request.post('/account/oidc/clients', {
    headers: { Origin: new URL(page.url()).origin }, maxRedirects: 0,
    form: { name: 'Unsafe app', homepage_url: 'javascript:alert(1)', redirect_uris: oidcRedirectURI! },
  });
  expect(invalidHomepage.status()).toBe(400);
  const invalidLogout = await page.request.post('/account/oidc/clients', {
    headers: { Origin: new URL(page.url()).origin }, maxRedirects: 0,
    form: { name: 'Unsafe logout', homepage_url: 'https://reader.example.test/', redirect_uris: oidcRedirectURI!,
      post_logout_uris: 'https://reader.example.test/logout#fragment' },
  });
  expect(invalidLogout.status()).toBe(400);
  if (await page.locator('.client-create:not([open]) > summary').count()) await page.locator('.client-create > summary').click();
  await page.getByTestId('oidc-client-name').fill('New reader application');
  await page.getByTestId('oidc-client-description').fill('Use the blog identity to read articles');
  await page.getByTestId('oidc-client-homepage').fill('https://reader.example.test/app');
  await page.getByTestId('oidc-client-redirects').fill(oidcRedirectURI!);
  await page.getByTestId('oidc-client-logout-uris').fill('https://reader.example.test/signed-out');
  await page.getByTestId('oidc-client-public').check();
  await page.getByTestId('oidc-client-submit').click();
  const newClientID = (await page.getByTestId('oidc-created-id').textContent())!;
  expect(newClientID).toBeTruthy();

  await page.goto('/account');
  await page.getByTestId('account-logout').click();
  const verifier = 'v'.repeat(64);
  const query = new URLSearchParams({ client_id: newClientID, redirect_uri: oidcRedirectURI!,
    response_type: 'code', scope: 'openid email', state: 'new-reader',
    code_challenge: createHash('sha256').update(verifier).digest('base64url'), code_challenge_method: 'S256' });
  await page.goto('/authorize?' + query);
  await expect(page).toHaveURL(/\/login\?return_to=/);
  expect((await page.request.get(page.url())).headers()['cache-control']).toContain('no-store');
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  await expect(page.getByTestId('oidc-application-name')).toHaveText('New reader application');
  await expect(page.getByTestId('oidc-application-description')).toContainText('Use the blog identity');
  await expect(page.getByTestId('oidc-application-owner')).toHaveAttribute('href', ownerProfile!);
  await expect(page.getByTestId('oidc-application-homepage')).toHaveAttribute('href', externalLink('https://reader.example.test/app'));
  await expect(page.getByTestId('oidc-application-owner')).toHaveAttribute('target', '_blank');
  await expect(page.getByTestId('oidc-application-homepage')).toHaveAttribute('rel', /noopener noreferrer/);
  await page.getByTestId('auth-email').fill(email);
  await page.getByTestId('auth-password').fill(password);
  await page.getByTestId('auth-captcha').fill('0');
  await expect(page.locator('input[name="captchaId"]')).not.toHaveValue('');
  await page.getByTestId('auth-submit').click();
  await expect(page).toHaveURL(/\/oidc\/consent\?/);
  expect((await page.request.get(page.url())).headers()['cache-control']).toContain('no-store');
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  await expect(page.getByTestId('oidc-application-owner')).toHaveAttribute('href', ownerProfile!);
  await expect(page.getByTestId('oidc-application-homepage')).toHaveAttribute('href', externalLink('https://reader.example.test/app'));
  await expect(page.getByTestId('oidc-requested-scopes')).toContainText('Verify your blog identity');
  await page.getByTestId('oidc-consent-allow').click();
  const code = new URL(page.url()).searchParams.get('code');
  expect(code).toBeTruthy();
  const token = await page.request.post('/oauth/token', { form: {
    grant_type: 'authorization_code', client_id: newClientID, redirect_uri: oidcRedirectURI!,
    code: code!, code_verifier: verifier,
  } });
  expect(token.status()).toBe(200);
  const userInfo = await page.request.get('/userinfo', {
    headers: { Authorization: `Bearer ${(await token.json()).access_token}` },
  });
  expect((await userInfo.json()).email).toBe(email);
});

test('site navigation and search form work in both site themes', async ({ page }) => {
  const home = await page.goto('/', { waitUntil: 'domcontentloaded' });
  expect(home?.status()).toBe(200);
  await expect(page.locator('footer')).not.toContainText('_BuildVersion_');
  await expect(page.getByTestId('site-account-nav')).toHaveAttribute('href', '/login');
  if (siteTheme === 'folio') await expect(page.getByTestId('site-account-nav-mobile')).toHaveAttribute('href', '/login');
  // The front page intentionally contains a bounded, newest-first selection;
  // publishing another fixture may push the original story into the archive.
  await expect(page.locator(siteTheme === 'folio' ? '[data-testid="folio-story"]' : '.home-articles-section .post-title-row').first()).toBeVisible();
  await expect(page.locator(`link[href*="/static/site/${siteTheme}/"]`).first()).toHaveCount(1);
  for (const route of ['/posts/', '/books/', '/tags/']) {
    expect((await page.goto(route, { waitUntil: 'domcontentloaded' }))?.status()).toBe(200);
  }
  await page.goto('/search/', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('site-search-input').fill('Solitudes');
  await page.getByTestId('site-search-submit').click();
  await expect(page).toHaveURL(/\/search\/\?w=Solitudes/);
  await expect(page.getByTestId('site-search-input')).toHaveValue('Solitudes');
  if (siteTheme === 'cactus') {
    // The archive offers search in its header.
    await page.setViewportSize({ width: 1280, height: 800 });
    await page.goto('/posts/', { waitUntil: 'domcontentloaded' });
    await page.getByTestId('header-search-input').fill('Solitudes');
    await page.getByTestId('header-search-submit').click();
    await expect(page).toHaveURL(/\/search\/\?w=Solitudes/);
    await expect(page.getByTestId('site-search-input')).toHaveValue('Solitudes');
    // The search page has its own form and does not repeat the field.
    await expect(page.getByTestId('header-search-input')).toHaveCount(0);
  }
  expect((await page.goto('/does-not-exist-for-e2e', { waitUntil: 'domcontentloaded' }))?.status()).toBe(404);
});

test('public pages load local assets without script errors and redirect safely', async ({ page }) => {
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  for (const route of ['/', '/posts/', '/books/', '/tags/', '/search/', '/visual-page', '/does-not-exist-for-e2e']) {
    const response = await page.goto(route, { waitUntil: 'load' });
    expect(response?.status()).toBe(route.includes('does-not-exist') ? 404 : 200);
    await expect(page.locator('#main-content')).toBeVisible();
    const assets = await page.locator('link[rel="stylesheet"][href^="/static/"], script[src^="/static/"]').evaluateAll(nodes =>
      nodes.map(node => node.getAttribute('href') || node.getAttribute('src')!)
    );
    expect(assets.length).toBeGreaterThan(0);
    for (const asset of assets) expect((await page.request.get(asset)).status(), asset).toBe(200);
  }
  // Icons, social cards and structured data all point at these two paths; a
  // theme without its own files answered 404 on a fresh installation.
  for (const [icon, type] of [['/logo.png', /^image\/png/], ['/favicon.ico', /icon/]] as const) {
    const response = await page.request.get(icon);
    expect(response.status(), icon).toBe(200);
    expect(response.headers()['content-type'], icon).toMatch(type);
    expect((await response.body()).length, icon).toBeGreaterThan(200);
  }
  // Keep the external target local to the test: do not navigate to another site.
  const target = 'https://external.example.test/read?from=blog';
  await page.goto('/r/go?url=' + Buffer.from(target).toString('base64url'));
  await expect(page.locator('#continue-link')).toHaveAttribute('href', target);
  await expect(page.locator('#target-url')).toHaveText(target);
  await page.goto('/r/go?url=' + Buffer.from('javascript:alert(1)').toString('base64url'));
  await expect(page.locator('#continue-link')).toHaveCount(0);
  await expect(page.locator('#redirect-container')).toContainText('Invalid URL');
  expect((await page.goto('/r/go'))?.status()).toBe(400);
  await expect(page.locator('body')).toHaveText('Missing url parameter');
  expect(errors).toEqual([]);
});

test('front account entry remains reachable on mobile', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  if (siteTheme === 'folio') {
    await page.locator('#folio-menu-toggle').click();
    await page.getByTestId('site-account-nav-mobile').click();
  } else if (siteTheme === 'indie') {
    // The section band wraps instead of folding behind a menu button.
    await expect(page.getByTestId('site-account-nav')).toBeInViewport();
    await page.getByTestId('site-account-nav').click();
  } else {
    await page.locator('#cactus-navigation .icon button').click();
    await page.getByTestId('site-account-nav').click();
  }
  await expect(page).toHaveURL(/\/login$/);
  if (siteTheme === 'cactus' && articleSlug) {
    await page.goto('/' + articleSlug, { waitUntil: 'domcontentloaded' });
    await page.locator('#menu-footer').click();
    await expect(page.getByTestId('site-account-nav-mobile')).toBeVisible();
    await expect(page.locator('#menu-footer')).toHaveAttribute('aria-expanded', 'true');
  }
});

test('post listings remain visible when motion is disabled', async ({ page }) => {
  test.skip(!articleTitle, 'Requires isolated article fixture.');
  await page.addInitScript(() => {
    const style = document.createElement('style');
    style.textContent = '*, *::before, *::after { animation: none !important; transition: none !important; }';
    document.addEventListener('DOMContentLoaded', () => document.head.append(style), { once: true });
  });
  for (const route of ['/', '/posts/']) {
    await page.goto(route, { waitUntil: 'domcontentloaded' });
    const article = route === '/' ? page.locator(siteTheme === 'folio' ? '[data-testid="folio-story"]' : '.home-articles-section .post-title-row').first() : page.getByText(articleTitle!, { exact: true }).first();
    await expect(article).toBeVisible();
    if (siteTheme === 'folio') {
      await expect(page.locator('.article-list-item').first()).toHaveCSS('opacity', '1');
    }
  }
});

test('mobile admin tables expose actions without horizontal page overflow', async ({ page }) => {
  test.skip(!adminEmail || !adminPassword, 'Requires isolated admin fixture.');
  await page.setViewportSize({ width: 390, height: 844 });
  await signIn(page);
  for (const [route, action] of [['/admin/articles', 'article-edit'], ['/admin/users', 'user-role-save']] as const) {
    await page.goto(route, { waitUntil: 'domcontentloaded' });
    await expect(page.getByTestId(action).first()).toBeVisible();
    const width = await page.evaluate(() => document.documentElement.scrollWidth);
    expect(width, `${adminTheme} ${route} has horizontal overflow`).toBeLessThanOrEqual(394);
    const box = await page.getByTestId(action).first().boundingBox();
    expect(box!.x + box!.width).toBeLessThanOrEqual(390);
  }
  await page.goto('/admin/articles', { waitUntil: 'domcontentloaded' });
  const toggle = page.locator('.admin-mobile-toggle');
  await toggle.click();
  const nav = page.locator('#admin-navigation');
  await expect(nav).toBeVisible();
  await expect(nav).toHaveCSS('background-color', /^(?!rgba\(0, 0, 0, 0\))[^\n]+$/);
  if (adminTheme === 'default') await expect(page.getByTestId('admin-account-nav')).toBeVisible();
});

test('restricted pages explain access and return each role to a reachable destination', async ({ page }) => {
  test.skip(!editorEmail || !readerEmail || !readerPassword, 'Requires isolated roles.');
  await signIn(page, editorEmail!, readerPassword!);
  expect((await page.goto('/admin/users', { waitUntil: 'domcontentloaded' }))?.status()).toBe(403);
  await expect(page.locator('body')).toContainText('403 Access denied');
  await expect(page.locator('body')).not.toContainText('administrator required');
  await expect(page.getByTestId('error-recovery-link')).toHaveAttribute('href', '/account');
  await page.getByTestId('error-recovery-link').click();
  await expect(page).toHaveURL(/\/account$/);
  await page.goto('/account', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('account-logout').click();

  await signIn(page, readerEmail!, readerPassword!, /\/account/);
  expect((await page.goto('/account/publish', { waitUntil: 'domcontentloaded' }))?.status()).toBe(403);
  await expect(page.locator('body')).toContainText('403 Access denied');
  await expect(page.getByTestId('error-recovery-link')).toHaveAttribute('href', '/account');
  await page.getByTestId('error-recovery-link').click();
  await expect(page).toHaveURL(/\/account$/);
});

test('article and page editing affordances match the server authorization for all roles', async ({ page }) => {
  test.skip(!articleSlug || !editorEmail || !readerEmail || !readerPassword || !adminEmail,
    'Requires isolated admin, editor, and reader fixtures.');
  const edit = page.locator('[data-testid="article-edit-link"], [data-testid="page-edit-link"]');
  for (const slug of [articleSlug!, 'visual-editor-post', 'visual-page']) {
    await page.goto('/' + slug, { waitUntil: 'domcontentloaded' });
    await expect(edit).toHaveCount(0);
  }

  await signIn(page, readerEmail!, readerPassword!);
  for (const slug of [articleSlug!, 'visual-editor-post', 'visual-page']) {
    await page.goto('/' + slug, { waitUntil: 'domcontentloaded' });
    await expect(edit).toHaveCount(0);
  }
  await page.goto('/account');
  await page.getByTestId('account-logout').click();

  await signIn(page, editorEmail!, readerPassword!);
  for (const slug of [articleSlug!, 'visual-page']) {
    await page.goto('/' + slug, { waitUntil: 'domcontentloaded' });
    await expect(edit).toHaveCount(0);
  }
  await page.goto('/visual-editor-post', { waitUntil: 'domcontentloaded' });
  await expect(edit).toBeVisible();
  const ownEditURL = await edit.getAttribute('href');
  expect(ownEditURL).toMatch(/^\/account\/publish\?id=/);
  expect((await page.goto(ownEditURL!, { waitUntil: 'domcontentloaded' }))?.status()).toBe(200);
  await page.goto('/account');
  await page.getByTestId('account-logout').click();

  await signIn(page);
  for (const slug of [articleSlug!, 'visual-editor-post', 'visual-page']) {
    await page.goto('/' + slug, { waitUntil: 'domcontentloaded' });
    await expect(edit).toBeVisible();
  }
});

test('account identity separates name, email and translated role on narrow screens', async ({ page }) => {
  test.skip(!adminEmail || !editorEmail || !readerEmail || !readerPassword,
    'Requires isolated admin, editor and member accounts.');
  await page.setViewportSize({ width: 390, height: 844 });
  for (const [email, label] of [[readerEmail!, 'User'], [editorEmail!, 'Editor'], [adminEmail!, 'Administrator']] as const) {
    await signIn(page, email, email === adminEmail ? adminPassword! : readerPassword!);
    await page.goto('/account', { waitUntil: 'domcontentloaded' });
    await expect(page.getByTestId('account-role')).toHaveText(label);
    await expect(page.locator('.account-summary-email')).toHaveText(email);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(394);
    await page.getByTestId('account-logout').click();
  }
});

test('Cactus shows each reader avatar beside the name on the home page and in the directory', async ({ page }) => {
  test.skip(siteTheme !== 'cactus');
  for (const width of [1440, 320]) {
    await page.setViewportSize({ width, height: 900 });
    for (const route of ['/', '/readers/']) {
      await page.goto(route, { waitUntil: 'domcontentloaded' });
      const rows = await page.getByTestId('reader-circle-member').evaluateAll(links => links.map(link => {
        const avatar = link.closest('li')!.querySelector('img');
        if (!avatar) throw new Error('Missing avatar for ' + link.textContent);
        const face = avatar.getBoundingClientRect(), name = link.getBoundingClientRect();
        return { path: link.getAttribute('href')!, source: avatar.src, width: face.width, height: face.height,
          gap: name.left - face.right, offset: Math.abs(face.top + face.height / 2 - name.top - name.height / 2) };
      }));
      expect(rows.length).toBeGreaterThan(0);
      for (const row of rows) {
        expect(row).toMatchObject({ width: 24, height: 24 });
        if (row.path === readerProfile) expect(row.source).toBe('https://api.dicebear.com/9.x/lorelei/svg?seed=' + process.env.E2E_READER_ID);
        if (row.path.startsWith('/users/')) expect(row.source).toBe('https://api.dicebear.com/9.x/lorelei/svg?seed=' + row.path.slice(7));
        expect(row.gap).toBeGreaterThan(0);
        expect(row.offset).toBeLessThan(1);
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    }
  }
});

test('home reader names flow at natural widths and truncate without wrapping role badges', async ({ browser }) => {
  const names = ['这是一位昵称很长很长的读者也喜欢读书交流', 'AnExtremelyLongUnbrokenReaderNickname', 'A reader with a very long display name 🌱'].map(name=>name.repeat(4));
  for (const language of ['zh-CN', 'en']) {
    const context = await browser.newContext({locale:language,baseURL:process.env.E2E_BASE_URL || 'http://localhost:8080'});
    const page = await context.newPage();
    try {
    for (const width of [320,390,768,1280]) {
      await page.setViewportSize({width,height:900});
      expect((await page.goto('/', {waitUntil:'domcontentloaded'}))?.status()).toBe(200);
      const links = page.getByTestId('reader-circle-member');
      expect(await links.count()).toBeGreaterThan(0);
      // Only authors and administrators carry a label; registered readers,
      // nearly everyone, used to read "Member" on every name.
      await expect(page.locator('.reader-home-list .role-user')).toHaveCount(0);
      await expect(page.locator('.reader-home-list .comment-role').first()).toHaveText(language==='zh-CN' ? /管理员|编辑/ : /Administrator|Editor/);
      // Stress just the layout with long names; do not mutate shared accounts.
      for (let i=0;i<await links.count();i++) {
        const link=links.nth(i);
        await expect(link).toHaveAttribute('title', (await link.textContent())!);
        await link.evaluate((element,name) => {element.textContent=name; element.setAttribute('title',name);}, names[i%names.length]!);
      }
      const rows=await page.locator('.reader-home-list li').evaluateAll(elements=>elements.map(row=>{
        const link=row.querySelector('a')!;
        const role=row.querySelector('.comment-role');
        const a=link.getBoundingClientRect(), b=(role ?? link).getBoundingClientRect(), r=row.getBoundingClientRect();
        return {nameWidth:a.width,centerDelta:Math.abs((a.top+a.bottom-b.top-b.bottom)/2),
          badgeRight:b.right,rowRight:r.right,overflow:link.scrollWidth>link.clientWidth,
          ellipsis:getComputedStyle(link).textOverflow,shrink:role ? getComputedStyle(role).flexShrink : '0'};
      }));
      for (const row of rows) {
        expect(row.nameWidth).toBeGreaterThan(0);
        expect(row.centerDelta).toBeLessThan(1);
        expect(row.badgeRight).toBeLessThanOrEqual(row.rowRight+1);
        expect(row.overflow).toBe(true);
        expect(row.ellipsis).toBe('ellipsis');
        expect(row.shrink).toBe('0');
      }
      expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width+1);
      // Short names and their badges form compact units, not stretched columns.
      for (let i=0;i<await links.count();i++) {
        const name=['叶','Ada','认真读书也喜欢交流的朋友',names[0]!][i%4]!;
        await links.nth(i).evaluate((element,value)=>{element.textContent=value; element.setAttribute('title',value);},name);
      }
      const list=page.locator('.reader-home-list');
      await expect(list).toHaveCSS('display','flex');
      await expect(list).toHaveCSS('flex-wrap','wrap');
      const compact=await list.locator('li').evaluateAll(elements=>elements.slice(0,2).map(row=>{
        const link=row.querySelector('a')!, badge=row.querySelector('.comment-role');
        const range=document.createRange(); range.selectNodeContents(link);
        const text=range.getBoundingClientRect(), a=link.getBoundingClientRect(), b=(badge ?? link).getBoundingClientRect(), r=row.getBoundingClientRect();
        return {hasBadge:!!badge,textWidth:text.width,nameWidth:a.width,badgeGap:b.x-a.right,rightGap:r.right-b.right,x:r.x,y:r.y,width:r.width};
      }));
      for (const item of compact) {
        expect(Math.abs(item.nameWidth-item.textWidth),'short name is not stretched').toBeLessThan(1);
        if (item.hasBadge) {
          expect(item.badgeGap).toBeGreaterThan(0);
          expect(item.badgeGap).toBeLessThanOrEqual(8);
        }
        expect(Math.abs(item.rightGap),'no trailing empty column').toBeLessThan(1);
      }
      const listWidth=(await list.boundingBox())!.width;
      if (compact.length===2 && compact[0]!.width+compact[1]!.width+16<=listWidth) {
        expect(compact[0]!.y,'short entries pack into the same row when they fit').toBe(compact[1]!.y);
      }
      expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width+1);
      if (process.env.SOLITUDES_READER_SCREENSHOTS && language==='zh-CN' && [390,1280].includes(width)) {
        await page.getByTestId('reader-circle-home').screenshot({path:path.join(process.env.SOLITUDES_READER_SCREENSHOTS,`${siteTheme}-${width}.png`),animations:'disabled'});
      }
    }
    } finally { await context.close(); }
  }
});

test('cactus home keeps a compact article list and aligned column headings and content', async ({ page }) => {
  test.skip(siteTheme !== 'cactus', 'Cactus has independently stacked home columns.');
  for (const width of [1440, 1024, 768, 390]) {
    await page.setViewportSize({ width, height: 1000 });
    // Measure visible, styled content once fonts settle, not unrelated network
    // silence across five navigations within this case's 30-second budget.
    expect((await page.goto('/', { waitUntil: 'domcontentloaded' }))?.status()).toBe(200);
    await expect(page.locator('#main-content')).toHaveCSS('display', 'flow-root');
    await expect(page.locator('.home-grid-layout')).toHaveCSS('display', width > 650 ? 'grid' : 'flex');
    await expect(page.getByTestId('site-search-input')).toBeVisible();
    await expect(page.getByTestId('header-search-input')).toHaveCount(0);
    await page.evaluate(async () => { await document.fonts.ready; });
    await expect(page.locator('.home-articles-section [data-testid="article-list-link"]')).toHaveCount(6);
    await expect(page.locator('.home-most-read-section h2')).toHaveText('Recommended');
    const picks = await page.locator('.home-most-read-section [data-testid="article-list-link"]').evaluateAll(links => links.map(link => link.getAttribute('href')));
    expect(picks).toHaveLength(3);
    expect(new Set(picks).size).toBe(3);
    expect(await page.getByTestId('reader-circle-home').getByTestId('reader-circle-member').count()).toBeLessThanOrEqual(4);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    if (width > 650) {
      const search = (await page.locator('.home-search-section h2').boundingBox())!;
      const input = (await page.getByTestId('site-search-input').boundingBox())!;
      const button = (await page.getByTestId('site-search-submit').boundingBox())!;
      const firstTitle = page.locator('.home-most-read-section [data-testid="article-list-link"]').first();
      const firstTextLine = await firstTitle.evaluate(node => {
        // The border needs a small optical inset within the text's font box,
        // not alignment with the outer list item and its extra line leading.
        const range = document.createRange();
        range.selectNodeContents(node);
        const textBox = range.getClientRects()[0];
        if (!textBox) throw new Error('First article title has no rendered text');
        return textBox.y;
      });
      expect(input.y, `search field must not sit above the first title at ${width}px`).toBeGreaterThanOrEqual(firstTextLine);
      expect(input.y - firstTextLine, `optical text inset at ${width}px`).toBeLessThanOrEqual(4);
      expect(Math.abs(button.y - input.y)).toBeLessThanOrEqual(1);
      expect(input.height).toBeGreaterThanOrEqual(44);
      // The first available sidebar heading must align even if earlier widgets
      // have no data. Removing them mirrors the template's conditional output.
      for (const selector of ['.home-most-read-section', '.home-comments', '.reader-circle-home']) {
        const widget = page.locator(selector);
        await expect(widget).toBeVisible();
        const heading = (await widget.locator(':scope > .h1').boundingBox())!;
        expect(Math.abs(heading.y - search.y), `${selector} at ${width}px`).toBeLessThanOrEqual(1);
        await widget.evaluate(node => node.remove());
      }
    } else {
      await expect(page.locator('.home-search-section #search > form')).toHaveCSS('margin-top', '0px');
      const primary = (await page.locator('.home-primary').boundingBox())!;
      const secondary = (await page.locator('.home-secondary').boundingBox())!;
      expect(secondary.y).toBeGreaterThanOrEqual(primary.y + primary.height - 1);
    }
  }
  await page.setViewportSize({ width: 1440, height: 1000 });
  expect((await page.goto('/search/', { waitUntil: 'domcontentloaded' }))?.status()).toBe(200);
  await expect(page.locator('#main-content')).toHaveCSS('display', 'flow-root');
  await expect(page.locator('#search > form')).toBeVisible();
  await expect(page.locator('#search > form')).toHaveCSS('margin-top', '0px');
});

test('Cactus header search keeps clear of long menus on archive pages', async ({ page }) => {
  test.skip(siteTheme !== 'cactus');
  for (const width of [1440, 1110, 1024, 768, 390]) {
    await page.setViewportSize({ width, height: 1000 });
    await page.goto('/posts/');
    const headerSearch = page.getByTestId('header-search-input');
    const header = (await page.locator('#header').boundingBox())!;
    const main = (await page.locator('#main-content').boundingBox())!;
    if (width > 1100) {
      // A small field at the right of the header, closing on the page edge and
      // centred on the height of the logo, title and navigation beside it.
      const input = (await page.locator('#header .header-search').boundingBox())!;
      expect(input.width, 'the field stays small').toBeLessThanOrEqual(240);
      expect(input.height).toBeLessThanOrEqual(40);
      expect(Math.abs(input.x + input.width - (header.x + header.width)), 'the field closes on the right edge').toBeLessThanOrEqual(1);
      const beside = await page.locator('#header').evaluate(node => {
        const boxes = ['#logo', '#title', '#nav'].map(part => node.querySelector(part)!.getBoundingClientRect());
        return { top: Math.min(...boxes.map(box => box.top)), bottom: Math.max(...boxes.map(box => box.bottom)) };
      });
      expect(Math.abs((input.y + input.height / 2) - (beside.top + beside.bottom) / 2), 'the field is centred beside the header content').toBeLessThanOrEqual(1.5);
      // The header is a layout, not a set of offsets: with a long site name and
      // a long menu the title and the navigation wrap in their own column, the
      // field keeps its place beside them without covering either, and it stays
      // centred on whatever height they reach.
      await page.evaluate(() => {
        document.querySelector('#header #title a')!.textContent = 'A publication with a deliberately long name that has to wrap inside the header';
        const menu = document.querySelector('#cactus-navigation')!, last = menu.lastElementChild!;
        for (let n = 1; n <= 9; n++) { const item = last.cloneNode(true) as HTMLElement; item.querySelector('a')!.textContent = 'Section ' + n; menu.insertBefore(item, last); }
      });
      const crowded = await page.locator('#header').evaluate(node => {
        const box = (part: string) => node.querySelector(part)!.getBoundingClientRect();
        const [logo, title, nav, field] = [box('#logo'), box('#title'), box('#nav'), box('.header-search')];
        const links = Array.from(node.querySelectorAll('#title a, #nav li:not(.icon) a')).map(link => link.getBoundingClientRect());
        return { header: node.getBoundingClientRect().right, field: { left: field.left, right: field.right, top: field.top, bottom: field.bottom, width: field.width },
          covered: links.filter(link => link.right > field.left && link.left < field.right && link.bottom > field.top && link.top < field.bottom).length,
          top: Math.min(logo.top, title.top, nav.top), bottom: Math.max(logo.bottom, title.bottom, nav.bottom), navLines: new Set(links.slice(1).map(link => Math.round(link.top))).size };
      });
      expect(crowded.navLines, `the long menu wraps at ${width}px`).toBeGreaterThan(1);
      expect(crowded.covered, `the field covers header links at ${width}px`).toBe(0);
      expect(Math.abs(crowded.field.right - crowded.header)).toBeLessThanOrEqual(1);
      expect(crowded.field.width).toBeGreaterThanOrEqual(140);
      expect(Math.abs((crowded.field.top + crowded.field.bottom) / 2 - (crowded.top + crowded.bottom) / 2), `the field stays centred beside a taller header at ${width}px`).toBeLessThanOrEqual(1.5);
      expect(input.y + input.height).toBeLessThanOrEqual(main.y);
    } else {
      // In the collapsed header search is a button beside the menu button, in
      // reach without opening anything; it opens the search page with the
      // cursor in the field. As a row of the menu it took two taps to find.
      await expect(headerSearch).toBeHidden();
      const searchButton = page.getByTestId('header-search-submit');
      await expect(searchButton).toBeVisible();
      const [searchBox, menuBox] = [(await searchButton.boundingBox())!, (await page.locator('#cactus-navigation .icon button').boundingBox())!];
      expect(searchBox.width).toBeGreaterThanOrEqual(44);
      expect(searchBox.height).toBeGreaterThanOrEqual(44);
      expect(searchBox.x + searchBox.width, 'search sits before the menu button without covering it').toBeLessThanOrEqual(menuBox.x);
      expect(Math.abs((searchBox.y + searchBox.height / 2) - (menuBox.y + menuBox.height / 2))).toBeLessThanOrEqual(1);
      if (width === 390) {
        await searchButton.click();
        await expect(page).toHaveURL(/\/search\/\?w=$/);
        await expect(page.getByTestId('site-search-input')).toBeFocused();
        // Nothing was searched for, so nothing is reported as not found.
        await expect(page.locator('.search-no-result')).toHaveCount(0);
      }
    }
  }
});

test('reader circle defaults to visible and supports opt-out and rejoin without revealing email', async ({ page }) => {
  test.skip(!readerEmail || !readerPassword || !editorEmail || !adminEmail || !adminPassword,
    'Requires isolated reader, editor, and admin fixtures.');
  // A member is listed once: as active after contributing, otherwise among the new faces.
  const readerCard = () => page.locator('.reader-card').filter({
    has: page.getByRole('link', { name: 'Browser Reader', exact: true }),
  });
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('reader-circle-home')).toBeVisible();
  await expect(page.getByTestId('reader-circle-home')).toContainText('newest readers');
  await expect(page.getByTestId('reader-circle-more')).toHaveAttribute('href', '/readers/');
  await expect(page.getByTestId('reader-circle-more')).toHaveText(
    siteTheme === 'folio' ? /View [Mm]ore\s*→/ : siteTheme === 'indie' ? /^\s*Reader circle\s*$/ : /^\s*View [Mm]ore\s*➤\s*$/);
  const homeMore = await page.getByTestId('reader-circle-more').boundingBox();
  if (siteTheme === 'cactus') {
    const homeTitle = await page.getByTestId('reader-circle-home').locator('.home-community-heading a').first().boundingBox();
    expect(homeTitle && homeMore && homeMore.x - homeTitle.x - homeTitle.width).toBeGreaterThan(8);
  } else if (siteTheme === 'indie') {
    await expect(page.locator('#readers-title').getByTestId('reader-circle-more')).toHaveCount(1);
    await expect(page.locator('#main-content .section-more')).toHaveCount(0);
    for (const [title, href] of [['#recent-articles-title', '/posts/'], ['#recent-notes-title', '/notes/']] as const) {
      const heading = page.locator(title);
      await expect(heading.locator(`a[href="${href}"]`)).toHaveCount(1);
    }
    expect(await page.locator(`#main-content a[href="/readers/"]`).count(), 'one way into the reader circle').toBe(1);
  } else {
    // Folio names the department in the left margin, with its link below the name.
    const label = (await page.getByTestId('reader-circle-home').locator('.journal-department-label').boundingBox())!;
    const names = (await page.locator('.reader-home-list').boundingBox())!;
    expect(label.x + label.width, 'department name sits in the margin').toBeLessThanOrEqual(names.x);
    expect(homeMore!.x + homeMore!.width).toBeLessThanOrEqual(names.x);
  }
  await expect(page.locator('.reader-home-list')).toHaveCSS('flex-wrap','wrap');
  if (siteTheme === 'cactus') {
    const intro = await page.getByTestId('home-top-content').boundingBox();
    const search = await page.locator('.home-search-section').boundingBox();
    expect(intro && search && search.y - intro.y - intro.height, 'search follows the introduction').toBeLessThan(70);
    await expect(page.locator('.home-notes-section')).toHaveCSS('max-height', 'none');
  }
  await expect(page.getByTestId('site-reader-circle-nav')).toHaveAttribute('href', '/readers/');
  await expect(page.getByTestId('site-manage-nav')).toHaveCount(0);
  await page.getByTestId('site-reader-circle-nav').click();
  await expect(page).toHaveURL(/\/readers\/$/);
  await expect(page.getByTestId('reader-circle-activity').first()).toBeVisible();
  const feedBox = (await page.locator('.circle-feed').boundingBox())!;
  const membersBox = (await page.locator('.reader-circle-members').boundingBox())!;
  // Both themes run every section the width of the page: a feed beside the
  // member lists could never end on the same line. They differ in how a
  // section is set: Cactus prints a one-column log, Folio a two-column grid of dispatches.
  expect(membersBox.y, 'member discovery follows the feed').toBeGreaterThanOrEqual(feedBox.y + feedBox.height);
  expect(Math.abs(membersBox.width - feedBox.width)).toBeLessThan(2);
  const firstActivity = (await page.getByTestId('reader-circle-activity').nth(0).boundingBox())!;
  const secondActivity = (await page.getByTestId('reader-circle-activity').nth(1).boundingBox())!;
  if (siteTheme !== 'folio') {
    expect(secondActivity.y, 'the log reads down one column').toBeGreaterThanOrEqual(firstActivity.y + firstActivity.height);
  } else {
    expect(Math.abs(secondActivity.y - firstActivity.y), 'dispatches are set two across, like the front page').toBeLessThan(2);
    expect(secondActivity.x).toBeGreaterThan(firstActivity.x + firstActivity.width);
  }
  const activeSection = (await page.locator('section[aria-labelledby="circle-active-title"]').boundingBox())!;
  // The follower fixture has no local posts or comments and must appear here.
  const newFaces = page.locator('section[aria-labelledby="circle-new-title"]');
  await expect(newFaces).toBeVisible();
  expect((await newFaces.boundingBox())!.y, 'member sections stack').toBeGreaterThanOrEqual(activeSection.y + activeSection.height);
  const memberColumns = (await listColumnBottoms(page, '.reader-card')).length;
  if (siteTheme === 'folio') expect(memberColumns, 'member cards are set several across').toBeGreaterThan(1);
  else expect(memberColumns, 'the member list gives each member a line').toBe(1);
  const listedMembers = await page.getByTestId('reader-circle-member').evaluateAll(links => links.map(link => link.getAttribute('href')));
  expect(new Set(listedMembers).size, 'nobody is listed under both headings').toBe(listedMembers.length);
  await expect(page.locator('body')).not.toContainText('Spam comment content');
  await expect(page.locator('body')).not.toContainText('Private profile draft');
  await expect(page.getByTestId('reader-circle-active').filter({ hasText: 'Browser Editor' })).toHaveCount(1);
  await expect(readerCard()).toHaveCount(1);
  await expect(page.locator('body')).not.toContainText(editorEmail!);
  await expect(page.locator('body')).not.toContainText(readerEmail!);
  expect((await page.goto('/readers/?page=1001', { waitUntil: 'domcontentloaded' }))?.status()).toBe(400);

  await page.goto('/visual-editor-post', { waitUntil: 'domcontentloaded' });
  const memberText = `Member home conversation ${Date.now()}`;
  // Guest commenting was removed: an anonymous comment is refused.
  const anonymousComment = await page.request.post('/api/comment', {
    headers: { Origin: new URL(page.url()).origin },
    data: { nickname: 'Guest Neighbour', email: 'private-guest@example.test', content: memberText, version: 1, slug: 'visual-editor-post' },
  });
  expect(anonymousComment.status()).toBe(401);
  await signIn(page, readerEmail!, readerPassword!);
  await page.goto('/visual-editor-post', { waitUntil: 'domcontentloaded' });
  const memberComment = await page.request.post('/api/comment', {
    headers: { Origin: new URL(page.url()).origin },
    data: { content: memberText, version: 1, slug: 'visual-editor-post' },
  });
  expect(memberComment.status()).toBe(200);
  await page.context().clearCookies();
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  const firstReaderHomeComment = page.getByTestId('home-recent-comment').filter({ hasText: memberText });
  await expect(firstReaderHomeComment).toHaveCount(1);
  await expect(firstReaderHomeComment.getByTestId('home-comment-link')).toHaveAttribute('href', /^\/visual-editor-post#comment-/);
  await expect(firstReaderHomeComment.getByTestId('home-comment-author')).toHaveCount(1);
  await expect(firstReaderHomeComment).not.toContainText(readerEmail!);
  await expect(page.getByTestId('home-recent-comments')).not.toContainText('private-guest@example.test');
  if (siteTheme === 'cactus') {
    const primary = page.locator('.home-primary');
    const secondary = page.locator('.home-secondary');
    await expect(primary.getByTestId('note-entry').first()).toBeVisible();
    await expect(secondary.getByTestId('home-recent-comments')).toBeVisible();
    const primaryBox = (await primary.boundingBox())!;
    const secondaryBox = (await secondary.boundingBox())!;
    expect(primaryBox.x).toBeLessThan(secondaryBox.x);
    expect(primaryBox.width).toBeGreaterThan(secondaryBox.width * 1.5);
    expect(await firstReaderHomeComment.getByTestId('home-comment-link').evaluate(node => parseFloat(getComputedStyle(node).fontSize))).toBeLessThanOrEqual(14);
  } else if (siteTheme === 'indie') {
    // Indie runs one column of sections: notes, then comments, at the same measure.
    const notes = (await page.locator('.home-notes-section').boundingBox())!;
    const comments = (await page.getByTestId('home-recent-comments').boundingBox())!;
    await expect(page.locator('.home-notes-section').getByTestId('note-entry').first()).toBeVisible();
    expect(comments.y, 'comments follow the notes').toBeGreaterThanOrEqual(notes.y + notes.height - 1);
    expect(Math.abs(comments.x - notes.x)).toBeLessThan(2);
    // Who replied comes first, then what they said, in reading size.
    const said = (await firstReaderHomeComment.getByTestId('home-comment-link').boundingBox())!;
    const byline = (await firstReaderHomeComment.locator('.response-byline').boundingBox())!;
    expect(said.y).toBeGreaterThanOrEqual(byline.y + byline.height - 1);
    expect(await firstReaderHomeComment.getByTestId('home-comment-link').evaluate(node => parseFloat(getComputedStyle(node).fontSize))).toBeGreaterThanOrEqual(16);
  } else {
    // Folio stacks its departments: notes, then letters, each the width of the page.
    const notes = (await page.locator('.journal-community .home-notes-section').boundingBox())!;
    const letters = (await page.getByTestId('home-recent-comments').boundingBox())!;
    await expect(page.locator('.journal-community .home-notes-section').getByTestId('note-entry').first()).toBeVisible();
    expect(letters.y, 'letters follow the notes').toBeGreaterThanOrEqual(notes.y + notes.height - 1);
    expect(Math.abs(letters.width - notes.width)).toBeLessThan(2);
    // A letter leads with what was said, set as running text rather than a caption.
    const quote = (await firstReaderHomeComment.getByTestId('home-comment-link').boundingBox())!;
    const byline = (await firstReaderHomeComment.locator('.home-comment-byline').boundingBox())!;
    expect(quote.y).toBeLessThan(byline.y);
    expect(await firstReaderHomeComment.getByTestId('home-comment-link').evaluate(node => parseFloat(getComputedStyle(node).fontSize))).toBeLessThanOrEqual(16);
  }

  await signIn(page, readerEmail!, readerPassword!);
  await expect(page.getByTestId('site-manage-nav')).toHaveCount(0);
  await page.goto('/visual-editor-post', { waitUntil: 'domcontentloaded' });
  const commentText = `<img src=x onerror=alert(1)> Reader circle test conversation ${Date.now()}`;
  const posted = await page.request.post('/api/comment', {
    headers: { Origin: new URL(page.url()).origin },
    data: { content: commentText, version: 1, slug: 'visual-editor-post' },
  });
  expect(posted.status()).toBe(200);
  const readerActivity = () => page.getByTestId('reader-circle-activity').filter({ hasText: commentText });
  await page.goto('/readers/', { waitUntil: 'domcontentloaded' });
  await expect(readerActivity()).toHaveCount(1);
  // The author avatar is the only image. Markup in a comment must stay plain text.
  const activityAuthor = readerActivity().getByTestId('reader-circle-activity-author');
  await expect(activityAuthor).toHaveAttribute('href', readerProfile);
  await expect(activityAuthor.locator('img.reader-avatar')).toHaveAttribute('src', 'https://api.dicebear.com/9.x/lorelei/svg?seed=' + process.env.E2E_READER_ID);
  await expect(readerActivity().locator('img')).toHaveCount(1);
  const excerpt = readerActivity().locator('.circle-feed-excerpt');
  await expect(excerpt).toHaveText(commentText);
  await expect(excerpt.locator('*')).toHaveCount(0);
  await expect(readerActivity().getByTestId('reader-circle-activity-link')).toHaveAttribute('href', /^\/visual-editor-post#comment-/);
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  const memberHomeComment = page.getByTestId('home-recent-comment').filter({ hasText: commentText });
  await expect(memberHomeComment).toHaveCount(1);
  await expect(memberHomeComment.locator('img')).toHaveCount(0);
  await expect(memberHomeComment.getByTestId('home-comment-author')).toHaveAttribute('href', readerProfile);
  await expect(memberHomeComment.getByTestId('home-comment-link')).toHaveAttribute('href', /^\/visual-editor-post#comment-/);
  await expect(page.getByTestId('home-recent-comments')).not.toContainText(readerEmail!);
  await page.goto('/account', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('account-workspace')).toHaveCount(0);
  await page.goto('/account/profile');
  await expect(page.getByTestId('account-directory-listed')).toBeChecked();
  await page.getByTestId('account-profile-bio').fill('I like talking about good books.');
  await page.getByTestId('account-profile-save').click();
  await expect(page.getByTestId('account-directory-listed')).toBeChecked();
  await page.goto('/readers/', { waitUntil: 'domcontentloaded' });
  await expect(readerCard()).toContainText('good books');
  await expect(page.locator('body')).not.toContainText(readerEmail!);
  await page.goto('/account/profile');
  await page.getByTestId('account-directory-listed').uncheck();
  await page.getByTestId('account-profile-save').click();
  await page.goto('/readers/', { waitUntil: 'domcontentloaded' });
  await expect(readerCard()).toHaveCount(0);
  await expect(readerActivity()).toHaveCount(0);
  await expect(page.getByTestId('reader-circle-join')).toHaveAttribute('href', '/account/profile');
  await page.goto('/account/profile');
  await expect(page.getByTestId('account-directory-listed')).not.toBeChecked();
  await page.getByTestId('account-directory-listed').check();
  await page.getByTestId('account-profile-save').click();
  await page.goto('/readers/', { waitUntil: 'domcontentloaded' });
  await expect(readerCard()).toHaveCount(1);
  await expect(readerActivity()).toHaveCount(1);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.reload({ waitUntil: 'domcontentloaded' });
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(394);
  const mobileFeed = (await page.locator('.circle-feed').boundingBox())!;
  const mobileMembers = (await page.locator('.reader-circle-members').boundingBox())!;
  expect(mobileMembers.y, 'mobile member discovery follows the feed in both themes').toBeGreaterThanOrEqual(mobileFeed.y + mobileFeed.height);
  const mobileFirst = (await page.getByTestId('reader-circle-activity').nth(0).boundingBox())!;
  const mobileSecond = (await page.getByTestId('reader-circle-activity').nth(1).boundingBox())!;
  expect(mobileSecond.y).toBeGreaterThanOrEqual(mobileFirst.y + mobileFirst.height);
  await page.goto('/account');
  await page.getByTestId('account-logout').click();
  await page.setViewportSize({ width: 1280, height: 900 });

  await signIn(page, editorEmail!, readerPassword!);
  await expect(page.getByTestId('site-manage-nav')).toHaveCount(0);
  await expect(page.getByTestId('site-manage-nav-mobile')).toHaveCount(0);
  await page.goto('/');
  await page.getByTestId('site-account-nav').click();
  await expect(page.getByTestId('account-workspace')).toBeVisible();
  await page.getByTestId('account-manage-articles').click();
  await expect(page).toHaveURL(/\/account\/articles$/);
  await page.goto('/account');
  await expect(page.getByTestId('account-compose')).toHaveAttribute('href', '/account/publish');
  await expect(page.getByTestId('account-admin-dashboard')).toHaveCount(0);
  await page.getByTestId('account-logout').click();

  await signIn(page, adminEmail!, adminPassword!);
  await expect(page.getByTestId('site-manage-nav')).toHaveCount(0);
  await expect(page.getByTestId('site-manage-nav-mobile')).toHaveCount(0);
  await page.goto('/account');
  await expect(page.getByTestId('account-admin-dashboard')).toHaveAttribute('href', '/admin/');
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  if (siteTheme === 'folio') {
    await page.locator('#folio-menu-toggle').click();
    await expect(page.getByTestId('site-manage-nav-mobile')).toHaveCount(0);
    await expect(page.getByTestId('site-account-nav-mobile')).toBeVisible();
    await expect(page.getByTestId('site-reader-circle-nav-mobile')).toBeVisible();
  }
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(394);
});

test('public feeds credit the post authors without exposing the administrator email address', async ({ page }) => {
  test.skip(!adminEmail || !articleSlug, 'Requires isolated multi-author feed fixtures.');
  const response = await page.request.get('/feed/json');
  expect(response.status()).toBe(200);
  const feed = await response.json();
  expect(feed.authors).toBeUndefined();
  expect(feed.items.length).toBeGreaterThan(0);
  expect(feed.items.length).toBeLessThanOrEqual(20);
  const includedAuthors = new Set<string>();
  for (const item of feed.items) {
    const author = item.authors?.[0];
    expect(author?.name).toMatch(/^Browser (Admin|Editor)$/);
    expect(author?.url).toMatch(/\/users\/[^/]+$/);
    includedAuthors.add(author.name);
  }
  const adminStory = feed.items.find((item: { url: string }) => item.url.endsWith('/' + articleSlug));
  const editorStory = feed.items.find((item: { url: string }) => item.url.endsWith('/visual-editor-post'));
  if (adminStory) expect(adminStory.authors[0].name).toBe('Browser Admin');
  if (editorStory) expect(editorStory.authors[0].name).toBe('Browser Editor');
  expect(JSON.stringify(feed)).not.toContain(adminEmail!);
  expect(JSON.stringify(feed)).not.toContain('Private profile draft');
  for (const format of ['rss', 'atom']) {
    const result = await page.request.get(`/feed/${format}`);
    expect(result.status()).toBe(200);
    const body = await result.text();
    for (const author of includedAuthors) expect(body).toContain(author);
    expect(body).not.toContain(adminEmail!);
    expect(body).not.toContain('Private profile draft');
  }
});

test('featured story gives readers a linked author before its date', async ({ page }) => {
  test.skip(siteTheme !== 'folio' || !articleSlug, 'Folio featured story requires the isolated browser fixture.');
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  const featured = page.locator('.hero-featured');
  await expect(featured.getByRole('heading')).toBeVisible();
  const author = featured.getByTestId('article-author-link');
  await expect(author).toHaveAttribute('rel', 'author');
  await expect(author).toHaveAttribute('href', /^\/users\//);
  expect(await featured.locator('.hero-meta').evaluate(node => {
    const link = node.querySelector('[data-testid="article-author-link"]');
    const date = node.querySelector('time');
    return !!link && !!date && !!(link.compareDocumentPosition(date) & Node.DOCUMENT_POSITION_FOLLOWING);
  })).toBe(true);
});

test('series structure and chapter navigation stay distinct from prose in each theme', async ({page}) => {
  await page.emulateMedia({reducedMotion:'reduce'});
  for (const width of [320,390,650,768,1280]) {
    await page.setViewportSize({width,height:900});
    for (const route of ['/visual-book','/visual-empty-book','/visual-book-part','/visual-chapter-two','/visual-nested-chapter']) {
      await page.goto(route);
      const content=page.locator('[data-reading-content]');
      await expect(content.getByTestId('book-chapters')).toHaveCount(0);
      await expect(content.getByTestId('book-navigation')).toHaveCount(0);
      const hasParent = ['/visual-book-part','/visual-chapter-two','/visual-nested-chapter'].includes(route);
      const hasChapters = route === '/visual-book' || route === '/visual-book-part';
      await expect(page.getByTestId('book-section')).toHaveCount(hasChapters || route === '/visual-empty-book' ? 1 : 0);
      await expect(page.getByTestId('book-navigation')).toHaveCount(hasParent ? 1 : 0);
      if (hasChapters) expect(await page.getByTestId('book-chapters').count()).toBeGreaterThan(0);
      for (const list of await page.getByTestId('book-chapters').all()) {
        // Cactus bullets its chapters, Indie numbers them plainly, Folio sets its own numerals.
        await expect(list).toHaveCSS('list-style-type',{cactus:'disc',indie:'decimal'}[siteTheme] ?? 'none');
        expect(await list.evaluate(n=>n.tagName)).toBe(siteTheme==='cactus' ? 'UL' : 'OL');
        if (siteTheme==='folio') {
          await expect(list.locator(':scope > li').first()).toHaveCSS('counter-increment','folio-chapter 1');
          expect(await list.locator(':scope > li').first().evaluate(n=>getComputedStyle(n,'::before').content)).toContain('folio-chapter');
        }
      }
      const body=(await content.boundingBox())!;
      for (const section of await page.locator('[data-testid="book-section"], [data-testid="book-navigation"]').all()) {
        const box=(await section.boundingBox())!;
        expect(box.y-body.y-body.height,'series region has space above prose').toBeGreaterThanOrEqual(24);
        expect(Math.abs(box.x-body.x)).toBeLessThan(1);
        expect(Math.abs(box.width-body.width)).toBeLessThan(1);
        await expect(section).toHaveCSS('border-top-width','1px');
        await expect(section).toHaveCSS('border-top-style',siteTheme==='cactus' ? 'dotted' : 'solid');
        await expect(section).toHaveCSS('border-bottom-width','0px');
        await expect(section).toHaveCSS('background-color','rgba(0, 0, 0, 0)');
        await expect(section).toHaveCSS('box-shadow','none');
        await expect(section).toHaveCSS('border-radius','0px');
        await expect(section.locator(':scope > h2')).toBeVisible();
        const sectionHeading = await section.getAttribute('data-testid')==='book-section' ? {cactus:'16px',indie:width >= 768 ? '27px' : '22.5px'} : {cactus:'16px',indie:width >= 768 ? '22.5px' : '18.75px'};
        await expect(section.locator(':scope > h2')).toHaveCSS('font-size',sectionHeading[siteTheme as 'cactus'|'indie'] ?? (await section.getAttribute('data-testid')==='book-section' ? '28px' : '24px'));
        if (siteTheme==='folio') {
          expect(await section.locator(':scope > h2').evaluate(n=>getComputedStyle(n).fontFamily)).toBe(await page.locator('.article-title').evaluate(n=>getComputedStyle(n).fontFamily));
        }
      }
      if (hasParent) {
        await expect(page.locator('.book-context')).toHaveText('In this series');
        await expect(page.getByTestId('book-parent')).toHaveAccessibleName(/^Back to series:/);
      }
      if (process.env.SOLITUDES_SERIES_SCREENSHOTS && [390,1280].includes(width) && ['/visual-book','/visual-chapter-two'].includes(route)) {
        const section=page.getByTestId(route==='/visual-book' ? 'book-section' : 'book-navigation');
        await section.evaluate(n=>scrollTo({top:n.getBoundingClientRect().top+scrollY-140,behavior:'instant'}));
        await page.screenshot({path:path.join(process.env.SOLITUDES_SERIES_SCREENSHOTS,`${siteTheme}-${route.slice(1)}-${width}.png`),animations:'disabled'});
      }
      if (route==='/visual-chapter-two') {
        const previous=page.getByTestId('book-previous'), next=page.getByTestId('book-next');
        await expect(previous).toHaveAttribute('href','/visual-chapter');
        await expect(next).toHaveAttribute('href','/visual-book-part');
        for (const link of [previous,next]) {
          await link.locator('span').last().evaluate(n=>{n.textContent='一篇很长的章节标题，关于写作与阅读 / ALongUnbrokenChapterTitleForResponsiveNavigation'.repeat(3);});
          expect((await link.boundingBox())!.height).toBeGreaterThanOrEqual(siteTheme==='cactus' && width>500 ? 32 : 44);
        }
        const a=(await previous.boundingBox())!, b=(await next.boundingBox())!;
        if (siteTheme==='cactus') {
          expect(b.y).toBeGreaterThanOrEqual(a.y+a.height);
          await expect(previous).toHaveCSS('grid-template-columns',/px /);
          const label=(await previous.locator('.book-direction').boundingBox())!;
          const title=(await previous.locator('span').last().boundingBox())!;
          expect(title.x).toBeGreaterThan(label.x+label.width);
        } else if (siteTheme==='indie') {
          // Two plain cards in reading order: the previous chapter, then the next.
          if (Math.abs(a.y-b.y)<1) expect(b.x).toBeGreaterThan(a.x+a.width);
          else expect(b.y).toBeGreaterThanOrEqual(a.y+a.height);
          await expect(previous.locator('.book-direction')).toHaveText('Previous Chapter');
        } else {
          expect(a.y,'previous chapter is secondary to the continue-reading feature').toBeGreaterThanOrEqual(b.y+b.height);
          await expect(next.locator('.section-label')).toHaveText('Continue reading · Next Chapter');
          const title=next.locator('.sibling-title');
          expect(await title.evaluate(n=>parseFloat(getComputedStyle(n).fontSize))).toBeGreaterThan(22);
        }
      }
      expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    }
    await page.goto('/visual-long-article');
    await expect(page.locator('[data-testid="book-section"], [data-testid="book-navigation"]')).toHaveCount(0);
  }
});

test('book reading contract covers nested chapters, roles, navigation and empty series', async ({ page }) => {
  test.skip(!adminEmail || !readerEmail || !editorEmail || !!process.env.E2E_PAGING_THREAD, 'Requires the normal isolated book fixtures.');
  test.setTimeout(90000);
  const capture = async (name: string) => {
    if (!process.env.SOLITUDES_BOOK_SCREENSHOTS) return;
    await page.screenshot({path:path.join(process.env.SOLITUDES_BOOK_SCREENSHOTS, `${siteTheme}-${name}-${page.viewportSize()!.width}.png`),fullPage:true,animations:'disabled'});
  };
  for (const role of ['guest', 'reader', 'editor', 'admin'] as const) {
    await page.context().clearCookies();
    if (role !== 'guest') await signIn(page, role === 'reader' ? readerEmail! : role === 'editor' ? editorEmail! : adminEmail!, role === 'admin' ? adminPassword! : readerPassword!);
    for (const width of [390, 1280]) {
      await page.setViewportSize({width, height: 950});
      await page.goto('/books/');
      await expect(page.locator('main h1')).toBeVisible();
      await expect(page.locator('main h1')).toHaveText('Books');
      if (role === 'guest') await capture('archive');
      await page.locator('a[data-testid="article-list-link"][href$="/visual-book"]').click();
      const links = page.getByTestId('book-chapter-link');
      await expect(links).toHaveCount(role === 'guest' ? 4 : role === 'reader' ? 5 : role === 'editor' ? 6 : 7);
      await expect(page.locator('[data-testid="book-chapters"] > ul')).toHaveCount(0);
      await expect(page.locator('li > [data-testid="book-chapters"] [href="/visual-nested-chapter"]')).toBeVisible();
      if (siteTheme === 'cactus') {
        expect(await page.getByTestId('book-chapters').first().evaluate(node => getComputedStyle(node).display)).toBe('block');
        expect(await page.getByTestId('book-chapters').first().evaluate(node => getComputedStyle(node).listStyleType)).toBe('disc');
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
      await capture(role);
      await links.filter({hasText:'Chapter 1:'}).click();
      await expect(page.getByTestId('book-previous')).toHaveCount(0);
      await expect(page.getByTestId('book-next')).toHaveAttribute('href', '/visual-chapter-two');
      await page.getByTestId('book-next').click();
      await expect(page.getByTestId('book-previous')).toHaveAttribute('href', '/visual-chapter');
      await expect(page.getByTestId('book-next')).toHaveAttribute('href', '/visual-book-part');
      if (role === 'guest') await capture('chapter');
      await page.getByTestId('book-next').click();
      if (role === 'guest') await capture('nested');
      await page.getByTestId('book-chapter-link').filter({hasText:'Chapter 3:'}).click();
      await expect(page.getByTestId('book-parent')).toHaveAttribute('href', '/visual-book-part');
      await expect(page.getByTestId('book-previous')).toHaveCount(0);
      await expect(page.getByTestId('book-next')).toHaveCount(0);
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
      await page.getByTestId('book-parent').click();
      await page.getByTestId('book-parent').click();
      await expect(page).toHaveURL(/\/visual-book$/);
      await page.goto('/visual-empty-book');
      await expect(page.getByTestId('book-empty')).toBeVisible();
      await expect(page.getByTestId('book-chapter-link')).toHaveCount(0);
      if (role === 'guest') await capture('empty');
    }
    for (const [slug, allowed] of [['visual-members-chapter', role !== 'guest'], ['visual-editors-chapter', role === 'editor' || role === 'admin'], ['visual-private-part', role === 'admin']] as const) {
      expect((await page.request.get('/'+slug)).status()).toBe(allowed ? 200 : 404);
    }
  }
});

test('Cactus publication dates wrap as complete labelled facts above the body', async ({browser}) => {
  test.skip(siteTheme !== 'cactus');
  test.setTimeout(90000);
  for (const locale of ['zh-CN','en']) {
    const context=await browser.newContext({locale,baseURL:process.env.E2E_BASE_URL,reducedMotion:'reduce'});
    try {
      const page=await context.newPage();
      for (const width of [320,375,390,428,768,1280]) {
        await page.setViewportSize({width,height:900});
        for (const route of ['/visual-editor-post','/visual-long-article']) {
          await page.goto(route);
          const meta=page.locator('.article-header');
          const times=meta.locator('time');
          await expect(times).toHaveCount(route==='/visual-long-article' ? 1 : 2);
          for (const time of await times.all()) {
            await expect(time).toHaveAttribute('datetime',/^\d{4}-\d{2}-\d{2}T/);
            const group=time.locator('..');
            await expect(group).toHaveClass('postdate-item');
            await expect(group).toHaveCSS('white-space','nowrap');
            const lines=await time.evaluate(n=>{const r=document.createRange();r.selectNodeContents(n);return Array.from(r.getClientRects()).filter(b=>b.width>0).map(b=>b.y);});
            expect(new Set(lines).size,'date never breaks between year, month and day').toBe(1);
            const rect=(await group.boundingBox())!, bounds=(await meta.boundingBox())!;
            expect(rect.x).toBeGreaterThanOrEqual(bounds.x-1);
            expect(rect.x+rect.width).toBeLessThanOrEqual(bounds.x+bounds.width+1);
            expect(rect.height,'label and date stay on one line').toBeLessThanOrEqual(await group.evaluate(n=>parseFloat(getComputedStyle(n).lineHeight))+1);
          }
          const share=page.locator('.article-actions').getByTestId('article-share');
          await expect(share).toBeVisible();
          const a=(await meta.boundingBox())!, b=(await share.boundingBox())!;
          expect(a.y+a.height).toBeLessThanOrEqual(b.y);
          expect(b.height).toBeGreaterThanOrEqual(44);
          if (process.env.SOLITUDES_DATE_SCREENSHOTS && width===390) {
            await page.getByTestId('article-author-link').evaluate((n,name)=>{n.textContent=name;},locale==='zh-CN' ? '作者' : 'Author');
            await page.screenshot({path:path.join(process.env.SOLITUDES_DATE_SCREENSHOTS,`${locale}-${route.slice(1)}.png`),animations:'disabled'});
          }
          await page.getByTestId('article-author-link').evaluate(n=>{n.textContent='AnUnbrokenAuthorName'.repeat(8);});
          expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
        }
      }
    } finally {await context.close();}
  }
});

test('every role can share from the actions below the body and Cactus keeps its desktop shortcut', async ({ page }) => {
  test.skip(!articleSlug || !readerEmail || !editorEmail || !adminEmail, 'Requires isolated roles.');
  test.setTimeout(90000);
  const assertInlineShare = async () => {
    const actions = page.locator('.article-actions');
    const share = actions.getByTestId('article-share');
    await expect(page.getByTestId('article-byline').getByTestId('article-share')).toHaveCount(0);
    await expect(actions.locator('a[href="#reply"]')).toHaveCount(0);
    if (siteTheme === 'cactus' && page.viewportSize()!.width >= 900) {
      await expect(articleShareTrigger(page)).toBeVisible();
    }
    await expect(share).toBeVisible();
    const button = (await share.boundingBox())!;
    const body = (await page.locator('[data-reading-content]').boundingBox())!;
    expect(button.height).toBeGreaterThanOrEqual(44);
    expect(button.width).toBeLessThan(110);
    expect(button.y).toBeGreaterThanOrEqual(body.y + body.height - 1);
    expect(await share.evaluate(node => getComputedStyle(node).borderTopWidth)).toBe('0px');
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(page.viewportSize()!.width);
    await expect(actions).toHaveCount(1);
  };
  for (const role of ['guest', 'reader', 'editor', 'admin'] as const) {
    await page.context().clearCookies();
    if (role !== 'guest') {
      await signIn(page, role === 'reader' ? readerEmail! : role === 'editor' ? editorEmail! : adminEmail!, role === 'admin' ? adminPassword! : readerPassword!);
    }
    for (const width of [360, 1280]) {
      await page.setViewportSize({width, height: 900});
      for (const slug of [role === 'editor' ? 'visual-editor-post' : articleSlug!, 'visual-book']) {
        await page.goto('/' + slug, {waitUntil: 'domcontentloaded'});
        await assertInlineShare();
        await expect(page.getByTestId('article-edit-link')).toHaveCount(role === 'admin' || (role === 'editor' && slug === 'visual-editor-post') ? 1 : 0);
        if (role === 'guest' && process.env.SOLITUDES_SHARE_SCREENSHOTS) {
          await page.screenshot({path: path.join(process.env.SOLITUDES_SHARE_SCREENSHOTS, `${siteTheme}-${slug}-${width}.png`), animations: 'disabled'});
        }
      }
    }
  }
  await page.setViewportSize({width: 320, height: 900});
  await page.goto('/' + articleSlug!);
  await page.getByTestId('article-author-link').evaluate(node => { node.textContent = 'AnUnusuallyLongAuthorNameWithoutAnySpaces'.repeat(3); });
  await assertInlineShare();
});

test('readers can share articles and books with a working copy fallback', async ({ page }) => {
  test.skip(!articleSlug, 'Sharing requires an isolated article.');
  await page.addInitScript(() => {
    Object.defineProperty(navigator, 'share', { configurable: true, value: undefined });
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: {
      writeText: async (value: string) => { (window as any).__sharedURL = value; },
    } });
  });
  for (const slug of [articleSlug!, 'visual-book']) {
    await page.goto('/' + slug, { waitUntil: 'domcontentloaded' });
    expect((await articleShareTrigger(page).boundingBox())!.height).toBeGreaterThanOrEqual(siteTheme === 'cactus' ? 32 : 44);
    await articleShareTrigger(page).click();
    await page.getByTestId('article-share-copy').click();
    await expect(page.getByTestId('article-share-status')).toHaveText('Link copied');
    expect(await page.evaluate(() => (window as any).__sharedURL)).toBe(await page.getByTestId('article-share').getAttribute('data-url'));
  }
  await page.addInitScript(() => {
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: {
      writeText: async () => { throw new Error('Clipboard blocked'); },
    } });
  });
  await page.goto('/' + articleSlug, { waitUntil: 'domcontentloaded' });
  await articleShareTrigger(page).click();
    await page.getByTestId('article-share-copy').click();
  await expect(page.getByTestId('article-share-status')).toHaveText('Select and copy this link');
  await expect(page.getByTestId('article-share-fallback')).toBeVisible();
  await expect(page.getByTestId('article-share-fallback')).toHaveValue((await page.getByTestId('article-share').getAttribute('data-url'))!);
});

test('reading share dialog supports native share, cancellation, focus and canonical URLs', async ({ page }) => {
  await page.addInitScript(() => {
    (window as any).__shareResult = 'cancel';
    Object.defineProperty(navigator, 'share', { configurable: true, value: async (value: unknown) => {
      (window as any).__nativePayload = value;
      const result = (window as any).__shareResult;
      if (result !== 'success') throw new DOMException(result, result === 'cancel' ? 'AbortError' : 'NotAllowedError');
    } });
  });
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(`/${articleSlug}?utm_source=private-tracking#reply`);
  const trigger = page.getByTestId('article-share');
  await trigger.click();
  const dialog = page.getByTestId('article-share-dialog');
  await expect(dialog).toBeVisible();
  await expect(page.getByTestId('article-share-copy')).toBeFocused();
  for (let i = 0; i < 8; i++) {
    await page.keyboard.press('Tab');
    expect(await dialog.evaluate(el => el.contains(document.activeElement))).toBe(true);
  }
  await page.getByTestId('article-share-native').click();
  await expect(dialog).toBeVisible();
  await expect(page.getByTestId('article-share-status')).toBeEmpty();
  const payload = await page.evaluate(() => (window as any).__nativePayload);
  expect(payload.url).toBe(await trigger.getAttribute('data-url'));
  expect(payload.url).not.toMatch(/utm_source|#reply/);
  expect(payload.title).toBe(articleTitle);
  await page.evaluate(() => { (window as any).__shareResult = 'denied'; });
  await page.getByTestId('article-share-native').click();
  await expect(page.getByTestId('article-share-status')).toHaveText('Select and copy this link');
  await expect(page.getByTestId('article-share-fallback')).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(dialog).not.toBeVisible();
  await expect(trigger).toBeFocused();
  await trigger.click();
  await page.evaluate(() => { (window as any).__shareResult = 'success'; });
  await page.getByTestId('article-share-native').click();
  await expect(dialog).not.toBeVisible();
  await expect(trigger).toBeFocused();
});

test('reading contents follow the active section and remain reachable on desktop and phone', async ({ page }) => {
  test.skip(siteTheme !== 'folio', 'Cactus uses its original menu and footer TOC.');
  await page.emulateMedia({ reducedMotion: 'reduce' });
  for (const width of [1920,1440,1300,1299,1024,768,390,320]) {
    await page.setViewportSize({ width, height: 800 });
    await page.goto('/visual-long-article');
    const toc = page.getByTestId('article-toc');
    const details = toc.locator('details');
    const reading = (await page.locator('[data-reading-content]').boundingBox())!;
    const shell = (await page.locator('#main-content').boundingBox())!;
    // 46rem: about 80 Latin or 40 Chinese characters to a line. At the former 58rem a line ran past a hundred.
    expect(Math.abs(reading.width-Math.min(736,shell.width)),'Folio reads in a 46rem column').toBeLessThan(1);
    expect(Math.abs(reading.x+reading.width/2-shell.x-shell.width/2),'reading stays centered').toBeLessThan(1);
    for (const selector of ['.article-header','#comments']) {
      const box = (await page.locator(selector).boundingBox())!;
      expect(Math.abs(box.x-reading.x),selector+' left edge').toBeLessThan(1);
      expect(Math.abs(box.width-reading.width),selector+' width').toBeLessThan(1);
    }
    // The narrower column leaves the margin free for the contents from 1300px up.
    if (width >= 1300) {
      await expect(details).toHaveAttribute('open', '');
      const panel = (await toc.boundingBox())!;
      expect(panel.x-reading.x-reading.width,'sidebar clearance after widening').toBeGreaterThanOrEqual(31);
      expect(panel.x+panel.width).toBeLessThanOrEqual(await page.evaluate(()=>document.documentElement.clientWidth)-15);
    } else {
      await expect(details).not.toHaveAttribute('open');
      const panel = (await toc.boundingBox())!;
      expect(Math.abs(panel.x-reading.x)).toBeLessThan(1);
      expect(Math.abs(panel.width-reading.width)).toBeLessThan(1);
      await toc.locator('summary').click();
    }
    const target = toc.locator('a').nth(1);
    const hash = await target.getAttribute('href');
    await target.click();
    await expect(page).toHaveURL(new RegExp(hash!.replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + '$'));
    await expect(target).toHaveAttribute('aria-current', 'location');
    await expect(page.getByTestId('reading-progress')).not.toHaveText('0%');
    if (width < 1300) {
      await expect(details).not.toHaveAttribute('open');
      const box = (await toc.boundingBox())!;
      expect(box.y).toBeGreaterThanOrEqual(0);
      expect(box.y).toBeLessThan(150);
      await toc.locator('summary').click();
      await page.keyboard.press('Escape');
      await expect(toc.locator('summary')).toBeFocused();
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
  await page.goto('/' + articleSlug);
  await expect(page.getByTestId('article-toc')).toHaveCount(0);
});

test('Folio magazine typography keeps centered headers and safe opening drop caps', async ({page}) => {
  test.skip(siteTheme !== 'folio');
  test.setTimeout(90000);
  await page.emulateMedia({reducedMotion:'reduce'});
  for (const width of [320,390,768,1280,1440,1920]) {
    await page.setViewportSize({width,height:900});
    for (const slug of [articleSlug!, 'visual-book']) {
      await page.goto('/'+slug);
      await expect(page.locator('.article-header')).toHaveCSS('text-align','center');
      await expect(page.locator('.article-title')).toHaveCSS('text-align','center');
      await expect(page.locator('.article-header .article-divider')).toHaveCount(1);
      await expect(page.locator('.article-header .article-divider')).toHaveAttribute('aria-hidden','true');
      const content=page.locator('[data-reading-content]');
      const paragraph=content.locator('p').first();
      const firstLetter=await paragraph.evaluate(node=>({float:getComputedStyle(node,'::first-letter').cssFloat,size:parseFloat(getComputedStyle(node,'::first-letter').fontSize),body:parseFloat(getComputedStyle(node).fontSize)}));
      expect(firstLetter.float).toBe('left');
      expect(firstLetter.size).toBeGreaterThan(firstLetter.body*2);
      expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    }
    await page.locator('.article-title').evaluate(node=>{node.textContent='一篇很长的专栏标题：关于写作、读者与共同成长 / A long editorial headline across different screens';});
    const title=(await page.locator('.article-title').boundingBox())!;
    const content=(await page.locator('[data-reading-content]').boundingBox())!;
    expect(title.x).toBe(content.x);
    expect(title.width).toBe(content.width);
    expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
  const content=page.locator('[data-reading-content]');
  for (const markup of [
    '<p><img alt="Example" src="data:image/svg+xml,%3Csvg xmlns=%22http://www.w3.org/2000/svg%22/%3E">Image caption</p>',
    '<p><code>const value = 1</code> is a code opening.</p>',
    '<div class="access-notice">Sign in to read this part.</div><p>A paragraph after a permission notice.</p>',
    '<div class="version-notice">Viewing an earlier version.</div><p>A paragraph after a version notice.</p>',
  ]) {
    await content.evaluate((node,html)=>{node.innerHTML=html;},markup);
    expect(await content.locator('p').evaluate(node=>getComputedStyle(node,'::first-letter').cssFloat)).toBe('none');
  }
});

test('Cactus links underline only on hover and preserve explicit Markdown formatting', async ({page}) => {
  test.skip(siteTheme !== 'cactus');
  for (const width of [390,1280]) {
    await page.setViewportSize({width,height:900});
    for (const route of ['/', '/posts/', '/visual-long-article', '/deep-chapter-3-1', '/visual-page']) {
      await page.goto(route);
      await page.mouse.move(0,0);
      const decorated = await page.locator('a:visible').evaluateAll(links => links.filter(link => {
        const style = getComputedStyle(link);
        return style.textDecorationLine !== 'none' || (link.id !== 'logo' && style.backgroundImage !== 'none');
      }).map(link => link.outerHTML));
      expect(decorated, route).toEqual([]);
      if (route === '/visual-long-article') {
        const content=page.locator('[data-reading-content]');
        const readingLink=content.getByRole('link',{name:'Ordinary reading link',exact:true});
        await expect(readingLink).toHaveAttribute('href','/visual-page');
        for (const link of [readingLink, page.locator('.article-header .tag-link').first()]) {
          await link.hover();
          await expect(link).toHaveCSS('text-decoration-line','underline');
          await expect(link).toHaveCSS('text-underline-offset','3px');
          await page.mouse.move(0,0);
          await expect(link).toHaveCSS('text-decoration-line','none');
          await link.focus();
          await expect(link).toHaveCSS('outline-style','solid');
          await expect(link).toHaveCSS('outline-width','2px');
        }
        for (const underline of await content.locator('u').all()) await expect(underline).toHaveCSS('text-decoration-line','underline');
        await expect(content.locator('u')).toHaveCount(3);
        await expect(content.locator('del')).toHaveCSS('text-decoration-line','line-through');
        await expect(content.locator('h3')).toHaveCSS('text-decoration-line','none');
      }
      if (route === '/deep-chapter-3-1' || route === '/visual-page') {
        const heading=page.locator('.discussion-heading h2');
        await expect(heading).toHaveCSS('font-size','24px');
        await expect(heading).toHaveCSS('font-weight','700');
        await expect(page.locator('.discussion-heading')).toHaveCSS('margin-bottom','12px');
      }
    }
  }
});

test('Cactus desktop menu opens at the viewport corner with compact links and separators', async ({page}) => {
  test.skip(siteTheme !== 'cactus');
  for (const width of [390,768,899,900,1024,1279,1280,1440,1920]) {
    await page.setViewportSize({width,height:900});
    for (const slug of ['visual-long-article','visual-book']) {
      await page.goto('/'+slug);
      const inlineShare = page.locator('.article-actions').getByTestId('article-share');
      if (width < 900) {
        await expect(inlineShare).toBeVisible();
        await expect(page.locator('#header-post #nav')).not.toBeVisible();
        continue;
      }
      const toggle = page.locator('#menu-icon');
      await expect(toggle).toHaveClass(/active/);
      await expect(toggle).toHaveAttribute('aria-expanded','true');
      await expect(inlineShare).toBeVisible();
      await expect(page.getByTestId('article-share-menu')).toBeVisible();
      const box = (await toggle.boundingBox())!;
      const clientWidth = await page.evaluate(()=>document.documentElement.getBoundingClientRect().width);
      expect(Math.abs(clientWidth-box.x-box.width-32)).toBeLessThan(1);
      expect(box.y).toBe(32);
      const links = page.locator('#header-post #nav a');
      for (const link of await links.all()) expect((await link.boundingBox())!.height).toBe(15);
      for (const item of await page.locator('#header-post #nav li:not(:last-child)').all()) {
        expect(await item.evaluate(node=>getComputedStyle(node,'::after').height)).toBe('15px');
        expect(await item.evaluate(node=>getComputedStyle(node).borderRightWidth)).toBe('0px');
      }
      await links.first().hover();
      await expect(links.first()).toHaveCSS('text-underline-offset','3px');
      await expect(links.first()).toHaveCSS('background-image','none');
      await toggle.click();
      await expect(toggle).toHaveAttribute('aria-expanded','false');
      await expect(page.locator('#header-post #nav')).not.toBeVisible();
      await toggle.click();
      await expect(page.getByTestId('article-share-menu')).toBeVisible();
    }
  }
  await page.setViewportSize({width:899,height:900});
  await expect(page.locator('#menu-icon-tablet')).toHaveAttribute('aria-expanded','false');
  await page.setViewportSize({width:900,height:900});
  await expect(page.locator('#menu-icon')).toHaveAttribute('aria-expanded','true');
  await page.setViewportSize({width:1279,height:900});
  await expect(page.locator('#menu-icon')).toHaveAttribute('aria-expanded','true');
});

test('comment reply and like controls share a compact content-aligned action row', async ({page}) => {
  for (const width of [390,1280]) {
    await page.setViewportSize({width,height:900});
    await page.goto('/deep-chapter-3-1#comments');
    const entry=page.getByTestId('comment-entry').filter({has:page.getByTestId('comment-parent-link')}).first();
    const actions=entry.locator('.comment-actions').first();
    const reply=actions.getByTestId('comment-reply');
    await expect(reply).toBeVisible();
    await expect(actions.locator('.comment-like')).toBeVisible();
    const a=(await reply.boundingBox())!;
    if (siteTheme==='cactus') {
      const content=(await entry.locator('p.comment-meta').last().boundingBox())!;
      // Mobile hit areas meet at their edges. Check the spacing between
      // the visible labels separately so padding counts towards the gap.
      const like=(await actions.locator('.comment-like').boundingBox())!;
      expect(Math.abs(like.x-content.x)).toBeLessThan(1);
      expect(Math.abs(like.y+like.height/2-a.y-a.height/2)).toBeLessThan(1);
      expect(like.x+like.width).toBeLessThanOrEqual(a.x);
      const labels=await actions.getByTestId(/^(comment-like-count|comment-reply)$/).evaluateAll(nodes =>
        nodes.map(node => {
          const range=document.createRange();
          range.selectNodeContents(node);
          const {left,right,width}=range.getBoundingClientRect();
          return {left,right,width};
        }));
      expect(labels).toHaveLength(2);
      let previousRight: number | undefined;
      for (const label of labels) {
        expect(label.width).toBeGreaterThan(0);
        if (previousRight !== undefined) expect(label.left - previousRight).toBeGreaterThanOrEqual(10);
        previousRight = label.right;
      }
      expect(a.y).toBeGreaterThanOrEqual(content.y+content.height);
      expect(a.height).toBe(width<500 ? 44 : 28);
    }
    // Signed out, Reply leads to the sign-in link: guest commenting was removed.
    await page.getByTestId('comment-reply').first().click();
    await expect(page.getByTestId('comment-sign-in')).toBeFocused();
  }
});

test('Cactus never lays the article menu over the text', async ({ page }) => {
  test.skip(siteTheme !== 'cactus', 'Cactus article menu.');
  for (const width of [899, 900, 1024, 1279, 1280, 1366, 1440, 1536, 1799, 1800]) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/visual-long-article');
    const toc = page.locator('#toc');
    if (width < 900) {
      await expect(toc).toBeHidden();
      await page.locator('#menu-icon-tablet').click();
      await expect(toc).toBeVisible();
      expect(await toc.evaluate(node => getComputedStyle(node).backgroundColor)).not.toBe('rgba(0, 0, 0, 0)');
      await expect(page.locator('.article-actions').getByTestId('article-share')).toBeVisible();
      continue;
    }
    const body = (await page.locator('[data-reading-content]').boundingBox())!;
    for (const panel of [toc, page.locator('#actions')]) {
      await expect(panel).toBeVisible();
      expect((await panel.boundingBox())!.x, 'menu clears the text at ' + width).toBeGreaterThanOrEqual(body.x + body.width);
    }
  }
});

test('article credits, reading figures and tags have separate rows at every width', async ({ page }) => {
  for (const width of [320, 390, 480, 768, 900, 1280, 1440]) {
    await page.setViewportSize({width, height: 900});
    await page.goto('/visual-long-article');
    const header = page.locator('.article-header');
    const credit = header.locator('.article-credit');
    const figures = header.getByTestId('article-reactions');
    const tags = header.locator('a[href*="/tags/"]');
    await expect(credit.getByTestId('article-author-link')).toBeVisible();
    await expect(credit.locator('.dt-published')).toBeVisible();
    await expect(figures.getByTestId('article-reading-time')).toBeVisible();
    await expect(figures).toContainText(/\d+ views?/);
    await expect(tags).toHaveCount(2);
    const author = (await credit.boundingBox())!;
    const stats = (await figures.boundingBox())!;
    const tag = (await tags.first().boundingBox())!;
    expect(stats.y).toBeGreaterThanOrEqual(author.y + author.height - 1);
    expect(tag.y).toBeGreaterThanOrEqual(stats.y + stats.height - 1);
    if (siteTheme === 'cactus') {
      expect(tag.x).toBeCloseTo(author.x, 0);
      expect(await header.locator('.article-tag').evaluate(el => getComputedStyle(el, '::before').content)).toBe('none');
    } else if (siteTheme === 'folio') {
      expect(author.x + author.width / 2).toBeCloseTo(stats.x + stats.width / 2, 0);
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
});

test('Cactus original TOC lives in the article menu and mobile footer', async ({page}) => {
  test.skip(siteTheme !== 'cactus');
  await page.emulateMedia({reducedMotion:'reduce'});
  for (const width of [1920,1800,1799,1440,1280,1024,768,500,390,320]) {
    await page.setViewportSize({width,height:900});
    await page.goto('/visual-long-article');
    await expect(page.locator('.reader-toc')).toHaveCount(0);
    await expect(page.locator('[data-testid="site-article"] [data-testid="article-toc"]')).toHaveCount(0);
    const mobile = width <= 500;
    const toc = page.locator(mobile ? '#toc-footer' : '#toc');
    const toggle = mobile ? page.locator('#toc-footer-toggle') : page.locator('#menu-icon, #menu-icon-tablet').filter({visible:true});
    if (width < 900) {
      await expect(toc).not.toBeVisible();
      await toggle.click();
    }
    await expect(toc).toBeVisible();
    await expect(toc.locator('a')).toHaveCount(3);
    for (const link of await toc.locator('a').all()) await expect(link).toBeVisible();
    if (!mobile) {
      const menu = (await toggle.boundingBox())!;
      await expect(toc.locator('.toc-text')).toHaveCount(3);
      for (const label of await toc.locator('.toc-text').all()) {
        const text = (await label.boundingBox())!;
        expect(Math.abs(text.x + text.width - (menu.x + menu.width)),
          'TOC headings share the right edge of the article menu at ' + width).toBeLessThan(1);
      }
    }
    // The panel keeps to the margin wherever the margin can hold it.
    if (width >= 900) {
      const panel = (await toc.boundingBox())!, body = (await page.locator('[data-reading-content]').boundingBox())!;
      expect(panel.x).toBeGreaterThanOrEqual(body.x+body.width);
    }
    if (process.env.SOLITUDES_LAYOUT_SCREENSHOTS && [1440,1024,390].includes(width)) await page.screenshot({path:path.join(process.env.SOLITUDES_LAYOUT_SCREENSHOTS,`cactus-toc-${width}.png`),animations:'disabled'});
    const target = toc.locator('a').nth(1);
    const hash = await target.getAttribute('href');
    await target.click();
    await expect.poll(() => new URL(page.url()).hash).toBe(hash);
    await expect(target).toHaveAttribute('aria-current', 'location');
    if (mobile) {
      await expect(toc).not.toBeVisible();
      await page.evaluate(() => window.scrollTo(0,0));
      await toggle.click();
      await expect(toc).toBeVisible();
    } else {
      await expect(toc).toBeVisible();
      await expect(toggle).toHaveAttribute('aria-expanded', 'true');
    }
    await page.keyboard.press('Escape');
    await expect(toc).not.toBeVisible();
    await expect(toggle).toBeFocused();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
});

test('standalone pages have their own layout, metadata and working comments', async ({page}) => {
  test.setTimeout(90000);
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.emulateMedia({reducedMotion:'reduce'});
  for (const width of [320,390,768,1440]) {
    await page.setViewportSize({width,height:900});
    await page.goto('/visual-page');
    const content = page.getByTestId('site-page');
    await expect(content).toBeVisible();
    await expect(content).toHaveAttribute('aria-label','About this publication');
    await expect(page).toHaveTitle(/About this publication/);
    await expect(content.locator('h1, .standalone-page-header')).toHaveCount(0);
    const dates = page.getByTestId('page-dates');
    await expect(dates.locator('time')).toHaveCount(2);
    const bodyBox = (await page.locator('[data-reading-content]').boundingBox())!;
    const datesBox = (await dates.boundingBox())!;
    expect(datesBox.y).toBeGreaterThanOrEqual(bodyBox.y+bodyBox.height);
    expect(datesBox.y+datesBox.height).toBeLessThanOrEqual((await page.locator(siteTheme === 'folio' ? '#comments' : '#reply-list').boundingBox())!.y);
    for (const time of await dates.locator('time').all()) {
      await expect(time).toHaveAttribute('datetime',/^\d{4}-\d{2}-\d{2}T/);
      await expect(time).toContainText(/\d{2}:\d{2}$/);
      const box = (await time.locator('..').boundingBox())!;
      expect(box.x).toBeGreaterThanOrEqual(datesBox.x);
      expect(box.x+box.width).toBeLessThanOrEqual(datesBox.x+datesBox.width+1);
    }
    for (const id of ['site-article','article-byline','article-share','article-toc','article-previous','article-next','page-edit-link']) {
      await expect(page.getByTestId(id)).toHaveCount(0);
    }
    await expect(page.locator('#header-post, #footer-post, #article-share-dialog, .reading-content')).toHaveCount(0);
    await expect(page.locator('meta[property="og:type"]')).toHaveAttribute('content','website');
    await expect(page.locator('meta[property^="article:"]')).toHaveCount(0);
    const schemas = await page.locator('script[type="application/ld+json"]').evaluateAll(nodes => nodes.map(node=>JSON.parse(node.textContent!)));
    expect(schemas.some(schema=>schema['@type']==='WebPage')).toBe(true);
    expect(schemas.some(schema=>schema['@type']==='Article')).toBe(false);
    const crumbs = schemas.find(schema=>schema['@type']==='BreadcrumbList').itemListElement;
    expect(crumbs.map((item:{position:number})=>item.position)).toEqual([1,2]);
    expect(crumbs[1].name).toBe('About this publication');
    await expect(page.getByTestId('comment-sign-in')).toBeVisible();
    await expect(page.getByTestId('comment-register')).toBeVisible();
    if (siteTheme === 'folio') {
      expect(await page.locator('[data-reading-content] > p').first().evaluate(node=>getComputedStyle(node,'::first-letter').float)).toBe('none');
    } else if (siteTheme === 'indie') {
      await expect(page.locator('#header')).toBeVisible();
      // A quotation is a tinted block the width of the text, opened by a large quotation mark.
      const quote = page.locator('[data-reading-content] > blockquote');
      const quoteBox = (await quote.boundingBox())!;
      expect(Math.abs(quoteBox.x - bodyBox.x)).toBeLessThan(1);
      expect(Math.abs(bodyBox.width - quoteBox.width)).toBeLessThan(1);
      await expect(quote).not.toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
      expect(await quote.locator('p').first().evaluate(node => getComputedStyle(node).marginTop)).toBe('0px');
      expect(await quote.evaluate(node => getComputedStyle(node, '::before').content)).toBe('"“"');
    } else {
      await expect(page.locator('#header')).toBeVisible();
      // Page and article templates must share Markdown typography, not browser
      // default blockquote margins (40px per side on a narrow phone screen).
      const quote = page.locator('[data-reading-content] > blockquote');
      const quoteBox = (await quote.boundingBox())!;
      expect(quoteBox.x - bodyBox.x).toBeCloseTo(10, 0);
      expect(bodyBox.width - quoteBox.width).toBeCloseTo(20, 0);
      expect(await quote.locator('p').first().evaluate(node => getComputedStyle(node).margin)).toBe('0px');
      await expect(quote).toHaveCSS('border-left-style', 'none');
      expect(await quote.evaluate(node => getComputedStyle(node, '::before').content)).toBe('"“"');
      expect(await page.locator('[data-reading-content] h2').evaluate(node => getComputedStyle(node).fontSize)).toBe('24px');
    }
    // Whitespace belongs to the figure, not a second percentage constraint on its image.
    const image = page.locator('[data-reading-content] img');
    expect(await image.evaluate(node => getComputedStyle(node).display)).toBe('block');
    expect(await image.evaluate(node => getComputedStyle(node).maxWidth)).toBe('100%');
    const figureBox = (await page.locator('[data-reading-content] figure.article-image').boundingBox())!;
    expect(figureBox.width / bodyBox.width).toBeCloseTo(width <= 600 ? 1 : .88, 2);
    const codeBox = (await page.locator('[data-reading-content] pre').boundingBox())!;
    expect(codeBox.x).toBeGreaterThanOrEqual(bodyBox.x);
    expect(codeBox.x + codeBox.width).toBeLessThanOrEqual(bodyBox.x + bodyBox.width + 1);
    expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    if (process.env.SOLITUDES_LAYOUT_SCREENSHOTS && [390,1440].includes(width)) {
      await page.screenshot({path:path.join(process.env.SOLITUDES_LAYOUT_SCREENSHOTS,`${siteTheme}-standalone-page-${width}.png`),fullPage:true,animations:'disabled'});
    }
    if (width <= 768) {
      if (siteTheme === 'cactus') {
        await page.locator('#header #nav button').click();
        await expect(page.getByTestId('site-account-nav')).toBeVisible();
        await page.locator('#header #nav button').click();
      } else if (siteTheme === 'indie') {
        await expect(page.getByTestId('site-account-nav')).toBeVisible();
      } else {
        await page.locator('#folio-menu-toggle').click();
        await expect(page.getByTestId('site-account-nav-mobile')).toBeVisible();
        await page.keyboard.press('Escape');
        await expect(page.locator('#folio-mobile-menu')).not.toBeVisible();
      }
    }
  }
  await page.goto('/visual-closed-2');
  await expect(page.getByTestId('page-created-at')).toBeVisible();
  await expect(page.getByTestId('page-updated-at')).toHaveCount(0);
  await page.goto('/visual-page');
  // Guest commenting was removed: a visitor is offered sign-in instead of a form.
  await expect(page.getByTestId('comment-sign-in')).toBeVisible();
  await expect(page.getByTestId('comment-content')).toHaveCount(0);
  for (const [role,email,password] of [['reader',readerEmail,readerPassword],['editor',editorEmail,readerPassword],['admin',adminEmail,adminPassword]]) {
    await page.context().clearCookies();
    await signIn(page,email!,password!);
    await page.goto('/visual-page');
    await expect(page.getByTestId('page-edit-link')).toHaveCount(role === 'admin' ? 1 : 0);
    if (role === 'reader') {
      await expect(page.getByTestId('comment-sign-in')).toHaveCount(0);
      const memberMessage = `Standalone member comment ${siteTheme} ${Date.now()}`;
      await page.getByTestId('comment-content').fill(memberMessage);
      await page.getByTestId('comment-submit').click();
      // A missing badge alone passes before the redirect to the new comment.
      const posted = page.getByTestId('comment-entry').filter({ hasText: memberMessage });
      await expect(posted).toBeVisible();
      await expect(posted.getByTestId('comment-role')).toHaveCount(0);
    }
    if (role === 'admin') {
      await page.getByTestId('page-edit-link').click();
      await expect(page.getByTestId('publish-title')).toHaveValue('About this publication');
    }
  }
  expect(errors).toEqual([]);
});

test('Cactus reading pages share the site width and leave room for the open menu', async ({page,browser}) => {
  test.skip(siteTheme !== 'cactus');
  test.setTimeout(90000);
  for (const width of [320,390,500,501,768,900,1024,1200,1280,1440,1799,1800,1920]) {
    await page.setViewportSize({width,height:900});
    await page.goto('/posts/');
    const site = (await page.locator('#main-content').boundingBox())!;
    const siteHeader = (await page.locator('#header').boundingBox())!;
    await page.goto('/visual-long-article');
    const title = page.locator('[data-testid="site-article"] h1').first();
    const heading = (await title.boundingBox())!;
    const body = (await page.locator('[data-reading-content]').boundingBox())!;
    expect(Math.abs(body.x-site.x),'article starts at the site edge at '+width).toBeLessThan(1);
    if (width < 900 || width >= 1440) {
      expect(Math.abs(body.width-site.width),'full site width at '+width).toBeLessThan(1);
    } else {
      const panel = (await page.locator('#toc').boundingBox())!;
      expect(panel.x-body.x-body.width,'only a small gutter at '+width).toBeLessThanOrEqual(24);
      await page.locator('#menu-icon').click();
      const expanded = (await page.locator('[data-reading-content]').boundingBox())!;
      expect(Math.abs(expanded.width-site.width),'closing the menu restores the full width').toBeLessThan(1);
      await page.locator('#menu-icon').click();
    }
    expect(Math.abs(heading.x-body.x),'title follows the column edge at '+width).toBeLessThan(1);
    expect(Math.abs(heading.y-siteHeader.y),'same top baseline, including 500/501 breakpoint at '+width).toBeLessThan(1);
    for (const selector of ['[data-testid="article-byline"]','#reply-list','#reply']) {
      const box = (await page.locator(selector).boundingBox())!;
      expect(Math.abs(box.x-body.x),selector+' shares the column edge').toBeLessThan(1);
      expect(Math.abs(box.width-body.width),selector+' shares the column width').toBeLessThan(1);
    }
    // The footer closes the same column.
    const footer = (await page.locator('#footer').boundingBox())!;
    expect(Math.abs(footer.x-body.x),'footer shares the column edge at '+width).toBeLessThan(1);
    const fontSize = await title.evaluate(node => parseFloat(getComputedStyle(node).fontSize));
    const sectionSize = await page.locator('[data-reading-content] h2').first().evaluate(node => parseFloat(getComputedStyle(node).fontSize));
    expect(fontSize,'article title outranks section headings').toBeGreaterThan(sectionSize);
    if (width >= 1800) {
      const toggle = page.locator('#menu-icon');
      if (await toggle.getAttribute('aria-expanded') === 'false') await toggle.click();
      const toc = (await page.locator('#toc').boundingBox())!;
      expect(toc.x-body.x-body.width,'TOC has a real gutter').toBeGreaterThanOrEqual(31);
      expect(toc.x+toc.width,'TOC stays inside viewport').toBeLessThanOrEqual(width-16);
    } else if (width > 500 && width < 900) {
      await expect(page.locator('#toc')).not.toBeVisible();
    }
    if (width >= 900) {
      const toggle = (await page.locator('#menu-icon').boundingBox())!;
      expect(toggle.x,'fixed menu toggle does not cover full-width text').toBeGreaterThanOrEqual(body.x+body.width);
    }
    // Long bilingual titles may grow naturally, but cannot shift or overflow.
    await title.evaluate(node => { node.textContent = '一篇较长的文章标题：从阅读笔记到共同写作，理解多作者博客的协作方式 / Writing together'; });
    const longTitle = (await title.boundingBox())!;
    expect(longTitle.y).toBe(heading.y);
    expect(longTitle.x).toBe(heading.x);
    expect(longTitle.width).toBe(body.width);
    expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
  const touch = await browser.newContext({hasTouch:true});
  try {
    const touchPage = await touch.newPage();
    for (const width of [501,900,1440]) {
      await touchPage.setViewportSize({width,height:900});
      await touchPage.goto(new URL('/visual-long-article',process.env.E2E_BASE_URL!).href);
      const toggle = touchPage.locator('#menu-icon, #menu-icon-tablet').filter({visible:true});
      if (await toggle.getAttribute('aria-expanded') === 'false') await toggle.tap();
      const nav = (await touchPage.locator('#header-post #nav').boundingBox())!;
      const heading = (await touchPage.locator('[data-testid="site-article"] h1').first().boundingBox())!;
      expect(nav.y+nav.height,'44px touch targets do not overlap title at '+width).toBeLessThanOrEqual(heading.y);
      for (const link of await touchPage.locator('#header-post #nav a').all()) {
        await link.focus();
        const box = (await link.boundingBox())!;
        expect(box.x,'focused menu link can be reached').toBeGreaterThanOrEqual(nav.x-1);
        expect(box.x+box.width).toBeLessThanOrEqual(nav.x+nav.width+1);
      }
    }
  } finally { await touch.close(); }
});

test('page width and start height contract stays consistent within each theme and page family', async ({page}) => {
  test.skip(!readerEmail || !process.env.E2E_ADMIN_ID || !!process.env.E2E_PAGING_THREAD);
  test.setTimeout(150000);
  await page.emulateMedia({reducedMotion:'reduce'});
  const bounds = async (selector:string) => {
    const box = await page.locator(selector).first().boundingBox();
    expect(box).not.toBeNull();
    return box!;
  };
  const sameWidth = (actual:{x:number;width:number}, expected:{x:number;width:number}, route:string) => {
    expect(Math.abs(actual.width-expected.width), route+' width').toBeLessThan(1);
    expect(Math.abs(actual.x-expected.x), route+' left edge').toBeLessThan(1);
  };
  const capture = async (name:string, width:number) => {
    if (process.env.SOLITUDES_LAYOUT_SCREENSHOTS && [390,1440].includes(width)) await page.screenshot({path:path.join(process.env.SOLITUDES_LAYOUT_SCREENSHOTS,`${siteTheme}-${name}-${width}.png`),animations:'disabled'});
  };
  let reference: {x:number;width:number}|undefined;
  try {
  for (const width of [390,768,1024,1440]) {
    await page.context().clearCookies();
    await page.setViewportSize({width,height:900});
    await page.goto('/');
    const wide = await bounds('#main-content');
    reference = wide;
    await capture('home',width);
    const routes = [
      ['/posts/','posts','.posts-listing'], ['/books/','books','.posts-listing'],
      ['/tags/','tags','.tag-cloud'], ['/notes/','notes','.posts-listing'],
      ['/search/?w=reading','search','.search-section'], ['/readers/','readers','#main-content'],
      ['/users/'+process.env.E2E_ADMIN_ID,'profile','#main-content'],
    ] as const;
    for (const [route,name,folioSelector] of routes) {
      await page.goto(route);
      sameWidth(await bounds(siteTheme === 'folio' ? folioSelector : '#main-content'), wide, route);
      expect(Math.abs((await bounds('#main-content')).y-wide.y),route+' content start').toBeLessThan(1);
      if (siteTheme === 'folio' && folioSelector !== '#main-content') sameWidth(await bounds('.page-header'),wide,route+' heading');
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
      await capture(name,width);
    }
    let reading: {x:number;width:number}|undefined;
    let titleY: number|undefined;
    for (const slug of [articleSlug!, 'visual-book', 'visual-long-article']) {
      await page.goto('/'+slug);
      const box = await bounds('[data-reading-content]');
      const heading = await bounds('[data-testid="site-article"] h1');
      if (titleY === undefined) titleY = heading.y;
      else expect(Math.abs(heading.y-titleY),slug+' title start').toBeLessThan(1);
      if (reading) sameWidth(box,reading,slug); else reading=box;
      expect(box.width).toBeLessThanOrEqual(wide.width);
      if (siteTheme === 'indie') {
        // Title, byline and writing all span the frame, from the site name to
        // the colour scheme button.
        sameWidth(await bounds('[data-testid="article-byline"]'),wide,slug+' byline');
        sameWidth(box,wide,slug+' reading width');
      } else if (siteTheme === 'cactus' && width >= 900 && width < 1440) {
        sameWidth(await bounds('[data-testid="article-byline"]'),box,slug+' byline');
        expect(box.x).toBeCloseTo(wide.x, 0);
        expect(box.x + box.width).toBeLessThanOrEqual((await bounds('#actions')).x);
      } else if (siteTheme === 'cactus' || width <= 768) {
        sameWidth(await bounds('[data-testid="article-byline"]'),box,slug+' byline');
        sameWidth(box,wide,slug+' site width');
      }
      else {
        // A centred 46rem reading column in Folio.
        sameWidth(await bounds('[data-testid="article-byline"]'),box,slug+' byline');
        expect(Math.abs(box.width-736),slug+' reading measure').toBeLessThan(1);
        expect(Math.abs((box.x+box.width/2)-(wide.x+wide.width/2)),slug+' reading column is centred').toBeLessThan(1);
      }
      await capture(slug,width);
    }
    await page.goto('/visual-page');
    for (const selector of ['#main-content','[data-reading-content]','[data-testid="page-dates"]',siteTheme === 'folio' ? '#comments' : '#reply-list']) {
      sameWidth(await bounds(selector),wide,'standalone page '+selector+' follows site width');
    }
    expect(Math.abs((await bounds('#main-content')).y-wide.y),'standalone page follows site navigation').toBeLessThan(1);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    await capture('visual-page',width);
    await page.goto('/login');
    const auth = await bounds('[data-testid="site-auth-page"]');
    await capture('login',width);
    await page.goto('/register');
    sameWidth(await bounds('[data-testid="site-auth-page"]'),auth,'register');
    expect(Math.abs((await bounds('[data-testid="site-auth-page"]')).y-auth.y),'auth start').toBeLessThan(1);
    await capture('register',width);
    for (const [email,password] of [[readerEmail!,readerPassword!],[editorEmail!,readerPassword!],[adminEmail!,adminPassword!]]) {
      await page.context().clearCookies();
      await signIn(page,email,password);
      const account = await bounds('#main-content');
      for (const route of ['/account','/account/oidc/clients']) {
        await page.goto(route);
        await expect(page.getByTestId('personal-navigation')).toHaveCount(1);
        sameWidth(await bounds('#main-content'),account,route);
        expect(Math.abs((await bounds('#main-content')).y-account.y),route+' start '+width+' '+email).toBeLessThan(1);
        expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
        if (email === readerEmail) await capture(route.replaceAll('/','-'),width);
      }
      await page.goto('/visual-page');
      sameWidth(await bounds('#main-content'),wide,'standalone page for '+email);
      expect(Math.abs((await bounds('#main-content')).y-wide.y),'standalone page start for '+email).toBeLessThan(1);
      sameWidth(await bounds('[data-reading-content]'),wide,'standalone page body for '+email);
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    }
  }
  } catch (error) {
    try {
      const current = await page.evaluate(() => {
        const selectors = ['#main-content', '[data-reading-content]', '[data-testid="page-dates"]', '#comments', '#reply-list'];
        return {
          pathname: location.pathname,
          viewport: {width: innerWidth, height: innerHeight, clientWidth: document.documentElement.clientWidth, scrollWidth: document.documentElement.scrollWidth},
          fonts: document.fonts.status,
          stylesheets: Array.from(document.styleSheets, sheet => ({href: sheet.href?.split('?')[0] ?? null, disabled: sheet.disabled})),
          elements: Object.fromEntries(selectors.map(selector => {
            const element = document.querySelector(selector);
            if (!element) return [selector, null];
            const rect = element.getBoundingClientRect();
            const style = getComputedStyle(element);
            return [selector, {x: rect.x, y: rect.y, width: rect.width, height: rect.height, display: style.display,
              margin: style.margin, padding: style.padding, boxSizing: style.boxSizing, maxWidth: style.maxWidth}];
          })),
        };
      });
      await test.info().attach('layout-diagnostics', {body: JSON.stringify({theme: siteTheme, reference, current}, null, 2), contentType: 'application/json'});
    } catch { /* Preserve the original failure if the page is no longer available. */ }
    throw error;
  }
});

test('three-level books and flat discussions keep direct replies navigable', async ({page}) => {
  test.skip(!readerEmail || !!process.env.E2E_PAGING_THREAD);
  test.setTimeout(120000);
  await page.emulateMedia({reducedMotion:'reduce'});
  const capture = async (name:string) => {
    if (process.env.SOLITUDES_LAYOUT_SCREENSHOTS) await page.screenshot({path:path.join(process.env.SOLITUDES_LAYOUT_SCREENSHOTS,`${siteTheme}-deep-${name}-${page.viewportSize()!.width}.png`),animations:'disabled'});
  };
  for (const width of [390,1440]) {
    await page.context().clearCookies();
    await page.setViewportSize({width,height:900});
    await page.goto('/deep-book-1');
    await expect(page.getByTestId('book-chapters')).toHaveCount(3);
    await expect(page.getByTestId('book-chapter-link')).toHaveCount(8);
    await page.getByTestId('book-chapters').first().scrollIntoViewIfNeeded();
    await capture('tree');
    for (let level=1;level<=3;level++) {
      // Each step waits for its page before the next click. The chapter links
      // are on the page being left as well: clicked while the next page was
      // still loading, the click landed on the old page and was lost (the case
      // then found the parent of the wrong level).
      if (level>1) {
        await page.getByTestId('book-chapter-link').filter({hasText:`Level ${level} ·`}).click();
        await expect(page).toHaveURL(new RegExp(`/deep-book-${level}$`));
      }
      for (let n=1;n<=2;n++) {
        await page.locator(`[data-testid="book-chapter-link"][href="/deep-chapter-${level}-${n}"]`).click();
        await expect(page).toHaveURL(new RegExp(`/deep-chapter-${level}-${n}$`));
        await expect(page.getByTestId('book-parent')).toHaveAttribute('href',`/deep-book-${level}`);
        const comments = page.getByTestId('comment-entry');
        const total = 4 + await comments.filter({hasText:'A new reply to the deepest discussion'}).count();
        await expect(comments).toHaveCount(total);
        await expect(page.getByTestId('article-comment-count')).toHaveText(String(total));
        await expect(comments).toContainText(['Level 1:', 'Level 2:', 'Level 3:', 'Another level 2 reply:']);
        const root = comments.filter({hasText:'Level 1:'});
        const reply = comments.filter({hasText:'Level 2:'});
        const deep = comments.filter({hasText:'Level 3:'});
        await expect(root.getByTestId('comment-role')).toContainText('Guest');
        await expect(root.getByTestId('comment-parent-link')).toHaveCount(0);
        await expect(page.locator('#comment-list > [data-testid="comment-entry"]')).toHaveCount(total);
        const columns = await comments.evaluateAll(nodes => nodes.map(node => node.getBoundingClientRect().left));
        expect(Math.max(...columns) - Math.min(...columns)).toBeLessThan(1);
        const replyID = (await reply.getAttribute('id'))!.slice('comment-'.length);
        const rootID = (await root.getAttribute('id'))!.slice('comment-'.length);
        await deep.getByTestId('comment-parent-link').click();
        await expect(page).toHaveURL(new RegExp(`#comment-${replyID}$`));
        await expect(reply).toBeVisible();
        await expect(comments).toHaveCount(total);
        expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
        if (n===1) await capture('discussion-level-'+level);
        await reply.getByTestId('comment-parent-link').click();
        await expect(page).toHaveURL(new RegExp(`#comment-${rootID}$`));
        await expect(root).toBeVisible();
        await page.getByTestId('book-parent').click();
        await expect(page).toHaveURL(new RegExp(`/deep-book-${level}$`));
      }
    }
    await page.getByTestId('book-parent').click();
    await expect(page).toHaveURL(/\/deep-book-2$/);
    await page.getByTestId('book-parent').click();
    await expect(page).toHaveURL(/\/deep-book-1$/);
  }
  await signIn(page,readerEmail!,readerPassword!);
  await page.goto('/deep-chapter-3-1');
  const previousTotal = await page.getByTestId('comment-entry').count();
  const deepest = page.getByTestId('comment-entry').filter({hasText:'Level 3:'});
  const parentID = (await deepest.getAttribute('id'))!.slice('comment-'.length);
  await deepest.getByTestId('comment-reply').click();
  await expect(page.locator('#id_reply_to')).toHaveValue(parentID);
  const message = 'A new reply to the deepest discussion '+siteTheme;
  await page.getByTestId('comment-content').fill(message);
  await page.getByTestId('comment-submit').click();
  await expect(page.getByTestId('comment-entry').last()).toContainText(message);
  await expect(page.getByTestId('comment-entry').filter({hasText:message})).toBeVisible();
  await expect(page.getByTestId('article-comment-count')).toHaveText(String(previousTotal+1));
  await page.getByTestId('comment-entry').filter({hasText:message}).getByTestId('comment-parent-link').click();
  await expect(page).toHaveURL(new RegExp(`#comment-${parentID}$`));
  await expect(page.getByTestId('comment-entry').filter({hasText:'Level 3:'})).toBeVisible();
  await expect(page.getByTestId('comment-entry').filter({hasText:message})).toBeVisible();
});

test('the owner\'s home introduction stands under the Folio nameplate and keeps its script', async ({ page }) => {
  test.skip(siteTheme !== 'folio' || process.env.SOLITUDES_HOMETOP_FIXTURE !== '1');
  for (const width of [1440, 768, 390, 320]) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/');
    await page.evaluate(async () => { await document.fonts.ready; });
    const masthead = page.getByTestId('folio-masthead');
    const custom = page.getByTestId('home-top-content');
    // One thing stands under the nameplate: the introduction, in place of the
    // site description. Printed together they greeted the reader twice.
    await expect(custom).toHaveCount(1);
    await expect(masthead.locator('h1 + p')).toHaveCount(0);
    const description = await page.locator('meta[name="description"]').getAttribute('content');
    expect(description).toMatch(/\S/);
    await expect(page.locator('#main-content')).not.toContainText(description!);
    const [name, intro, dateline, stories] = [
      (await masthead.locator('h1').first().boundingBox())!, (await custom.boundingBox())!,
      (await masthead.locator('.journal-tools').boundingBox())!, (await page.getByTestId('folio-frontpage').boundingBox())!];
    expect(intro.y, 'the introduction follows the name').toBeGreaterThanOrEqual(name.y + name.height);
    expect(dateline.y, 'the dateline closes the masthead under it').toBeGreaterThanOrEqual(intro.y + intro.height);
    expect(Math.abs((intro.x + intro.width / 2) - (name.x + name.width / 2)), 'centred under the name').toBeLessThanOrEqual(1);
    // The dateline dates the stories, so nothing stands between the two.
    const gap = stories.y - (dateline.y + dateline.height);
    expect(gap).toBeGreaterThanOrEqual(0);
    expect(gap, 'the stories follow the dateline directly').toBeLessThan(48);
    // The lead story opens in the upper part of the first screen, not below its fold.
    expect(stories.y, `${width}px`).toBeLessThan(width >= 768 ? 520 : 600);
    // It is the owner's to mark up; the theme lends it the page's serif and ink.
    const lettering = await custom.evaluate(node => ({ family: getComputedStyle(node).fontFamily, ink: getComputedStyle(node).color, page: getComputedStyle(document.body).color, rule: getComputedStyle(node).borderBottomWidth }));
    expect(lettering.family).toMatch(/^"?Source Serif 4/);
    expect(lettering.ink).toBe(lettering.page);
    expect(lettering.rule, 'no band of its own').toBe('0px');
    await expect(page.locator('#garden-beds')).toHaveText('3');
    await expect(page.locator('#garden-plants')).toHaveText('12');
    await expect(page.locator('.homepage-btn')).toHaveAttribute('href', 'https://garden.example/guide');
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
});

test('server failures hide internal details in both HTML and plain-text responses', async ({ page, request }) => {
  const html = await page.goto('/__e2e/server-error', { waitUntil: 'domcontentloaded' });
  expect(html?.status()).toBe(500);
  await expect(page.locator('body')).not.toContainText('private-database-token-must-not-leak');
  await expect(page.locator('body')).toContainText('500');
  expect(html?.headers()['cache-control']).toContain('no-store');

  const plain = await request.get('/__e2e/server-error', { headers: { Accept: 'text/plain' } });
  expect(plain.status()).toBe(500);
  expect(await plain.text()).not.toContain('private-database-token-must-not-leak');
  expect(plain.headers()['cache-control']).toContain('no-store');
});

test('invalid application metadata cannot initiate authorization', async ({ page }) => {
  const clientID = process.env.E2E_INVALID_OIDC_CLIENT_ID;
  test.skip(!clientID || !oidcRedirectURI, 'Requires an isolated invalid client.');
  const query = new URLSearchParams({client_id:clientID!, redirect_uri:oidcRedirectURI!, response_type:'code', scope:'openid',
    code_challenge:createHash('sha256').update('v'.repeat(64)).digest('base64url'), code_challenge_method:'S256'});
  const response = await page.request.get('/authorize?'+query, {maxRedirects:0});
  expect(response.status()).toBe(400);
  expect(response.headers()['location']).toBeUndefined();
  expect(await response.text()).not.toContain('javascript:');
});

test('mention popup follows the caret through wrapping, scrolling and IME composition', async ({page}) => {
  await signIn(page, readerEmail!, readerPassword!);
  await page.goto('/' + articleSlug);
  await checkMentionCaret(page);
});

test('comment mentions pick real accounts at the caret without changing the reply', async ({ page }) => {
  await signIn(page, readerEmail!, readerPassword!);
  await page.goto('/' + articleSlug);
  const field = page.getByTestId('comment-content');
  const menu = page.getByTestId('comment-mentions');
  const choice = page.locator('[data-testid="comment-mention-option"][data-handle="@follower_reader"]');
  const searches: string[] = [];
  page.on('request', request => {
    if (request.url().includes('/api/comment/mentions')) searches.push(request.url());
  });
  // A popup is deliberately hidden when its caret is outside the viewport.
  // Focus the field as a reader would, rather than filling an offscreen input.
  await field.scrollIntoViewIfNeeded();
  await field.click();
  await field.fill('`@code` mail@example.org');
  await expect(menu).toBeHidden();
  await field.fill('谢谢@follower_');
  await expect(choice).toBeVisible();
  await expect(choice).toHaveAttribute('aria-selected', 'true');
  await expect(choice).toContainText('Browser Follower');
  await field.press('Enter');
  await expect(field).toHaveValue('谢谢@follower_reader ');
  await expect(menu).toBeHidden();
  await expect(page.locator('#id_reply_to')).toHaveValue('');
  await page.setViewportSize({width: 390, height: 780});
  await field.scrollIntoViewIfNeeded();
  await field.fill('before  after');
  await field.evaluate((element: HTMLTextAreaElement) => element.setSelectionRange(7, 7));
  await page.keyboard.insertText('@follower_reader');
  await expect(choice).toBeInViewport();
  await choice.click();
  await expect(field).toHaveValue('before @follower_reader after');
  await expect(field).toBeFocused();
  await field.fill('Thanks @foll');
  await expect(choice).toBeVisible();
  await field.press('Escape');
  await expect(menu).toBeHidden();
  await expect(field).toHaveValue('Thanks @foll');
  expect(searches.length).toBeGreaterThan(0);
  expect(searches.every(url => !url.includes('example.org') && !url.includes('before') && !url.includes('resolve'))).toBeTruthy();
  await field.fill('谢谢@follower_reader');
  await expect(choice).toBeVisible();
  await field.press('Tab');
  await expect(field).toHaveValue('谢谢@follower_reader ');
  const response = page.waitForResponse(r => r.url().endsWith('/api/comment') && r.request().method() === 'POST');
  await page.getByTestId('comment-submit').click();
  expect((await response).status()).toBe(200);
  // The form navigates as soon as it decodes the body. Check the actual
  // destination instead of racing that navigation for the response bytes.
  await expect(page).toHaveURL(/\?thread=([a-f0-9-]{36})#comment-\1$/);
  const id = new URL(page.url()).searchParams.get('thread');
  const posted = page.locator('#comment-' + id);
  await expect(posted.locator('a.mention')).toHaveAttribute('href', '/@follower_reader');
  await expect(posted.locator('a.mention')).toHaveText('@Browser Follower');
  await expect(posted.locator('a.mention')).toHaveAttribute('title', '@follower_reader');
  await expect(posted.getByTestId('comment-permalink')).toHaveAttribute('href', '/' + articleSlug + '#comment-' + id);
  await posted.getByTestId('comment-permalink').click();
  await expect(page).toHaveURL(new RegExp('/' + articleSlug + '#comment-' + id + '$'));
  await expect(posted).toHaveClass(/comment-focused/);
  await expect(page.getByTestId('comment-back-to-article')).toHaveAttribute('href', '/' + articleSlug);
  await page.goto('/replies/' + id);
  await expect(page.getByTestId('site-article')).toContainText(articleTitle!);
  await expect(page.locator('.h-entry')).toHaveCount(1);
  await expect(page.locator('.h-entry .e-content a.mention')).toHaveText('@Browser Follower');
  const site = new URL(page.url());
  await expect(page.locator('.h-entry .u-in-reply-to')).toHaveAttribute('href', `${site.origin}/${articleSlug}/v1`);
  await expect(page.locator('link[rel=canonical]')).toHaveAttribute('href', `https://${site.host}/${articleSlug}`);
  await expect(posted).toHaveClass(/comment-focused/);
  await expect(page.getByTestId('comment-location')).toBeInViewport();
  await page.getByTestId('comment-back-to-article').click();
  await expect(page).toHaveURL(new RegExp('/'+articleSlug+'$'));
});

test('article comment submission and reply use shared site selectors', async ({ page }) => {
  test.skip(!articleSlug || !articleTitle, 'Set E2E_ARTICLE_SLUG and E2E_ARTICLE_TITLE (isolated test data).');
  test.skip(!readerEmail, 'Set the reader account (isolated test data).');
  await signIn(page, readerEmail!, readerPassword!);
  const article = await page.goto('/' + articleSlug, { waitUntil: 'domcontentloaded' });
  expect(article?.status()).toBe(200);
  await expect(page.getByTestId('site-article')).toContainText(articleTitle!);
  for (const id of ['comment-form', 'comment-content', 'comment-submit']) {
    await expect(page.getByTestId(id)).toBeVisible();
  }
  const submit = page.getByTestId('comment-submit');
  const original = await submit.innerText();
  page.once('dialog', dialog => dialog.accept());
  await submit.click();
  await expect(submit).toHaveText(original);
  await expect(submit).toBeEnabled();
  await page.route('**/api/comment', route => route.fulfill({json: {pending: true}}), {times: 1});
  await page.getByTestId('comment-content').fill('Awaiting moderation');
  await submit.click();
  await expect(page.getByTestId('comment-pending')).toHaveText(/review|审核/);
  await expect(page.getByTestId('comment-content')).toHaveValue('');
  const comment = `Browser comment ${Date.now()}`;
  await page.getByTestId('comment-content').fill(comment);
  await page.getByTestId('comment-submit').click();
  await expect(page.getByText(comment, { exact: true })).toBeVisible();
  await page.getByTestId('comment-reply').last().click();
  await expect(page.locator('#id_reply_to')).not.toHaveValue('');
});

test('Cactus article menu stays aligned and usable through resize and scroll', async ({ page }) => {
  test.skip(siteTheme !== 'cactus', 'Cactus article navigation.');
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  for (const width of [768, 900, 1200, 1440]) {
    await page.setViewportSize({ width, height: 700 });
    await page.goto('/visual-long-article', { waitUntil: 'domcontentloaded' });
    const toggle = page.locator(width < 900 ? '#menu-icon-tablet' : '#menu-icon');
    await expect(toggle).toBeVisible();
    if (await toggle.getAttribute('aria-expanded') === 'false') await toggle.click();
    const link = page.locator('#header-post #nav a').last();
    await expect(link).toBeVisible();
    const buttonBox = (await toggle.boundingBox())!;
    const linkBox = (await link.boundingBox())!;
    expect(buttonBox.height, 'desktop menu stays compact').toBe(32);
    expect(linkBox.height, 'desktop links keep the original text-height hit area').toBe(15);
    expect(Math.abs(buttonBox.y + buttonBox.height / 2 - linkBox.y - linkBox.height / 2), `menu alignment at ${width}px`).toBeLessThan(2);
    await page.evaluate(() => window.scrollTo(0, 200));
    await expect.poll(() => page.evaluate(() => window.scrollY)).toBeGreaterThan(64);
    await expect(toggle).toBeVisible();
    await expect(toggle).toHaveAttribute('aria-expanded', 'true');
    await expect(link).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(toggle).toHaveAttribute('aria-expanded', 'false');
    await expect(toggle).toBeFocused();
    await expect(link).not.toBeVisible();
    await page.keyboard.press('Enter');
    await expect(link).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
  for (const route of ['/search/', '/visual-page', '/visual-closed-1', '/visual-closed-2']) {
    await page.goto(route, { waitUntil: 'domcontentloaded' });
    await page.evaluate(() => window.scrollTo(0, 300));
  }
  await page.setViewportSize({ width: 390, height: 900 });
  await page.goto('/visual-editor-post', { waitUntil: 'domcontentloaded' });
  await page.locator('#menu-footer').click();
  expect((await page.locator('#nav-footer ul').evaluate(node => getComputedStyle(node).gridTemplateColumns)).split(' ')).toHaveLength(2);
  for (const link of await page.locator('#nav-footer a').all()) {
    const box = (await link.boundingBox())!;
    expect(box.height, 'mobile article navigation labels must not split into narrow vertical columns').toBe(44);
  }
  expect(errors, 'article, page and search scripts must not fail on scroll or missing comment forms').toEqual([]);
});

test('Cactus article menu retains previous next and back to top without panel decoration', async ({page}) => {
  test.skip(siteTheme !== 'cactus');
  test.setTimeout(90000);
  for (const width of [501,768,900,1200,1440,1920]) {
    await page.setViewportSize({width,height:700});
    for (const direction of ['previous','next']) {
      await page.goto('/visual-editor-post');
      const toggle = page.locator('#menu-icon, #menu-icon-tablet').filter({visible:true});
      if (await toggle.getAttribute('aria-expanded') === 'false') await toggle.click();
      const link = page.getByTestId('article-'+direction);
      await expect(link).toBeVisible();
      const href = (await link.getAttribute('href'))!;
      expect(href).toMatch(/^\/[^/]/);
      await link.click();
      await expect.poll(()=>new URL(page.url()).pathname).toBe(href);
      await expect(page.getByTestId('site-article')).toBeVisible();
    }
    await page.goto('/visual-long-article');
    await page.evaluate(()=>window.scrollTo(0,600));
    await expect.poll(()=>page.evaluate(()=>window.scrollY)).toBeGreaterThan(300);
    const toggle = page.locator('#menu-icon, #menu-icon-tablet').filter({visible:true});
    if (await toggle.getAttribute('aria-expanded') === 'false') await toggle.click();
    // Below 900px the reader opens the menu over the text, so its parts take
    // the page colour to hide the text beneath; still no card, shadow or border.
    const pageColour = await page.evaluate(() => getComputedStyle(document.body).backgroundColor);
    for (const selector of ['#header-post','#header-post #nav','#actions','#toc']) {
      const node = page.locator(selector);
      await expect(node).toBeVisible();
      await expect(node).toHaveCSS('background-color', width >= 900 || selector === '#header-post' ? 'rgba(0, 0, 0, 0)' : pageColour);
      await expect(node).toHaveCSS('box-shadow','none');
      await expect(node).toHaveCSS('border-top-width','0px');
    }
    await page.getByTestId('article-back-top').click();
    await expect.poll(()=>page.evaluate(()=>window.scrollY)).toBe(0);
    expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
  // An end chapter must not manufacture a nonexistent neighbour.
  await page.goto('/deep-chapter-3-1');
  await expect(page.getByTestId('article-previous')).toHaveCount(0);
  await expect(page.getByTestId('article-next')).toHaveAttribute('href','/deep-chapter-3-2');
  await page.goto('/deep-chapter-3-2');
  await expect(page.getByTestId('article-previous')).toHaveAttribute('href','/deep-chapter-3-1');
  await expect(page.getByTestId('article-next')).toHaveCount(0);
});

test('Cactus action buttons do not move under the pointer and share works on the first click', async ({ page, browser }) => {
  test.skip(siteTheme !== 'cactus', 'Cactus article actions.');
  for (const width of [900, 1200, 1440, 1800, 1920]) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/visual-editor-post', { waitUntil: 'load' });
    const toggle = page.locator('#menu-icon');
    if (await toggle.getAttribute('aria-expanded') === 'false') await toggle.click();
    await expect(page.locator('#actions')).toBeVisible();
    for (const action of await page.locator('#actions .icon').all()) {
      await page.mouse.move(0, 0);
      const before = (await action.boundingBox())!;
      await page.mouse.move(before.x + before.width / 2, before.y + before.height / 2, { steps: 8 });
      const after = (await action.boundingBox())!;
      expect(after, 'hover labels must never move the click target').toEqual(before);
      const hint = action.locator('..').locator('.action-hint');
      const targetTitle = await action.getAttribute('title');
      await expect(hint).toBeVisible();
      await expect(hint).toHaveText(targetTitle || (await action.getAttribute('aria-label'))!);
      await expect(page.locator('#actions .action-hint').filter({visible:true})).toHaveCount(1);
      await expect(hint).toHaveCSS('background-color','rgba(0, 0, 0, 0)');
      await expect(hint).toHaveCSS('pointer-events','none');
      const hintBox = (await hint.boundingBox())!;
      const toolbar = (await page.locator('#actions').boundingBox())!;
      expect(hintBox.x).toBeGreaterThanOrEqual(0);
      expect(hintBox.x+hintBox.width).toBeLessThan(toolbar.x);
    }
    await page.mouse.move(0,0);
    await expect(page.locator('#actions .action-hint').filter({visible:true})).toHaveCount(0);
    const share = page.locator('#actions [data-share-open]');
    const box = (await share.boundingBox())!;
    // Raw coordinates: locator.click() would retry/re-aim and hide this regression.
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2, { steps: 8 });
    await page.mouse.click(box.x + box.width / 2, box.y + box.height / 2);
    await expect(page.getByTestId('article-share-dialog')).toBeVisible();
    await expect(page.getByTestId('article-share-copy')).toBeFocused();
    await page.keyboard.press('Escape');
    await expect(page.getByTestId('article-share-dialog')).not.toBeVisible();
    await expect(share).toBeFocused();
  }
  const touchContext = await browser.newContext({ hasTouch: true });
  try {
    const touchPage = await touchContext.newPage();
    for (const width of [900, 1440]) {
      await touchPage.setViewportSize({ width, height: 900 });
      await touchPage.goto(new URL('/visual-editor-post', process.env.E2E_BASE_URL!).href, { waitUntil: 'load' });
      const toggle = touchPage.locator('#menu-icon');
      if (await toggle.getAttribute('aria-expanded') === 'false') await toggle.tap();
      expect((await toggle.boundingBox())!.height).toBe(44);
      await touchPage.getByTestId('article-share-menu').tap();
      const panel = (await touchPage.getByTestId('article-share-dialog').boundingBox())!;
      expect(panel.x).toBeGreaterThanOrEqual(0);
      expect(panel.x + panel.width).toBeLessThanOrEqual(width);
      await touchPage.locator('[data-share-close]').tap();
    }
  } finally {
    await touchContext.close();
  }
});

test('Cactus action title hints support keyboard focus and long titles without moving controls', async ({page}) => {
  test.skip(siteTheme !== 'cactus');
  for (const width of [501,900,1440,1920]) {
    await page.setViewportSize({width,height:900});
    await page.goto('/visual-editor-post');
    const toggle = page.locator('#menu-icon, #menu-icon-tablet').filter({visible:true});
    if (await toggle.getAttribute('aria-expanded') === 'false') await toggle.click();
    await page.mouse.move(0,0);
    await page.keyboard.press('Tab');
    for (const action of await page.locator('#actions .icon').all()) {
      const before = (await action.boundingBox())!;
      await action.focus();
      const hint = action.locator('..').locator('.action-hint');
      await expect(hint).toBeVisible();
      await expect(page.locator('#actions .action-hint').filter({visible:true})).toHaveCount(1);
      expect(await action.boundingBox()).toEqual(before);
    }
    const action = page.getByTestId('article-previous');
    const title = '把读者的问题变成下一篇文章：多作者协作中的阅读、讨论与修订 / A very long article title '+ 'unbroken'.repeat(15);
    const hint = action.locator('..').locator('.action-hint');
    await action.evaluate((node,title)=>node.setAttribute('title',title),title);
    await hint.evaluate((node,title)=>{node.textContent=title;},title);
    const before = (await action.boundingBox())!;
    await action.focus();
    await expect(hint).toBeVisible();
    await expect(action).toHaveAttribute('title',title);
    const box = (await hint.boundingBox())!;
    const line = await hint.evaluate(node=>parseFloat(getComputedStyle(node).lineHeight));
    expect(box.height).toBeLessThanOrEqual(line*2+1);
    expect(box.x).toBeGreaterThanOrEqual(0);
    expect(await action.boundingBox()).toEqual(before);
    await page.keyboard.press('Escape');
    await expect(toggle).toBeFocused();
    await expect(hint).not.toBeVisible();
  }
});

test('closed articles and pages remain error-free for all viewer roles', async ({ page }) => {
  test.skip(!adminEmail || !readerEmail || !editorEmail, 'Requires isolated accounts.');
  const errors: string[] = [];
  page.on('pageerror', error => errors.push(error.message));
  for (const role of ['guest', 'reader', 'editor', 'admin'] as const) {
    if (role !== 'guest') await signIn(page, role === 'admin' ? adminEmail! : role === 'editor' ? editorEmail! : readerEmail!, role === 'admin' ? adminPassword! : readerPassword!);
    for (const route of ['/visual-closed-1', '/visual-closed-2']) {
      expect((await page.goto(route, { waitUntil: 'load' }))?.status()).toBe(200);
      await expect(page.getByTestId('comment-form')).toHaveCount(0);
      // Comments written before closing stay readable, but offer no reply:
      // the reply buttons once stayed and pointed at a form that was gone.
      await expect(page.getByTestId('comment-entry')).toHaveCount(1);
      await expect(page.getByTestId('comment-reply')).toHaveCount(0);
      // The notice says when comments closed; a reply held since then stays hidden (one entry above).
      const closureTime = page.getByTestId('comments-closed').locator('time');
      await expect(closureTime).toHaveAttribute('datetime', '2026-12-01T09:00:00Z');
      await expect(closureTime).toContainText('2026');
      expect(errors).toEqual([]);
    }
    if (role !== 'guest') {
      await page.goto('/account');
      await page.getByTestId('account-logout').click();
    }
  }
});

test('comment previews are unnumbered without removing Markdown list numbers or reusing stale styles', async ({ page }) => {
  // Old asset URLs can stay in a returning visitor's cache for 30 days.
  // Poison those URLs so accidentally restoring one fails this regression.
  await page.route(/\/static\/site\/(cactus\/css\/main\.css\?v2026092706|folio\/css\/style\.css\?v2026092705)$/, route =>
    route.fulfill({ contentType: 'text/css', body: '.home-comments-list, .note-comments-preview { list-style: decimal !important; }' }));
  for (const width of [1280, 390]) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/', { waitUntil: 'load' });
    for (const selector of ['.home-comments-list', '.note-comments-preview']) {
      const list = page.locator(selector).first();
      await expect(list).toBeVisible();
      expect(await list.evaluate(node => node.tagName)).toBe('UL');
      await expect(list).toHaveCSS('list-style-type', 'none');
      for (const item of await list.locator(':scope > li').all()) {
        await expect(item).toHaveCSS('list-style-type', 'none');
        expect(await item.evaluate(node => getComputedStyle(node, '::before').content)).toMatch(/^(none|normal|"")$/);
      }
    }
    await page.goto('/visual-page', { waitUntil: 'load' });
    const ordered = page.getByTestId('site-page').locator('ol').filter({ hasText: 'Choose a story' });
    await expect(ordered).toBeVisible();
    await expect(ordered).toHaveCSS('list-style-type', 'decimal');
  }
});

const panorama = {
  contentType: 'image/svg+xml',
  body: '<svg xmlns="http://www.w3.org/2000/svg" width="4800" height="600"><rect width="4800" height="600" fill="teal"/></svg>',
};

async function expectPanoramaToFit(page: Page, column: Locator) {
  const image = column.locator('img[alt="Panorama"]');
  await image.scrollIntoViewIfNeeded();
  await expect(image).toHaveJSProperty('naturalWidth', 4800);
  for (const width of [320, 768, 1280]) {
    await page.setViewportSize({ width, height: 900 });
    const box = (await image.boundingBox())!;
    const bounds = (await column.boundingBox())!;
    expect(box.width).toBeGreaterThan(0);
    expect(box.height).toBeCloseTo(box.width / 8, 1);
    expect(box.x).toBeGreaterThanOrEqual(bounds.x - 1);
    expect(box.x + box.width).toBeLessThanOrEqual(bounds.x + bounds.width + 1);
    expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0);
  }
}

test('wide images fit notes, full posts and revision columns without enlarging icons', async ({ page }) => {
  await page.route('**/panorama.svg', route => route.fulfill(panorama));
  await page.route('**/thumbnail.svg', route => route.fulfill({
    contentType: 'image/svg+xml',
    body: '<svg xmlns="http://www.w3.org/2000/svg" width="12" height="8"><rect width="12" height="8"/></svg>',
  }));
  for (const [route, column] of [
    ['/notes/', page.locator('[data-note-slug="visual-note"]').getByTestId('note-content')],
    ['/visual-note', page.locator('[data-reading-content]')],
    ['/visual-revisions/compare/v1...v51', page.locator('.compare-prose:visible').first()],
  ] as const) {
    await page.goto(route, { waitUntil: 'domcontentloaded' });
    await column.evaluate(node => {
      node.insertAdjacentHTML('beforeend', `<p>
        <img alt="Panorama" src="/panorama.svg" style="width:4800px;min-width:4800px;max-width:4800px;height:600px">
        <img alt="Thumbnail" src="/thumbnail.svg">
      </p>`);
    });
    await expectPanoramaToFit(page, column);
    await expect(column.getByAltText('Thumbnail')).toHaveCSS('width', '12px');
  }
});

async function expectLocalScroll(block: Locator) {
  await expect(block).toHaveCSS('overflow-x', 'auto');
  const canReachEnd = await block.evaluate(element => {
    // Highlight.js moves horizontal scrolling from the pre to its code child.
    const code = element.querySelector(':scope > code');
    const scroller = code && getComputedStyle(code).overflowX === 'auto' ? code : element;
    const end = scroller.scrollWidth - scroller.clientWidth;
    if (end <= 0 || scroller.clientWidth === 0) return false;
    const start = scroller.scrollLeft;
    scroller.scrollLeft = end;
    const reached = Math.abs(scroller.scrollLeft - end) <= 1;
    scroller.scrollLeft = start;
    return reached;
  });
  expect(canReachEnd).toBe(true);
  expect(await block.page().evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0);
}

test('wide tables and code scroll inside notes and profile introductions', async ({ page }) => {
  await page.setViewportSize({width: 320, height: 900});
  for (const [route, column] of [
    ['/notes/', page.locator('[data-note-slug="visual-note"]').getByTestId('note-content')],
    ['/users/' + process.env.E2E_READER_ID, page.getByTestId('public-profile-bio')],
  ] as const) {
    await page.goto(route, {waitUntil: 'domcontentloaded'});
    await column.evaluate(node => {
      node.innerHTML = '<pre><code>' + '0123456789'.repeat(50) + '</code></pre>' +
        '<table><tbody><tr>' + '<td>Column</td>'.repeat(40) + '</tr></tbody></table>';
    });
    await expectLocalScroll(column.locator('pre'));
    await expectLocalScroll(column.locator('table'));
    // Reproduce Highlight.js's nested scroll area even when its CDN is offline.
    await column.locator('pre > code').evaluate(code => {
      code.style.display = 'block';
      code.style.overflowX = 'auto';
    });
    await expectLocalScroll(column.locator('pre'));
  }
});

test('long names leave space for the note excerpt and wrap in full discussions and profiles', async ({ page }) => {
  await page.setViewportSize({width: 320, height: 900});
  const name = 'W'.repeat(80);
  const entry = page.locator('[data-note-slug="visual-note-discussion"]').getByTestId('note-comment')
    .filter({ has: page.getByTestId('comment-author-link') }).first();
  for (const [route, author] of [
    ['/notes/', entry.getByTestId('comment-author-link')],
    ['/visual-note-discussion', page.getByTestId('comment-entry').getByTestId('comment-author-link').first()],
    ['/users/' + process.env.E2E_READER_ID, page.locator('h1.p-name')],
  ] as const) {
    await page.goto(route, { waitUntil: 'domcontentloaded' });
    await author.evaluate((node, name) => { node.textContent = name; }, name);
    await expect(author).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(320);
    if (route === '/notes/') {
      expect((await entry.getByTestId('note-comment-link').boundingBox())!.width).toBeGreaterThan(40);
    } else {
      const lines = await author.evaluate(node => {
        const range = document.createRange();
        range.selectNodeContents(node);
        const box = node.getBoundingClientRect();
        return Array.from(range.getClientRects(), line =>
          line.left >= box.left - 1 && line.right <= box.right + 1 &&
          line.top + line.height / 2 >= box.top && line.top + line.height / 2 <= box.bottom);
      });
      expect(lines.length).toBeGreaterThan(1);
      expect(lines.every(Boolean)).toBe(true);
    }
  }
});

test('notes keep compact comments inside the bubble and author metadata outside', async ({ page }) => {
  for (const width of [1280, 390, 320]) {
    await page.setViewportSize({ width, height: 900 });
    for (const route of ['/', '/notes/']) {
      await page.goto(route, { waitUntil: 'domcontentloaded' });
      const quiet = page.locator('[data-note-slug="visual-note"]');
      const busy = page.locator('[data-note-slug="visual-note-discussion"]');
      for (const entry of [quiet, busy]) {
        await expect(entry).toBeVisible();
        if (siteTheme === 'cactus') await expect(entry.getByTestId('note-bubble')).toHaveCSS('border-style', 'dashed');
        await expect(entry.getByTestId('note-content').getByTestId('article-author-link')).toHaveCount(0);
        // Read both boxes in one step: web fonts arriving between two separate reads move the page under the first one.
        const [contentBottom, bylineTop] = await entry.evaluate(node => [
          node.querySelector('[data-testid="note-bubble"]')!.getBoundingClientRect().bottom,
          node.querySelector('[data-testid="note-byline"]')!.getBoundingClientRect().top]);
        expect(bylineTop, 'author row belongs outside and below the content bubble').toBeGreaterThanOrEqual(contentBottom);
        await expect(entry.getByTestId('article-author-link')).toHaveAttribute('href', /^\/users\//);
        await expect(entry.getByTestId('note-reply-link')).toBeVisible();
      }
      await expect(quiet.getByTestId('note-comments')).toHaveCount(0);
      await expect(busy.getByTestId('note-comment')).toHaveCount(4);
      await expect(busy.getByTestId('note-comment-link')).toHaveText([
        /^Guest note reply:/, /^Member note reply:/, /^Editor note reply:/, /^Admin note reply:/,
      ]);
      // Registered readers carry no role label; authors, administrators and guests do.
      for (const role of ['admin', 'editor', 'guest']) await expect(busy.locator('.role-' + role)).toHaveCount(1);
      await expect(busy.locator('.role-user')).toHaveCount(0);
      await expect(busy).not.toContainText('note-spam-must-not-render');
      await expect(busy.getByTestId('comment-author-link')).toHaveCount(3);
      const bubble = busy.getByTestId('note-bubble');
      await expect(bubble.getByTestId('note-comments')).toHaveCount(1);
      // Folio animates the whole entry, so compare both rectangles in the same frame.
      const {topGap, bottomGap, height} = await bubble.evaluate(node => {
        const bounds = node.getBoundingClientRect();
        const preview = node.querySelector('[data-testid="note-comments"]')!.getBoundingClientRect();
        return {topGap: preview.top - bounds.top, bottomGap: bounds.bottom - preview.bottom, height: preview.height};
      });
      expect(topGap).toBeGreaterThan(0);
      expect(bottomGap).toBeGreaterThan(0);
      expect(height).toBeGreaterThan(0);
      expect(height, 'four comment previews remain compact at every width').toBeLessThan(130);
      if (siteTheme === 'indie') {
        const {border, gaps} = await busy.getByTestId('note-comments').evaluate(list => {
          const border = parseFloat(getComputedStyle(list).borderLeftWidth);
          const edge = list.getBoundingClientRect().left + border;
          const gaps = Array.from(list.querySelectorAll('.note-comment-byline'), row => row.getBoundingClientRect().left - edge);
          return {border, gaps};
        });
        expect(border).toBeGreaterThan(0);
        expect(gaps).toHaveLength(4);
        for (const gap of gaps) expect(gap, 'compact space between the rule and each author').toBeCloseTo(width === 1280 ? 12 : 10, 1);
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
      const link = busy.getByTestId('note-comment-link').first();
      const target = await link.getAttribute('href');
      const badgeColors = await busy.locator('.comment-role').evaluateAll(badges => badges.map(badge => ({
        role: Array.from(badge.classList).find(name => name.startsWith('role-'))!,
        color: getComputedStyle(badge).color,
      })));
      await link.click();
      await expect(page).toHaveURL(new RegExp(target!.replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + '$'));
      await expect(page.locator(new URL(page.url()).hash)).toBeVisible();
      // A direct link keeps the entire flat page and its other role badges.
      await expect(page.getByTestId('comment-entry')).toHaveCount(4);
      for (const badge of badgeColors) {
        await expect(page.getByTestId('comment-role').and(page.locator('.' + badge.role)).first(),
          'article comments preserve the readable role colors from the preview').toHaveCSS('color', badge.color);
      }
    }
  }
});

test('public profiles show content directly without redundant anchor controls', async ({ page }) => {
  test.setTimeout(90000);
  test.skip(!adminEmail || !readerEmail || !editorEmail, 'Requires isolated profile fixtures.');
  await page.emulateMedia({ reducedMotion: 'reduce' });
  const adminID = process.env.E2E_ADMIN_ID!;
  for (const role of ['guest', 'reader', 'editor', 'admin'] as const) {
    const email = role === 'admin' ? adminEmail : role === 'editor' ? editorEmail : readerEmail;
    const ownerID = role === 'guest' || role === 'admin' ? adminID :
      role === 'reader' ? process.env.E2E_READER_ID! : process.env.E2E_EDITOR_ID!;
    if (role !== 'guest') await signIn(page, email!, role === 'admin' ? adminPassword! : readerPassword!);
    for (const width of [1280, 390, 320]) {
      await page.setViewportSize({ width, height: 900 });
      await page.goto(`/users/${ownerID}`, { waitUntil: 'domcontentloaded' });
      // The circle and edit links sit in the line of facts under the name; a
      // back-link toolbar and a "Public profile" kicker were furniture.
      await expect(page.locator('.public-profile-meta').getByTestId('profile-reader-circle')).toBeVisible();
      await expect(page.locator('.public-profile-meta').getByTestId('profile-edit-link')).toHaveCount(role === 'guest' ? 0 : 1);
      await expect(page.locator('.public-profile-toolbar, .public-profile-eyebrow, .public-profile-header .section-label')).toHaveCount(0);
      await expect(page.locator('.public-profile-identity h1 a')).toHaveCount(0);
      await expect(page.locator('.public-profile-header a[href^="#"]')).toHaveCount(0);
      await expect(page.locator('#profile-articles')).toBeVisible();
      await expect(page.locator('#profile-comments')).toBeVisible();
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
      await page.getByTestId('profile-reader-circle').focus();
      await expect(page.getByTestId('profile-reader-circle')).toHaveCSS('outline-style', 'solid');
    }
    await page.getByTestId('profile-reader-circle').click();
    await expect(page).toHaveURL(/\/readers\/$/);
    if (role !== 'guest') {
      const otherID = role === 'admin' ? process.env.E2E_READER_ID! : adminID;
      await page.goto(`/users/${otherID}`, { waitUntil: 'domcontentloaded' });
      await expect(page.getByTestId('profile-edit-link')).toHaveCount(0);
      await page.goto(`/users/${ownerID}`, { waitUntil: 'domcontentloaded' });
      await page.getByTestId('profile-edit-link').click();
      await expect(page).toHaveURL(/\/account\/profile$/);
      await page.getByTestId('account-logout').click();
    }
  }
});

test('public profiles show only public activity and comments distinguish every identity', async ({ page }) => {
  test.skip(!articleSlug || !adminEmail || !readerEmail || !editorEmail, 'Requires isolated accounts and articles.');
  const adminID = process.env.E2E_ADMIN_ID!;
  const readerID = process.env.E2E_READER_ID!;
  const editorID = process.env.E2E_EDITOR_ID!;
  await page.goto('/posts/', { waitUntil: 'domcontentloaded' });
  const listedPost = page.getByTestId('article-author-link').first().locator('xpath=ancestor::li[1]');
  await expect(listedPost).toBeVisible();
  expect(await listedPost.evaluate(node => {
    const title = node.querySelector('.post-title-row a, .article-card-title');
    const author = node.querySelector('[data-testid="article-author-link"]');
    const date = node.querySelector('time');
    return !!title && !!author && !!date &&
      !!(title.compareDocumentPosition(author) & Node.DOCUMENT_POSITION_FOLLOWING) &&
      !!(author.compareDocumentPosition(date) & Node.DOCUMENT_POSITION_FOLLOWING);
  })).toBe(true);
  await expect(listedPost.getByTestId('article-author-link')).toHaveAttribute('rel', 'author');
  await page.goto('/' + articleSlug, { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('article-author-link').first()).toHaveAttribute('href', `/users/${adminID}`);
  await expect(page.getByTestId('article-author-link').first()).toHaveAttribute('rel', 'author');
  await expect(page.locator('meta[name="author"]')).toHaveAttribute('content', /Browser Admin/);
  await expect(page.getByTestId('comment-sign-in')).toBeVisible();
  // Percent escapes are case-insensitive (%2F and %2f both mean '/').
  // Assert the full URL meaning, including nested return_to, rather than the
  // renderer's spelling of those escapes.
  for (const [testID, destination] of [['comment-sign-in', '/login'], ['comment-register', '/register']] as const) {
    const href = await page.getByTestId(testID).getAttribute('href');
    expect(href).not.toBeNull();
    const target = new URL(href!, page.url());
    expect(target.origin).toBe(new URL(page.url()).origin);
    expect(target.pathname).toBe(destination);
    expect([...target.searchParams]).toEqual([['return_to', `/${articleSlug}#reply`]]);
    expect(target.hash).toBe('');
  }
  await expect(page.getByTestId('comment-sign-in')).toHaveCSS('min-height', '44px');
  await page.getByTestId('article-author-link').first().click();
  await expect(page.getByTestId('public-profile')).toBeVisible();
  await expect(page.locator('meta[name="author"]')).toHaveAttribute('content', /Browser Admin/);
  await expect(page.locator('link[rel="canonical"]')).toHaveAttribute('href', new RegExp(`/users/${adminID}$`));
  await expect(page.locator('.public-profile-header a[href^="#"]')).toHaveCount(0);
  await expect(page.getByTestId('profile-reader-circle')).toHaveAttribute('href', '/readers/');
  await page.waitForLoadState('domcontentloaded');
  const profileArticle = page.getByTestId('public-profile-article').filter({ hasText: articleTitle! });
  // Earlier publishing tests can move this shared article off the first page.
  // Follow the actual pagination UI rather than assuming it is always recent.
  for (let n = 0; n < 20 && await profileArticle.count() === 0; n++) {
    await expect(page.locator('body')).not.toContainText('Private profile draft');
    const next = page.locator('#profile-articles').getByTestId('pagination-next');
    await expect(next, `Missing ${articleSlug} at ${page.url()}; articles: ${await page.getByTestId('public-profile-article').allTextContents()}`).toBeVisible();
    await next.click();
    await page.waitForLoadState('domcontentloaded');
  }
  await expect(profileArticle).toHaveAttribute('href', '/' + articleSlug);
  await expect(page.locator('body')).not.toContainText(adminEmail!);
  await expect(page.locator('body')).not.toContainText('Private profile draft');
  await expect(page.locator('body')).not.toContainText('Private comment content');
  await expect(page.locator('body')).not.toContainText('Spam comment content');
  await expect(page.locator('body')).not.toContainText('Reply to spam root');
  expect((await page.request.get('/users/not-a-uuid')).status()).toBe(404);
  expect((await page.request.get(`/users/${adminID}?comments_page=1001`)).status()).toBe(400);

  await page.goto('/' + articleSlug, { waitUntil: 'domcontentloaded' });
  // Guest commenting was removed: no form for a visitor, and the API refuses
  // an anonymous comment whatever identity it claims.
  await expect(page.getByTestId('comment-content')).toHaveCount(0);
  await expect(page.getByTestId('comment-sign-in')).toBeVisible();
  const anonymous = await page.request.post('/api/comment', {
    headers: { Origin: new URL(page.url()).origin },
    data: { nickname: 'Browser Admin', email: adminEmail, content: `Guest identity ${Date.now()}`, slug: articleSlug, version: 1 },
  });
  expect(anonymous.status()).toBe(401);

  await signIn(page, readerEmail!, readerPassword!, /\/account/);
  await page.goto('/account/profile', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('account-public-profile')).toHaveAttribute('href', readerProfile);
  await page.getByTestId('account-profile-nickname').fill('Browser Reader');
  await page.getByTestId('account-profile-bio').fill('<img src=x onerror=alert(1)> Reader bio');
  await page.getByTestId('account-profile-save').click();
  await expect(page).toHaveURL(/profile_updated=1/);
  await page.getByTestId('account-public-profile').click();
  await expect(page.getByTestId('public-profile-bio')).toContainText('<img src=x onerror=alert(1)>');
  await expect(page.getByTestId('public-profile-bio').locator('img')).toHaveCount(0);
  await expect(page.getByTestId('profile-edit-link')).toHaveAttribute('href', '/account/profile');
  await expect(page.locator('body')).not.toContainText(readerEmail!);
  await page.setViewportSize({ width: 390, height: 844 });
  const bioBox = (await page.getByTestId('public-profile-bio').boundingBox())!;
  const profileHeaderBox = (await page.locator('.public-profile-header').boundingBox())!;
  expect(bioBox.width, 'mobile biography uses the full card width').toBeGreaterThan(profileHeaderBox.width * .75);
  await page.setViewportSize({ width: 1280, height: 900 });

  await page.goto('/' + articleSlug, { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('comment-sign-in')).toHaveCount(0);
  await expect(page.getByTestId('comment-content')).toBeVisible();
  const memberUIMessage = `Signed-in comment ${Date.now()}`;
  await page.getByTestId('comment-content').fill(memberUIMessage);
  await page.getByTestId('comment-submit').click();
  const memberUI = page.getByTestId('comment-entry').filter({ hasText: memberUIMessage });
  // Wait for the posted comment before checking the absence of a reader badge.
  await expect(memberUI).toBeVisible();
  await expect(memberUI.getByTestId('comment-role')).toHaveCount(0);
  const postAs = async (message: string) => {
    const response = await page.request.post('/api/comment', {
      headers: { Origin: new URL(page.url()).origin },
      data: { nickname: 'Spoofed Administrator', email: 'not-a-valid-email', website: 'not-a-url', content: message,
        version: 1, slug: articleSlug },
    });
    expect(response.status()).toBe(200);
    const created = await response.json();
    await page.goto('/'+articleSlug+'?thread='+created.id+'#comment-'+created.id, { waitUntil: 'domcontentloaded' });
    const entry = page.locator('#comment-' + created.id);
    await expect(entry).toHaveAttribute('data-testid', 'comment-entry');
    await expect(entry).toContainText(message);
    return entry;
  };
  const member = await postAs(`Member identity ${Date.now()}`);
  await expect(member.getByTestId('comment-role')).toHaveCount(0);
  await expect(member.getByTestId('comment-author-link')).toHaveAttribute('href', readerProfile);
  await expect(member).not.toContainText('Spoofed Administrator');
  await page.goto(`/users/${readerID}`, { waitUntil: 'domcontentloaded' });
  expect(new URL(page.url()).pathname).toBe(readerProfile);
  // A preview permission is indexable; only noindex should exclude public profiles.
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute('content', 'max-image-preview:large');
  await expect(page.locator('link[rel="canonical"]')).toHaveAttribute('href', `https://${new URL(page.url()).host}${readerProfile}`);
  await expect(page.getByTestId('public-profile-comment').first()).toContainText('Member identity');
  await expect(page.getByTestId('public-profile-comment-article').first()).toContainText(articleTitle!);
  await page.goto('/account', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('account-logout').click();

  await signIn(page, editorEmail!, readerPassword!);
  await page.goto('/' + articleSlug, { waitUntil: 'domcontentloaded' });
  const editor = await postAs(`Editor identity ${Date.now()}`);
  await expect(editor.getByTestId('comment-role')).toContainText('Editor');
  await expect(editor.getByTestId('comment-author-link')).toHaveAttribute('href', `/users/${editorID}`);
  await page.goto('/account', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('account-logout').click();

  await signIn(page);
  await page.goto('/' + articleSlug, { waitUntil: 'domcontentloaded' });
  const admin = await postAs(`Administrator identity ${Date.now()}`);
  await expect(admin.getByTestId('comment-role')).toContainText('Administrator');
  await expect(admin.getByTestId('comment-author-link')).toHaveAttribute('href', `/users/${adminID}`);
});

test('admin navigation, authoring, identity, users, and OIDC controls share selectors', async ({ page }) => {
  test.skip(!adminEmail || !adminPassword, 'Set isolated E2E_ADMIN_EMAIL / E2E_ADMIN_PASSWORD.');
  await signIn(page);
  await page.goto('/account/publish', { waitUntil: 'domcontentloaded' });
  for (const id of ['publish-title', 'publish-slug', 'publish-tags', 'publish-template',
    'publish-content', 'publish-visibility', 'publish-submit']) {
    await expect(page.getByTestId(id)).toBeVisible();
  }
  await page.goto('/account/security', { waitUntil: 'domcontentloaded' });
  for (const id of ['account-passkey-add', 'account-password-form', 'account-current-password',
    'account-new-password', 'account-password-submit', 'account-logout']) {
    await expect(page.getByTestId(id)).toBeVisible();
  }
  await page.goto('/admin/users', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('user-role-form').first()).toBeVisible();
  await expect(page.getByTestId('user-role-select').first()).toBeVisible();
  expect((await page.goto('/admin/media', { waitUntil: 'domcontentloaded' }))?.status()).toBe(200);
  await page.goto('/admin/oidc/clients', { waitUntil: 'domcontentloaded' });
  for (const id of ['oidc-client-form', 'oidc-client-name', 'oidc-client-description', 'oidc-client-homepage', 'oidc-client-redirects',
    'oidc-client-public', 'oidc-client-submit', 'oidc-rotate-keys']) {
    await expect(page.getByTestId(id)).toBeVisible();
  }
  await expect(page.locator(`link[href*="/static/admin/${adminTheme}/"]`).first()).toHaveCount(1);
});

test('an administrator publishes from their personal workspace', async ({ page }) => {
  test.skip(!adminEmail || !adminPassword, 'Set isolated E2E_ADMIN_EMAIL / E2E_ADMIN_PASSWORD.');
  await signIn(page);
  // Exercise the real publish request even when the editor has no poll toolbar.
  await page.route('**/jquery.min.js', route => route.fulfill({
    path: path.resolve('node_modules/jquery/dist/jquery.min.js'),
    headers: { 'access-control-allow-origin': '*' },
  }));
  await page.route(/https:\/\/cdn\.jsdelivr\.net\/npm\/vditor@[^/]+\/dist\/index\.min\.js/, route =>
    route.fulfill({ contentType: 'application/javascript', body: `window.Vditor = class {
      constructor(id, options) {
        this.value = options.value || '';
        window.__testEditor = this;
        document.getElementById(id).setAttribute('data-editor-ready', 'true');
        queueMicrotask(() => { if (options.after) options.after(); });
      }
      getValue() { return this.value; }
      setValue(value) { this.value = value; }
      setTheme() {}
    };` })
  );
  await page.goto('/account/publish', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('publish-content')).toHaveAttribute('data-editor-ready', 'true');
  const slug = `e2e-ui-${Date.now()}`;
  await page.getByTestId('publish-title').fill('Browser UI post');
  await page.getByTestId('publish-slug').fill(slug);
  await page.evaluate(() => (window as any).__testEditor.setValue('Published using the real button'));
  await expect(page.locator('[data-type="note-poll"]')).toHaveCount(0);
  const [published] = await Promise.all([
    page.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === '/account/publish'),
    page.getByTestId('publish-submit').click(),
  ]);
  expect(published.status()).toBe(200);
  expect((await page.request.get('/' + slug)).status()).toBe(200);
  if (adminTheme === 'default') {
    // Default redirects to the new article; wait for its own navigation to
    // finish instead of racing it with a second page.goto().
    await expect(page).toHaveURL(new RegExp(`/${slug}$`));
  } else {
    await expect(page).toHaveURL(/\/account\/publish\?id=/);
    await page.goto('/' + slug, { waitUntil: 'domcontentloaded' });
  }
  await expect(page.getByTestId('site-article')).toContainText('Browser UI post');
  await expect(page.getByTestId('site-article')).toContainText('Published using the real button');
});

test('admin can change a reader role from the default admin workspace', async ({ page }) => {
  test.skip(!adminEmail || !adminPassword || !roleReaderEmail || !followerEmail, 'Requires isolated admin, reader and following fixtures.');
  await signIn(page);
  // Other themes register accounts in the same database. The account being
  // changed may no longer be on the first page after the redirect.
  const findAccount = async (email: string) => {
    await page.goto('/admin/users?q=' + encodeURIComponent(email), { waitUntil: 'domcontentloaded' });
    await expect(page.getByTestId('admin-user-row')).toHaveCount(1);
    await expect(page.getByTestId('admin-user-row')).toContainText(email);
  };
  const role = page.getByTestId('user-role-select');
  const save = page.getByTestId('user-role-save');
  const demote = async (confirm: boolean) => {
    await role.selectOption('user');
    const dialogShown = page.waitForEvent('dialog');
    const clicked = save.click();
    const dialog = await dialogShown;
    if (confirm) await dialog.accept();
    else await dialog.dismiss();
    await clicked;
    expect(dialog.type()).toBe('confirm');
    expect(dialog.message()).toMatch(/fediverse|联邦宇宙/);
  };
  // A verified reader already has a handle. Returning to the reader role
  // after promotion requires acknowledging the pause of the author's actor.
  const roleSaved = () => page.waitForResponse(response => response.request().method() === 'POST' && response.url().endsWith('/role'));
  await findAccount(roleReaderEmail!);
  await expect(role).toHaveValue('user');
  await role.selectOption('editor');
  const [promoted] = await Promise.all([roleSaved(), save.click()]);
  expect(promoted.status()).toBe(303);
  await findAccount(roleReaderEmail!);
  await expect(role).toHaveValue('editor');
  const [demoted] = await Promise.all([roleSaved(), demote(true)]);
  expect(demoted.status()).toBe(303);
  await findAccount(roleReaderEmail!);
  await expect(role).toHaveValue('user');
  await findAccount(followerEmail!);
  await demote(false);
  await findAccount(followerEmail!);
  await expect(role).toHaveValue('editor');
});

test('admin creates and disables an OIDC client via the UI', async ({ page }) => {
  test.skip(!adminEmail || !adminPassword, 'Requires an isolated admin fixture.');
  await signIn(page);
  await page.goto('/admin/oidc/clients', { waitUntil: 'domcontentloaded' });
  const name = `Browser client ${Date.now()}`;
  if (await page.locator('.client-create:not([open]) > summary').count()) await page.locator('.client-create > summary').click();
  await page.getByTestId('oidc-client-name').fill(name);
  await page.getByTestId('oidc-client-homepage').fill('https://browser.example.test/');
  await page.getByTestId('oidc-client-redirects').fill('http://localhost:9999/callback');
  await page.getByTestId('oidc-client-public').check();
  await page.getByTestId('oidc-client-submit').click();
  await expect(page.getByTestId('oidc-created-id')).not.toBeEmpty();
  await page.getByTestId('oidc-created-back').click();
  const client = page.locator('li').filter({ has: page.getByText(name, { exact: true }) });
  await client.getByTestId('oidc-client-disable').click();
  await expect(page.locator('li').filter({ has: page.getByText(name, { exact: true }) })).toContainText('(');
});

test('ordinary readers can register their own OIDC app but cannot manage another client', async ({ page }) => {
  test.skip(!readerEmail || !readerPassword || !oidcClientID, 'Requires isolated reader and another client.');
  await signIn(page, readerEmail!, readerPassword!, /\/account(?:\?|$)/);
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('site-account-nav')).toHaveAttribute('href', '/account');
  await page.getByTestId('site-account-nav').click();
  await expect(page).toHaveURL(/\/account$/);
  await expect(page.locator('link[href*="/static/admin/default/account.css"]')).toHaveCount(1);
  await expect(page.getByTestId('personal-navigation')).toHaveCount(1);
  await page.goto('/account/security');
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  await page.getByTestId('account-oidc-clients').click();
  await expect(page).toHaveURL(/\/account\/oidc\/clients$/);
  expect((await page.request.get('/admin/oidc/clients', { maxRedirects: 0 })).status()).toBe(403);
  await expect(page.getByText('Browser external app', { exact: true })).toHaveCount(0);
  const name = `My app ${Date.now()}`;
  if (await page.locator('.client-create:not([open]) > summary').count()) await page.locator('.client-create > summary').click();
  await page.getByTestId('oidc-client-name').fill(name);
  await page.getByTestId('oidc-client-homepage').fill('https://reader.example.test/');
  await page.getByTestId('oidc-client-redirects').fill('http://localhost:9998/callback');
  await page.getByTestId('oidc-client-public').check();
  await page.getByTestId('oidc-client-submit').click();
  const clientID = await page.getByTestId('oidc-created-id').textContent();
  expect(clientID).toBeTruthy();
  await page.getByTestId('oidc-created-back').click();
  await expect(page.getByText(name, { exact: true })).toBeVisible();
  const denied = await page.request.post(`/account/oidc/clients/${oidcClientID}/disable`,
    { headers: { Origin: new URL(page.url()).origin }, maxRedirects: 0 });
  expect(denied.status()).toBe(404);
  const forbiddenEdit = await page.request.post(`/account/oidc/clients/${oidcClientID}/metadata`, {
    headers: { Origin: new URL(page.url()).origin }, maxRedirects: 0,
    form: { name: 'Takeover', homepage_url: 'https://takeover.example.test/', redirect_uris: 'https://takeover.example.test/callback' },
  });
  expect(forbiddenEdit.status()).toBe(404);
  const own = page.locator('li').filter({ has: page.getByText(name, { exact: true }) });
  await own.locator('details summary').click();
  await own.getByTestId('oidc-client-edit-form').locator('[name="description"]').fill('Reader-owned application');
  await own.getByTestId('oidc-client-edit-form').locator('[name="homepage_url"]').fill('https://updated-reader.example.test/');
  await own.getByTestId('oidc-client-edit-save').click();
  await expect(page.locator('li').filter({ has: page.getByText(name, { exact: true }) })).toContainText('Application website');
  await expect(page.locator('li').filter({ has: page.getByText(name, { exact: true }) }).locator('a[href="' + externalLink('https://updated-reader.example.test/') + '"]')).toBeVisible();
  await page.locator('li').filter({ has: page.getByText(name, { exact: true }) }).getByTestId('oidc-client-disable').click();
  await expect(page.locator('li').filter({ has: page.getByText(name, { exact: true }) })).toContainText('(');
});

test('front account can unlink an OAuth identity and start a PKCE-protected account link', async ({ page }) => {
  test.skip(!readerEmail || !readerPassword, 'Requires an isolated reader with a linked GitHub account.');
  await signIn(page, readerEmail!, readerPassword!, /\/account(?:\?|$)/);
  await page.goto('/account/security');
  await expect(page.getByTestId('identity-hint')).toHaveText('b•••r');
  await expect(page.locator('.connected-identities')).not.toContainText(/739105|7•••5|browser-reader/);
  await expect(page.getByTestId('account-oauth-unlink')).toBeVisible();
  await expect(page.getByTestId('account-link-github')).toHaveCount(0);
  await page.getByTestId('account-oauth-unlink').click();
  await expect(page.getByTestId('account-oauth-unlink')).toHaveCount(0);
  await expect(page.getByTestId('identity-hint')).toHaveCount(0);
  await expect(page.getByTestId('account-link-github')).toBeVisible();
  const redirect = await page.request.post('/auth/github/link', {
    headers: { Origin: new URL(page.url()).origin }, maxRedirects: 0,
  });
  expect(redirect.status()).toBe(302);
  const url = new URL(redirect.headers()['location']!);
  expect(url.origin).toBe('https://github.com');
  expect(url.pathname).toBe('/login/oauth/authorize');
  expect(url.searchParams.get('state')).toMatch(/^[a-f0-9]{64}$/);
  expect(url.searchParams.get('code_challenge_method')).toBe('S256');
});

test('reader can register and remove a WebAuthn passkey from the front site', async ({ page }) => {
  test.setTimeout(60000);
  test.skip(!readerEmail || !readerPassword, 'Requires isolated WebAuthn configuration and reader credentials.');
  await signIn(page, readerEmail!, readerPassword!, /\/account(?:\?|$)/);
  const session = await page.context().newCDPSession(page);
  await session.send('WebAuthn.enable');
  await session.send('WebAuthn.addVirtualAuthenticator', {
    options: { protocol: 'ctap2', transport: 'internal', hasResidentKey: true, hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true },
  });
  // Account actions must initialize without waiting for optional CDN scripts
  // in the footer, and must not accept clicks before their handlers are ready.
  let releaseAccount!: () => void;
  let releaseFooter!: () => void;
  const accountReady = new Promise<void>(resolve => { releaseAccount = resolve; });
  const footerReady = new Promise<void>(resolve => { releaseFooter = resolve; });
  await page.route('**/static/admin/default/account.js?*', async route => { await accountReady; await route.continue(); });
  await page.route('https://cdn.jsdelivr.net/npm/vditor@4.0.1/dist/method.min.js', async route => { await footerReady; await route.abort(); });
  try {
    await page.goto('/account/security', {waitUntil:'commit'});
    await expect(page.getByTestId('account-passkey-add')).toBeDisabled();
    releaseAccount();
    await expect(page.getByTestId('account-passkey-add')).toBeEnabled();
    const registered = page.waitForResponse(response => new URL(response.url()).pathname === '/account/passkeys/finish');
    await page.getByTestId('account-passkey-add').click({noWaitAfter:true});
    expect((await registered).status()).toBe(201);
  } finally {
    releaseAccount();
    releaseFooter();
  }
  await expect(page.getByTestId('account-passkey-delete')).toBeVisible();
  await page.getByTestId('account-logout').click();
  await page.goto('/login', { waitUntil: 'domcontentloaded' });
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  await page.getByTestId('auth-email').fill(readerEmail!);
  await page.locator('#passkey-login').click();
  await expect(page).toHaveURL(/\/account(?:\?|$)/);
  await page.goto('/account/security');
  await expect(page.getByTestId('account-passkey-delete')).toBeVisible();
  page.once('dialog', dialog => dialog.accept());
  await page.getByTestId('account-passkey-delete').click();
  await expect(page.getByTestId('account-passkey-delete')).toHaveCount(0);
  await session.detach();
});

test('reader creates a confidential OAuth client with a one-time secret in each site theme', async ({ page }) => {
  test.skip(!readerEmail || !readerPassword, 'Requires isolated reader credentials.');
  await signIn(page, readerEmail!, readerPassword!, /\/account(?:\?|$)/);
  await page.goto('/account/security');
  await page.getByTestId('account-oidc-clients').click();
  if (await page.locator('.client-create:not([open]) > summary').count()) await page.locator('.client-create > summary').click();
  await page.getByTestId('oidc-client-name').fill('Private app');
  await page.getByTestId('oidc-client-homepage').fill('https://client.example.com/');
  await page.getByTestId('oidc-client-redirects').fill('https://client.example.com/callback');
  await page.getByTestId('oidc-client-submit').click();
  await expect(page.getByTestId('oidc-created-id')).not.toBeEmpty();
  await expect(page.getByTestId('oidc-created-secret')).not.toBeEmpty();
  await page.getByTestId('oidc-created-back').click();
  await expect(page.getByTestId('oidc-created-secret')).toHaveCount(0);
});

for (const publicClient of [true, false]) {
  test(`member-owned ${publicClient ? 'public' : 'confidential'} OIDC app returns the visiting user identity, not its owner`, async ({ page }) => {
    test.skip(!readerEmail || !editorEmail || !readerPassword || !oidcRedirectURI);
    await signIn(page, readerEmail!, readerPassword!);
    await page.goto('/account/oidc/clients');
    if (await page.locator('.client-create:not([open]) > summary').count()) await page.locator('.client-create > summary').click();
    await page.getByTestId('oidc-client-name').fill(`Cross-user ${publicClient ? 'public' : 'confidential'} app`);
    await page.getByTestId('oidc-client-homepage').fill('https://external.example.test/');
    await page.getByTestId('oidc-client-redirects').fill(oidcRedirectURI!);
    await page.getByTestId('oidc-client-public').setChecked(publicClient);
    await page.getByTestId('oidc-client-submit').click();
    const clientID = (await page.getByTestId('oidc-created-id').innerText()).trim();
    const secret = publicClient ? '' : (await page.getByTestId('oidc-created-secret').innerText()).trim();
    await page.goto('/account');
    await page.getByTestId('account-logout').click();
    const discovery = await (await page.request.get('/.well-known/openid-configuration')).json();
    for (const scope of ['openid email profile', 'openid']) {
      const verifier = 'c'.repeat(64);
      const state = 'different-owner-and-user-' + scope;
      const nonce = 'cross-user-nonce-' + scope;
      await page.goto('/authorize?' + new URLSearchParams({client_id: clientID, redirect_uri: oidcRedirectURI!,
        response_type: 'code', scope, state, nonce,
        code_challenge: createHash('sha256').update(verifier).digest('base64url'), code_challenge_method: 'S256'}));
      if (scope !== 'openid') {
        await expect(page).toHaveURL(/\/login\?return_to=/);
        await expect(page.getByTestId('oidc-application-owner')).toHaveAttribute('href', readerProfile);
        await page.getByTestId('auth-email').fill(editorEmail!);
        await page.getByTestId('auth-password').fill(readerPassword!);
        await page.getByTestId('auth-captcha').fill('0');
        await page.getByTestId('auth-submit').click();
      }
      if (scope !== 'openid') {
        await expect(page).toHaveURL(/\/oidc\/consent\?/);
        await page.getByTestId('oidc-consent-allow').click();
      } else {
        await expect(page.getByTestId('oidc-consent-allow')).toHaveCount(0);
      }
      await expect(page).toHaveURL(/callback\?code=/);
      expect(new URL(page.url()).searchParams.get('state')).toBe(state);
      const form = { grant_type: 'authorization_code', client_id: clientID, redirect_uri: oidcRedirectURI!,
        code: new URL(page.url()).searchParams.get('code')!, code_verifier: verifier };
      const headers: Record<string, string> = publicClient ? {} : {Authorization: 'Basic ' + Buffer.from(clientID + ':' + secret).toString('base64')};
      const response = await page.request.post('/oauth/token', {form, headers});
      expect(response.status()).toBe(200);
      const tokens = await response.json();
      const [encodedHeader, encodedClaims, signature] = tokens.id_token.split('.');
      const jwtHeader = JSON.parse(Buffer.from(encodedHeader, 'base64url').toString());
      expect(jwtHeader.alg).toBe('RS256');
      const jwks = await (await page.request.get(discovery.jwks_uri)).json();
      const jwk = jwks.keys.find((key: any) => key.kid === jwtHeader.kid);
      expect(jwk).toBeTruthy();
      expect(verify('RSA-SHA256', Buffer.from(encodedHeader + '.' + encodedClaims),
        createPublicKey({key: jwk, format: 'jwk'}), Buffer.from(signature, 'base64url'))).toBe(true);
      const claims = JSON.parse(Buffer.from(encodedClaims, 'base64url').toString());
      expect(claims.sub).toBe(process.env.E2E_EDITOR_ID);
      expect(claims.sub).not.toBe(process.env.E2E_READER_ID);
      expect(claims.iss).toBe(discovery.issuer);
      expect([claims.aud].flat()).toContain(clientID);
      expect(claims.nonce).toBe(nonce);
      expect(claims.exp).toBeGreaterThan(Date.now() / 1000);
      const userInfo = await page.request.get('/userinfo', {headers: {Authorization: 'Bearer ' + tokens.access_token}});
      expect(userInfo.status()).toBe(200);
      const profile = await userInfo.json();
      expect(profile.sub).toBe(process.env.E2E_EDITOR_ID);
      if (scope === 'openid') {
        expect(profile).not.toHaveProperty('email');
        expect(profile).not.toHaveProperty('name');
        expect(profile).not.toHaveProperty('nickname');
      } else {
        expect(profile.email).toBe(editorEmail);
        expect(profile.email).not.toBe(readerEmail);
        expect(profile.email_verified).toBe(true);
        expect(profile.name).toBe('Browser Editor');
      }
      expect((await page.request.post('/oauth/token', {form, headers})).status()).toBe(400);
    }
    expect((await page.request.get('/userinfo')).status()).toBe(401);
    expect((await page.request.get('/userinfo', {headers: {Authorization: 'Bearer invalid-token'}})).status()).toBe(401);
    const authorizeURL = (extra: Record<string, string>) => '/authorize?' + new URLSearchParams({
      client_id:clientID, redirect_uri:oidcRedirectURI!, response_type:'code', scope:'openid email profile', state:'reuse-state',
      code_challenge:createHash('sha256').update('c'.repeat(64)).digest('base64url'), code_challenge_method:'S256', ...extra,
    });
    await page.goto(authorizeURL({prompt:'none'}));
    await expect(page).toHaveURL(/callback\?code=/);
    expect(new URL(page.url()).searchParams.get('state')).toBe('reuse-state');
    await page.goto(authorizeURL({prompt:'none',scope:'openid email profile offline_access'}));
    expect(new URL(page.url()).searchParams.get('error')).toBe('consent_required');
    const consentPrompts: Record<string, string>[] = [{prompt:'consent'}, {scope:'openid email profile offline_access'}];
    for (const extra of consentPrompts) {
      await page.goto(authorizeURL(extra));
      await expect(page).toHaveURL(/\/oidc\/consent\?/);
      await expect(page.getByTestId('oidc-consent-allow')).toBeVisible();
    }
    await page.goto(authorizeURL({prompt:'login'}));
    await expect(page).toHaveURL(/\/login\?return_to=/);
    await page.getByTestId('auth-email').fill(editorEmail!);
    await page.getByTestId('auth-password').fill(readerPassword!);
    await page.getByTestId('auth-captcha').fill('0');
    await page.getByTestId('auth-submit').click();
    await expect(page).toHaveURL(/callback\?code=/);
    await page.goto('/account');
    await page.getByTestId('account-logout').click();
    const silentGuest = await page.request.get(authorizeURL({prompt:'none'}), {maxRedirects:0});
    expect(silentGuest.status()).toBe(302);
    expect(new URL(silentGuest.headers().location!).searchParams.get('error')).toBe('login_required');
    await signIn(page, readerEmail!, readerPassword!);
    const otherUser = await page.request.get(authorizeURL({prompt:'none'}), {maxRedirects:0});
    expect(otherUser.status()).toBe(302);
    expect(new URL(otherUser.headers().location!).searchParams.get('error')).toBe('consent_required');
    for (const width of [1440, 390]) {
      await page.setViewportSize({width, height:1000});
      await page.goto('/account/oidc/clients');
      const app = page.getByTestId('account-client-row').filter({has: page.locator('code').filter({hasText:clientID})});
      // Two authorizations by one person are one user, never two token users.
      await expect(app.getByTestId('oidc-client-login-users')).toHaveText('1');
      await expect(app.getByTestId('oidc-client-active-users')).toHaveText('1');
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
      if (process.env.SOLITUDES_USAGE_SCREENSHOTS && publicClient) await page.screenshot({path:path.join(process.env.SOLITUDES_USAGE_SCREENSHOTS,`${siteTheme}-usage-${width}.png`),fullPage:true,animations:'disabled'});
    }
    const app = page.getByTestId('account-client-row').filter({has: page.locator('code').filter({hasText:clientID})});
    await app.getByTestId('oidc-client-disable').click();
    await expect(app.getByTestId('oidc-client-active-users')).toHaveText('0');
    await expect(app.getByTestId('oidc-client-login-users')).toHaveText('1');
  });
}

test('admin navigation groups sign-in providers separately from external OIDC applications', async ({ page }) => {
  test.skip(!adminEmail, 'Requires an isolated administrator.');
  await signIn(page);
  await page.goto('/admin/', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('admin-nav-providers').click();
  await expect(page).toHaveURL(/\/admin\/auth\/providers$/);
  for (const id of ['provider-settings-form', 'provider-github-id', 'provider-github-secret',
    'provider-google-id', 'provider-google-secret', 'provider-oidc-id',
    'provider-oidc-issuer', 'provider-oidc-secret', 'provider-settings-save']) {
    await expect(page.getByTestId(id)).toBeVisible();
  }
  try {
    await page.getByTestId('provider-github-id').fill('browser-github-client');
    await page.getByTestId('provider-github-secret').fill('browser-github-secret');
    await page.getByTestId('provider-settings-save').click();
    await expect(page).toHaveURL(/\/admin\/auth\/providers\?saved=1/);
    await expect(page.getByTestId('provider-github-id')).toHaveValue('browser-github-client');
    await expect(page.getByTestId('provider-github-secret')).toHaveValue('');
    expect(await page.content()).not.toContain('browser-github-secret');
    await page.getByTestId('provider-github-disable').check();
    await page.getByTestId('provider-settings-save').click();
    await expect(page.getByTestId('provider-github-id')).toHaveValue('');
  } finally {
    // Cases share the server configuration: restore the fixture credentials so
    // disabling GitHub here cannot remove later OAuth registration entry points.
    await page.goto('/admin/auth/providers');
    await page.getByTestId('provider-github-disable').uncheck();
    await page.getByTestId('provider-github-id').fill('browser-github-client');
    await page.getByTestId('provider-github-secret').fill('browser-github-secret');
    await page.getByTestId('provider-settings-save').click();
    await expect(page).toHaveURL(/\/admin\/auth\/providers\?saved=1/);
    await expect(page.getByTestId('provider-github-id')).toHaveValue('browser-github-client');
    await expect(page.getByTestId('provider-github-secret')).toHaveValue('');
  }
});

for (const role of ['user', 'editor', 'admin'] as const) {
  test(`${role} can consent to an external OIDC app and receive their own identity`, async ({ page }) => {
    const email = role === 'user' ? readerEmail : role === 'editor' ? editorEmail : adminEmail;
    test.skip(!email || !oidcClientID || !oidcRedirectURI || !readerPassword, 'Requires isolated users and a public OIDC client.');
    const verifier = 'v'.repeat(64);
    const challenge = createHash('sha256').update(verifier).digest('base64url');
    const query = new URLSearchParams({ client_id: oidcClientID!, redirect_uri: oidcRedirectURI!,
      response_type: 'code', scope: 'openid email profile', state: `browser-${role}`, prompt: 'consent',
      code_challenge: challenge, code_challenge_method: 'S256' });
    await page.goto('/authorize?' + query.toString(), { waitUntil: 'domcontentloaded' });
    await expect(page).toHaveURL(/\/login\?return_to=/);
    await expect(page.getByTestId('oidc-application-name')).toHaveText('Browser external app');
    await expect(page.getByTestId('oidc-application-owner')).toHaveAttribute('href', `/users/${process.env.E2E_ADMIN_ID}`);
    await expect(page.getByTestId('oidc-application-homepage')).toHaveAttribute('href', externalLink('https://client.example.test/'));
    await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
    await page.getByTestId('auth-email').fill(email!);
    await page.getByTestId('auth-password').fill(readerPassword!);
    await page.getByTestId('auth-captcha').fill('0');
    await expect(page.locator('input[name="captchaId"]')).not.toHaveValue('');
    await page.getByTestId('auth-submit').click();
    await expect(page).toHaveURL(/\/oidc\/consent\?authRequestID=/);
    await expect(page.getByTestId('oidc-application-owner')).toHaveAttribute('href', `/users/${process.env.E2E_ADMIN_ID}`);
    await expect(page.getByTestId('oidc-application-homepage')).toHaveAttribute('href', externalLink('https://client.example.test/'));
    await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
    await expect(page.getByText('Browser external app', { exact: true })).toBeVisible();
    await page.getByTestId('oidc-consent-allow').click();
    await expect(page).toHaveURL(new RegExp(`^${oidcRedirectURI!.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}\\?`));
    const callback = new URL(page.url());
    expect(callback.searchParams.get('state')).toBe(`browser-${role}`);
    const code = callback.searchParams.get('code');
    expect(code).toBeTruthy();
    const token = await page.request.post('/oauth/token', { form: {
      grant_type: 'authorization_code', client_id: oidcClientID!,
      redirect_uri: oidcRedirectURI!, code: code!, code_verifier: verifier,
    } });
    expect(token.status()).toBe(200);
    const body = await token.json();
    expect(body.id_token).toBeTruthy();
    const userInfo = await page.request.get('/userinfo', { headers: { Authorization: `Bearer ${body.access_token}` } });
    expect(userInfo.status()).toBe(200);
    expect((await userInfo.json()).email).toBe(email);
  });
}

test('mobile admin navigation keeps provider settings reachable', async ({ page }) => {
  test.skip(!adminEmail, 'Requires an isolated administrator.');
  await page.setViewportSize({ width: 390, height: 844 });
  await signIn(page);
  await page.goto('/admin/', { waitUntil: 'domcontentloaded' });
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
  const toggle = page.locator('.admin-mobile-toggle');
  await toggle.click();
  await expect(toggle).toHaveAttribute('aria-expanded', 'true');
  await page.getByTestId('admin-nav-providers').click();
  await expect(page).toHaveURL(/\/admin\/auth\/providers$/);
});

test('admin can trace a reader-owned application, its logins and security events', async ({ page }) => {
  test.skip(!readerEmail || !adminEmail || !oidcRedirectURI, 'Requires isolated identities.');
  await signIn(page, readerEmail!, readerPassword!);
  const name = `Audited reader application ${Date.now()}`;
  await page.goto('/account/oidc/clients');
  if (await page.locator('.client-create:not([open]) > summary').count()) await page.locator('.client-create > summary').click();
  await page.getByTestId('oidc-client-name').fill(name);
  await page.getByTestId('oidc-client-homepage').fill('https://audit.example.test/');
  await page.getByTestId('oidc-client-redirects').fill(oidcRedirectURI!);
  await page.getByTestId('oidc-client-public').check();
  await page.getByTestId('oidc-client-submit').click();
  const clientID = (await page.getByTestId('oidc-created-id').textContent())!.trim();
  const verifier = 'a'.repeat(64);
  const authorize = new URLSearchParams({client_id: clientID, redirect_uri: oidcRedirectURI!, response_type: 'code',
    scope: 'openid email offline_access', state: 'audit-e2e', code_challenge: createHash('sha256').update(verifier).digest('base64url'), code_challenge_method: 'S256'});
  await page.goto('/authorize?' + authorize);
  await page.getByTestId('oidc-consent-allow').click();
  await expect(page).toHaveURL(/callback\?code=/);
  const code = new URL(page.url()).searchParams.get('code')!;
  const token = await page.request.post('/oauth/token', { form: { grant_type: 'authorization_code', client_id: clientID,
    redirect_uri: oidcRedirectURI!, code, code_verifier: verifier } });
  expect(token.status()).toBe(200);
  const issued = await token.json();
  expect(issued.refresh_token).toBeTruthy();
  const refreshed = await page.request.post('/oauth/token', {form: {
    grant_type:'refresh_token', client_id:clientID, refresh_token:issued.refresh_token,
  }});
  expect(refreshed.status()).toBe(200);
  const userInfo = await page.request.get('/userinfo', {headers: {
    Authorization:`Bearer ${(await refreshed.json()).access_token}`,
  }});
  expect(userInfo.status()).toBe(200);
  expect((await userInfo.json()).email).toBe(readerEmail);
  for (const role of ['reader', 'editor'] as const) {
    if (role === 'editor') {
      await page.goto('/account'); await page.getByTestId('account-logout').click();
      await signIn(page, editorEmail!, readerPassword!);
    }
    for (const route of ['/admin/audit', `/admin/users/${process.env.E2E_READER_ID}`, `/admin/oidc/clients/${clientID}`]) {
      expect((await page.request.get(route, {maxRedirects: 0})).status()).toBe(403);
    }
  }
  await page.goto('/account'); await page.getByTestId('account-logout').click();
  await signIn(page);
  const auditVisit = await page.goto('/admin/audit');
  for (const id of [refreshed.headers()['x-request-id'], userInfo.headers()['x-request-id'], auditVisit!.headers()['x-request-id']]) {
    expect(id).toBeTruthy();
    await page.goto('/admin/audit?request_id='+encodeURIComponent(id!));
    await expect(page.getByTestId('audit-event')).toHaveCount(0);
  }
  const tokenRequestID = token.headers()['x-request-id'];
  expect(tokenRequestID).toBeTruthy();
  await page.goto('/admin/audit?request_id='+encodeURIComponent(tokenRequestID!));
  await expect(page.getByTestId('audit-event')).toHaveCount(1);
  await expect(page.getByTestId('audit-event')).toContainText('oidc.login');
  for (const width of [1280, 390]) {
    await page.setViewportSize({width, height: 900});
    await page.goto('/admin/users');
    await expect(page.getByTestId('identity-total-users')).not.toHaveText('0');
    await page.getByTestId('admin-user-search').fill(readerEmail!);
    await page.getByTestId('admin-user-filter').click();
    await expect(page.getByTestId('admin-user-row')).toHaveCount(1);
    await expect(page.getByTestId('user-app-count')).not.toHaveText('0');
    await page.getByTestId('admin-user-detail').click();
    await expect(page.getByTestId('admin-user-profile')).toBeVisible();
    await page.getByRole('link', {name, exact: true}).click();
    await expect(page.getByTestId('client-login-count')).toHaveText('1');
    await expect(page.getByTestId('client-login-users')).toHaveText('1');
    await expect(page.getByTestId('admin-client-owner')).toHaveAttribute('href', `/admin/users/${process.env.E2E_READER_ID}`);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    await page.getByTestId('client-audit-link').click();
    await page.getByTestId('audit-action-filter').selectOption('oidc.login');
    await page.getByTestId('audit-filter-submit').click();
    await expect(page.getByTestId('audit-event')).toHaveCount(1);
    await expect(page.getByTestId('audit-event').locator('a[href="/admin/users/' + process.env.E2E_READER_ID + '"]')).toBeVisible();
    await expect(page.locator('body')).not.toContainText(issued.access_token);
    await expect(page.locator('body')).not.toContainText(code);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
  await page.goto(`/admin/oidc/clients/${clientID}`);
  await page.getByTestId('oidc-client-disable').click();
  await page.goto(`/admin/oidc/clients/${clientID}`);
  await expect(page.getByTestId('client-login-count')).toHaveText('1');
  await page.goto(`/admin/audit?client_id=${clientID}&action=client.disable`);
  await expect(page.getByTestId('audit-event')).toHaveCount(1);
});

test('OAuth reader can set a first password and retain the connected provider', async ({ page, context, baseURL }) => {
  test.skip(!adminEmail, 'Requires isolated account fixtures.');
  const email = process.env.E2E_OAUTH_EMAIL;
  const session = process.env.E2E_OAUTH_SESSION;
  expect(email).toBeTruthy();
  expect(session).toBeTruthy();
  expect(baseURL).toBeTruthy();
  await page.goto('/register?return_to=%2Faccount');
  await expect(page.locator('.auth-providers a[href^="/auth/github?"]')).toHaveAttribute('href', '/auth/github?return_to=%2Faccount');
  await context.addCookies([{ name: 'i_like_solitude', value: session!, url: baseURL!, httpOnly: true, sameSite: 'Lax' }]);
  await page.goto('/account/security');
  await expect(page.getByTestId('account-summary')).toContainText(email!);
  await expect(page.getByTestId('account-current-password')).toHaveCount(0);
  await expect(page.getByTestId('account-password-submit')).toHaveText('Set password');
  // This verified provider returned an email and a subject, without a login.
  await expect(page.locator('.connected-identities')).toContainText('GitHub');
  await expect(page.locator('.connected-identities')).not.toContainText('browser-oauth-');
  await expect(page.getByTestId('identity-hint')).toHaveCount(0);
  await expect(page.getByTestId('account-oauth-unlink')).toBeVisible();
  await page.getByTestId('account-new-password').fill('oauth-reader-password');
  await page.getByTestId('account-password-submit').click();
  await expect(page).toHaveURL(/\/account\/security\?password_changed=1/);
  await expect(page.getByTestId('account-current-password')).toBeVisible();
  await expect(page.getByTestId('account-password-submit')).toHaveText('Change password');
  await expect(page.getByTestId('account-oauth-unlink')).toHaveCount(1);
  await page.getByTestId('account-logout').click();
  await signIn(page, email!, 'oauth-reader-password', /\/account(?:\?|$)/);
  await expect(page.getByTestId('account-summary')).toContainText(email!);
  await page.goto('/account/security');
  await expect(page.getByTestId('account-oauth-unlink')).toHaveCount(1);
});

test('reader can change their password in the shared personal workspace', async ({ page }) => {
  test.skip(!readerEmail || !readerPassword, 'Requires an isolated reader fixture.');
  await signIn(page, readerEmail!, readerPassword!, /\/account(?:\?|$)/);
  await page.goto('/account/security');
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  await page.getByTestId('account-current-password').fill(readerPassword!);
  await page.getByTestId('account-new-password').fill('updated-reader-password');
  await page.getByTestId('account-password-submit').click();
  await expect(page).toHaveURL(/\/account\/security\?password_changed=1/);
  await page.addStyleTag({ content: '*, *::before, *::after { animation: none !important; transition: none !important; }' });
  await page.getByTestId('account-logout').click();
  await signIn(page, readerEmail!, 'updated-reader-password', /\/account(?:\?|$)/);
  await expect(page.getByTestId('account-logout')).toBeVisible();
});

test('visitor theme preference persists through reload in both site themes', async ({ page }) => {
  // Both themes read the shared `solitudes_theme` key. Cactus shows all three
  // choices at once; Folio and Indie cycle through them with one button.
  await page.emulateMedia({ colorScheme: 'light' });
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  const toggle = page.getByTestId('site-theme-toggle');
  const background = () => page.evaluate(() => getComputedStyle(document.body).backgroundColor);
  const preference = () => page.evaluate(() => localStorage.getItem('solitudes_theme'));
  const choose = async (scheme: 'auto' | 'light' | 'dark') => {
    // Cactus shows all three choices; Folio and Indie cycle through them with one button.
    if (siteTheme === 'cactus') await page.getByTestId(`site-theme-${scheme}`).click();
    else for (let presses = 0; presses < 3 && await preference() !== scheme; presses++) await toggle.click();
    expect(await preference()).toBe(scheme);
  };
  await expect(toggle).toBeVisible();
  await expect(toggle).toHaveAccessibleName(/.+/);
  expect(await preference()).toBeNull();
  const light = await background();
  if (siteTheme === 'cactus') {
    // The colour scheme is the reader's choice of three, with the current one marked.
    await expect(toggle.getByRole('button')).toHaveCount(3);
    await expect(toggle.locator('[aria-pressed="true"]')).toHaveAttribute('data-theme-choice', 'auto');
    for (const choice of await toggle.getByRole('button').all()) await expect(choice).toHaveText(/\S/);
  }

  await choose('dark');
  if (siteTheme === 'cactus') await expect(toggle.locator('[aria-pressed="true"]')).toHaveAttribute('data-theme-choice', 'dark');
  await page.reload({ waitUntil: 'domcontentloaded' });
  await expect(page.locator('html')).toHaveClass(/dark/);
  if (siteTheme === 'cactus') await expect(toggle.locator('[aria-pressed="true"]'), 'the stored choice is marked after a reload').toHaveAttribute('data-theme-choice', 'dark');
  // A single button names the scheme it shows.
  if (siteTheme !== 'cactus') await expect(toggle).toHaveAttribute('aria-label', /: \S/);
  const dark = await background();
  expect(dark, 'a stored dark preference overrides a light system').not.toBe(light);

  await page.emulateMedia({ colorScheme: 'dark' });
  await choose('light');
  await page.reload({ waitUntil: 'domcontentloaded' });
  await expect(page.locator('html')).toHaveClass(/light/);
  expect(await background(), 'a stored light preference overrides a dark system').toBe(light);

  await choose('auto');
  await page.reload({ waitUntil: 'domcontentloaded' });
  await expect(page.locator('html')).not.toHaveClass(/\blight\b/);
  expect(await background(), 'auto follows the system again').toBe(dark);

  // Cactus articles replace the site header with the reading menu, so the
  // control must not live only in the header.
  await page.goto('/visual-long-article', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('site-theme-toggle')).toBeVisible();
  expect(await background()).toBe(dark);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(page.viewportSize()!.width);
});

test('the single colour-scheme button draws its icon in the middle of the button', async ({ page }) => {
  // Cactus offers three labelled choices; Folio and Indie cycle with one icon button.
  test.skip(siteTheme === 'cactus', 'Cactus has no icon-only scheme button.');
  // Indie once drew the icon with text glyphs (◐ ☀ ☾). The page font has no such
  // glyphs, so a fallback font drew them with its own baseline and side bearings
  // and the ink sat about 3px above the centre. Measure the painted ink, because
  // a text box can be centred while its glyph is not.
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await page.evaluate(() => document.fonts.ready);
  await page.addStyleTag({ content: '[data-testid="site-theme-toggle"] { border-color: transparent !important; box-shadow: none !important; } *, *::before, *::after { transition: none !important; animation: none !important; }' });
  const toggle = page.getByTestId('site-theme-toggle');
  for (let step = 0; step < 3; step++) {
    await page.mouse.move(0, 0);
    await page.waitForTimeout(50);
    const label = await toggle.getAttribute('aria-label');
    const shot = await toggle.screenshot({ scale: 'device' });
    const ink = await page.evaluate(async (data) => {
      const image = new Image();
      image.src = 'data:image/png;base64,' + data;
      await image.decode();
      const canvas = new OffscreenCanvas(image.width, image.height);
      const context = canvas.getContext('2d')!;
      context.drawImage(image, 0, 0);
      const pixels = context.getImageData(0, 0, image.width, image.height).data;
      // The button corner, outside any round outline, shows the background.
      const background = [pixels[0], pixels[1], pixels[2]];
      let left = Infinity, right = -1, top = Infinity, bottom = -1;
      for (let y = 0; y < image.height; y++) for (let x = 0; x < image.width; x++) {
        const at = (y * image.width + x) * 4;
        const distance = Math.abs(pixels[at]! - background[0]!) + Math.abs(pixels[at + 1]! - background[1]!) + Math.abs(pixels[at + 2]! - background[2]!);
        if (distance > 90) { left = Math.min(left, x); right = Math.max(right, x); top = Math.min(top, y); bottom = Math.max(bottom, y); }
      }
      return { width: image.width, height: image.height, found: right >= 0, dx: (left + right + 1) / 2 - image.width / 2, dy: (top + bottom + 1) / 2 - image.height / 2 };
    }, shot.toString('base64'));
    expect(ink.found, label + ' draws an icon').toBe(true);
    expect(Math.abs(ink.dx), label + ' icon is centred across the button').toBeLessThanOrEqual(1.5);
    expect(Math.abs(ink.dy), label + ' icon is centred down the button').toBeLessThanOrEqual(1.5);
    await toggle.click();
  }
});

test('the comment sign-in prompt keeps its sentence beside the actions on wide screens', async ({ page }) => {
  // Indie once stacked the sentence above the buttons in a grid even on a
  // desktop, so one short line read as two blocks. Signing in is the main
  // action: replying while signed out moves focus to it.
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.goto('/visual-page', { waitUntil: 'domcontentloaded' });
  // The copy button's stylesheet can move the entire prompt as it loads.
  // Measure both elements in one layout so the comparison stays relative.
  const prompt = page.locator('.comment-guest-prompt');
  await expect(prompt.locator(':scope > p')).toBeVisible();
  await expect(prompt.locator('.comment-auth-actions')).toBeVisible();
  const {gap, offset} = await prompt.evaluate(async node => {
    await document.fonts.ready;
    const sentence = node.querySelector(':scope > p')!.getBoundingClientRect();
    const actions = node.querySelector('.comment-auth-actions')!.getBoundingClientRect();
    return {
      gap: actions.left - sentence.right,
      offset: Math.abs((actions.top + actions.height / 2) - (sentence.top + sentence.height / 2)),
    };
  });
  expect(gap, 'the actions follow the sentence on its row').toBeGreaterThanOrEqual(-1);
  expect(offset, 'sentence and actions share a centre line').toBeLessThanOrEqual(4);
  const filled = (selector: string) => page.locator(selector).evaluate(node => getComputedStyle(node).backgroundColor !== 'rgba(0, 0, 0, 0)');
  expect(await filled('[data-testid="comment-sign-in"]'), 'sign in is the filled action').toBe(true);
  expect(await filled('[data-testid="comment-register"]'), 'register is the secondary action').toBe(false);
});

test('Indie fact lines never start a wrapped row with a separator', async ({ page }) => {
  test.skip(siteTheme !== 'indie', 'Only Indie draws "/" between facts.');
  // Each fact once drew its "/" as ::before on every item after the first. When
  // the line wrapped on a phone, the item that began the new row still drew
  // its "/", so the row began with a stray slash. Hit testing follows the
  // painted (clipped) area, so a visible separator is a hit on its item.
  await page.setViewportSize({ width: 320, height: 900 });
  let wrappedRows = 0;
  for (const route of ['/', '/articles/']) {
    await page.goto(route, { waitUntil: 'domcontentloaded' });
    await page.evaluate(() => document.fonts.ready);
    const report = await page.locator('.entry-meta').evaluateAll(lines => lines.flatMap(line => {
      const items = Array.from(line.querySelectorAll(':scope > *, :scope > .note-inline-actions > *'))
        .filter(item => !item.classList.contains('note-inline-actions') && item.getClientRects().length > 0);
      // Rows come from page coordinates taken before any scrolling below.
      const tops = items.map(item => item.getBoundingClientRect().top + window.scrollY);
      let previousTop = -Infinity;
      return items.map((item, index) => {
        const height = item.getBoundingClientRect().height;
        const startsRow = tops[index]! > previousTop + height / 2;
        previousTop = startsRow ? tops[index]! : previousTop;
        item.scrollIntoView({ block: 'center' });
        const fresh = item.getBoundingClientRect();
        // Probe the middle of the separator, where the "/" is drawn.
        const separator = getComputedStyle(item, '::before');
        const probeX = fresh.left + (parseFloat(separator.width) || 4) / 2;
        const hit = document.elementFromPoint(probeX, fresh.top + fresh.height / 2);
        const separatorVisible = separator.content.includes('/') && !!hit && (hit === item || item.contains(hit));
        return { text: (item.textContent || '').trim().slice(0, 24), startsRow, first: item === items[0], separatorVisible, probeX };
      });
    }));
    wrappedRows += report.filter(item => item.startsRow && !item.first).length;
    for (const item of report) {
      // A probe outside the viewport hits nothing and would pass by accident.
      expect(item.probeX, route + ' "' + item.text + '" separator lies inside the viewport').toBeGreaterThanOrEqual(0);
      if (item.startsRow) expect(item.separatorVisible, route + ' row starting with "' + item.text + '" has no leading slash').toBe(false);
      else expect(item.separatorVisible, route + ' "' + item.text + '" is still set off by a slash').toBe(true);
    }
  }
  expect(wrappedRows, 'the phone width wraps at least one fact line').toBeGreaterThan(0);
});

test('diagram rendering follows the painted palette', async ({ page }) => {
  // The contract is the theme handed to the renderer, not Mermaid's own output.
  await page.route('**/vditor@*/dist/method.min.js', route => route.fulfill({
    contentType: 'application/javascript',
    body: `window.Vditor = new Proxy({}, { get: (_, name) => (...args) => {
      if (name === 'mermaidRender') window.__mermaidTheme = args[2] === undefined ? 'default' : args[2];
    } });`,
  }));
  for (const colorScheme of ['light', 'dark'] as const) {
    await page.emulateMedia({ colorScheme });
    await page.goto('/visual-long-article', { waitUntil: 'load' });
    await expect.poll(() => page.evaluate(() => (window as unknown as { __mermaidTheme?: string }).__mermaidTheme))
      .toBe(colorScheme === 'dark' ? 'dark' : 'default');
  }
});

test('Cactus responsive site header aligns controls and keeps menu rows compact', async ({ page }, testInfo) => {
  test.skip(siteTheme !== 'cactus');
  test.setTimeout(120000);
  for (const width of [390, 320, 768, 769, 1100, 1101, 1440]) {
    await page.setViewportSize({ width, height: 900 });
    for (const route of ['/', '/posts/', '/books/', '/tags/', '/search/?w=reading', '/readers/', '/users/' + process.env.E2E_READER_ID, '/login', '/register']) {
      await page.goto(route);
      const title = page.locator('#header #title');
      const button = page.locator('#cactus-navigation .icon button');
      const links = page.locator('#cactus-navigation > li:not(.icon) > a');
      if (width <= 1100) {
        await expect(button).toBeVisible();
        await expect(links.first()).toBeHidden();
        const titleBox = (await title.boundingBox())!;
        const buttonBox = (await button.boundingBox())!;
        expect.soft(Math.abs(titleBox.y + titleBox.height / 2 - buttonBox.y - buttonBox.height / 2), `${width} ${route}: header centers`).toBeLessThanOrEqual(1);
        if (route === '/' && width === 390) await page.screenshot({ path: testInfo.outputPath('cactus-home-collapsed.png'), fullPage: true });
        await button.click();
        await expect(button).toHaveAttribute('aria-expanded', 'true');
        await expect(links.first()).toBeVisible();
        if (route === '/' && width === 390) await page.screenshot({ path: testInfo.outputPath('cactus-home-expanded.png'), fullPage: true });
        const boxes = await links.evaluateAll(nodes => nodes.map(node => { const r = node.getBoundingClientRect(); return { y: r.y, height: r.height }; }));
        for (const [index, box] of boxes.entries()) {
          expect.soft(box.height, `${width} ${route}: touch target`).toBeGreaterThanOrEqual(44);
          expect.soft(box.height, `${width} ${route}: compact row`).toBeLessThanOrEqual(44);
          if (index > 0) {
            // noUncheckedIndexedAccess cannot infer array bounds from index > 0.
            // Assert the predecessor exists so spacing checks never silently skip.
            const previousBox = boxes[index - 1];
            if (!previousBox) throw new Error(`Missing preceding menu row at index ${index}`);
            expect.soft(box.y - previousBox.y, `${width} ${route}: row spacing`).toBeLessThanOrEqual(48);
          }
        }
        const openedTitle = (await title.boundingBox())!;
        expect(openedTitle.y).toBe(titleBox.y);
        await page.keyboard.press('Escape');
        await expect(button).toHaveAttribute('aria-expanded', 'false');
        await expect(links.first()).toBeHidden();
      } else {
        await expect(button).toBeHidden();
        for (const link of await links.all()) await expect(link).toBeVisible();
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
    }
  }
});


test('machine content is discoverable without JavaScript and redirect targets are client-only', async ({ browser, baseURL }) => {
  const context = await browser.newContext({ baseURL, javaScriptEnabled: false });
  const page = await context.newPage();
  try {
    await page.goto('/visual-page', { waitUntil: 'domcontentloaded' });
    await expect(page.locator('link[rel="describedby"]')).toHaveAttribute('href', '/llms.txt');
    const markdownURL = await page.locator('link[rel="alternate"][type="text/markdown"]').getAttribute('href');
    expect(markdownURL).toMatch(/\/read\/[a-f0-9-]+\/article\.md$/);
    // The fixture config uses a canonical host; use its path on the isolated server.
    const response = await context.request.get(new URL(markdownURL!).pathname);
    expect(response.status()).toBe(200);
    expect(response.headers()['content-type']).toContain('text/markdown');
    expect(response.headers()['cache-control']).toBe('no-store');
    expect(response.headers()['link']).toContain('rel="canonical"');
    const markdown = await response.text();
    expect(markdown).toContain('# About this publication');
    expect(markdown).toContain('/visual-page');
    expect(markdown).not.toContain('<script');
    const directory = await context.request.get('/llms.txt');
    expect(directory.status()).toBe(200);
    expect(await directory.text()).toContain('## Navigation');
    const target = 'https://external.example.test/reference?source=blog&format=paper';
    await page.goto('/r/go?url=' + Buffer.from(target).toString('base64url'), { waitUntil: 'domcontentloaded' });
    // User-controlled redirect targets must never be reflected by the server.
    await expect(page.locator('#target-url')).toHaveText('');
    await expect(page.locator('#continue-link')).toHaveAttribute('href', '#');
    expect(await page.content()).not.toContain(target);
    await expect(page.locator('meta[name="robots"]')).toHaveAttribute('content', 'noindex');
    await page.goto('/r/go?url=' + Buffer.from('javascript:alert(1)').toString('base64url'));
    await expect(page.locator('#continue-link')).toHaveAttribute('href', '#');
    expect(await page.content()).not.toContain('javascript:alert(1)');
  } finally {
    await context.close();
  }
});

test('administrator moderates nicknames and bans accounts with active sessions', async ({ page, browser }) => {
  const email = `moderation-${siteTheme}-${Date.now()}@example.com`;
  const password = 'moderation-reader-password';
  await page.goto('/register?return_to=%2Faccount');
  await page.getByTestId('register-email').fill(email);
  await page.getByTestId('register-nickname').fill('Moderation reader');
  await page.getByTestId('register-password').fill(password);
  await page.getByTestId('register-captcha').fill('0');
  await expect(page.locator('input[name="captchaId"]').first()).not.toHaveValue('');
  const registered = page.waitForResponse(r => r.url().endsWith('/register') && r.request().method() === 'POST');
  await page.getByTestId('register-submit').click();
  expect((await registered).status()).toBe(202);
  let verification = '';
  await expect.poll(async () => {
    const response = await page.request.get('/__e2e/verification-mail');
    if (response.ok()) verification = await response.text();
    return verification;
  }).toContain('/verify-email?token=');
  await page.goto(verification);
  await signIn(page, email, password, /\/account(?:\?|$)/);
  const profile = await page.getByTestId('account-public-profile').getAttribute('href');
  expect(profile).toMatch(/^\/@reader_[0-9a-f]{20}$/);
  const adminContext = await browser.newContext({ baseURL: new URL(page.url()).origin });
  try {
    const admin = await adminContext.newPage();
    await admin.goto('/login');
    await signIn(admin, adminEmail!, adminPassword!);
    // The public handle can change. Moderation addresses accounts by ID.
    await admin.goto('/admin/users?q=' + encodeURIComponent(email));
    const row = admin.getByTestId('admin-user-row').filter({ hasText: email });
    await row.getByTestId('admin-user-detail').click();
    await expect(admin).toHaveURL(/\/admin\/users\/[0-9a-f-]{36}$/);
    const accountID = new URL(admin.url()).pathname.split('/').pop()!;
    for (const width of [1280,390]) {
      await admin.setViewportSize({width,height:900});
      await expect(admin.getByTestId('user-profile-form')).toBeVisible();
      await expect(admin.getByTestId('user-disable-form')).toBeVisible();
      expect(await admin.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    }
    await admin.getByTestId('user-profile-nickname').fill('Reviewed nickname');
    await admin.getByTestId('user-profile-save').click();
    await expect(admin.locator('h1')).toHaveText('Reviewed nickname');
    await page.goto(profile!);
    await expect(page.getByTestId('public-profile').locator('h1')).toHaveText('Reviewed nickname');
    const ban = admin.getByTestId('user-disable-form');
    await ban.locator('input[type="checkbox"]').check();
    await ban.locator('button').click();
    await expect(admin.locator('h1')).toHaveText('已封禁用户');
    await expect(admin.getByTestId('user-profile-form')).toHaveCount(0);
    await page.goto('/account');
    await expect(page).toHaveURL(/\/login/);
    // Only administrators can see the ban. Public lookups hide the account.
    expect((await page.goto(profile!))?.status()).toBe(404);
    await expect(page.getByTestId('public-profile')).toHaveCount(0);
    await expect(page.locator('body')).not.toContainText('Reviewed nickname');
    await page.goto('/login');
    await page.getByTestId('auth-email').fill(email);
    await page.getByTestId('auth-password').fill(password);
    await page.getByTestId('auth-captcha').fill('0');
    await expect(page.locator('input[name="captchaId"]')).not.toHaveValue('');
    const rejected = page.waitForResponse(r => r.url().endsWith('/login') && r.request().method() === 'POST');
    await page.getByTestId('auth-submit').click();
    expect((await rejected).status()).toBe(401);
    await admin.goto('/admin/audit?action=user.disable&user_id=' + accountID);
    await expect(admin.getByTestId('audit-event')).toHaveCount(1);
    await expect(admin.getByTestId('audit-event').locator('.identity-metrics')).toContainText(accountID);
    await expect(admin.getByTestId('audit-event').locator(`a[href="/admin/users/${process.env.E2E_ADMIN_ID}"]`)).toBeVisible();
  } finally { await adminContext.close(); }
});

test('Cactus tags stay readable as a compact wrapping cluster', async ({ page }, testInfo) => {
  test.skip(siteTheme !== 'cactus');
  for (const scheme of ['light', 'dark']) {
    for (const width of [1440, 390, 320]) {
      await page.setViewportSize({width,height:900});
      await page.goto('/tags/');
      // The theme has one light and one dark palette; select it the way the footer switch does.
      await page.evaluate(value => {
        document.documentElement.classList.remove('light', 'dark');
        document.documentElement.classList.add(value);
      }, scheme);
      const entries = page.getByTestId('tag-entry');
      await expect(entries.first()).toBeVisible();
      await page.screenshot({path: process.env.SOLITUDES_TAG_SCREENSHOTS
        ? path.join(process.env.SOLITUDES_TAG_SCREENSHOTS, `cactus-tags-${scheme}-${width}.png`)
        : testInfo.outputPath(`cactus-tags-${scheme}-${width}.png`),fullPage:true});
      // Random inline backgrounds override the directory stylesheet and can hide labels/counts.
      expect(await entries.evaluateAll(nodes => nodes.map(node => (node as HTMLElement).style.backgroundColor))).toEqual(
        Array(await entries.count()).fill(''));
      await expect(page.locator('#main-content h1')).toBeVisible();
      const geometry = await entries.evaluateAll(nodes => nodes.map(node => {
        const bounds=node.getBoundingClientRect();
        return {height:bounds.height,background:getComputedStyle(node).backgroundColor};
      }));
      for (const item of geometry) {
        expect(item.height).toBeGreaterThanOrEqual(44);
        expect(item.background).toBe('rgba(0, 0, 0, 0)');
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
      const boxes = await entries.evaluateAll(nodes => nodes.map(node => { const r=node.getBoundingClientRect(); return {x:r.x,y:r.y,width:r.width}; }));
      expect(boxes.length).toBeGreaterThan(1);
      expect(boxes[1]!.y, 'short tags share a line instead of becoming full-width index rows').toBe(boxes[0]!.y);
      expect(boxes[0]!.width, 'tag hit area follows its text').toBeLessThan(150);
      expect((await page.locator('#tags').boundingBox())!.height, 'four tags remain a compact cluster').toBeLessThan(110);
      // A tag can collect both articles and notes. Notes also have their own archive.
      const design = entries.and(page.locator('a[href="/tags/design/"]'));
      await expect(design).toHaveCount(1);
      await design.focus();
      await expect(design).toBeFocused();
      await page.keyboard.press('Enter');
      await expect(page).toHaveURL(/\/tags\/design\/$/);
      await expect(page.locator('#main-content h1')).toContainText('design');
      await expect(page.locator('#posts a[href="/visual-long-article"]')).toBeVisible();
      for (const slug of ['visual-note', 'visual-note-discussion']) {
        await expect(page.locator(`[data-testid="note-entry"][data-note-slug="${slug}"]`)).toBeVisible();
      }
      await page.locator('#main-content a[href="/tags/"]').click();
      await expect(page).toHaveURL(/\/tags\/$/);
      const menu = page.locator('#cactus-navigation');
      if (width <= 1100) await menu.locator('button').click();
      await menu.locator('a[href="/notes/"]').click();
      await expect(page).toHaveURL(/\/notes\/$/);
      await expect(page.locator('#main-content h1')).toContainText('Note');
      await expect(page.locator('#posts a[href="/visual-long-article"]')).toHaveCount(0);
      for (const slug of ['visual-note', 'visual-note-discussion']) {
        await expect(page.locator(`[data-testid="note-entry"][data-note-slug="${slug}"]`)).toBeVisible();
      }
    }
  }
});

test('Cactus lists are dated one-line entries under plain accent headings', async ({ browser }) => {
  test.skip(siteTheme !== 'cactus');
  for (const locale of ['en-US', 'zh-CN']) {
    const context = await browser.newContext({ locale, baseURL: process.env.E2E_BASE_URL || 'http://localhost:8080' });
    const page = await context.newPage();
    try {
      for (const width of [1280, 390, 320]) {
        await page.setViewportSize({ width, height: 900 });
        for (const [route, pattern] of [['/', /^\d{4}-\d{2}-\d{2}$/], ['/posts/', /^\d{2}-\d{2}$/], ['/books/', /^\d{2}-\d{2}$/]] as const) {
          await page.goto(route, { waitUntil: 'domcontentloaded' });
          const rows = page.locator('.post-list .post-item:has(> .post-title-row)');
          expect(await rows.count()).toBeGreaterThan(2);
          const measured = await rows.evaluateAll(items => items.map(item => {
            const date = item.querySelector(':scope > time.post-date')!;
            const title = item.querySelector('[data-testid="article-list-link"]')!;
            const d = date.getBoundingClientRect();
            const range = document.createRange(); range.selectNodeContents(title);
            const first = range.getClientRects()[0]!;
            return { text: date.textContent!.trim(), datetime: date.getAttribute('datetime'), tooltip: date.getAttribute('title'),
              dateX: d.x, dateRight: d.right, dateMid: d.y + d.height / 2, titleX: first.x, titleMid: first.y + first.height / 2,
              family: getComputedStyle(date).fontFamily, numeric: getComputedStyle(date).fontVariantNumeric, height: item.getBoundingClientRect().height,
              titleRowHeight: item.querySelector(':scope > .post-title-row')!.getBoundingClientRect().height,
              titleRowX: item.querySelector(':scope > .post-title-row')!.getBoundingClientRect().x };
          }));
          for (const row of measured) {
            // A locale-neutral date of constant length cannot collide with translated bylines.
            expect(row.text, `${route} ${locale}`).toMatch(pattern);
            expect(row.datetime).toMatch(/^\d{4}-\d{2}-\d{2}T/);
            expect(row.tooltip, 'the localized date stays available').toBeTruthy();
            // Dates line up through tabular figures in the body face; monospace is for code.
            expect(row.family).not.toMatch(/mono/i);
            expect(row.numeric).toContain('tabular-nums');
            expect(row.dateRight, 'date gutter sits left of the title').toBeLessThan(row.titleX);
            expect(Math.abs(row.dateMid - row.titleMid), 'date shares the title line').toBeLessThan(6);
            // The date and byline add no row of their own: an entry is exactly as tall as its title text.
            expect(row.height - row.titleRowHeight, 'no separate byline row').toBeLessThan(2);
          }
          expect(new Set(measured.map(row => Math.round(row.dateX))).size, 'date gutters align').toBeLessThanOrEqual(route === '/' ? 2 : 1);
          // Series icons sit inside the title column; the column edge itself is shared.
          expect(new Set(measured.map(row => Math.round(row.titleRowX))).size, 'titles start on one edge per column').toBeLessThanOrEqual(route === '/' ? 2 : 1);
          expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
        }
        await page.goto('/', { waitUntil: 'domcontentloaded' });
        await expect(page.getByTestId('home-recent-comment').first().locator('time')).toHaveText(/^\d{4}-\d{2}-\d{2}$/);
      }
      // Every list page is titled like the home page's sections: the accent
      // colour, the body face, and no path prefix or other decoration.
      const accent = await page.evaluate(() => { const probe = document.createElement('i'); probe.style.color = 'var(--color-accent)'; document.body.append(probe); const color = getComputedStyle(probe).color; probe.remove(); return color; });
      await page.setViewportSize({ width: 1280, height: 900 });
      for (const route of ['/posts/', '/books/', '/tags/', '/tags/design/', '/readers/']) {
        await page.goto(route, { waitUntil: 'domcontentloaded' });
        const heading = page.locator('#main-content h1.page-title');
        await expect(heading).toHaveCount(1);
        expect(await heading.evaluate(node => getComputedStyle(node, '::before').content)).toBe('none');
        expect(await heading.evaluate(node => getComputedStyle(node).fontFamily)).not.toMatch(/mono/i);
        expect(await heading.evaluate(node => getComputedStyle(node).color)).toBe(accent);
      }
      await page.goto('/tags/design/');
      await expect(page.locator('#main-content h1.page-title a[href="/tags/"]')).toBeVisible();
      await page.goto('/search/?w=reading');
      await expect(page.locator('#main-content h1')).toHaveCount(1);
      expect(await page.locator('#search > h1.page-title').evaluate(node => getComputedStyle(node, '::before').content)).toBe('none');
      await page.goto('/r/go?url=' + Buffer.from('https://external.example.test/read').toString('base64url'));
      await expect(page.locator('#main-content h1.page-title')).toHaveCount(1);
      await expect(page.locator('#target-url code')).toHaveText('https://external.example.test/read');
      expect((await page.locator('#continue-link').boundingBox())!.height).toBeGreaterThanOrEqual(44);
      expect((await page.goto('/visual-missing-page'))?.status()).toBe(404);
      await expect(page.locator('#main-content h1')).toHaveCount(1);
      await expect(page.locator('#main-content .error-actions a[href="/"]')).toBeVisible();
      await expect(page.getByTestId('site-search-input')).toBeVisible();
    } finally { await context.close(); }
  }
});

test('theme surfaces keep their own material: Cactus rules and Folio columns, never shared cards', async ({ page }) => {
  test.skip(!adminEmail, 'Requires isolated administrator.');
  const flat = async (selector: string) => page.locator(selector).first().evaluate(node => {
    const style = getComputedStyle(node);
    return { radius: style.borderTopLeftRadius, background: style.backgroundColor, shadow: style.boxShadow,
      top: style.borderTopWidth, right: style.borderRightWidth };
  });
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.goto('/notes/');
  const note = await flat('[data-testid="note-bubble"]');
  expect(note.background).toBe('rgba(0, 0, 0, 0)');
  expect(note.shadow).toBe('none');
  if (siteTheme === 'cactus') {
    const bubble = page.getByTestId('note-bubble').first();
    await expect(bubble).toHaveCSS('border', '1px dashed rgb(102, 102, 102)');
    await expect(bubble).toHaveCSS('border-radius', '14.4px');
    await expect(bubble).toHaveCSS('padding', '8px');
  } else {
    expect(note.radius).toBe('0px');
    expect(note.right).toBe('0px');
  }
  if (siteTheme === 'indie') {
    // A note is set as plain writing in the site's one serif, without a rule or quotation mark.
    await expect(page.locator('[data-testid="note-bubble"]').first()).toHaveCSS('border-left-width', '0px');
    expect(await page.locator('[data-testid="note-bubble"]').first().evaluate(node => getComputedStyle(node, '::before').content)).toBe('none');
    await expect(page.getByTestId('note-content').first()).toHaveCSS('font-family', /Newsreader/);
  } else if (siteTheme === 'folio') {
    expect(await page.locator('[data-testid="note-bubble"]').first().evaluate(node => getComputedStyle(node, '::before').content)).toBe('"\u201C"');
    await expect(page.getByTestId('note-content').first()).toHaveCSS('font-family', /Cormorant|serif/i);
  }

  // The comment form is for members only: guest commenting was removed.
  // The editor: an earlier case changes the reader's password.
  await signIn(page, editorEmail!, readerPassword!);
  await page.goto('/visual-note-discussion#comments');
  if (siteTheme === 'folio') {
    // Correspondence is ruled, with the letter aligned under its signature.
    const comment = await flat('[data-testid="comment-entry"]');
    expect(comment.background).toBe('rgba(0, 0, 0, 0)');
    expect(comment.radius).toBe('0px');
    expect(comment.right).toBe('0px');
    expect(comment.top).toBe('1px');
    const entry = page.getByTestId('comment-entry').first();
    const name = (await entry.locator('.comment-author').boundingBox())!;
    const body = (await entry.locator('.comment-body').boundingBox())!;
    expect(Math.abs(body.x - name.x), 'letter aligns with its signature').toBeLessThan(2);
    expect((await entry.getByTestId('comment-reply').boundingBox())!.height).toBeGreaterThanOrEqual(36);
    const form = await flat('[data-testid="comment-form"]');
    expect(form.background).toBe('rgba(0, 0, 0, 0)');
    expect(form.right).toBe('0px');
    // Regression: `.comment-form button` out-specified the quiet cancel control,
    // so it rendered as a second filled primary button, full width on phones.
    await entry.getByTestId('comment-reply').click();
    const cancel = page.locator('.comment-reply-cancel');
    await expect(cancel).toBeVisible();
    await expect(cancel).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
    expect((await cancel.boundingBox())!.height).toBeGreaterThanOrEqual(44);
    const target = await flat('#comment_reply_target');
    expect(target.radius, 'the reply note is ruled like the rest of the correspondence').toBe('0px');
    expect(target.background).toBe('rgba(0, 0, 0, 0)');
    await page.setViewportSize({ width: 390, height: 900 });
    expect((await cancel.boundingBox())!.width, 'cancel stays a compact text control on phones').toBeLessThan(160);
    await cancel.click();
    await expect(page.locator('#comment_reply_target')).toBeHidden();
    await page.setViewportSize({ width: 1280, height: 900 });
  } else {
    // The sign-in prompt is what a signed-out visitor sees instead of the form.
    await page.context().clearCookies();
    // Same URL with a hash: goto would only scroll, so reload to drop the session.
    await page.reload();
    const prompt = await flat('.comment-guest-prompt');
    expect(prompt.background, 'the guest notice is a prompt rule, not a tinted card').toBe('rgba(0, 0, 0, 0)');
    expect(prompt.radius).toBe('0px');
    await expect(page.getByTestId('comment-entry').first().locator('time')).toHaveText(/^\d{4}-\d{2}-\d{2}$/);
  }
  if (siteTheme === 'folio') {
    // Folio checked the members' form above; the sign-in link is for visitors.
    await page.context().clearCookies();
    await page.reload();
  }
  expect((await page.getByTestId('comment-sign-in').boundingBox())!.height).toBeGreaterThanOrEqual(44);

  // Role labels are mixed from the active palette. The former fixed pastel chips
  // were identical in both themes and glared on dark palettes.
  for (const colorScheme of ['light', 'dark'] as const) {
    await page.emulateMedia({ colorScheme });
    await page.goto('/visual-note-discussion#comments');
    const badges = await page.getByTestId('comment-role').evaluateAll(nodes => nodes.map(node => {
      // color-mix() computes to color(srgb …); paint it to read plain 8-bit channels.
      const context = document.createElement('canvas').getContext('2d', { willReadFrequently: true })!;
      const resolve = (color: string) => { context.clearRect(0, 0, 1, 1); context.fillStyle = color; context.fillRect(0, 0, 1, 1); return Array.from(context.getImageData(0, 0, 1, 1).data); };
      const luminance = (rgb: number[]) => rgb.slice(0, 3).map(v => { const c = v / 255; return c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4; })
        .reduce((sum, v, i) => sum + v * [0.2126, 0.7152, 0.0722][i]!, 0);
      const style = getComputedStyle(node);
      const own = resolve(style.backgroundColor);
      const sheet = resolve(getComputedStyle(document.body).backgroundColor);
      const background = own[3] === 0 ? sheet : own;
      const [a, b] = [luminance(resolve(style.color)), luminance(background)];
      return { contrast: (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05), chip: luminance(background), sheet: luminance(sheet), role: node.className };
    }));
    // Guest, editor and administrator; the registered reader has no label.
    expect(badges.length).toBeGreaterThanOrEqual(3);
    expect(badges.some(badge => badge.role.includes('role-user')), 'registered readers carry no role label').toBe(false);
    for (const badge of badges) {
      expect(badge.contrast, `${badge.role} ${colorScheme}`).toBeGreaterThanOrEqual(4.5);
      // A label follows the page: dark on dark palettes, light on light ones.
      if (colorScheme === 'dark') expect(badge.chip, `${badge.role} is not a pale chip on a dark page`).toBeLessThan(0.2);
      else expect(badge.chip, badge.role).toBeGreaterThan(0.5);
    }
  }
  await page.emulateMedia({ colorScheme: 'light' });

  await page.goto('/search/?w=reading');
  const results = page.locator('.search-result-title');
  expect(await results.count()).toBeGreaterThan(2);
  const positions = await results.evaluateAll(nodes => nodes.map(node => { const r = node.getBoundingClientRect(); return { x: r.x, y: r.y }; }));
  for (let i = 1; i < positions.length; i++) {
    expect(Math.abs(positions[i]!.x - positions[0]!.x), 'ranked results form one reading sequence').toBeLessThan(1);
    expect(positions[i]!.y).toBeGreaterThan(positions[i - 1]!.y);
  }
  if (siteTheme === 'folio') {
    // Regression: the heading rule targeted h2/h3 inside results, but titles are
    // links, so they silently fell back to the small body face.
    expect(await results.first().evaluate(node => getComputedStyle(node).fontFamily))
      .toBe(await page.locator('.page-title').evaluate(node => getComputedStyle(node).fontFamily));
    expect(parseFloat(await results.first().evaluate(node => getComputedStyle(node).fontSize))).toBeGreaterThanOrEqual(22);
    const excerpt = (await page.locator('.search-result-excerpt').first().boundingBox())!;
    const title = (await results.first().boundingBox())!;
    expect(excerpt.x, 'the matching passage sits beside its headline').toBeGreaterThan(title.x + title.width - 1);
    await page.goto('/posts/');
    // Regression: the year label drew its own short rule at the foot of the margin column.
    await expect(page.locator('.posts-listing .year-label').first()).toHaveCSS('border-bottom-width', '0px');
    await page.goto('/tags/design/');
    await expect(page.locator('.page-header .page-eyebrow a[href="/tags/"]')).toBeVisible();
    await expect(page.locator('.page-header h1')).toHaveText('design');
    await page.goto('/books/');
    const volumes = await page.locator('.posts-listing-books .year-group').first().locator('.article-list-item').evaluateAll(nodes => nodes.map(node => node.getBoundingClientRect().x));
    expect(new Set(volumes.map(Math.round)).size, 'books are listed one volume per row').toBe(1);
  }

  await signIn(page);
  await page.goto('/account');
  const shortcuts = page.getByTestId('account-workspace').getByRole('link');
  await expect(shortcuts).toHaveCount(4);
  for (const link of await shortcuts.all()) {
    expect((await link.boundingBox())!.height, await link.innerText()).toBeGreaterThanOrEqual(44);
    await expect(link.locator('svg, i')).toHaveAttribute('aria-hidden', 'true');
  }
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(1280);
  await page.setViewportSize({ width: 390, height: 900 });
  await expect(page.getByTestId('account-admin-dashboard')).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
  await page.goto('/account');
  await page.getByTestId('account-logout').click();
});

test('Folio layout does not depend on the optional Tailwind request', async ({ browser }) => {
  test.skip(siteTheme !== 'folio');
  // Compare the theme with Tailwind's reset layer against the theme alone. Both
  // runs are offline for the CDN and web fonts, so the result is deterministic.
  const preflight = readFileSync(path.resolve('fixtures/tailwind-2.2.19-preflight.css'), 'utf8');
  const measure = async (withTailwindReset: boolean) => {
    const context = await browser.newContext({ baseURL: process.env.E2E_BASE_URL || 'http://localhost:8080', viewport: { width: 1280, height: 900 }, reducedMotion: 'reduce' });
    const page = await context.newPage();
    try {
      let requested = 0;
      await page.route('**/tailwindcss@*/**', route => {
        requested++;
        return withTailwindReset ? route.fulfill({ contentType: 'text/css', body: preflight }) : route.abort();
      });
      await page.route(/fonts\.(googleapis|gstatic)\.cn/, route => route.abort());
      const result: Record<string, string[]> = {};
      for (const route of ['/posts/', '/tags/', '/readers/', '/visual-page', '/visual-book', '/login']) {
        await page.goto(route, { waitUntil: 'load' });
        if (withTailwindReset) {
          await page.waitForFunction(() => Array.from(document.styleSheets).some(sheet => (sheet.href || '').includes('tailwindcss') && sheet.media.mediaText === 'all'));
        }
        // List entries slide in; a box measured mid-flight is 20px off and differs between the two runs by timing alone.
        await page.evaluate(() => Promise.all(document.getAnimations().map(animation => animation.finished.catch(() => undefined))));
        // Book and private titles start with a Font Awesome icon, whose font is
        // not blocked here and arrives after "load". Measured before it arrived,
        // those titles came out 1-2px narrower in one of the two runs at random.
        await page.evaluate(() => document.fonts.ready);
        result[route] = await page.evaluate(() => Array.from(document.querySelectorAll(
          'body, .folio-header, .folio-footer, #main-content, #main-content :is(h1, h2, h3, p, ul, ol, li, dl, blockquote, pre, hr, form, label, input, textarea, table, img)'))
          .slice(0, 500).map(node => {
            const box = node.getBoundingClientRect();
            const style = getComputedStyle(node);
            return [node.tagName, Math.round(box.x), Math.round(box.y), Math.round(box.width), Math.round(box.height),
              style.marginTop, style.marginBottom, style.paddingLeft, style.listStyleType, style.borderTopWidth, style.borderTopStyle,
              style.fontSize, style.fontWeight, style.lineHeight, style.display].join('|');
          }));
        expect(result[route]!.length, route).toBeGreaterThan(4);
      }
      expect(requested, 'the stylesheet is still offered for owner-written utility classes').toBeGreaterThan(0);
      return result;
    } finally { await context.close(); }
  };
  const alone = await measure(false);
  const withReset = await measure(true);
  for (const route of Object.keys(alone)) expect(alone[route], `${route} is identical without Tailwind`).toEqual(withReset[route]);
});

test('authentication preserves distinct compact layouts and uninterrupted password flow', async ({ page }) => {
  for (const width of [1440, 390, 320]) {
    await page.setViewportSize({ width, height: 900 });
    for (const route of ['/login', '/register']) {
      await page.goto(route, { waitUntil: 'networkidle' });
      const panel = (await page.locator('.auth-card').boundingBox())!;
      const shell = (await page.locator('.auth-shell').boundingBox())!;
      expect(Math.abs(panel.x + panel.width / 2 - shell.x - shell.width / 2), 'authentication is balanced within the site shell').toBeLessThan(3);
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
      const form = page.getByTestId(route === '/login' ? 'auth-login-form' : 'register-form');
      const emailInput = page.getByTestId(route === '/login' ? 'auth-email' : 'register-email');
      const emailBox = (await emailInput.boundingBox())!;
      if (width === 1440) {
        if (siteTheme === 'cactus') {
          const label = (await form.locator('label').first().boundingBox())!;
          expect(label.x + label.width).toBeLessThan(emailBox.x);
          expect(Math.abs(label.y + label.height / 2 - emailBox.y - emailBox.height / 2)).toBeLessThan(3);
        } else if (siteTheme === 'indie') {
          // A short letter: the title, then each label above its field. The
          // card fills the content box like every Indie page; the fields keep
          // to a reading measure inside it.
          const label = (await form.locator('label').first().boundingBox())!;
          const title = (await page.locator('.auth-shell h1').boundingBox())!;
          expect(label.y + label.height).toBeLessThanOrEqual(emailBox.y + 1);
          expect(Math.abs(label.x - emailBox.x)).toBeLessThan(2);
          expect(title.y + title.height).toBeLessThanOrEqual(label.y);
          const name = (await page.locator('.site-name').boundingBox())!;
          const toggle = (await page.locator('.theme-cycle').boundingBox())!;
          expect(Math.abs(panel.x - name.x), 'the card starts under the site name').toBeLessThan(2);
          expect(Math.abs(panel.x + panel.width - toggle.x - toggle.width), 'the card ends under the colour-scheme button').toBeLessThan(2);
          expect(emailBox.width, 'the fields keep to a reading measure').toBeLessThanOrEqual(640);
        } else {
          const heading = (await page.locator('.auth-editorial-heading').boundingBox())!;
          expect(heading.x + heading.width).toBeLessThan(emailBox.x);
        }
      }
      const captcha = (await form.locator('.auth-captcha input').boundingBox())!;
      const captchaImage = form.locator('.auth-captcha-image');
      await expect.poll(() => captchaImage.evaluate(node => (node as HTMLImageElement).naturalWidth)).toBeGreaterThan(0);
      const image = (await captchaImage.boundingBox())!;
      expect(Math.abs(image.y - captcha.y)).toBeLessThan(2);
      await emailInput.focus();
      await expect(emailInput).toHaveCSS('outline-style', 'solid');
      if (route === '/register') await page.locator('.auth-resend summary').click();
      for (const control of await page.locator('.auth-card input:not([type=hidden]):not([type=checkbox]), .auth-card button').all()) {
        expect((await control.boundingBox())!.height).toBeGreaterThanOrEqual(44);
      }
      if (route === '/login') {
        const submit = (await page.getByTestId('auth-submit').boundingBox())!;
        const passkey = (await page.getByTestId('auth-passkey').boundingBox())!;
        expect(passkey.y, 'alternative methods do not interrupt email and password').toBeGreaterThanOrEqual(submit.y + submit.height);
        const email = (await page.getByTestId('auth-email').boundingBox())!;
        expect(submit.y + submit.height - email.y, 'primary login controls stay together regardless of translated help text').toBeLessThan(360);
      }
    }
  }
});

// Reads a computed colour as 8-bit channels; color-mix() computes to color(srgb …).
const paintedContrast = (page: Page, selector: string, property: 'color' | 'borderTopColor') => page.locator(selector).first().evaluate((node, property) => {
  const context = document.createElement('canvas').getContext('2d', { willReadFrequently: true })!;
  const resolve = (color: string) => { context.clearRect(0, 0, 1, 1); context.fillStyle = color; context.fillRect(0, 0, 1, 1); return Array.from(context.getImageData(0, 0, 1, 1).data); };
  const luminance = (rgb: number[]) => rgb.slice(0, 3).map(v => { const c = v / 255; return c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4; })
    .reduce((sum, v, i) => sum + v * [0.2126, 0.7152, 0.0722][i]!, 0);
  let sheet = [0, 0, 0, 0];
  for (let parent: Element | null = node.parentElement; parent && sheet[3] !== 255; parent = parent.parentElement) sheet = resolve(getComputedStyle(parent).backgroundColor);
  if (sheet[3] !== 255) throw new Error('no opaque background behind ' + node.tagName);
  const [a, b] = [luminance(resolve(getComputedStyle(node)[property])), luminance(sheet)];
  return (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
}, property);

test('short pages end at the viewport, with readable links and findable fields in both palettes', async ({ page }) => {
  // Cactus sized its content as "100vh - 50px", which overflowed by the
  // difference to the real footer height and showed a scrollbar on every short
  // page; Folio had no minimum height, so its footer stopped half-way down.
  for (const [width, height] of [[1366, 900], [390, 844], [1280, 680]] as const) {
    await page.setViewportSize({ width, height });
    for (const route of ['/tags/', '/search/?w=zzzznothing']) {
      await page.goto(route);
      await page.evaluate(async () => { await document.fonts.ready; });
      const footer = (await page.locator(siteTheme === 'folio' ? '.folio-footer' : '#footer').boundingBox())!;
      const main = (await page.locator('#main-content').boundingBox())!;
      const scrollHeight = await page.evaluate(() => document.documentElement.scrollHeight);
      // Only a page whose content fits must end exactly at the viewport.
      if (main.y + main.height + footer.height + 140 > height) continue;
      expect(scrollHeight, `${route} at ${width}x${height} has nothing to scroll`).toBe(height);
      expect(Math.abs(footer.y + footer.height - height), `${route} footer closes the page at ${width}x${height}`).toBeLessThanOrEqual(1);
    }
  }
  await page.setViewportSize({ width: 1366, height: 900 });
  for (const colorScheme of ['light', 'dark'] as const) {
    await page.emulateMedia({ colorScheme });
    await page.goto('/login');
    // A link in a sentence is told apart by its ink: it was set in the text colour.
    const register = page.getByTestId('auth-register-link');
    expect(await register.evaluate(node => getComputedStyle(node).color), `register link ${colorScheme}`)
      .not.toBe(await register.evaluate(node => getComputedStyle(node.parentElement!).color));
    expect(await paintedContrast(page, '[data-testid="auth-register-link"]', 'color'), `register link ${colorScheme}`).toBeGreaterThanOrEqual(4.5);
    // The edge of a field is the only thing that shows where to type (WCAG 1.4.11).
    expect(await paintedContrast(page, '[data-testid="auth-email"]', 'borderTopColor'), `field edge ${colorScheme}`).toBeGreaterThanOrEqual(3);
    // Text on the filled button, and accent-coloured small text.
    await page.goto('/');
    const moreLink = siteTheme === 'folio' ? '.journal-section-heading a' : '[data-testid="reader-circle-more"]';
    expect(await paintedContrast(page, moreLink, 'color'), `small accent link ${colorScheme}`).toBeGreaterThanOrEqual(4.5);
    // The comment field is for members only: guest commenting was removed.
    // The editor: an earlier case changes the reader's password.
    await signIn(page, editorEmail!, readerPassword!);
    await page.goto('/visual-note-discussion#comments');
    expect(await paintedContrast(page, '#reply .comment-editor', 'borderTopColor'), `comment field edge ${colorScheme}`).toBeGreaterThanOrEqual(3);
    await page.context().clearCookies();
  }
  await page.emulateMedia({ colorScheme: 'light' });
});

test('interface text stays legible and keeps to the faces of its theme', async ({ page }) => {
  for (const width of [1366, 390]) {
    await page.setViewportSize({ width, height: 900 });
    for (const route of ['/', '/readers/', '/visual-note-discussion', '/tags/', '/login']) {
      await page.goto(route);
      await page.evaluate(async () => { await document.fonts.ready; });
      const small = await page.evaluate(() => {
        const found: string[] = [];
        const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
        for (let node = walker.nextNode(); node; node = walker.nextNode()) {
          const element = node.parentElement!;
          if (!(node as Text).data.trim() || element.closest('script, style, noscript, pre, code, .sr-only, [inert], [hidden]')) continue;
          const box = element.getBoundingClientRect(), style = getComputedStyle(element);
          if (box.width <= 2 || box.height === 0 || style.visibility === 'hidden') continue;
          if (parseFloat(style.fontSize) < 12) found.push(`${parseFloat(style.fontSize)}px ${element.className || element.tagName}: ${(node as Text).data.trim().slice(0, 20)}`);
          // Monospace is for code. Folio set bylines, tags and kickers in a third face.
          if (/mono|courier/i.test(style.fontFamily.split(',')[0]!)) found.push(`monospace ${element.className || element.tagName}: ${(node as Text).data.trim().slice(0, 20)}`);
        }
        return [...new Set(found)];
      });
      expect(small, `${route} at ${width}px`).toEqual([]);
    }
  }
  if (siteTheme !== 'folio') {
    // Kickers in letter-spaced capitals belong to the journal theme.
    for (const route of ['/login', '/register']) {
      await page.goto(route);
      await expect(page.locator('.auth-eyebrow')).toHaveCount(0);
    }
  }
  // Use the editor because an earlier case changes the reader's password.
  await signIn(page, editorEmail!, readerPassword!);
  await page.goto('/visual-note-discussion#comments');
  const field = page.getByTestId('comment-content');
  const hint = page.locator('#comment-reply-hint');
  const recipient = page.locator('#comment_reply_target_text');
  await expect(field).toHaveAttribute('placeholder', /Markdown/);
  if (siteTheme !== 'folio') expect((await field.getAttribute('placeholder'))!.length).toBeLessThan(40);
  // The notification hint stays readable while typing. Moving the editor to
  // a reply adds the recipient to its accessible description until canceled.
  await field.fill('Draft');
  await expect(hint).toBeVisible();
  const notification = await hint.innerText();
  expect(notification.trim()).not.toBe('');
  await expect(field).toHaveAccessibleDescription(notification);
  await page.getByTestId('comment-entry').filter({hasText: 'Guest note reply:'}).getByTestId('comment-reply').click();
  await expect(recipient).toHaveText('Replying to A visitor with a longer name');
  await expect(field).toHaveAccessibleDescription('Replying to A visitor with a longer name ' + notification);
  await page.locator('.comment-reply-cancel').click();
  await expect(recipient).toBeEmpty();
  await expect(field).toHaveAccessibleDescription(notification);
  await expect(field).toHaveValue('Draft');
  await page.context().clearCookies();
  if (siteTheme === 'folio') {
    // The masthead carries the title on the front page, so the header does not repeat it.
    await page.goto('/');
    await expect(page.locator('.folio-header .folio-logo')).toBeHidden();
    await expect(page.getByTestId('folio-masthead').locator('h1')).toBeVisible();
    await page.goto('/posts/');
    await expect(page.locator('.folio-header .folio-logo')).toBeVisible();
    // One rule under the page header, not the header's and the first year's.
    await expect(page.locator('.posts-listing .year-group').first()).toHaveCSS('border-top-width', '0px');
    // On a phone the neighbouring chapters stack instead of sharing a line.
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/visual-chapter');
    const neighbours = await page.locator('.sibling-nav a').evaluateAll(links => links.map(link => link.getBoundingClientRect().y));
    if (neighbours.length === 2) expect(neighbours[1]!).toBeGreaterThan(neighbours[0]!);
  }
});

test('a member profile on a phone keeps each date beside the first line and the source on its line', async ({ page }) => {
  test.skip(siteTheme !== 'cactus', 'Cactus sets the profile as dated lists.');
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/users/' + process.env.E2E_EDITOR_ID);
  const rows = await page.locator('#profile-articles .post-item').evaluateAll(items => items.map(item => {
    const title = item.querySelector('.post-title-row a')!, date = item.querySelector('.post-date')!;
    const lines = title.getClientRects();
    return { firstLine: lines[0]!.y, date: date.getBoundingClientRect().y, wrapped: title.getBoundingClientRect().height > 30 };
  }));
  expect(rows.length).toBeGreaterThan(0);
  // An inline-block title took the baseline of its last line and hung the date beside it.
  for (const row of rows) expect(Math.abs(row.date - row.firstLine), 'date sits beside the first line of its title').toBeLessThan(8);
  for (const link of await page.locator('.public-profile-reply-source a').all()) await expect(link).toHaveCSS('display', 'inline');
});

test('admin comment actions fit a laptop screen and the phone editor is not split in two', async ({ page }) => {
  test.skip(!adminEmail || !adminPassword, 'Requires isolated admin fixture.');
  await signIn(page);
  // 1366px leaves the workspace 1039px. A 1060px minimum table width scrolled
  // sideways there and cut the spam and restore buttons at the edge.
  for (const width of [1366, 1280]) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/admin/comments', { waitUntil: 'domcontentloaded' });
    const scroller = page.locator('.table-scroll').first();
    expect(await scroller.evaluate(node => node.scrollWidth - node.clientWidth), `comment table scrolls sideways at ${width}px`).toBeLessThanOrEqual(1);
    const edge = await scroller.evaluate(node => node.getBoundingClientRect().right);
    for (const button of await page.locator('.comment-table .actions-cell button').all()) {
      const box = (await button.boundingBox())!;
      expect(box.x + box.width, `comment action is cut off at ${width}px`).toBeLessThanOrEqual(edge);
    }
  }
  // Author and date read on one line each.
  await page.goto('/admin/articles', { waitUntil: 'domcontentloaded' });
  for (const column of [3, 6]) await expect(page.locator(`.article-table tbody tr td:nth-child(${column})`).first()).toHaveCSS('white-space', 'nowrap');
  // Only the personal workspace offers publishing, including on phones.
  await page.goto('/admin/', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('.sidebar-compose')).toHaveCount(0);
  await expect(page.locator('.stat-note').first()).toHaveText(/: \d+$/);
  await page.getByTestId('admin-account-nav').click();
  const publish = page.getByTestId('personal-nav-publish');
  const note = page.getByTestId('personal-nav-note');
  await expect(publish).toBeVisible();
  await expect(note).toBeVisible();
  // Split view on a phone left a 157px editor beside a 134px preview.
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/account', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('admin-nav-toggle').click();
  await expect(note).toBeVisible();
  await expect(note).toHaveAttribute('href', '/account/note');
  await useRealEditor(page);
  await publish.click();
  await expect(page).toHaveURL(/\/account\/publish$/);
  await waitForEditor(page);
  const source = page.locator('#editSection .vditor-sv');
  await expect(source).toBeVisible({ timeout: 20000 });
  await expect(page.locator('#editSection .vditor-preview')).toBeHidden();
  expect((await source.boundingBox())!.width, 'the editor has the whole width on a phone').toBeGreaterThan(250);
});

test('comments are Markdown with a live preview, proxied images and no raw HTML', async ({ page }) => {
  test.skip(!editorEmail || !readerPassword, 'Requires isolated editor fixture.');
  // The editor: an earlier case changes the reader's password.
  await signIn(page, editorEmail!, readerPassword!);
  await page.goto('/visual-long-article#reply', { waitUntil: 'load' });
  await expect(page.locator('.comment-toolbar')).toBeVisible();
  await expect(page.getByTestId('comment-content')).toHaveAttribute('placeholder', /Markdown/);
  const draft = '**Bold words** and `code`\n\n> a quote\n\n```\n' + 'abcdef'.repeat(80) +
    '\n```\n\n![pixel](https://tracker.example/p.gif) <b>typed tag</b> ' + siteTheme;
  await page.getByTestId('comment-content').fill(draft);
  const preview = page.getByTestId('comment-preview');
  await expect(preview).toBeHidden();
  await page.getByTestId('comment-preview-toggle').click();
  await expect(page.getByTestId('comment-preview-toggle')).toHaveAttribute('aria-expanded', 'true');
  await expect(preview.locator('strong')).toHaveText('Bold words');
  await expect(preview.locator('blockquote')).toContainText('a quote');
  await expectLocalScroll(preview.locator('pre'));
  // Images load only through the site's image proxy and typed HTML stays
  // text: the browser never contacts the image's own site.
  await expect(preview.locator('b, a')).toHaveCount(0);
  await expect(preview.locator('img')).toHaveCount(1);
  await expect(preview.locator('img')).toHaveAttribute('src', /^\/r\/img\?u=[A-Za-z0-9_-]+&s=[0-9a-f]+$/);
  await expect(preview.locator('img')).toHaveAttribute('alt', 'pixel');
  await expect(preview).toContainText('<b>typed tag</b>');
  // The preview follows further typing.
  await page.getByTestId('comment-content').fill(draft + ' *more*');
  await expect(preview.locator('em')).toHaveText('more');
  let payload!: {id: string};
  await page.route('**/api/comment', async route => {
    const response = await route.fetch();
    payload = await response.json();
    await route.fulfill({ response });
  }, { times: 1 });
  await page.getByTestId('comment-submit').click();
  await expect(page).toHaveURL(/#comment-/);
  const posted = page.locator('#comment-' + payload.id + ' [data-testid="comment-markdown"]');
  await expect(posted.locator('strong')).toHaveText('Bold words');
  await expectLocalScroll(posted.locator('pre'));
  await expect(posted.locator('b')).toHaveCount(0);
  await expect(posted.locator('img')).toHaveAttribute('src', /^\/r\/img\?u=[A-Za-z0-9_-]+&s=[0-9a-f]+$/);

  // A blog reply has different actions and provenance, not a separate layout.
  const local = page.locator('#comment-' + payload.id);
  const blog = page.locator('#comment-list > [data-testid="comment-entry"].webmention');
  await expect(blog).toHaveCount(1);
  await expect(blog.locator('[data-testid="comment-plain"].p-content')).toHaveText('A response without a photo.');
  await expect(blog.locator('form, [data-comment-id], [data-report-kind]')).toHaveCount(0);
  const metrics = (entry: Locator) => entry.evaluate(row => {
    const box = (selector: string) => row.querySelector(selector)!.getBoundingClientRect();
    const image = box('.gravatar img, .comment-avatar img');
    const body = box('[data-testid="comment-markdown"], [data-testid="comment-plain"]');
    return {
      avatar: image.left, width: image.width, height: image.height,
      author: box('[data-testid="comment-author-link"], [data-testid="webmention-author"]').left,
      body: body.left, actions: box('.comment-actions').left,
      replyHeight: box('.comment-reply-btn').height,
    };
  });
  for (const width of [1100, 390, 320]) {
    await page.setViewportSize({width, height: 844});
    await page.evaluate(() => document.fonts.ready);
    await expect.poll(() => metrics(blog)).toEqual(await metrics(local));
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    if (siteTheme === 'cactus' && width >= 900) {
      const submit = (await page.getByTestId('comment-submit').boundingBox())!;
      const nav = (await page.locator('#header-post #nav').boundingBox())!;
      expect(submit.x + submit.width).toBeLessThan(nav.x);
    }
  }
  await blog.locator('.webmention-reply').click();
  await expect(page.locator('.webmention + #reply')).toBeVisible();
  await expect(page.locator('#comment_reply_target')).toHaveAttribute('data-webmention-id', (await blog.getAttribute('id'))!.slice('comment-'.length));
  await expect(page.locator('#id_reply_to')).toHaveValue('');
});

test('responses without a photo use a local fallback on a visible backing', async ({ page }) => {
  await page.goto('/visual-long-article', { waitUntil: 'load' });
  await expect(page.getByTestId('webmention-likes')).toBeVisible();
  await expect(page.getByTestId('webmention-form')).toBeVisible();
  // Replies and likes must never send remote actor URLs to an avatar service.
  for (const face of [page.getByTestId('webmention-avatar').first(), page.getByTestId('webmention-face').locator('img').first()]) {
    await expect(face).toHaveAttribute('src', '/logo.png');
    await expect(face).not.toHaveClass(/u-photo/);
    expect(await face.evaluate(node => getComputedStyle(node).backgroundColor), 'fallback faces sit on a backing').not.toBe('rgba(0, 0, 0, 0)');
  }
  // The author box took its baseline from the avatar image, lifting the name
  // about 10px above the date beside it. A zero-height marker finds each
  // text baseline.
  const offset = await page.locator('#comment-list .webmention.h-cite').first().evaluate(line => {
    const baseline = (element: Element) => { const marker = document.createElement('span'); marker.style.cssText = 'display:inline-block;width:0;height:0;vertical-align:baseline'; element.prepend(marker); const y = marker.getBoundingClientRect().top; marker.remove(); return y; };
    return baseline(line.querySelector('time')!) - baseline(line.querySelector('.p-name')!);
  });
  expect(Math.abs(offset), 'the responder name and the date share a baseline').toBeLessThanOrEqual(1);
});

test('an article without external reactions offers a single Webmention form', async ({ page }) => {
  await page.goto('/e2e-theme-article');
  const section = page.getByTestId('webmentions');
  const form = page.getByTestId('webmention-form');
  await expect(section.locator('details')).toHaveCount(0);
  await expect(section.getByRole('heading')).toBeVisible();
  await expect(page.locator('#article-like a[href="#webmention-source"]')).toHaveCount(0);
  await expect(form).toBeVisible();
  await expect(form.getByTestId('webmention-source')).toBeEditable();
});

test('admin manages fediverse followers, deliveries, blocks and sent Webmentions', async ({ page }) => {
  test.skip(!adminEmail || !adminPassword, 'Requires isolated admin fixture.');
  await signIn(page);
  await page.setViewportSize({ width: 1366, height: 900 });
  await page.goto('/admin/', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('admin-nav-fediverse').click();
  await expect(page).toHaveURL(/\/admin\/fediverse\/followers$/);
  const follower = page.getByTestId('admin-fediverse-follower');
  await expect(follower).toHaveCount(1);
  await expect(follower).toContainText('@follower@remote.example');
  // Every list fits the workspace without scrolling sideways.
  for (const path of ['/admin/fediverse/followers', '/admin/fediverse/deliveries', '/admin/fediverse/blocks', '/admin/webmentions/outgoing']) {
    await page.goto(path, { waitUntil: 'domcontentloaded' });
    const scroller = page.locator('.table-scroll').first();
    await expect(scroller).toBeVisible();
    expect(await scroller.evaluate(node => node.scrollWidth - node.clientWidth), path + ' scrolls sideways').toBeLessThanOrEqual(1);
  }

  await page.goto('/admin/fediverse/deliveries?status=failed', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('admin-fediverse-delivery')).toHaveCount(1);
  await expect(page.getByTestId('admin-fediverse-delivery')).toContainText('gone.example');
  await expect(page.getByTestId('admin-fediverse-delivery')).toContainText('HTTP 410');
  await page.getByTestId('admin-retry-delivery').click();
  await expect(page.getByTestId('admin-fediverse-delivery')).toHaveCount(0);
  await page.goto('/admin/fediverse/deliveries?status=pending', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('admin-fediverse-delivery')).toHaveCount(2);

  await page.goto('/admin/fediverse/blocks', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('admin-fediverse-block')).toHaveCount(1);
  const refusal = page.waitForEvent('dialog');
  await page.getByTestId('fediverse-block-target').fill('@someone@bad.example');
  // The click is awaited after the alert is answered: when the refusal came
  // back before the click finished, the click waited for the alert and the
  // test for the click, until the time limit.
  const refusedClick = page.getByTestId('fediverse-block-submit').click();
  const dialog = await refusal;
  expect(dialog.message()).toContain('example.social');
  await dialog.accept();
  await refusedClick;
  await page.getByTestId('fediverse-block-target').fill('https://remote.example/');
  await page.getByTestId('fediverse-block-submit').click();
  await expect(page.getByTestId('admin-fediverse-block')).toHaveCount(2);
  // Blocking the follower's server removed its follow.
  await page.goto('/admin/fediverse/followers', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('admin-fediverse-follower')).toHaveCount(0);

  await page.goto('/admin/webmentions', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('admin-outgoing-webmentions-tab').click();
  await expect(page.getByTestId('admin-outgoing-webmention')).toHaveCount(2);
  await page.goto('/admin/webmentions/outgoing?status=failed', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('admin-outgoing-webmention')).toContainText('endpoint answered 400');

  await page.goto('/admin/settings', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('settings-activitypub')).toBeChecked();
  await expect(page.getByTestId('settings-webmention')).toBeChecked();
});

test('each theme shows its own signature on the front page and in an article', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  await page.goto('/');
  await page.evaluate(async () => { await document.fonts.ready; });
  // The menu marks the page you are on, in both themes.
  const current = page.locator({cactus: '#header #nav a[aria-current="page"]', indie: '.site-nav a[aria-current="page"]'}[siteTheme] ?? '.folio-nav a[aria-current="page"]');
  await expect(current).toHaveCount(1);
  await expect(current).toHaveAttribute('href', '/');
  if (siteTheme === 'cactus') {
    await expect(current).toHaveCSS('font-weight', '700');
    await expect(current).toHaveCSS('background-image', 'none');
    for (const title of [0, 1].map(index => page.locator('.home-articles-section .post-title-row a').nth(index))) {
      await expect(title).toHaveCSS('text-decoration-line', 'none');
      await title.hover();
      await expect(title).toHaveCSS('text-decoration-line', 'underline');
      await expect(title).toHaveCSS('background-image', 'none');
    }
    await page.mouse.move(0, 0);
    for (const heading of ['.home-articles-section > .h1', '.home-most-read-section > .h1']) {
      expect(await page.locator(heading).evaluate(node => getComputedStyle(node, '::after').content)).toBe('none');
    }
    const writing = page.locator('.home-articles-section > .h1');
    const label = (await writing.locator('a').first().boundingBox())!;
    const more = (await writing.locator('a').last().boundingBox())!;
    expect(more.x - label.x - label.width).toBeGreaterThan(8);
    expect(more.x - label.x - label.width).toBeLessThan(24);
    // The logo is the owner's own image, shown whole whatever its shape: no
    // inset tile around it and no cropping.
    const logo = page.locator('#header #logo');
    await expect(logo).toHaveCSS('background-size', 'contain');
    await expect(logo).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
    await expect(logo).toHaveCSS('filter', 'grayscale(1)');
    await logo.hover();
    await expect(logo).toHaveCSS('filter', 'none');
    await expect(logo).toHaveCSS('transform', 'none');
    await expect(page.locator('.home-search-section #search')).toBeVisible();
    await expect(page.getByTestId('site-search-input')).toHaveCSS('border-top-style', 'solid');
    await expect(page.getByTestId('site-theme-toggle')).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
    await page.goto('/visual-long-article');
    await page.locator('[data-reading-content]').evaluate(node => node.insertAdjacentHTML('beforeend', '<blockquote>Quoted text</blockquote>'));
    const quote = page.locator('[data-reading-content] blockquote').first();
    await expect(quote).toHaveCSS('font-weight', '700');
    await expect(quote).toHaveCSS('border-left-width', '0px');
    expect(await quote.evaluate(node => getComputedStyle(node, '::before').content)).toBe('"“"');
    await expect(quote).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
  } else if (siteTheme === 'indie') {
    // One serif everywhere; the sections of the site sit on a tinted band and
    // the current one is filled with the link colour.
    expect(await page.evaluate(() => getComputedStyle(document.body).fontFamily)).toMatch(/^"?Newsreader/);
    await expect(page.locator('.site-nav')).not.toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
    const linkColour = await current.evaluate(node => getComputedStyle(node).backgroundColor);
    expect(linkColour).not.toBe('rgba(0, 0, 0, 0)');
    // Links keep the ink and carry the colour in their underline.
    const title = page.locator('.home-articles-section [data-testid="article-list-link"]').first();
    await expect(title).toHaveCSS('text-decoration-line', 'underline');
    await expect(title).toHaveCSS('text-decoration-color', linkColour);
    expect(await title.evaluate(node => getComputedStyle(node).color)).not.toBe(linkColour);
    // Every section is headed with its own anchor, and an entry opens with a line of facts.
    expect(await page.locator('.home > .home-section > .section-title .section-anchor').count()).toBeGreaterThanOrEqual(2);
    const facts = page.locator('.home-articles-section .stream-entry').first().locator('.entry-meta');
    expect((await facts.boundingBox())!.y, 'the facts come above the title').toBeLessThan((await title.boundingBox())!.y);
    expect(await facts.locator(':scope > :nth-child(2)').evaluate(node => getComputedStyle(node, '::before').content)).toBe('"/"');
    await page.goto('/visual-long-article');
    const parent = page.locator('.site-nav a[aria-current="location"]');
    await expect(current).toHaveCount(0);
    await expect(parent).toHaveAttribute('href', '/posts/');
    await expect(parent).toHaveCSS('text-decoration-line', 'none');
    const parentColour = await parent.evaluate(node => getComputedStyle(node).backgroundColor);
    expect(parentColour).not.toBe(linkColour);
    expect(parentColour).not.toBe('rgba(0, 0, 0, 0)');
    expect(parentColour).not.toBe(await page.locator('.site-nav').evaluate(node => getComputedStyle(node).backgroundColor));
    // The facts precede the larger opening paragraph.
    const sizes = await page.locator('[data-reading-content]').evaluate(node => {
      const first = node.firstElementChild, later = Array.from(node.children).slice(1).find(child => child.tagName === 'P');
      return first?.tagName === 'P' && later ? [parseFloat(getComputedStyle(first).fontSize), parseFloat(getComputedStyle(later).fontSize)] : null;
    });
    if (sizes) expect(sizes[0]).toBeGreaterThan(sizes[1]!);
    await expect(page.getByTestId('article-facts').locator('dd').first()).toBeVisible();
    await expect(page.locator('#article-like a[href="#webmention-source"]')).toHaveCount(0);
    await expect(page.getByTestId('webmention-form')).toBeVisible();
    await expect(page.getByTestId('webmention-source')).toBeEditable();
  } else {
    await expect(current).toHaveCSS('color', await page.locator('.hero-featured .section-label').evaluate(node => getComputedStyle(node).color));
    // The nameplate is centred between rules, with the dateline beneath it.
    const masthead = (await page.getByTestId('folio-masthead').boundingBox())!;
    const name = (await page.getByTestId('folio-masthead').locator('h1').boundingBox())!;
    expect(Math.abs((name.x + name.width / 2) - (masthead.x + masthead.width / 2)), 'the title is centred').toBeLessThanOrEqual(1);
    const dateline = page.locator('.journal-masthead .journal-tools');
    await expect(dateline).toHaveCSS('border-top-style', 'double');
    await expect(dateline.locator('.journal-edition time')).toHaveText(/\d/);
    expect((await dateline.boundingBox())!.y, 'the dateline runs under the title').toBeGreaterThan(name.y + name.height);
    // Stories carry their running number; the lead has a standfirst in the display face.
    const numbers = await page.locator('.journal-story-grid .article-list-item').evaluateAll(items => items.map(item => getComputedStyle(item, '::before').content));
    expect(numbers.slice(0, 2)).toEqual(['counter(story, decimal-leading-zero)', 'counter(story, decimal-leading-zero)']);
    const standfirst = page.locator('.hero-excerpt');
    // The standfirst is set in the reading serif, a size above the excerpts of the list.
    expect(await standfirst.evaluate(node => getComputedStyle(node).fontFamily)).toMatch(/^"?Source Serif 4/);
    expect(parseFloat(await standfirst.evaluate(node => getComputedStyle(node).fontSize))).toBeGreaterThanOrEqual(19);
    // A piece ends with the printer's mark.
    await page.goto('/visual-long-article');
    expect(await page.locator('.reading-content').evaluate(node => getComputedStyle(node, '::after').content)).toMatch(/\u2766/);
    // Faces without an italic (Chinese, Japanese, Korean) are never slanted mechanically.
    expect(await page.evaluate(() => getComputedStyle(document.documentElement).fontSynthesisStyle)).toBe('none');
    // On a phone the dateline keeps one line.
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/');
    expect((await page.locator('.journal-edition').boundingBox())!.height, 'the dateline is one line on a phone').toBeLessThan(48);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
  }
});

test('inner pages, the end of an article and search keep the manner of each theme', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  if (siteTheme === 'cactus') {
    for (const route of ['/posts/', '/tags/', '/search/?w=reading']) {
      await page.goto(route);
      expect(await page.locator('h1.page-title').evaluate(node => getComputedStyle(node, '::after').content), route).toBe('none');
    }
    await page.goto('/posts/');
    await expect(page.locator('#posts .archive-year').first()).toHaveCSS('border-top-width', '0px');
    // Headings inside a page take the accent ink.
    await page.goto('/readers/');
    const sectionHeading = page.locator('.circle-section-heading h2').first();
    expect(await sectionHeading.evaluate(node => getComputedStyle(node).color)).not.toBe(await page.evaluate(() => getComputedStyle(document.body).color));
    // An article ends with the way to its neighbours, not only arrows at the top.
    await page.goto('/visual-long-article');
    const neighbours = page.getByTestId('article-neighbors');
    await expect(neighbours).toBeVisible();
    const neighbour = neighbours.locator('a').first();
    await expect(neighbour).toHaveAttribute('href', /^\/.+/);
    const reading = (await page.locator('[data-reading-content]').boundingBox())!;
    expect((await neighbours.boundingBox())!.y, 'neighbours follow the text').toBeGreaterThanOrEqual(reading.y + reading.height - 1);
    // A chapter is led on by its book and does not get a second set of links.
    await page.goto('/visual-chapter');
    await expect(page.getByTestId('article-neighbors')).toHaveCount(0);
    await expect(page.getByTestId('book-navigation')).toBeVisible();
    // A portrait that has not loaded leaves a tinted square, not a hole.
    await page.goto('/visual-note-discussion');
    await expect(page.locator('#reply-list .gravatar img').first()).toHaveCSS('background-color', /^(?!rgba\(0, 0, 0, 0\))/);
  } else if (siteTheme === 'indie') {
    // Page titles start at the edge of the writing, like the sections of the front page.
    for (const route of ['/posts/', '/tags/', '/search/?w=reading']) {
      await page.goto(route);
      const title = (await page.locator('#main-content h1.page-title').boundingBox())!;
      const main = (await page.locator('#main-content').boundingBox())!;
      await expect(page.locator('#main-content h1.page-title')).toHaveCSS('text-align', 'start');
      expect(title.x - main.x, `${route} title starts at the edge of the writing`).toBeLessThan(40);
    }
    // The facts introduce the article. Navigation follows the author card.
    await page.goto('/visual-long-article');
    const neighbours = page.getByTestId('article-neighbors');
    await expect(neighbours).toBeVisible();
    const facts = (await page.getByTestId('article-facts').boundingBox())!;
    const reading = (await page.locator('[data-reading-content]').boundingBox())!;
    expect(facts.y + facts.height).toBeLessThanOrEqual(reading.y + 1);
    const card = (await page.getByTestId('article-author-card').boundingBox())!;
    const actions = (await page.locator('#article-like').boundingBox())!;
    expect(actions.y).toBeGreaterThanOrEqual(reading.y + reading.height - 1);
    expect(card.y).toBeGreaterThanOrEqual(actions.y + actions.height - 1);
    expect((await neighbours.boundingBox())!.y).toBeGreaterThanOrEqual(card.y + card.height - 1);
    const info = page.getByTestId('article-facts');
    // The definition terms stay available to screen readers. Visible values
    // can wrap as needed when the article has many tags or a long history.
    await expect(info.locator('dt').first()).toHaveClass(/sr-only/);
    for (const width of [390, 320]) {
      await page.setViewportSize({ width, height: 844 });
      await expect(info.locator('.article-tag')).toBeVisible();
      const stats = page.getByTestId('article-reactions');
      await expect(stats.getByTestId('article-reading-time')).toBeVisible();
      await expect(stats.locator('dd').filter({hasText:/views?/})).toBeVisible();
      const published = (await page.locator('.article-header .dt-published').boundingBox())!;
      const statsBox = (await stats.boundingBox())!;
      expect(statsBox.y).toBeGreaterThanOrEqual(published.y + published.height - 1);
      expect((await info.locator('.article-tag').boundingBox())!.y).toBeGreaterThanOrEqual(statsBox.y + statsBox.height - 1);
      const bounds = (await info.boundingBox())!;
      expect(bounds.y + bounds.height).toBeLessThanOrEqual((await page.locator('[data-reading-content]').boundingBox())!.y + 1);
      expect(await info.evaluate(node => node.scrollWidth)).toBeLessThanOrEqual(bounds.width + 1);
    }
    await page.setViewportSize({ width: 1366, height: 900 });
    await page.goto('/visual-chapter');
    await expect(page.getByTestId('article-neighbors')).toHaveCount(0);
    await expect(page.getByTestId('book-navigation')).toBeVisible();
    await page.goto('/visual-note-discussion');
    await expect(page.locator('#reply-list .gravatar img').first()).toHaveCSS('background-color', /^(?!rgba\(0, 0, 0, 0\))/);
  } else {
    // Section fronts open like the nameplate: centred, with the description as a deck.
    for (const route of ['/posts/', '/tags/', '/search/?w=reading']) {
      await page.goto(route);
      const header = (await page.locator('.page-header').boundingBox())!;
      const title = page.locator('.page-header .page-title');
      await expect(title).toHaveCSS('text-align', 'center');
      const box = (await title.boundingBox())!;
      expect(Math.abs((box.x + box.width / 2) - (header.x + header.width / 2)), `${route} title is centred`).toBeLessThanOrEqual(1);
    }
    // Search is in reach from every page: the bar links to it, except where a field is already on the page.
    await page.goto('/');
    await expect(page.getByTestId('site-search-nav')).toHaveCount(0);
    await page.goto('/posts/');
    await page.getByTestId('site-search-nav').click();
    await expect(page).toHaveURL(/\/search\/$/);
    await expect(page.getByTestId('site-search-nav')).toHaveCount(0);
    await expect(page.getByTestId('site-search-input')).toBeFocused();
    // Nothing was searched for, so nothing is reported as not found.
    await expect(page.locator('#main-content')).not.toContainText(/No results|没有找到|未找到/i);
    // The colour scheme switch names the state it shows.
    await page.goto('/posts/');
    const toggle = page.getByTestId('site-theme-toggle');
    const before = await toggle.getAttribute('aria-label');
    expect(before).toMatch(/: \S/);
    await toggle.click();
    await expect(toggle).not.toHaveAttribute('aria-label', before!);
    await expect(toggle).toHaveAttribute('title', (await toggle.getAttribute('aria-label'))!);
    await page.evaluate(() => localStorage.removeItem('solitudes_theme'));
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/posts/');
    await page.locator('#folio-menu-toggle').click();
    await expect(page.getByTestId('site-search-nav-mobile')).toBeVisible();
    await expect(page.getByTestId('site-theme-toggle-mobile').locator('.theme-state')).toHaveText(/\S/);
  }
});

test('a piece says how long it is and who wrote it, in the face of its theme', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  await page.goto('/visual-long-article');
  await page.evaluate(async () => { await document.fonts.ready; });
  // How much there is to read, counted on the server from the public text.
  const reading = page.getByTestId('article-reading-time');
  await expect(reading).toBeVisible();
  const figures = (await reading.innerText()).match(/\d+/g)!.map(Number);
  expect(figures).toHaveLength(2);
  expect(figures[0], 'minutes').toBeGreaterThanOrEqual(1);
  expect(figures[1], 'words').toBeGreaterThan(200);
  expect(figures[0], 'a few hundred words are a few minutes').toBeLessThanOrEqual(Math.ceil(figures[1]! / 200));
  // Who wrote it, where the piece ends: a face, a name, a line about them when they wrote one.
  const card = page.getByTestId('article-author-card');
  await card.scrollIntoViewIfNeeded();
  await expect(card).toBeVisible();
  await expect(card.locator('a')).toHaveAttribute('href', '/users/' + process.env.E2E_ADMIN_ID);
  await expect(card.locator('img')).toHaveJSProperty('complete', true);
  const body = (await page.locator('[data-reading-content]').boundingBox())!;
  const cardBox = (await card.boundingBox())!;
  expect(cardBox.y, 'the note follows the text').toBeGreaterThanOrEqual(body.y + body.height - 1);
  expect(Math.abs(cardBox.x - body.x), 'and keeps its column').toBeLessThan(1);
  // Each theme has a face of its own.
  const prose = page.locator('[data-reading-content] > p').first();
  const family = await prose.evaluate(node => getComputedStyle(node).fontFamily);
  if (siteTheme === 'cactus') {
    expect(family).toMatch(/^"?-apple-system/);
    expect(family).toContain('PingFang SC');
    const fonts = await page.evaluate(() => performance.getEntriesByType('resource').map(entry => entry.name)
      .filter(name => name.includes('/static/site/cactus/fonts/')));
    expect(fonts).toEqual([]);
    const title = page.locator('article header .posttitle');
    await expect(title).toHaveCSS('font-family', family);
    await expect(title).toHaveCSS('font-weight', '700');
    await expect(title).toHaveCSS('font-size', '32px');
    await expect(title).toHaveCSS('color', await page.locator('.discussion-heading h2').evaluate(node => getComputedStyle(node).color));
    // The contents mark where you are.
    await page.locator('[data-reading-content] h2').first().scrollIntoViewIfNeeded();
    await expect(page.locator('#header-post #toc a[aria-current="location"]')).toHaveCount(1);
  } else if (siteTheme === 'indie') {
    expect(family).toMatch(/^"?Newsreader/);
    expect(await page.evaluate(() => document.fonts.check('16px Newsreader')), 'Newsreader is served by the theme').toBe(true);
    const requests = await page.evaluate(() => performance.getEntriesByType('resource').map(entry => entry.name).filter(name => /\.woff2/.test(name)));
    expect(requests.some(name => name.includes('/static/site/indie/fonts/newsreader-latin.woff2')), 'the font comes from the theme, not a font host').toBe(true);
    // Titles and labels share the one serif of the prose.
    expect(await page.getByTestId('article-meta').evaluate(node => getComputedStyle(node).fontFamily)).toBe(family);
    const ink = await page.locator('[data-testid="site-article"] h1').first().evaluate(node => getComputedStyle(node).color.match(/[\d.]+/g)!.slice(0, 3).map(Number));
    expect(Math.max(...ink) - Math.min(...ink), 'the title of a piece is neutral ink').toBeLessThan(40);
  } else {
    expect(family, 'prose is set in the reading serif').toMatch(/^"?Source Serif 4/);
    expect(parseFloat(await prose.evaluate(node => getComputedStyle(node).fontSize))).toBeGreaterThanOrEqual(18);
    expect(await page.locator('.article-meta').evaluate(node => getComputedStyle(node).fontFamily), 'labels stay in the sans').not.toMatch(/Source Serif/);
  }
});

test('the front page presents the newest piece in the theme layout', async ({ page }) => {
  await page.setViewportSize({ width: 1366, height: 900 });
  await page.goto('/');
  await page.evaluate(async () => { await document.fonts.ready; });
  if (siteTheme === 'cactus') {
    // The front page opens with the owner's own introduction and nothing above
    // it. The site description is a line for search engines and browser tabs:
    // printed as a headline over the introduction it read as a stray slogan.
    await expect(page.locator('.home-intro-lead')).toHaveCount(0);
    const description = await page.locator('meta[name="description"]').getAttribute('content');
    expect(description).toMatch(/\S/);
    await expect(page.locator('#main-content')).not.toContainText(description!);
    const intro = page.getByTestId('home-top-content');
    await expect(intro).toBeVisible();
    expect(await intro.evaluate(node => getComputedStyle(node).color), 'the introduction is set in the text ink, not dimmed').toBe(await page.evaluate(() => getComputedStyle(document.body).color));
    const rows = page.locator('.home-articles-section .post-list .post-item');
    await expect(rows).toHaveCount(6);
    const links = rows.getByTestId('article-list-link');
    const hrefs = await links.evaluateAll(nodes => nodes.map(node => node.getAttribute('href')));
    expect(new Set(hrefs).size).toBe(6);
    const dates = await rows.locator('time').allTextContents();
    expect(dates).toHaveLength(6);
    expect(dates).toEqual([...dates].sort().reverse());
    await expect(page.locator('.home-articles-section :is(img, article)')).toHaveCount(0);
    const firstDate = (await rows.first().locator('time').boundingBox())!;
    const firstTitle = (await rows.first().locator('.post-title-row').boundingBox())!;
    for (const row of await rows.all()) {
      expect((await row.locator('time').boundingBox())!.x).toBeCloseTo(firstDate.x, 0);
      expect((await row.locator('.post-title-row').boundingBox())!.x).toBeCloseTo(firstTitle.x, 0);
    }
  } else if (siteTheme === 'indie') {
    // A multi-author site: Indie ships no introduction of its own (it read as
    // one author speaking for everyone), so the stream starts the page.
    const description = await page.locator('meta[name="description"]').getAttribute('content');
    await expect(page.locator('#main-content')).not.toContainText(description!);
    await expect(page.getByTestId('home-top-content')).toHaveCount(0);
    const entries = page.locator('.home-articles-section .stream-entry');
    expect(await entries.count()).toBeGreaterThan(1);
    await expect(entries.first().locator('.entry-summary')).toHaveText(/\S{3,}/);
    const heading = (await page.locator('#recent-articles-title').boundingBox())!;
    const header = (await page.locator('body > header, .site-header').first().boundingBox())!;
    expect(heading.y - (header.y + header.height), 'no gap is left for a missing introduction').toBeLessThan(80);
    // Every entry credits its author first in the line of facts, beside the
    // date: a credit on a line of its own made each entry a line longer.
    const credits = await entries.evaluateAll(items => items.filter(item => !item.querySelector('[data-testid="note-entry"]')).map(item => {
      const meta = item.querySelector('.entry-meta');
      const author = meta?.firstElementChild;
      const link = author?.querySelector('[data-testid="article-author-link"]');
      const date = meta?.querySelector('time');
      const middle = (node: Element | null | undefined) => { const box = node?.getBoundingClientRect(); return box ? box.top + box.height / 2 : NaN; };
      return { first: author?.className ?? '', href: link?.getAttribute('href') ?? '', avatar: !!author?.querySelector('img.entry-author-avatar'),
        sameLine: Math.abs(middle(link) - middle(date)) < 6 };
    }));
    expect(credits.length).toBeGreaterThan(0);
    for (const credit of credits) {
      expect(credit.first).toBe('entry-author');
      expect(credit.href).toMatch(/^\/(users\/|@)/);
      expect(credit.avatar).toBe(true);
      expect(credit.sameLine, 'the author shares the line with the date').toBe(true);
    }
    // A picture frame exists only around a picture.
    const frames = await entries.evaluateAll(items => items.map(item => item.querySelector('.entry-cover img')?.getAttribute('src') ?? null));
    expect(frames.filter(source => source === ''), 'no empty frames').toEqual([]);
  } else {
    // A lead with a picture runs beside four further stories, without one beside two.
    const recommendations = await page.getByTestId('folio-recommendation').count();
    expect(recommendations).toBe(await page.getByTestId('folio-lead-cover').count() ? 4 : 2);
    await expect(page.locator('.hero-meta .reading-time')).toHaveText(/\d+ min read/);
    // The standfirst is a few lines whatever the script: counted in characters,
    // a Chinese excerpt ran to twelve lines on a phone. A wide screen has room for six.
    await expect(page.locator('.hero-excerpt')).toHaveCSS('-webkit-line-clamp', '6');
    await page.setViewportSize({ width: 390, height: 844 });
    await expect(page.locator('.hero-excerpt')).toHaveCSS('-webkit-line-clamp', '4');
    await page.setViewportSize({ width: 1366, height: 900 });
    // Figures stand at full height beside Chinese: the display face's old-style
    // figures set "10k" and "1年" like stray lower-case letters in a headline.
    for (const selector of ['.hero-title', '.article-card-title', '.journal-masthead h1', '.journal-section-heading h2', '.journal-story-grid .article-list-item']) {
      expect(await page.locator(selector).first().evaluate(node => getComputedStyle(node).fontFeatureSettings), selector).toContain('lnum');
    }
    // What an owner puts inside a footer link (an icon, a counter with its own
    // border) keeps its own lettering: a subscriber badge inherited the link's
    // spaced capitals, outgrew its border and spread over the icon beside it.
    const footerLink = page.locator('.folio-footer-right a').first();
    await expect(footerLink).toHaveCSS('text-transform', 'uppercase');
    const badge = await footerLink.evaluate(link => {
      const counter = document.createElement('span');
      counter.textContent = '27 readers';
      link.append(counter);
      const style = getComputedStyle(counter);
      const lettering = { spacing: style.letterSpacing, transform: style.textTransform };
      counter.remove();
      return lettering;
    });
    expect(badge).toEqual({ spacing: 'normal', transform: 'none' });
  }
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(1366);
});

test('the Cactus footer keeps its parts apart on every screen', async ({ page }) => {
  test.skip(siteTheme !== 'cactus', 'The Folio colophon is a different footer.');
  for (const width of [1366, 768, 390]) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/tags/');
    await page.evaluate(async () => { await document.fonts.ready; });
    const box = async (selector: string) => (await page.locator(selector).first().boundingBox())!;
    const [footer, copyright, menu, toggle] = [await box('#footer'), await box('#footer .footer-left'), await box('#footer .footer-right'), await box('[data-testid="site-theme-toggle"]')];
    const links = await page.locator('#footer .footer-right li:not(.footer-theme)').evaluateAll(items => items.map(item => { const rect = item.getBoundingClientRect(); return { top: rect.top, bottom: rect.bottom, right: rect.right }; }));
    // The colour scheme switch is the tallest thing in the footer. Without room
    // of its own it sat flush against the menu above it, the copyright line
    // and the bottom edge of the page.
    expect(footer.y + footer.height - (toggle.y + toggle.height), `room under the switch at ${width}px`).toBeGreaterThanOrEqual(16);
    expect(toggle.y - footer.y, `room above the switch at ${width}px`).toBeGreaterThanOrEqual(12);
    const sameRow = links.filter(link => link.bottom > toggle.y && link.top < toggle.y + toggle.height);
    for (const link of sameRow) expect(toggle.x - link.right, `the switch stands clear of the menu beside it at ${width}px`).toBeGreaterThanOrEqual(12);
    for (const link of links.filter(link => !sameRow.includes(link))) expect(toggle.y - link.bottom, `the switch stands clear of the menu above it at ${width}px`).toBeGreaterThanOrEqual(8);
    if (menu.y >= copyright.y + copyright.height - 1) {
      // Stacked: the copyright line and the menu are separate rows.
      expect(menu.y - (copyright.y + copyright.height), `copyright and menu are apart at ${width}px`).toBeGreaterThanOrEqual(10);
    } else {
      // Side by side: both sit on the footer's centre line.
      expect(Math.abs((copyright.y + copyright.height / 2) - (menu.y + menu.height / 2)), `copyright and menu share a centre line at ${width}px`).toBeLessThanOrEqual(2);
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
});

test('a pictured piece keeps its image in the article and follows the theme layout on the front page', async ({ page }) => {
  test.skip(!adminEmail || !adminPassword, 'Requires isolated admin fixture.');
  await signIn(page);
  const origin = new URL(page.url()).origin;
  const stamp = Date.now();
  // Two pictured pieces: the newer becomes the lead, the older the first story below it.
  for (const [slug, title] of [[`pictured-older-${stamp}`, 'A pictured story'], [`pictured-newer-${stamp}`, 'A second pictured story']] as const) {
    const response = await page.request.post('/account/publish', { maxRedirects: 0, headers: { Origin: origin },
      form: { title, slug, content: `The opening line of ${title}.\n\n![A desk](/logo.png)\n\nMore of the story follows here.`, object_type: 'Article', template: '1', visibility: 'public' } });
    expect(response.status(), slug).toBeLessThan(400);
  }
  await page.context().clearCookies();
  await page.setViewportSize({ width: 1366, height: 900 });
  await page.goto('/');
  await page.evaluate(async () => { await document.fonts.ready; });
  const loaded = (image: Locator) => expect.poll(() => image.evaluate((node: HTMLImageElement) => node.naturalWidth)).toBeGreaterThan(0);
  if (siteTheme === 'cactus') {
    for (const width of [1366, 390]) {
      await page.setViewportSize({ width, height: 844 });
      await page.goto('/');
      const entries = page.locator('.home-articles-section .post-list').getByTestId('article-list-link');
      await expect(entries.first()).toHaveAttribute('href', '/pictured-newer-' + stamp);
      await expect(entries.nth(1)).toHaveAttribute('href', '/pictured-older-' + stamp);
      await expect(page.locator('.home-articles-section img')).toHaveCount(0);
      await entries.first().click();
      const image = page.locator('[data-reading-content] img[alt="A desk"]');
      await expect(image).toBeVisible();
      await loaded(image);
    }
  } else if (siteTheme === 'indie') {
    // Each pictured entry shows its first picture under its opening lines, cropped to one shape.
    for (const slug of [`pictured-newer-${stamp}`, `pictured-older-${stamp}`]) {
      const entry = page.locator('.home-articles-section .stream-entry').filter({ has: page.locator(`a[data-testid="article-list-link"][href="/${slug}"]`) });
      const cover = entry.getByTestId('entry-cover');
      await expect(cover).toHaveAttribute('src', '/logo.png');
      await cover.scrollIntoViewIfNeeded();
      await loaded(cover);
      const [coverBox, summaryBox] = [(await cover.boundingBox())!, (await entry.locator('.entry-summary').boundingBox())!];
      expect(coverBox.y, 'the picture follows the opening lines').toBeGreaterThanOrEqual(summaryBox.y + summaryBox.height - 1);
      expect(coverBox.width / coverBox.height).toBeCloseTo(16 / 9, 1);
    }
    const frames = await page.locator('.home-articles-section .stream-entry').evaluateAll(items => items.map(item => item.querySelector('.entry-cover img')?.getAttribute('src') ?? null));
    expect(frames.filter(source => source === null).length, 'entries without a picture get no frame').toBeGreaterThan(0);
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/');
  } else {
    const cover = page.getByTestId('folio-lead-cover');
    await expect(cover).toHaveAttribute('src', '/logo.png');
    await loaded(cover);
    await expect(page.getByTestId('folio-story').first()).toHaveAttribute('data-story-slug', `pictured-newer-${stamp}`);
    // The lead stands taller with its picture, so the column beside it carries four stories.
    await expect(page.getByTestId('folio-recommendation')).toHaveCount(4);
    // The first story below carries a thumbnail beside its text, and stories without a picture get no frame.
    const pictured = page.locator('.journal-story-grid .article-list-item').filter({ has: page.locator(`a[href="/pictured-older-${stamp}"]`) });
    const thumb = pictured.locator('.article-card-thumb img');
    await thumb.scrollIntoViewIfNeeded();
    await loaded(thumb);
    const [thumbBox, titleBox] = [(await thumb.boundingBox())!, (await pictured.getByTestId('article-list-link').boundingBox())!];
    expect(thumbBox.x, 'the picture sits beside the text, not over it').toBeGreaterThanOrEqual(titleBox.x + titleBox.width - 1);
    const frames = await page.locator('.journal-story-grid .article-list-item').evaluateAll(items => items.map(item => item.querySelector('.article-card-thumb img')?.getAttribute('src') ?? null));
    expect(frames.filter(source => source === ''), 'no empty frames').toEqual([]);
    expect(frames.filter(source => source === null).length, 'stories without a picture get no frame').toBeGreaterThan(0);
    // Thumbnails are the article's own full-size image. The archive lists twenty
    // pieces a page, so it stays text: twenty large images for twenty small frames.
    await page.goto('/posts/');
    await expect(page.locator(`a[href="/pictured-older-${stamp}"]`).first()).toBeVisible();
    await expect(page.locator('.article-card-thumb')).toHaveCount(0);
    // On a phone the thumbnail leaves the title most of the line.
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/');
    await thumb.scrollIntoViewIfNeeded();
    const [thumbPhone, itemPhone] = [(await thumb.boundingBox())!, (await pictured.boundingBox())!];
    expect(thumbPhone.width, 'a small square on a phone').toBeLessThanOrEqual(76);
    expect(thumbPhone.width / itemPhone.width).toBeLessThan(0.25);
  }
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
});

test('Folio sets a piece in two scripts as one line and keeps its furniture out of the way', async ({ page }) => {
  test.skip(siteTheme !== 'folio');
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await page.setViewportSize({ width: 1366, height: 900 });
  await page.goto('/visual-chapter-two');
  await page.evaluate(async () => { await document.fonts.ready; });
  const style = (target: Locator) => target.first().evaluate(node => {
    const computed = getComputedStyle(node);
    return { family: computed.fontFamily, weight: Number(computed.fontWeight), tracking: parseFloat(computed.letterSpacing) || 0, slant: computed.fontStyle };
  });
  // Headlines are in the text serif: its semibold has the colour of a bold Song
  // face, where the display face left a Latin word a size lighter than the
  // Chinese beside it. The nameplate keeps the display face. Both fall to the
  // system's Song faces for Chinese.
  const title = await style(page.locator('.article-title'));
  expect(title.family).toMatch(/^"?Source Serif 4"?,.*Songti SC/);
  expect(title.weight).toBe(700);
  expect(title.tracking, 'a headline is not tracked in').toBeGreaterThanOrEqual(0);
  expect((await style(page.locator('.folio-logo'))).family).toMatch(/^"?Cormorant Garamond"?,.*Songti SC/);
  const neighbour = page.locator('.sibling-title');
  expect((await style(neighbour)).family, 'the neighbours are set as titles').toMatch(/^"?Source Serif 4/);

  // A piece as a Chinese-language blog writes it: a one-line opening, then a heading.
  const content = page.locator('[data-reading-content]');
  await content.evaluate(node => {
    node.innerHTML = '<p>最近进行了大量 Solana 开发。</p>'
      + '<h2 id="tips">小提示 Tips<a class="vditor-anchor" href="#tips" aria-label="小提示 Tips"><svg viewBox="0 0 16 16" width="16" height="16"><path d="M4 9h1v1H4z"/></svg></a></h2>'
      + '<h3>CPI 调用</h3><p>在进行 CPI 调用时可能会遇到 account infos 超出数量限制的问题。</p>'
      + '<blockquote><p>「实践是检验真理的唯一标准」，写给 10 年后的自己：keep shipping。</p></blockquote>';
  });
  for (const level of ['h2', 'h3']) {
    const heading = await style(content.locator(level));
    expect(heading.family, level).toMatch(/^"?Source Serif 4/);
    expect(heading.weight, `${level} stands heavier than the paragraph under it`).toBeGreaterThanOrEqual(600);
    expect(heading.tracking, level).toBeGreaterThanOrEqual(0);
  }
  // The opening paragraph holds its own drop cap: after a one-line opening the
  // floated capital used to hang into the heading below.
  const opening = content.locator('p').first();
  const capital = await opening.evaluate(node => ({ float: getComputedStyle(node, '::first-letter').cssFloat, size: parseFloat(getComputedStyle(node, '::first-letter').fontSize) }));
  expect(capital.float).toBe('left');
  const [openingBox, headingBox] = [(await opening.boundingBox())!, (await content.locator('h2').boundingBox())!];
  expect(openingBox.height, 'the paragraph is as tall as its capital').toBeGreaterThanOrEqual(capital.size * 0.8);
  expect(headingBox.y, 'the heading starts below the capital').toBeGreaterThanOrEqual(openingBox.y + openingBox.height - 1);
  // The mark that links to a heading waits for the pointer.
  const anchor = content.locator('.vditor-anchor');
  await page.mouse.move(5, 5);
  await expect(anchor).toHaveCSS('opacity', '0');
  await content.locator('h2').hover();
  await expect(anchor).toHaveCSS('opacity', '1');
  // A quotation stands upright: in italic only its Latin words and figures leaned.
  expect((await style(content.locator('blockquote'))).slant).toBe('normal');
  // A note is a few lines, set without the capital.
  await page.getByTestId('site-article').evaluate(node => node.classList.add('folio-note'));
  expect(await opening.evaluate(node => getComputedStyle(node, '::first-letter').cssFloat)).toBe('none');

  // The same heading introduces the editor and the thread, even when empty.
  await page.goto('/visual-note-discussion');
  const comments = page.locator('.discussion-heading h2');
  const compose = page.getByTestId('comment-form');
  await expect(page.locator('.comments-section h2, .comment-form h3')).toHaveCount(1);
  expect((await style(comments)).weight).toBeGreaterThanOrEqual(600);
  const editor = (await compose.boundingBox())!;
  expect(editor.y).toBeGreaterThan((await comments.boundingBox())!.y);
  expect(editor.y + editor.height).toBeLessThanOrEqual((await page.getByTestId('comment-entry').first().boundingBox())!.y + 1);
  await page.locator('#comment-list').evaluate(section => section.replaceChildren());
  await expect(comments).toBeVisible();
  await expect(compose).toBeVisible();

  // The archive is a ruled index: rows are parted by a rule and room, not 8px of nothing.
  await page.goto('/posts/');
  const rows = page.locator('.posts-listing .year-group').first().locator('.article-list-item');
  expect(await rows.count()).toBeGreaterThan(2);
  await expect(rows.nth(0)).toHaveCSS('border-top-width', '0px');
  await expect(rows.nth(2)).toHaveCSS('border-top-width', '1px');
  expect(await rows.nth(2).evaluate(node => parseFloat(getComputedStyle(node).paddingTop))).toBeGreaterThanOrEqual(14);
  expect((await style(page.locator('.page-title'))).weight, 'a page title is bold on every page').toBe(700);
  await page.goto('/readers/');
  expect((await style(page.locator('.reader-circle-intro h1'))).weight).toBe(700);
  // The site header already ends in a rule. A second rule opening the page right
  // under it reads as a stray bar; inner pages close their title block instead.
  await expect(page.locator('.reader-circle-intro')).toHaveCSS('border-top-width', '0px');
  for (const route of ['/login', '/register']) {
    await page.goto(route);
    await expect(page.locator('.auth-card'), route).toHaveCSS('border-top-width', '0px');
  }

  // Tags are an index: several short columns, each count beside its name.
  for (const [width, columns] of [[1366, 4], [820, 3], [390, 2]] as const) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/tags/');
    const entries = page.getByTestId('tag-entry');
    const places = await entries.evaluateAll(nodes => nodes.map(node => {
      const range = document.createRange();
      range.selectNodeContents(node.firstChild!);
      return { x: Math.round(node.getBoundingClientRect().x), height: node.getBoundingClientRect().height,
        gap: node.querySelector('sup')!.getBoundingClientRect().x - range.getBoundingClientRect().right };
    }));
    expect(new Set(places.map(place => place.x)).size, `${width}px`).toBe(Math.min(columns, places.length));
    for (const place of places) {
      expect(place.gap, 'the count stands beside the name').toBeLessThan(24);
      expect(place.height).toBeGreaterThanOrEqual(44);
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
});

test('a note published without a title formats only an automatically generated timestamp', async ({ page }) => {
  test.skip(!adminEmail || !adminPassword, 'Requires isolated admin fixture.');
  await signIn(page);
  const origin = new URL(page.url()).origin;
  // Quick publishing leaves both fields blank. A numeric slug supplied
  // by the author is a literal fallback title even when it looks like a date.
  for (const slug of ['', '20000229123456']) {
    const response = await page.request.post('/account/publish', { maxRedirects: 0, headers: { Origin: origin },
      form: { title: '', slug, content: 'A short thought, set down between two tasks.', template: '1', visibility: 'public', object_type:'Note' } });
    expect(response.status()).toBe(200);
    const { ID, Slug, Title } = await response.json();
    expect(ID).toBeTruthy();
    try {
      expect(Slug).toMatch(/^\d{14}$/);
      expect(Title).toBe(Slug);
      await page.goto('/' + Slug);
      await expect(page.getByTestId('article-edit-link')).toHaveAttribute('href', '/account/publish?id=' + ID);
      const heading = page.locator('#main-content h1').first();
      await expect(heading).toBeVisible();
      if (slug) {
        expect(Slug).toBe(slug);
        await expect(heading).toHaveText(slug);
      } else {
        await expect(heading).not.toContainText(Slug);
        await expect(heading).toContainText(Slug.slice(0, 4));
        await expect(heading).toContainText(Slug.slice(8, 10) + ':' + Slug.slice(10, 12));
        expect(await page.title()).not.toContain(Slug);
      }
      const displayed = (await heading.innerText()).trim();
      if (siteTheme === 'folio') {
        // Folio sets a note without the drop cap of a full piece.
        await expect(page.getByTestId('site-article')).toHaveClass(/folio-note/);
        expect(await page.locator('[data-reading-content] > p').first().evaluate(node => getComputedStyle(node, '::first-letter').cssFloat)).toBe('none');
      }
      await page.goto('/readers/');
      const announced = page.locator('[data-testid="reader-circle-activity-link"][href="/' + Slug + '"]');
      await expect(announced).toHaveText(displayed);
    } finally {
      expect((await page.request.delete('/admin/articles?id=' + ID, { headers: { Origin: origin } })).status()).toBe(200);
    }
  }
});

const followerEmail = process.env.E2E_FOLLOWER_EMAIL;
const followingPostID = '00000000-0000-4000-9000-00000000e2e1';
const followingReplyID = '00000000-0000-4000-a000-00000000e2e1';

async function expectReplyHighlight(entry: Locator) {
  await expect(entry).toHaveCount(1);
  const highlighted = await entry.evaluate(el => {
    const style = getComputedStyle(el);
    return {
      target: el.matches(':target'),
      background: style.backgroundColor,
      inset: Math.min(parseFloat(style.paddingLeft), parseFloat(style.paddingRight)),
    };
  });
  expect(highlighted.target).toBe(true);
  expect(highlighted.background).not.toBe('rgba(0, 0, 0, 0)');
  expect(highlighted.inset).toBeGreaterThanOrEqual(10);
}

test('wide images in a reply preview fit without the external stylesheet', async ({ page }) => {
  await signIn(page, followerEmail!, readerPassword!);
  await page.route('**/tailwindcss/**', route => route.abort());
  await page.route('**/r/img?*', route => route.fulfill(panorama));
  await page.goto('/following/posts/' + followingPostID, { waitUntil: 'domcontentloaded' });
  await page.getByTestId('following-reply-content').fill('![Panorama](https://social.example/panorama.jpg)\n\n```\n' + 'x'.repeat(500) + '\n```');
  await page.getByTestId('comment-preview-toggle').click();
  await expectLocalScroll(page.getByTestId('comment-preview').locator('pre'));
  await expectPanoramaToFit(page, page.getByTestId('comment-preview'));
});

// Following other sites: the reading page, the list of follows, a post with
// its reply form and the public reply page, as a member who joined the
// fediverse. Fixture: router/browser_e2e_test.go resetFollowingFixture.
test('members follow other sites, reply, like and boost from the reading page', async ({ page }) => {
  test.skip(!followerEmail || !readerPassword, 'Requires the isolated following fixture.');
  await signIn(page, followerEmail!, readerPassword!);
  await page.setViewportSize({ width: 1366, height: 900 });
  await page.goto('/account', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('timeline-preview').locator('a[href="/following"]').click();
  await expect(page).toHaveURL(/\/following$/);
  await expect(page.locator('#admin-navigation a[href="/following"]')).toHaveAttribute('aria-current', 'page');
  const posts = page.getByTestId('remote-post');
  // Lin's followers-only post is among them (see the next test).
  await expect(posts).toHaveCount(4);
  // Newest arrival first: the boost, then Lin's post, then the feed entry (an excerpt).
  await expect(posts.first().getByTestId('remote-post-boost')).toContainText('Lin Remote');
  // Quoting has a separate disclosure on this same post.
  const warning = posts.first().locator('details.remote-post-warning');
  await expect(warning).toHaveJSProperty('open', false);
  await expect(warning.locator(':scope > summary')).toHaveText('Film spoilers');
  await expect(posts.nth(3).locator('.remote-post-excerpt')).toContainText('Three years ago');
  await expect(posts.nth(3).getByTestId('remote-post-like')).toHaveCount(0);

  // Quoting a public post must leave its content warning closed. The
  // submit action needs its own hit area even inside the compact action row.
  const actions = posts.first().locator('.remote-post-actions');
  const more = actions.locator('.post-more');
  await expect(actions.getByTestId('remote-post-message')).toBeHidden();
  await more.locator('summary').press('Enter');
  await expect(more.getByTestId('remote-post-message')).toBeVisible();
  await expect(more.locator('button[value=mute]')).toBeVisible();
  await expect(more.locator('button[value=block]')).toBeVisible();
  await more.locator('summary').press('Enter');
  await expect(actions.getByTestId('remote-post-message')).toBeHidden();
  await expect(actions.getByTestId('remote-post-like')).toBeVisible();
  await expect(actions.locator('button[value=save]')).toBeVisible();
  const quote = actions.locator('.post-quote');
  const offset = () => quote.locator('summary').evaluate(el => {
    const row = el.closest('.remote-post-actions')!;
    return el.getBoundingClientRect().x - row.getBoundingClientRect().x;
  });
  const initialX = await offset();
  await quote.locator('summary').press('Enter');
  expect(Math.abs(await offset() - initialX)).toBeLessThan(1);
  const request = quote.locator('button[value=publish_status]');
  await expect(request).toBeVisible();
  const shape = await request.evaluate(el => {
    const css = getComputedStyle(el);
    return [parseFloat(css.paddingInlineStart), parseFloat(css.paddingInlineEnd), el.getBoundingClientRect().height];
  });
  expect(Math.min(shape[0]!, shape[1]!)).toBeGreaterThanOrEqual(12);
  expect(shape[2]).toBeGreaterThanOrEqual(40);
  const audience = quote.locator('select[name=audience]');
  await expect(audience).toHaveValue('public');
  expect(await audience.locator('option').evaluateAll(nodes => nodes.map(n => (n as HTMLOptionElement).value))).toEqual(['public', 'unlisted', 'followers']);
  await audience.selectOption('followers');
  await expect(audience).toHaveValue('followers');
  await expect(audience.locator('option:checked')).toHaveText(/original author|原作者/i);
  await expect(quote.locator('textarea')).toHaveAttribute('required', '');
  await expect(request).toHaveAccessibleName(/publish|发布/i);
  await expect(request).toHaveAccessibleDescription(/immediately.*approv|立即发布.*同意/i);
  await expect(warning).toHaveJSProperty('open', false);
  await expect(page.locator('#post-' + followingPrivateID + ' input[name=quote]')).toHaveCount(0);
  await quote.locator('summary').press('Enter');
  await expect(request).toBeHidden();

  // Like Lin's post; the page comes back to it with the like shown.
  const lins = page.locator('#post-' + followingPostID);
  await expect(lins.getByTestId('remote-post-like')).toHaveAttribute('aria-pressed', 'false');
  await lins.getByTestId('remote-post-like').click();
  await expect(page).toHaveURL(new RegExp('/following#post-' + followingPostID + '$'));
  await expect(page.locator('#post-' + followingPostID).getByTestId('remote-post-like')).toHaveAttribute('aria-pressed', 'true');
  await page.locator('#post-' + followingPostID).getByTestId('remote-post-boost-button').click();
  await expect(page.locator('#post-' + followingPostID).getByTestId('remote-post-boost-button')).toHaveAttribute('aria-pressed', 'true');

  // Independent branches interleave by time. Each answer links to its own parent.
  await page.locator('#post-' + followingPostID).getByTestId('remote-post-reply').click();
  await expect(page).toHaveURL(new RegExp('/following/posts/' + followingPostID));
  const entries = page.getByTestId('discussion-entry');
  await expect(entries).toHaveCount(4);
  for (const [index, text] of ['river walk', 'spring', 'Going there tomorrow', 'Thank you!'].entries()) {
    await expect(entries.nth(index)).toContainText(text);
  }
  for (const index of [2, 3]) {
    const parent = await entries.nth(index - 2).getAttribute('id');
    await expect(entries.nth(index).locator('.discussion-parent')).toHaveAttribute('href', '#' + parent);
  }
  for (const action of ['discussion-like', 'discussion-boost']) {
    await expect(entries.nth(1).getByTestId(action)).toHaveCount(0);
    await expect(entries.nth(3).getByTestId(action)).toBeVisible();
  }
  const offsets = await entries.evaluateAll(items => items.map(item => item.getBoundingClientRect().left));
  expect(new Set(offsets).size, 'no indentation at any reply depth').toBe(1);
  // Cached replies stay visible while the public thread awaits a fetch worker.
  const pending = page.getByTestId('following-discussion-pending');
  await expect(pending).toBeVisible();
  await expect(pending).toHaveAttribute('role', 'status');
  await expect(pending).toContainText('Fetching the discussion from the original site');

  // Answering Kai: the form names Kai, and the answer joins the thread under
  // Kai's reply. A short window lets the jump to the form scroll it to the top.
  await page.setViewportSize({ width: 1366, height: 560 });
  await entries.nth(0).getByTestId('discussion-reply').click();
  await expect(page.locator('#following-reply-title')).toContainText('Kai Remote');
  await expect(page.getByTestId('following-reply-cancel')).toBeVisible();
  // The jump to the form leaves its heading in view: Folio's sticky header
  // covered it.
  let lastScroll = -1;
  await expect.poll(async () => {
    const scroll = await page.evaluate(() => window.scrollY);
    const settled = scroll > 0 && scroll === lastScroll;
    lastScroll = scroll;
    return settled;
  }, { intervals: [150] }).toBe(true);
  const hidden = await page.locator('#following-reply-title').evaluate(node => {
    const box = node.getBoundingClientRect();
    return !node.contains(document.elementFromPoint(box.left + 4, box.top + box.height / 2));
  });
  expect(hidden, 'the header covers the heading of the reply form').toBe(false);
  await page.setViewportSize({ width: 1366, height: 900 });
  await page.getByTestId('following-reply-content').fill('Which bridge?');
  await page.getByTestId('following-reply-submit').click();
  await expect(page).toHaveURL(new RegExp('/following/posts/' + followingPostID + '\\?focus_post=[0-9a-f-]{36}&focus=([0-9a-f-]{36})#d-\\1$'));
  await expect(entries).toHaveCount(5);
  await expect(entries.last()).toContainText('Which bridge?');
  await expect(entries.last().locator('.discussion-parent')).toContainText('Kai Remote');
  await expectReplyHighlight(entries.last());
  await expect(page.locator('#following-reply-title')).toContainText('Lin Remote');

  // Reply to the post itself; the reply also has a public page of its own.
  await page.getByTestId('following-reply-content').fill('So **pretty**. Where is this park?');
  await page.getByTestId('following-reply-submit').click();
  const mine = entries.filter({ hasText: 'Where is this park?' });
  await expect(mine.locator('.discussion-parent')).toHaveCount(0);
  await expectReplyHighlight(mine);
  await mine.locator('.discussion-date').click();
  await expect(page).toHaveURL(/\/replies\/[0-9a-f-]{36}$/);
  await expect(page.getByTestId('reply-content').locator('strong')).toHaveText('pretty');
  await expect(page.getByTestId('reply-quote')).toContainText('First cherry blossoms');
  await expect(page.getByTestId('reply-original')).toHaveAttribute('href', 'https://social.example/@lin/1');

  // The list of follows; an address that leads nowhere says so.
  await page.goto('/following/sources', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('following-source')).toHaveCount(0);
  const ungrouped = page.locator('a[href="/following/sources?group=ungrouped"]');
  await expect(ungrouped).toContainText('2');
  await page.getByTestId('following-target').fill('nothing-here.invalid');
  await page.getByTestId('following-add-submit').click();
  await expect(page.getByTestId('following-notice')).toBeVisible();
  const name = 'Garden & tea + #1';
  await page.locator('.source-group input[name=name]').first().fill(name);
  await page.locator('[value=group_create]').click();
  const folder = page.locator('.source-folder').filter({hasText:name});
  await expect(folder).toHaveAttribute('data-count','0');
  await ungrouped.click();
  await expect(page.getByTestId('following-source')).toHaveCount(2);
  const garden = page.getByTestId('following-source').filter({ hasText: 'Garden Notes' });
  const move = page.locator('#move-sources button');
  await expect(move).toBeDisabled();
  await garden.getByRole('checkbox').check();
  await page.locator('#move-sources select').selectOption({label:name});
  await move.click();
  await expect(page.locator('.source-breadcrumb')).toContainText(name);
  await expect(page.getByTestId('following-source')).toHaveCount(1);
  await expect(garden).toBeVisible();
  await page.locator('.source-breadcrumb a[href*="group_id="]').click();
  await expect(posts).toHaveCount(1);
  await expect(posts.first()).toContainText('balcony gardening');
  await page.goto('/following/sources');
  await expect(folder).toHaveAttribute('data-count','1');
  await folder.locator('summary').click();
  page.once('dialog', dialog => dialog.accept());
  await folder.locator('button[value=group_delete]').click();
  await expect(folder).toHaveCount(0);
  await ungrouped.click();
  await expect(page.getByTestId('following-source')).toHaveCount(2);
  await expect(garden).toBeVisible();

  // Reading views share the workspace. A permalink to a reply uses the public theme.
  const widths: number[] = [];
  for (const path of ['/following', '/following/sources', '/following/posts/' + followingPostID, '/following/saved', '/following/library']) {
    await page.goto(path, { waitUntil: 'domcontentloaded' });
    await expect(page.getByTestId('personal-navigation')).toBeVisible();
    widths.push(await page.locator('#main-content').evaluate(main => Math.round(main.getBoundingClientRect().width)));
  }
  await page.goto('/replies/' + followingReplyID);
  await expect(page.getByTestId('reply-page')).toBeVisible();
  await expect(page.getByTestId('personal-navigation')).toHaveCount(0);
  await expect(page.locator('link[href*="/static/site/' + siteTheme + '/"]').first()).toHaveCount(1);
  expect(spread(widths), 'following pages differ in width: ' + widths.join(', ')).toBeLessThanOrEqual(1);
  await page.setViewportSize({ width: 390, height: 844 });
  for (const path of ['/following', '/following/sources', '/following/posts/' + followingPostID, '/replies/' + followingReplyID]) {
    await page.goto(path, { waitUntil: 'domcontentloaded' });
    expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth), path + ' scrolls sideways').toBeLessThanOrEqual(0);
  }

  // The reply is on the member's profile; a visitor sees the reply page and its conversation.
  await page.goto('/@follower_reader', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('public-profile-reply-link').first()).toHaveText('Lin Remote');
  await page.context().clearCookies();
  await page.goto('/replies/' + followingReplyID, { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('reply-entry')).toContainText('spring');
  const answer = page.getByTestId('reply-conversation-item');
  await expect(answer).toContainText('Thank you!');
  await page.goto('/replies/' + followingReplyID + '#' + await answer.getAttribute('id'));
  await expectReplyHighlight(answer);
  await expect(page.getByTestId('reply-form')).toHaveCount(0);
  // Replies go out from fediverse accounts, which only authors have.
  await expect(page.getByTestId('reply-authors-only')).toBeVisible();
  await page.goto('/following', { waitUntil: 'domcontentloaded' });
  await expect(page).toHaveURL(/\/login\?return_to=/);
});

const followingPrivateID = '00000000-0000-4000-9000-00000000e2e4';
const followingMessageID = '00000000-0000-4000-9000-00000000e2e5';

// Followers-only posts and private messages: marked as such, never boosted,
// counted until read, and answered privately. Fixture: resetFollowingFixture.
test('members read followers-only posts and answer private messages privately', async ({ page }) => {
  test.skip(!followerEmail || !readerPassword, 'Requires the isolated following fixture.');
  await signIn(page, followerEmail!, readerPassword!);
  await page.setViewportSize({ width: 1366, height: 900 });
  // The unread count is on the way to the reading page.
  await page.goto('/account', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('account-private-unread')).toHaveText('1');
  if (siteTheme !== 'indie') {
    await page.goto('/', { waitUntil: 'domcontentloaded' });
    await expect(page.getByTestId('site-private-unread')).toHaveText('1');
  }
  await page.goto('/following', { waitUntil: 'domcontentloaded' });
  const secret = page.locator('#post-' + followingPrivateID);
  await expect(secret.getByTestId('remote-post-audience')).toBeVisible();
  await expect(secret.getByTestId('remote-post-boost-button')).toHaveCount(0);
  await expect(secret.getByTestId('remote-post-like')).toHaveCount(1);
  await expect(page.getByTestId('remote-post')).toHaveCount(4);
  await expect(page.getByText('share the name of that park')).toHaveCount(0);
  await expect(page.getByTestId('following-private-unread')).toHaveText('1');

  await page.getByTestId('following-tab-private').click();
  await expect(page).toHaveURL(/\/following\/private$/);
  // The messages page lists conversations; listing them does not mark them
  // read, opening one does.
  const conversations = page.getByTestId('private-conversation');
  await expect(conversations).toHaveCount(1);
  await expect(conversations.first()).toContainText('Kai Remote');
  await expect(conversations.first()).toContainText('share the name of that park');
  await expect(conversations.first().getByTestId('private-new')).toBeVisible();
  await expect(page.getByTestId('following-private-unread')).toHaveText('1');
  await conversations.first().locator('a.private-conversation-link').click();
  const conversationPath = '/following/private/c/p-' + followingMessageID;
  await expect(page).toHaveURL(new RegExp(conversationPath + '$'));
  await expect(page.getByTestId('account-private-unread')).toHaveCount(0);
  await expect(page.getByTestId('following-private-unread')).toHaveCount(0);
  const messages = page.getByTestId('private-message');
  await expect(messages).toHaveCount(1);
  await expect(messages.first()).toContainText('share the name of that park');
  await expect(messages.first().getByTestId('private-new')).toBeVisible();
  // Everything here is private: no badge repeats it.
  await expect(messages.first().getByTestId('remote-post-audience')).toHaveCount(0);
  await expect(messages.first().getByTestId('private-remove')).toBeVisible();

  // The send form identifies the sole recipient by their full federated address.
  await expect(page.getByTestId('private-conversation-form')).toContainText('Sent to @kai@social.example only, never public.');
  await page.getByTestId('private-conversation-content').fill('It is the **Riverside** park.');
  await page.getByTestId('private-conversation-send').click();
  await expect(page).toHaveURL(new RegExp(conversationPath + '#m-[0-9a-f-]{36}$'));
  const sent = page.getByTestId('private-sent').filter({ hasText: 'Riverside' });
  await expect(sent.locator('strong')).toHaveText('Riverside');
  // It answers Kai's message, so it is also in the discussion of it.
  await page.goto('/following/posts/' + followingMessageID, { waitUntil: 'domcontentloaded' });
  // Private discussions only receive delivered replies and never queue a public fetch.
  await expect(page.getByTestId('following-discussion-pending')).toHaveCount(0);
  const mine = page.getByTestId('discussion-entry').filter({ hasText: 'Riverside' });
  await expect(mine.getByTestId('discussion-private')).toBeVisible();
  await expect(mine.locator('strong')).toHaveText('Riverside');

  // Opened once, nothing is new any more; the answer is the last line.
  await page.goto('/following/private', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('private-new')).toHaveCount(0);
  await expect(page.getByTestId('private-conversation')).toHaveCount(1);
  await expect(page.getByTestId('private-conversation').first()).toContainText('It is the Riverside park.');

  // A new message: the form opens on demand; a recipient that is not an
  // account of another server is refused, and what was written stays.
  await expect(page.getByTestId('private-compose-form')).toBeHidden();
  await page.getByTestId('private-compose-toggle').click();
  // Typing suggests the accounts this site knows; each chosen one is a
  // chip, and two or more ask whether to send together or separately.
  const field = page.getByTestId('private-recipient');
  await field.pressSequentially('kai', { delay: 30 });
  await expect(page.getByTestId('private-recipient-option').first()).toContainText('Kai Remote');
  // A suggestion is taken once moved to (see recipient-picker.spec.ts).
  await field.press('ArrowDown');
  await field.press('Enter');
  await expect(page.getByTestId('private-recipient-chip')).toHaveCount(1);
  await expect(page.getByTestId('private-mode')).toBeHidden();
  await field.pressSequentially('lin', { delay: 30 });
  await expect(page.getByTestId('private-recipient-option').first()).toContainText('Lin Remote');
  await page.getByTestId('private-recipient-option').first().click();
  // Chips show the full address, the name in their title.
  await expect(page.getByTestId('private-recipient-chip')).toHaveText([/@kai@/, /@lin@/]);
  await expect(page.getByTestId('private-mode')).toBeVisible();
  await page.getByTestId('private-recipient-chip').filter({ hasText: '@lin@' }).getByRole('button').click();
  await expect(page.getByTestId('private-recipient-chip')).toHaveCount(1);
  await expect(page.getByTestId('private-mode')).toBeHidden();
  await page.getByTestId('private-recipient-chip').getByRole('button').click();
  const ownHandle = '@follower_reader@' + await page.evaluate(() => location.host);
  await field.fill(ownHandle);
  await page.getByTestId('private-content').fill('A message kept after a refusal.');
  await page.getByTestId('private-send').click();
  await expect(page.getByTestId('following-notice')).toHaveClass(/following-notice-error/);
  await expect(page.getByTestId('private-failed')).toContainText(ownHandle);
  await expect(page.getByTestId('private-compose-form')).toBeVisible();
  await expect(page.getByTestId('private-recipient-chip')).toHaveText([new RegExp(ownHandle)]);
  await expect(page.getByTestId('private-content')).toHaveValue('A message kept after a refusal.');

  // A sent private reply can be withdrawn from its conversation.
  await page.goto(conversationPath, { waitUntil: 'domcontentloaded' });
  page.once('dialog', dialog => dialog.accept());
  await page.getByTestId('private-sent').filter({ hasText: 'Riverside' }).getByTestId('private-sent-withdraw').click();
  await expect(page).toHaveURL(/\/following\/private\?notice=message_deleted$/);
  await page.goto(conversationPath, { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('private-sent').filter({ hasText: 'Riverside' })).toHaveCount(0);
  await expect(page.getByTestId('private-message')).toHaveCount(1);
  await page.setViewportSize({ width: 390, height: 844 });
  for (const path of ['/following/private', conversationPath, '/following/posts/' + followingMessageID, '/following']) {
    await page.goto(path, { waitUntil: 'domcontentloaded' });
    expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth), path + ' scrolls sideways').toBeLessThanOrEqual(0);
  }
});

test('administrators review member follows, followed posts and replies to other sites', async ({ page }) => {
  test.skip(!adminEmail || !adminPassword || !followerEmail, 'Requires the isolated following fixture.');
  await signIn(page);
  await page.setViewportSize({ width: 1366, height: 900 });
  await page.goto('/admin/fediverse/following', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('fediverse-tab-following')).toHaveAttribute('aria-current', 'page');
  await expect(page.getByTestId('admin-member-following')).toHaveCount(2);
  await page.goto('/admin/fediverse/posts?view=list', { waitUntil: 'domcontentloaded' });
  // Four followed posts (one followers-only), a private message and the two
  // replies of a discussion, each marked.
  await expect(page.getByTestId('admin-remote-post')).toHaveCount(7);
  await expect(page.getByTestId('remote-post-audience')).toHaveCount(2);
  await expect(page.getByTestId('remote-post-discussion-reply')).toHaveCount(2);
  await page.goto('/admin/fediverse/posts?view=gallery', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('remote-posts-preview')).toContainText('First cherry blossoms');
  await page.goto('/admin/comments?scope=replies', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('admin-comment-reply-target').first()).toBeVisible();
  for (const path of ['/admin/fediverse/following', '/admin/fediverse/posts?view=list', '/admin/comments?scope=replies']) {
    await page.goto(path, { waitUntil: 'domcontentloaded' });
    const scroller = page.locator('.table-scroll').first();
    expect(await scroller.evaluate(node => node.scrollWidth - node.clientWidth), path + ' scrolls sideways').toBeLessThanOrEqual(1);
  }
});
