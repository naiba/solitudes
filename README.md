# Solitudes

![Build status](https://github.com/naiba/solitudes/actions/workflows/docker.yml/badge.svg)

[中文](README_zh.md)

A multi-user blog built with Go and chi, with full-text search, nested series, revisions, short posts, comments, a reader circle, feeds and switchable themes. It also serves as an OIDC provider for other applications.

## Theme previews

Choose the site and admin themes independently in **Admin → System Settings**. Select a screenshot to view it at full size. The default navigation places Books between Posts and Tags. Add `/books/` to a custom menu to display the same link. Create any custom pages before adding them to the menu.

| Cactus | Folio |
| :---: | :---: |
| [![Cactus homepage with a dated list of posts](resource/themes/site/cactus/screenshot.png)](resource/themes/site/cactus/screenshot.png) | [![Folio homepage with a featured story and journal sections](resource/themes/site/folio/screenshot.png)](resource/themes/site/folio/screenshot.png) |
| **Indie** | **Solitudes Admin** |
| [![Indie homepage with a chronological stream of entries](resource/themes/site/indie/screenshot.png)](resource/themes/site/indie/screenshot.png) | [![Solitudes administration dashboard](resource/themes/admin/default/screenshot.png)](resource/themes/admin/default/screenshot.png) |

## Installation

Save this as `compose.yml` and replace the example database password:

```yaml
services:
  db:
    image: postgres:16-alpine
    restart: always
    environment:
      POSTGRES_USER: solitudes
      POSTGRES_PASSWORD: change-this-password
      POSTGRES_DB: solitudes
    volumes:
      - ./postgres-data:/var/lib/postgresql/data
  solitudes:
    image: ghcr.io/naiba/solitudes:latest
    restart: always
    stop_grace_period: 35s
    labels:
      com.centurylinklabs.watchtower.enable: "false"
    depends_on:
      - db
    ports:
      - "8080:8080"
    volumes:
      - ./blog-data:/solitudes/data
```

Create `blog-data/conf.yml` using the [example](data/conf.yml.example). Set the database host to `db` and match the credentials above. Set `site.domain` to your public host without a scheme. Use an HTTPS reverse proxy in production.

The site contacts other servers (fediverse, Webmention, email, third-party sign-in, Akismet, Telegram and remote images) only through the outgoing proxy set in **Admin → System Settings** (`egress.proxy`, HTTP, HTTPS or SOCKS5), so its own address is never revealed. Without a proxy these features are paused and the admin shows a warning; comments are kept for review while Akismet cannot be reached. Addresses that come from members or other sites are reached only on ports 80 and 443, so a proxy on the same host cannot be pointed at its other services.

```bash
docker compose up -d db
# Confirm PostgreSQL is ready before initializing the administrator
docker compose exec db pg_isready -U solitudes -d solitudes
docker compose run --rm solitudes /solitudes/solitudes init-admin --email you@example.com --nickname Administrator
docker compose up -d solitudes
```

Sign in at `http://localhost:8080/login`. There is no default account or password. Initialization requires an empty accounts table and displays a random password once; save it securely and change it in your account center.

`blog-data/` holds configuration, uploads and the search index. Accounts, passwords and articles live in PostgreSQL. Back up both the directory and database, protecting the credentials and signing keys they contain.

Use PostgreSQL 15 or later. Back up the database and `blog-data` before deployment. Check your configuration against the current example. Startup rejects unknown settings. Solitudes never infers consent from tokens, guesses verification addresses or renames article paths on startup.

Startup checks publication types and polls, subscription group ownership and comment targets. If a record violates a constraint, correct the conflicting data before restarting. Deleting a subscription group leaves its subscriptions ungrouped.

Startup waits up to 20 seconds for PostgreSQL to accept connections. Authentication and configuration errors fail immediately. Solitudes reconciles article counts against all visible comments and replies. Solitudes rebuilds the search index if its completion marker is missing or it contains fewer documents than the total number of articles and revisions. Only text visible to anonymous readers is indexed from each body.

At startup Solitudes tries to enable PostgreSQL’s optional `pg_trgm` extension and creates a partial GIN index for comment searches when available. If your database restricts extension installation, a database administrator can run `CREATE EXTENSION IF NOT EXISTS pg_trgm;` in the site database before startup. Searches still work without it. Allow extra disk space and time for the first index build. Short terms with fewer than three consecutive letters or digits may still require a scan.

### Single-instance upgrades and restore drills

Run one instance per search index. Reserve one additional PostgreSQL connection for the background worker lock per schema. Use a direct connection or session pooling. On SIGTERM or SIGINT, the service stops accepting new work and allows up to 25 seconds for in-flight requests and jobs to finish. Remote queues share 12 slots for top-level jobs and keep per-host order within each queue.

Use GET or HEAD on `/-/live` to check the process. The container checks `/-/ready`, which also gives PostgreSQL one second to respond and returns 503 during shutdown. The Compose example excludes the service from Watchtower to avoid competing upgrades. The [Caddy example](ops/Caddyfile.example) allows up to 10 seconds for upstream retries and limits replay to GET and HEAD. A single-instance upgrade may still interrupt traffic.

On the deployment host, use Python 3 and Docker Compose v2 with `--wait`. Replace the example origin with the canonical site address. Omit `--federation` when ActivityPub is disabled.

```bash
python3 ops/release.py check https://blog.example.com --federation
python3 ops/release.py upgrade https://blog.example.com --compose compose.yml --federation
```

`check` verifies the probes, homepage, sign-in form and RSS. The optional federation check verifies the instance actor and outbox. `upgrade` pulls the new image before stopping the old container, then starts and checks the new container. If any step fails, the script reports the error and exits with a nonzero status. If the old container has already stopped, you may need to restore service manually.

In an isolated environment with PostgreSQL and `postgresql-common`, run `ops/restore-drill.sh /var/backups/solitudes/latest.dump` on a trusted, decrypted `pg_dump -Fc` file. The script uses `pg_virtualenv` to create a disposable cluster, checks administrators, article visibility, comment references, polls and subscriptions, reports row counts and drops the cluster. It never starts the site or its queues. Test restoration of `blog-data` separately.

The [weekly timer](ops/solitudes-restore.timer) and [service](ops/solitudes-restore.service) assume a dedicated `solitudes-drill` user with read access to the dump and scripts under `/opt/solitudes/ops`. Adjust the paths and preserve the original backup modification time. Install both units in `/etc/systemd/system/`, run `systemctl daemon-reload`, then `systemctl enable --now solitudes-restore.timer`. The scheduled drill rejects files older than seven days. Inspect results with `journalctl -u solitudes-restore.service`.

## Usage

### Accounts and publishing

- Register at `/register` and verify your email. Registration requires a public site domain, a configured outbound proxy and SMTP. If the site rejects the proxy configuration, it cannot register accounts or reserve a new address for verification. Third-party sign-in then cannot replace the last usable credential. Configure SMTP through `email.host`, `email.port`, `email.user`, `email.pass` and `email.ssl`.
- **My account** opens your personal dashboard (`/account`) in the workspace shared by all three themes. Public profiles and public reply pages use the site theme. Readers can see recent replies and open external polls. Editors and administrators also see their own recent publications, article and short post counts, comments and likes. Private titles are visible only to their author here.
- Editors and administrators with federation enabled see updates from accounts and feeds they follow, pending requests, unread notifications and unread messages. The unread count covers the 40 most recent notifications. Opening **Notifications** marks the displayed notifications as read. Previewing activity on the dashboard leaves notifications and messages unread.
- Edit your public introduction (up to 5,000 characters) in **Profile settings** (`/account/profile`). Use **Password & security** (`/account/security`) for passwords, passkeys, linked sign-in methods, applications and authorizations. A linked account shows the first and last characters of the GitHub username or the part before `@` in a verified Google or OIDC email. One- and two-character names are masked entirely. If no login hint is available, the page shows only the provider and connection status.
- Editors and administrators can write articles (`/account/publish`), publish short posts and manage their own work under **My articles** (`/account/articles`). In Admin, **Site content** includes **All articles** and **All comments**. Editing an article from this list opens the personal workspace. Readers cannot publish or edit. Only administrators can switch to the admin dashboard (`/admin`) in the top bar to manage site content, users and settings. Both admin pages and admin APIs require the administrator role.
- Mark an article as a series cover, then assign its UUID to other articles to add chapters. Series can be nested.
- Separate tags with commas. Each tag can have up to 255 characters. Renaming a tag to an existing name merges the two. The editor returns up to 20 suggestions for tags or books and treats `%` and `_` as literal characters.
- Select **Check links** on the publishing page to check up to 20 links, images and poll references in the public body. Restricted articles and hidden sections are skipped. Local checks use site data or uploads. External checks send HEAD through the proxy. A refusal or timeout leaves the result unverified. Checking does not save the draft or block publication.
- Choose an article (`Article`) or short post (`Note`) in the editor. Adding a poll creates a `Question`. Tags only categorize content. Short posts appear at `/notes/`. To write a public short post, select **New Note** next to **Compose** in your personal workspace (`/account/note`). With federation enabled, choose **Public on blog**, **Followers only** or **Unlisted** in the same editor. Leave both title and slug blank to generate a timestamp and display it as a date and time. A custom slug doubles as the title when you leave only the title blank. Numeric titles you enter are displayed as written.
- The admin article list and your personal list share an editor for articles, pages, series, chapters, public notes and polls. You can close a published poll early. Its choices are fixed. Manage off-list posts separately.
- For a new public short post, click **Start poll** on the editor toolbar in **New Note** or **Publish Article**. Write the question in the body. Use **Add option** to enter 2–32 distinct options of up to 50 characters each. A combined emoji counts as one character. Choose single or multiple choice, then set a duration from 5 minutes to 1 month (default 24 hours) or select **No deadline**. Click **Apply**. You can edit or remove the poll before publishing. Each short post can have one poll.
- After publication you can edit the body. The options and any scheduled deadline are fixed. To end a poll with no deadline, edit the original post, select **Close permanently on save** and save. Voting stops at the deadline or when you close the poll. While the original post remains public, anyone can see the final tally on the post and in all embeds. Authors can still embed the closed poll in new articles.
- All three themes show polls on the homepage, in `/notes/` and on individual posts. Options are public, so keep sensitive information out of them. Signed-in readers can vote directly on this site, once per account. Results appear after voting or when the poll closes. Restricting the post stops voting. Republishing it keeps the tally and original deadline.
- To embed polls in a regular article, place the cursor in the body and click **Embed polls** on the editor toolbar. Search public question excerpts or URL paths and filter by **Open** or **Closed**. Results appear newest first, 10 per page. Your selections persist across searches, filters and pages. The numbers show the insertion order. Click a selected poll to deselect it. Click **Insert selected polls** to give each poll its own paragraph. Repeat at other positions as needed. The article keeps its tags. In Markdown, put each link, such as `[Poll](/read/<post-uuid>/poll)`, in its own paragraph with a blank line on either side. All three themes show the public question, original ballot, timing and results. Repeating a poll gives each account the same single vote.
- Inline links, older revisions, feeds, Markdown exports and ActivityPub articles keep the links. Changing the source slug preserves the links. If the source becomes private or is deleted, the card reverts to a link that returns 404.
- Select “Major Update” to archive the previous title and body. Ordinary edits keep the version number. While v1 is current, `/my-article/v1` redirects to the main article with HTTP 301 and preserves the comment query. After v2 is published, the same v1 URL serves the archived text with `noindex` and the main article as its canonical URL. Search returns only the current version.
- Creator and last editor are recorded separately. `/my-article/compare/v1...v3` compares rendered blocks with reader permissions applied; comparison pages are noindex and canonicalize to the main article.
- The reader circle shows the number of listed members, their public post and comment totals, and their 12 most recent contributions. Posts include the publication type, a public excerpt and up to three tags. Comments link directly to the discussion. The eight most recent contributors show individual counts and their last participation date. Private, held and spam comments and their replies are excluded. Verified users can opt out in profile settings. Emails remain private. Short post lists also show author avatars.
- Indie lists up to three levels of headings in the table of contents and keeps the author's numbering. The outline appears when it has at least three visible headings. On wide screens, the right margin highlights the current section. On smaller screens, the **Table of Contents** bar hides as you scroll down and returns as you scroll up. Tap a heading to jump to that section.
- Public articles and notes show the author and publication details with the title. Actions such as like, save, boost, quote and share follow the text and any poll. Available actions depend on permissions and the author's settings. The author card and adjacent posts come next, followed by external mentions, the comment box and the discussion. Local comments, public federated replies and verified blog replies appear in one list, oldest first, 20 per page. The count includes all visible entries. Select the inline `@display name` to jump to the parent comment. Other mentions link to profiles. Choose **Reply** to move the editor below a comment. Switching recipients or cancelling a reply keeps your draft.
- Each account counts once per post. Authors receive a notification in their workspace. You can undo a like after comments close. Totals include local likes, visible ActivityPub favourites and verified Webmention likes.
- When federation and comments are open, guests and signed-in readers can select **Like or comment on Mastodon** below the post. Copy the link into the search box on Mastodon, Misskey or a similar service. Open the post to like it or reply publicly. Public replies appear in the comments after moderation.
- When Webmention and comments are open, publish a reply on your blog with a link to the article. Paste your post’s URL into **Links from other sites** above the comments and select **Submit URL**. To answer a verified blog reply here, sign in and select **Reply** under it.
- Type `@` in a comment to see participants and recent contacts next to the caret. The editor inserts the account handle; published comments prefer the display name. Search by username, display name or domain. Use the arrow keys and Enter or Tab to insert a handle, or Escape to dismiss. Typing never contacts another server. A remote lookup requires an explicit search for a full `@user@domain` or submission of a federated comment. Public comments resolve up to 10 distinct handles, excluding code and links. Removing an automatic salutation does not change the reply target.
- Signed-in readers can like and save comments on public articles and notes. You can also save public comments on standalone pages. Saves are private, do not count towards public totals and never notify the commenter. The bell beside the comments heading mutes or restores notifications for that discussion. Muting hides replies and reactions to comments in your notifications and stops email and Telegram alerts for those events. It affects only your account.
- To report someone else's public post, comment or account, sign in and select **···** in the byline, on a note in the list, beside the comment actions or next to the name on a public profile. Only this site's administrators can see the reporter and the reason. Reports stay on this site. Each reader can have one pending report per target. A duplicate leaves the first reason intact. You can report a new incident after review.
- Administrators can open **Site content → Reports** (`/admin/reports`) to see pending counts, record a decision and an optional private note, or review past decisions. Marking a report as handled or requiring no action leaves the content and account unchanged. If the target is removed or no longer public, the report remains without a link to it.
- Federated authors can boost local public posts and federated local comments, undo boosts and post quotes subject to the original writer’s permissions. Hiding or deleting a comment or making its article private retires boosts and quote permissions. Restoring visibility does not reactivate them.
- Expand post interaction details for public likes, boosts and authorized public quotes. Approval alone does not count as a public quote. If the original is withdrawn, the quoting author’s own text remains visible without the quoted material. Names are paginated. The public count can exceed the number of names shown because some accounts are hidden from the directory.
- Search articles, notes, polls and standalone pages at `/search/`. Separate terms with spaces to require all of them across public titles, bodies, tags, URL slugs and poll options. Relevance ranking gives titles and tags more weight. You can also filter by type or sort by publication date, newest first. Results use the current version only. Restricted sections are excluded. Only authorized readers can find nonpublic posts, and only by title.
- Search also matches public comments on local posts, including public replies from the fediverse. Choose **Comment** to search only comments. Each term must occur literally in the comment text. Results include the display name and an excerpt. The title links to the matching comment. Relevance lists posts first, then comments in reverse chronological order. Sorting by newest interleaves both by date. Comments are read directly from the database using the same visibility rules as recent comments on the home page. Private messages, hidden threads and accounts that opt out of the directory are excluded.
- Signed-in readers can use the toolbar at the top of the comment box or type Markdown directly. Pick a **Site emoji** or type its shortcode. Select text to make it bold, quote it or add a link. **More formats** offers italics, strikethrough, numbered and bulleted lists, inline code, code blocks and images. Quotes and lists act on whole lines. Click **Preview** to see formatting and emoji update below the box as you type. Fediverse replies and private messages use the same toolbar.
- Hover over a button to see its name and any keyboard shortcut. Use Ctrl+B for bold, Ctrl+I for italics and Ctrl+K for links. On a Mac, use ⌘ in place of Ctrl. When inserting a link or image, selected text fills in the link text or image description. Selecting a full web address fills in the URL instead. Press Esc to cancel.
- Comments preserve line breaks and show headings as paragraphs. Tables and HTML appear as text. Comment excerpts on the home page, under short posts, on public profiles and in the reader circle also show custom emoji. Shortcodes stay literal in links and code.
- Bare URLs and links with empty labels in articles, profiles, Markdown comments and timelines display Unicode domain names and shortened paths. Destinations and custom labels stay intact.

### Email and Telegram notifications

All users can choose delivery channels by event in **Personal workspace → Account settings → Notification settings** (`/account/notifications`). You only receive alerts for activity you can access. Clear all boxes and save to stop personal alerts. In-site notifications, registration verification and email change confirmations continue to work.

| Event | Email default | Telegram default |
| --- | --- | --- |
| Comments on your posts, replies to your comments, mentions and direct messages | On | On |
| Follow requests, quote requests and mentions or replies via Webmention | On | On |
| New followers | Off | On |
| Likes and boosts | Off | Off |

Email goes to your current verified address. To connect a private chat, select **Connect Telegram**, open the bot, tap **Start** and refresh the settings page. Keep the link private. It expires after 10 minutes or when used, replaced or canceled. Each chat can connect to one account at a time. Disconnect it before switching accounts.

Public links use the post URL with `#comment-{id}` and load the matching page if necessary. In-app, email and Telegram notifications use `?thread={id}#comment-{id}` to locate the comment on the server, with a link back to the post.

Public comments notify the post author, the person being answered and the accounts mentioned. Each person gets at most one alert per channel, with direct replies taking priority. Your own actions never notify you. The worker rechecks access, moderation, mutes and blocks before sending. Alerts contain an event description and a link to this site. They omit message bodies, report reasons and error details. Only email about a direct reply to a local comment includes a read receipt. Only administrators see that status. Email image preloading can trigger a receipt.

Article links in workspace, email and Telegram notifications keep the version at the time of the event. Comment links locate the discussion on that version. When an article moves, old version links still resolve to the corresponding edition.

**Administrator setup** — Configure the outgoing proxy, SMTP and a dedicated Telegram bot under **Admin → System Settings**. Save the bot token, then select **Enable personal connections**. Provide a public HTTPS endpoint at `/api/telegram/webhook` and forward the `X-Telegram-Bot-Api-Secret-Token` header. Solitudes refuses to replace a webhook pointing elsewhere. After rotating the token, enable linking again and ask users to reconnect.

Under **System notifications**, choose the channels for new reports, comments awaiting moderation and delivery failures. Both channels default to on. Each active administrator with a verified address receives a separate email. Telegram sends one copy to the configured management chat. ActivityPub, Webmention and notification delivery failures each generate at most one alert per day.

Notifications are queued in the same database transaction as the activity. Temporary failures retry after 1, 2, 4, 8 and 16 minutes, up to six counted attempts in total. An unavailable proxy or a plaintext response during the TLS handshake defers delivery for five minutes without spending an attempt. Delivery stops on permanent rejection or after 24 hours. If the service accepts a message and the site stops before recording the result, recovery may send a duplicate.

Open **Personal workspace → Account settings → Notification history** (`/account/notifications/deliveries`) to review your email and Telegram alerts. Administrators can review site-wide records under **Admin → System → Notification history** (`/admin/notifications`). Filter by channel, event and status. Sent means the mail server or Telegram accepted the alert. It does not confirm that the recipient read it. Email verification and Telegram connection tests are excluded.

**Recipient** shows the full email address or Telegram chat ID used for delivery. If a retry succeeds at a different destination, the page also shows the address used for the last failed attempt. When no destination was recorded, the page labels any available address as **Current email** or **Current chat ID**. Completed records and their recorded destinations are kept for 30 days.

Administrators can select **Retry** on a failed record. This requeues the original event with a fresh 24-hour window and up to six counted attempts. The page shows the cumulative attempt count. The worker rechecks current access, preferences and binding before sending. A newly linked private Telegram chat cannot receive events that predate the binding.

In `notification_deliveries`, `last_failed_at` and `last_error_code` record the time and cause of the latest failure. Email codes include the delivery stage and, when available, the SMTP rejection status. Codes exclude recipient addresses, credentials and raw responses. A successful retry preserves the last failure.

### Content access

Articles can be public, members-only, editors-only or restricted to the author and administrators. Vditor's restricted-content tool inserts `access:members`, `access:editors` or `access:private` Markdown fences, filtered server-side. Editors cannot add or modify executable code.

Historical versions inherit the latest article's overall visibility but keep their own fragment rules: text hidden later may remain visible in older versions. Uploads are public, and hiding a link does not restrict downloads. Do not upload sensitive attachments or publish restricted raw Markdown.

The media library checks current and historical article bodies, including private content, for `/upload/filename` before deleting a file. It keeps the file if it finds the path or cannot complete the check. A bulk deletion can still remove other unused files.

### Sign in to the blog with another provider

Configure GitHub, Google or upstream OIDC at `/admin/auth/providers`. Register the callback `https://<host>/auth/{github,google,oidc}/callback`. The first OAuth sign-in registers an account using the provider's verified email and connects that sign-in method, without a password. Users can set a password in the account center to enable email/password sign-in. If an account already uses that email, sign in first and link the provider from the account center.

During GitHub or Google sign-in, the callback returns 503 if the proxy connection fails, a request times out, or the provider responds with a rate limit or server error. Once service resumes, start again from the sign-in page. Each callback works only once.

Passkeys require HTTPS. Set `auth.webauthn.rp_id` to the site's host and `auth.webauthn.origin` to its full HTTPS address.

### Sign in to other applications with your blog account

Every verified user can create clients at `/account/oidc/clients`. Provide an application name, homepage and exact redirect URI. Use HTTPS in production; localhost HTTP is allowed for development.

- OIDC discovery: `https://<host>/.well-known/openid-configuration`.
- OAuth metadata: `https://<host>/.well-known/oauth-authorization-server`.
- Use authorization code + PKCE S256. Rotating refresh tokens are supported; implicit/password grants are not. Request `openid` for an ID token.
- Public clients need no secret; confidential clients use `client_secret_basic`. Secrets are displayed only on creation.
- Review and revoke consent at `/account/oidc/authorizations`. Enabled applications remain listed after tokens expire until you revoke consent.
- Call `/end_session` with a valid `id_token_hint` to revoke that user's access and refresh tokens for the application. Without the hint, the endpoint only handles the redirect. It never infers the user from a browser cookie. To redirect back to the application, identify it with the ID token or `client_id` and supply a registered post-logout redirect URI. Both flows preserve the blog session and consent.
- Signed-in users skip consent when existing consent covers the requested scopes. New scopes or `prompt=consent` require confirmation; `prompt=none` returns `login_required` or `consent_required` when interaction is needed. `prompt=login` and `max_age` enforce a fresh enough sign-in.

Disabling or deleting an application clears its tokens and pending requests while preserving audits. Revocation cannot erase data already copied by the application, end its own sessions or immediately invalidate an ID token's offline signature. Restart after changing the site's host.

### Administration

Administrators manage users at `/admin/users`, inspect applications and login statistics at `/admin/oidc/clients`, and investigate security events at `/admin/audit`.

The admin dashboard shows the delivery and mention queues under **Service health**. ActivityPub delivery, inbound signature checks and OAuth identity checks are grouped by UTC day and saved every minute for 30 days. The dashboard shows seven days of totals plus the latest successful delivery and signature check. Unsuccessful deliveries include local deferrals. Inbound figures measure signature checks only. A crash can lose observations since the last write.

- Process counters show database pool usage, connection waits, average query time and queries slower than 200 ms. They reset on restart.
- Outgoing metrics cover proxy tunnels, DNS over HTTPS, TLS, response headers and content parsing since the last proxy configuration. The recovery rate counts requests that needed retries. A failed tunnel can also mean the destination refused the connection.
- Active feeds show only the host, failure category, consecutive failures, last success and next refresh. **Refresh now** advances the scheduled poll, coalescing duplicate requests and preserving failure counts and cache validators. Polls wait while no proxy is configured.

For a bodyless GET or HEAD, a transient connection failure before response headers allows up to two additional proxy connections. Both fixed proxies and proxy pools are supported. Reconnecting does not guarantee a different exit IP. DNS over HTTPS bounds A and AAAA requests separately. Feed redirects and validator repairs share two retries and a 30-second deadline per poll. Certificate errors, policy denials, destination HTTP statuses and parsing errors never trigger a new tunnel. OAuth code exchanges and Telegram requests can reconnect only before obtaining a connection. ActivityPub and Webmention writes use their own delivery queues.

A plaintext first response during a TLS handshake can come from the proxy or the destination. Eligible requests try a new tunnel first. If the failure persists, Webmention and ActivityPub deliveries wait five minutes between attempts. After 72 hours of continuous failures, attempts count toward the queue limit.

Audits retain logins, consent decisions, sensitive changes and failures. Routine browsing, successful token refresh/validation and intermediate authentication steps are not logged individually.

The default `audit_retention_days: 0` keeps audit details indefinitely. A positive value permanently deletes older details, retaining only aggregate login statistics. Back up or archive important audit records separately.

### Public feeds and embeds

To follow an author in a feed reader, paste a URL such as `https://example.org/@ada.rss`. Replace the final `rss` in any address below with `atom` or `json` for Atom or JSON Feed. Profile, article, book, tag and post listing pages advertise applicable feeds in their HTML.

| Public content | RSS address |
| --- | --- |
| Site, articles only, or short posts only | `/feed/rss`, `/feed/posts/rss`, `/feed/notes/rss` |
| Author, including short posts | `/@ada.rss` |
| Author with visible replies | `/@ada/with_replies.rss` |
| Author’s posts with images | `/@ada/media.rss` |
| Tag across the site or by one author | `/tags/travel.rss`, `/@ada/tagged/travel.rss` |
| Chapters of a book | `/feed/books/{book-uuid}/rss` |
| Comments on one article | `/feed/comments/{article-uuid}/rss` |

Feeds return up to 20 entries. An entry retains its UUID-based identifier across slug changes. Readers can send `If-None-Match` or `If-Modified-Since` to avoid downloading unchanged content. The media tab at `/@ada/media`, feed bodies and share previews use only the content available to anonymous visitors. Use `/api/oembed?url={encoded-article-url}` for a JSON preview of a current public article on this site.

The media tab and share previews use the first image rendered for an anonymous reader. They skip image syntax inside code samples and HTML comments.

The `subscribers` field at `/feed` estimates feed readership. It counts IP addresses with at least three recorded visits in the past 24 hours. Visits from the same IP across all feed formats count at most once every 20 minutes. Fediverse followers are counted separately. The dashboard lists the ten IP addresses with the most recorded feed requests in the past 24 hours.

### Webmention

Public articles, pages and local comment permalinks (`/replies/{id}`) receive [Webmentions](https://www.w3.org/TR/webmention/): replies, likes, reposts, bookmarks and mentions published on other sites. The endpoint is `/webmention`; target pages advertise it in an HTTP `Link` header and a `<link rel="webmention">`. The site fetches each source in the background, keeps only sources that link to the target, reads their microformats2 markup, and removes a mention when its source is deleted or no longer links. Sources on private or reserved addresses are never fetched. With comments closed, responses are still received but held until comments open again.

The [verification rules](https://www.w3.org/TR/webmention/#webmention-verification) depend on the source format. In JSON and `+json` documents, a decoded string value must equal the target URL. Keys and substrings do not count. On recheck, a complete HTTP 200 without a backlink, 410, or 404 removes the mention. Treating 404 as removal is a local choice. Incomplete responses such as 202, 204 and 206, malformed JSON and temporary outages leave the previous result intact while verification retries.

Moderate received mentions in **Admin → Webmentions**. Responses held while comments are closed appear under **Pending**. Each source document has one response per target, even after an article rename. A reply to a specific comment must link to its `/replies/{id}` URL or its `#comment-{id}` fragment on the article, not just the article. Initial and repeat checks use the article ID and accept its current URL and any former URL that still redirects to it, regardless of notification order. Local article paths in backlinks are decoded once. In plain text, the full URL takes precedence, including paired parentheses in its path. When trimming trailing punctuation one character at a time, the site stops at the longest path owned by an article or redirect. A trailing question mark in plain text counts as punctuation. Encoded question marks remain part of the path. Explicit links and notification targets must have no query, even an empty one. Another article using the old address gets its own moderation history. Making an article private pauses queued checks of verified responses until it becomes public again. If a hidden response is withdrawn, the site removes its content and retains the moderation decision for that source and article. A new notification stays hidden until a moderator shows or deletes the record. Replies appear in the discussion. If a verified source matches a signed ActivityPub reply from the same origin, the discussion shows the signed copy once. Mentions, likes, reposts and bookmarks form separate groups. Each group shows its latest 500 public responses in chronological order. Counts include all public responses in the group. To collect replies from Mastodon or Bluesky, post the article there and connect the account to [Bridgy](https://brid.gy/), which sends the replies as Webmentions.

The main article and each explicit version are separate backlink targets. A notification for `/my-article/v1` requires a link to v1. Notifications for the main article keep the version recorded at first receipt, even after rechecks.

Each save of a public article checks the first 100 distinct external link targets in the body. Each target receives a Webmention from the first version that cites it. If v1 cites a page, v2 drops the link and v3 restores it, the only notification is from v1. Reordering links or pausing delivery preserves this record.

Removing the link within the original version sends a withdrawal from that URL. Deleting the article or restricting its audience withdraws all outstanding citations from their original URLs. The 100-target limit does not apply to withdrawals. Links in rendered articles and full profile introductions are direct so receivers can verify them. Profile links carry `nofollow`.

Public discussion updates run separately. Changes to comments refresh only targets successfully notified from the current version URL. The first change schedules a refresh in one minute. Further changes share that refresh without delaying it or restarting pending retries. Links pasted into comments still go through `/r/go` and receive no Webmentions.

Selecting **Reply** under a verified blog reply creates a local comment. Once public, `/replies/{id}` renders the full post and the page of comments containing that reply. Only the selected comment is an `h-entry`, with a direct `u-in-reply-to` link to the source. The canonical URL is the original post. The site sends a Webmention from that page to the original reply's verified source. The receiving site decides whether to accept and display it. Hiding or deleting either reply, withdrawing the source, or making the article private takes the verification page offline and queues a withdrawal for the recipient.

A direct public reply to a feed entry sends a Webmention only to the original article if it has a valid URL. Other links in the reply receive no notifications. The site polls the original subscription URL and resolves relative entry links against the final feed document after redirects. Neither address is an article link. Relative links in entry bodies, images and attachments use the valid article URL as their base, falling back to the final feed document. After the last member unsubscribes, a fresh import restores access only to entries it receives. Initial imports, resubscriptions and polls process only the first 50 entries in document order. Matching entries in that window keep their replies and receive updated text and media even after 30 days. Entries outside it keep their earlier content. A 304 response supplies no new content. Polls skip expired entries that have already been removed. The site stores cache validators only after a successful import. If the final destination is blocked during a poll, the site keeps the previous validators and import status. If the first import fails, it keeps the subscription and schedules an unconditional retry. If the destination changes and returns 304, the site fetches the feed once more without cache validators. A 304 on an unconditional request counts as a failure. After a response, the site removes links to the subscription document from entries, media and queued notifications. It checks the final address even on an HTTP or parsing error. The site checks the original article link before queuing Webmentions for new or restored replies or replies promoted to the top level by deletion of their parent. This works independently of ActivityPub. Entries linking to the feed document, including fragment links, use their GUIDs when available. An entry keeps its last valid GUID when a poll omits it. If its article URL becomes the feed destination, a matching GUID can preserve the discussion through a simultaneous edit. Images already in the body do not appear again as attachments. A change of GUID alone normally leaves an article at the same link intact. When two entries in the same window share a link and have distinct valid GUIDs, the site uses those GUIDs to distinguish them on this and later imports. Domain blocks apply to original article links and their subdomains even on an allowed aggregator. Different feeds usually store entries separately. When a public ActivityPub post arrives first, feeds verified as belonging to its author can share the post while retaining separate sources of access. Joining a public discussion does not grant access to the subscription. Turning Webmention off pauses verification and sending. Requests already in flight may finish. Withdrawals stay queued until sending resumes.

Concurrent requests for one remote image URL share a fetch. The cache stays fresh for seven days. Different URLs require separate fetches and checks. On filesystems with hard links, identical images share disk space while each URL retains its own refresh and moderation state. After a transient remote image failure, the site can serve a cached copy and retry on the next visit after one minute. Missing or invalid images have a 30-minute retry interval. Emoji that fail to load show their shortcode. Periodic maintenance checks stale cached images in batches, even below the size limit. Replaced images are eligible for removal once no references remain.

### ActivityPub (Fediverse)

With ActivityPub enabled, user WebFinger documents advertise the subscription template `/authorize_interaction?uri={uri}`. Other sites can substitute a URL-encoded account address or profile URL for `{uri}`. Sign in and confirm the follow to send a request. A link to a remote post already stored on this site opens its discussion if you have access.

**Readers** get a random username unrelated to their email address after email verification or registration through a verified external identity. When the site enables ActivityPub, readers automatically have a Fediverse identity. They cannot turn it off or choose or change their username. Reader circle visibility is a separate preference. A reader’s actor publishes their username, display name, avatar and profile URL. It omits their email, bio and custom links.

New comments on federated public articles and short posts go to the author’s followers under the reader’s own identity. Replies to remote comments also go to the person being answered. Reader comments on restricted articles or written while ActivityPub was off stay local. Readers can vote and save local posts. If someone wants to quote your public comment, you can approve, reject or revoke permission under **Personal workspace → Quote requests and approvals**. The quoting author’s own text can appear immediately. The comment card appears only after you approve it. Local-only comments cannot be boosted or quoted. Following, posting notes or quotes, messaging, saving remote posts and boosting require an author role. After promotion to editor or administrator, changing the username preserves the actor ID, signing key and ownership of earlier interactions. Former names still resolve through WebFinger and cannot be claimed by another account. Remote servers may cache the old name.

**Editors and administrators** can be followed from Mastodon and other Fediverse software. Set a username in **My Account**; the account becomes `@username@your-domain` (WebFinger, NodeInfo and signed HTTP requests are supported). If copying the handle fails, the profile selects it for manual copying. A federated author who loses the right to publish, or is disabled, is paused the way Mastodon suspends an account, and resumed with the role. Withdrawals stay queued even if the author loses publishing rights. Turning off ActivityPub pauses delivery until it is enabled again. Followers receive new, edited and deleted articles, and short posts use `Note` and polls use `Question`. Replies from the Fediverse appear as comments and go through the same spam check; public boosts and likes appear with the Webmentions. When the original post or its author is temporarily unavailable during a boost, the inbox returns 503 with Retry-After. Recovery depends on the sender retrying. Invalid or permanently unavailable originals are ignored. Likes with an explicitly private audience are hidden. Likes without audience fields are accepted. This site addresses likes only to the author. Another Solitudes site accepts the activity without displaying it publicly or sending a private notification. After an article rename, replaying a like or boost with the same actor and activity ID preserves its moderation history. Blind recipients never appear in reply lists. Remote servers can reply using the published comment ID or its public page URL. Hiding a comment hides its entire branch on discussion and profile pages, including replies connected through a public copy of the same object by the same author in that discussion, stops further replies there and withdraws published member replies beneath it. This moderation survives cleanup of the discussion root. Restoring or deleting the hidden parent republishes eligible replies with new object IDs. Deleting a visible parent on an article or reply page preserves descendant IDs. Pending and failed deliveries reflect the new links, parent references, recipients and destination inboxes. The queue stays up to date during pauses. When a named recipient or follower changes inboxes, unfinished deliveries follow the actor to the new address. Completed deliveries are not repeated. The actor ID suffices even without a display handle. Failed deliveries are kept for 30 days. Replies to the same inbox wait for the parent’s queued Create to succeed. If an administrator discards that delivery or it expires, dependent replies to that inbox are marked as failed, including replies queued concurrently or later. A new Create for that object and inbox replaces the discarded dependency, including after an inbox move or the removal of a parent. Before sending a public reply, the site records the named recipients’ actor IDs for that version. It keeps those records until withdrawal if delivery succeeds or the request was sent but the response was lost. It clears the attempt if the request was never sent or was explicitly rejected. Withdrawing while a response is pending can send a Delete even if delivery ultimately fails. Even after a parent is removed, withdrawals include those recipients at their current trusted inboxes, subject to blocks. When no queue record remains, the admin page reports the outcome as unknown. The site URL must be public HTTPS.

The ActivityPub `url` of an article, short post or poll points to the version being published or updated. A comment’s `url` includes its version and comment anchor. Major updates preserve object IDs and reply relationships.

The ActivityPub outbox lists an author’s public articles, notes, polls, replies and boosts, newest first, in pages of 20. Clients can start at either end. Other servers can fetch older posts from the outbox, including posts published before the first follow. A new follow does not trigger a replay of old posts. The receiving server decides whether to import them. The outbox always shows the current anonymous view. It excludes pages, restricted posts and private messages, and omits restricted sections from the text, summaries, images, attachments and mentions.

Enter `@` in a public article or note to choose a known federated account, or type its full `@username@instance.domain` address. The site delivers the public post to the account’s inbox even if the recipient does not follow you. Each save allows up to six seconds for discovery across the first 10 distinct handles in the body. Repeated mentions of the same account share one Mention tag. Handles in code, links and restricted sections do not trigger discovery. Invalid handles remain plain text. Web pages and feeds link verified handles to the account’s profile, preserving the full handle and its original capitalization. Opening a page uses only locally stored account data. Pending, blocked or deleted accounts appear as plain text. Older revisions never borrow mention links from the current version.

Discovery retries timeouts, rate limits and temporary outages after 1, 2, 4, 8 and 16 minutes, stopping after six counted failures including the initial one. Local proxy and resolver failures defer discovery for five minutes at a time without consuming the budget for the first 72 hours. Each retry checks public visibility and blocks again. Once WebFinger identifies an actor, a retry cannot switch to a new owner of the same handle. Removing a mention stops separate delivery of future edits to that account. Deleting the post or restricting its visibility also sends a withdrawal to previous mention recipients.

When a reply disappears from a remote discussion, the site rechecks public posts and comments in turn. If the check times out, completed checks keep their place in the rotation. It removes them when the origin confirms deletion or the author restricts access. A comment and a public post with the same author and object ID use the latest body revision across both copies and commit edits together. The same rule applies to details fetched after reading a discussion collection. A combined entry retains its title, attachments and controls to undo likes and boosts even when one copy falls outside the latest 500 posts or comments. A deleted discussion root preserves history. An accessible live child still accepts replies on its own page. Comments under a withdrawn post remain visible in the history without a reply link. Attachment-only edits leave the body revision unchanged. A moderator can delete either copy independently. When a moderator removes the local post copy or blocks its author or domain, the site also queues withdrawals of members’ likes and boosts for eligible recipients. Replays cannot restore that copy, and the other still accepts edits. When the origin deletes the object or restricts public access, the site blocks replays and new sources of access before withdrawing both public copies together. Failed withdrawals can be retried. Clearing the text removes the comment while a separate post with a title or attachment can still receive edits.

On an author’s public profile, **Following** lists approved ActivityPub accounts and sites followed via RSS. Feed addresses and groups stay private. **Followers** lists approved Fediverse followers. RSS subscriptions are anonymous and provide no subscriber list. Both lists are public by default. Authors can hide both in **Personal workspace → Federation settings**. Counts stay public. **Personal workspace → Followers** (`/account/followers`) always shows the author’s own followers and when they followed.

In your workspace, **Followers** lets you follow someone back or withdraw a pending request. Once both follows are accepted, both workspace lists show **Mutuals**. Use **···** to send a private message or mute someone. Muting preserves both follows. **Unfollow** ends your follow. **Remove follower** ends their follow and lets them follow again. **Block** ends both follows. Unblocking does not restore them.

The ActivityPub `followers` and `following` collections include only accepted Fediverse relationships. Other servers may cache the counts or list only followers they know about. Refreshed remote profiles also update the subscription list. Source counts show distinct posts visible to each member for that subscription type. Multiple boosts of one post count once. A rejected follow grants no timeline access and contributes no posts to the source count. Following again requires a new request. Blocking a Fediverse account leaves independent feed subscriptions at the same address intact.

Private messages are not end-to-end encrypted. Each local recipient needs a grant. Separate batches of the initial delivery can add recipients only for the same author, object, version, content and attachments. The complete sets of visible external recipients must match regardless of order, excluding confirmed account deletions from both sets. Replies include at most the first 20 other external accounts from the initial delivery. Removing one leaves its place empty. Edits can only narrow local access and the external reply list. Removing a message affects only that recipient and withdraws their reactions to it. Replaying an earlier delivery cannot restore revoked access. If the original message is withdrawn or you lose access to it, your sent replies remain readable. You can still see a draft submitted from an old form, but it will not be sent. Private messages use one revision for the displayed content, including text, title and attachments. A newer attachment edit supersedes a late text edit with an earlier timestamp. Audience changes are ordered separately. An omitted field keeps its previous value. Editing only attachments preserves the text of a comment. Inbox and discussion updates withdraw a post on a current edit only when it leaves no readable body, title or attachment. Messages remain in the inboxes of authorized recipients when their audience changes from direct to followers only. Undated body edits apply in transaction commit order for each object until a dated body revision is stored. A restrictive update arriving first prevents an older delivery from granting access. Private replies without a recorded audience cannot be retrieved or resent remotely. Authors can read their own held messages and reply after approval. If all recipients have been removed, approval sends nothing and does not restore the recipient list. Hiding a parent pauses private follow-ups, including ones approved while the parent is hidden. The admin queue lists these deliveries separately as paused and disables retries. Restoring or deleting the parent updates reply references and resumes eligible deliveries without adding recipients. Once a remote account deletion is confirmed, group replies exclude that account so the remaining participants can continue. The admin member filter uses each private reply’s own recipient grants. Visible messages are marked as read only after a conversation or discussion renders successfully. The unread total on that page already excludes those messages. If saving the read status fails, reopen the page to retry.

When Akismet is configured, this site submits non-admin members’ outgoing messages and replies for spam checks. Incoming private text, including titles, content warnings, media descriptions and edits, is checked only when it reaches someone who does not follow the sender on the Fediverse. A feed subscription at the same address does not count as a follow. A spam verdict applies only to the text saved and to recipients who do not follow the sender when access is granted. Unchecked text is held for new non-followers.

#### Following and account controls

Federated editors and administrators can open **Following**, saved posts, notifications and messages from **Personal workspace → Reading and activity**. In **Following**, switch between the timeline, sources, tags, saved posts, notifications and messages. Use the actions under a post to reply, like, boost, quote or save it. You can also like or boost individual public replies from other servers and undo those actions. Open **More** to message the author, open the original, mute or block.

- **Notifications** (`/following/library`) shows the latest 40 eligible notifications. Public replies to your comments on followed posts link directly to the reply. A mention in the same reply counts once. The bell in Following shows the unread count. You can handle follow requests, review quote requests and revoke approvals here.
- **Tags** (`/following/tags`) shows tags you follow on this site and matching public posts.
- **Saved** (`/following/saved`) lists your saved local posts, comments and up to 500 remote posts separately. A saved comment links back to the discussion and disappears from the list if hidden or deleted. Saving a remote post again moves it to the top. Accessible saved posts survive routine 30-day cleanup. Withdrawal or deletion frees the slot. Access is checked on each visit. If you lose access while a copy remains, you can still remove the unavailable entry.

Use **Personal workspace → Account settings → Federation settings** (`/account/interactions`) to manage follow approval, quote permissions, muted and blocked accounts, and account migration. Muting hides an account from the timeline and notifications.

Blocking ends Fediverse follows in both directions, withdraws your likes and boosts of that account’s posts, and removes the account from the recipients of your previous private messages. The site also revokes access granted to you through that account’s messages and mentions. Unblocking or replaying an old delivery cannot restore those grants. Other group members keep their access.

Open **Sources** (`/following/sources`) to create, rename, reorder or delete subscription groups. Open a group to follow a new source there, view its timeline or move selected sources to another group. Deleting a group moves its sources to **Ungrouped** and keeps the subscriptions active. Import or export OPML or CSV at the bottom of **Sources**. OPML uses `xmlUrl` for feeds and a Solitudes `actor` attribute for Fediverse accounts. CSV also accepts Mastodon’s **Account address** column. Imports use the usual lookup and follow limits, report failed addresses and do not copy post history.

Manual approval excludes pending requests from follower counts and follower deliveries.

Federated editors and administrators can move their followers to another server. Add the old account as an alias on the new account, then enter the new account on the original site and confirm the move. Neither account can have moved already. Solitudes verifies the new account’s `alsoKnownAs`, sends a `Move` to followers, advertises `movedTo` on the old account and stops accepting new follows there. Followers’ servers decide whether to follow the move. Posts, messages, accounts you follow and credentials stay on the original site. When an account you follow sends a verified move, Solitudes requests a new follow in the same group. The receiving service decides whether to accept.

#### Publishing to the Fediverse

Pin a public post to add it to `featured`. Under **Federation settings**, select up to 10 tags for `featuredTags` and up to 20 local authors for one `featuredCollections` list. A tag needs a current public post. Authors in the reader circle allow recommendations by default. They can opt out in **Federation settings**. Leaving the reader circle also removes them from public recommendations. Cross-server recommendation requests are unsupported.

Public ActivityPub objects link to direct `replies`. A local publication’s `context` contains the original and its public discussion, including nested replies. The `likes` and `shares` collections expose totals only. Federated articles advertise ActivityPub and `fediverse:creator` in the page head.

For public local posts and federated replies, `GET /api/v1/statuses/{uuid}` returns the object URI and counts of favourites, boosts, direct replies and quotes. Append `/favourited_by`, `/reblogged_by` or `/quotes` for visible entries. Lists accept `page` (starting at 1) and `limit` (1–80, default 20) and return pagination links in the `Link` header. These are read-only endpoints using local UUIDs. They implement a subset of Mastodon’s API.

In **Following**, open an accepted account to preview up to 20 pinned and 20 recent public posts. Previewing does not import history. Open **Interactions at source** on a public post for the original server’s counts and any public lists it provides (up to 40 entries each). The source may restrict access. Missing counts stay unknown, and a failed refresh keeps the previous value marked as stale. The local discussion count includes visible nested replies and counts duplicate copies once. It can differ from the original server’s count.

Open **New Note** (`/account/note`) and choose an audience. The default is **Public on blog**. Federated authors can also select either audience below for posts of up to 5,000 characters. Both stay out of the public outbox, listings and feeds. View or withdraw them under **Manage off-list posts** (`/account/statuses`).

- **Followers only** requires an approved follow at publication. Signed reads and pending deliveries require that same follow to remain active. Following again does not grant access to older statuses.
- **Unlisted** also delivers the post to followers. Anyone with the object URL can read it.

For any audience, enter a **Content warning** of up to 300 characters to collapse the post and poll on the site. To fold only part of the text, select it and click **Insert spoiler**. This creates a Markdown fence labelled `spoiler`. Readers can expand it separately. Feeds, search previews and share cards show only the warning or the unfolded paragraphs. If either revision contains a warning or spoiler, the comparison starts collapsed. Images inside a warning or spoiler stay out of the public media list.

Warnings do not restrict access. Recipients receive the visible body and their clients decide whether to collapse it. A partial spoiler alone adds a whole-post `Spoiler` warning to the federated copy. To limit access on a blog post, wrap the spoiler in a restricted content block. Those restricted sections stay out of federated copies. Withdrawal asks receiving servers to delete their copies. It cannot erase copies saved elsewhere.

**Custom emoji.** Use **Site emoji** in the article, New Note, comment, reply, message or federated status editor, or type a shortcode such as `:blobfoxwave:`. Search by shortcode or category. Paste a full shortcode with both colons for an exact shortcode match. Shortcodes in links and code stay literal. ActivityPub posts include the emoji declared in their visible body. Remote names and posts use their own emoji definitions, with images fetched through the site proxy.

In **Custom emoji** (`/admin/emojis`), admins can create, rename, reorder and delete categories. Open a category to add emoji. Select one or more emoji to move, disable or enable them, or search across all categories by shortcode or name. The picker follows the category order. Deleting a category moves its emoji to **Uncategorized**.

Only uploaded or imported emoji can be deleted. A selection containing a built-in emoji cannot be deleted.

To import artwork you may redistribute, provide an instance URL and its original shortcode, or a direct image URL and a local shortcode. Import goes through the configured proxy and stores a local copy. Use 1–32 case-sensitive ASCII letters, digits or underscores without colons. PNG, GIF and JPEG files can be up to 256 KiB and 512 × 512 pixels. Disabled or deleted emoji revert to shortcodes on the site. Other servers may retain copies. Active emoji are listed at `/api/v1/custom_emojis`.

The two built-in packs include 24 [Blobfox](https://volpeon.ink/emojis/blobfox/) emoji by Volpeon ([Apache 2.0](resource/themes/site/shared/static/blobfox-license.txt)) and 24 [Blobhaj](https://heatherhorns.com/emojis/) emoji by Heatherhorns ([CC BY-SA 4.0](resource/themes/site/shared/static/blobhaj-license.txt)). Try `:blobfoxwave:` or `:blobhaj_heart:`. The artwork is unmodified. Built-in emoji can be disabled and re-enabled. Startup preserves the image and category for each existing shortcode.

**Federated polls.** When the author federates, a public short post with a poll becomes an ActivityPub [`Question`](https://www.w3.org/TR/activitystreams-vocabulary/#dfn-question) with `oneOf` for single choice or `anyOf` for multiple choice. Polls with no deadline omit `endTime` and `closed`. Closing one manually sends an `Update` with the closing time and final tally. Local and remote votes share one tally. Public pages and follower updates show totals and keep voter identities private.

ActivityStreams sets no upper bound on the number of choices and requires no deadline. Solitudes supports 2–32 options for both local and incoming polls. For local polls, Solitudes counts Unicode grapheme clusters and uses [Mastodon’s duration limits](https://mastodon.social/api/v2/instance) for timed polls. One month is a fixed 2,629,746 seconds. Other servers may accept more options than they let their users publish. Some clients may have limited support for longer lists or polls without a deadline.

With ActivityPub enabled, readers can paste a public poll URL into **My account → Remote polls** to preview the question and vote. Opening the link only grants the current account access to that poll. It does not follow the author or grant access to other posts or messages. The poll author can see your Fediverse identity and choices.

Editors and administrators can select **Add poll** for any audience in **New Note**. Enter 2–32 distinct options of up to 50 characters each. You can remove the poll before publishing. Set a duration from 5 minutes to 1 month (default 24 hours) or choose **No deadline**. Close public polls in the editor and off-list polls in **Manage off-list posts**. With **Multiple choice**, each account counts once toward the number of voters and once per selected option.

You can also vote on remote polls. Solitudes queues a private reply to the poll author for each choice. Submission confirms local acceptance. The remote server decides whether to count the vote. Available results appear after submission or when the poll closes.

**Quoting a remote post**

Open **Quote** or **Request quote** on the timeline or the post’s detail page. The original must be public or unlisted and its author must allow you to quote it. If the server supplies no policy or the author restricts quoting, open **More** to see why the action is unavailable.

Write your post, choose its audience and select **Publish post**. Your text appears immediately. The original keeps its own visibility.

- **Public post** is the default. It appears in the blog’s short posts, feeds and public outbox. Edit or delete it in article management.
- **Unlisted** and **Followers and original author** stay out of public listings. View or withdraw them under **Manage off-list posts**. The latter audience includes the original author and followers whose approved follow remains active since publication. Rejection or revocation ends the original author’s additional access.

Solitudes sends a request to the original author. Once the site verifies the [quote authorization](https://w3id.org/fep/044f), the original appears inside your existing post. Select the account on the quote card to visit the author’s profile or **Original post** to read the quoted post. If the author declines, revokes permission or makes the original unavailable, your text stays visible to the audience you chose. Making your public post private withdraws it. Publishing it again requires a new authorization.

In **Federation settings → Who can quote my public posts**, allow anyone (the default), restrict approval to current followers, review each request or decline all requests. You can revoke individual approvals in **Notifications**. An authorization contains the identifiers of both posts. Editing the original keeps its identifier and authorization. Making it private or deleting it invalidates the authorization. Publishing it again does not restore old approvals.

**Inbox forwarding.** Solitudes supports [ActivityPub server-to-server forwarding](https://www.w3.org/TR/activitypub/#inbox-forwarding) for moderated public replies, edits, likes and boosts that directly reference a current local publication. The activity must explicitly address its owner's followers collection. Only the first delivery can trigger forwarding. Private messages, hidden replies and addresses found only inside an embedded post are excluded. On receipt of a forwarded public reply, Solitudes checks the followed server's signature and retrieves the original activity from the author's server. A server that does not expose that activity cannot be verified this way. Solitudes does not provide the ActivityPub client-to-server API or the Mastodon REST API.

## Themes

The three [site themes](#theme-previews) offer different ways to browse your writing. Cactus lists posts by date, Folio highlights a lead story, and Indie pairs a chronological stream with serif typography and Webmentions on each post.

Custom themes live in `resource/themes/{site,admin}/<name>/`, containing `metadata.json`, `screenshot.png`, `templates/`, `static/` and `translations/`. The metadata `id` must match the directory name; see [Cactus](resource/themes/site/cactus/metadata.json) for the format.

Custom admin themes must include navigation, templates and translations for both the personal workspace and site administration. Shared publishing templates use `{{.WorkspaceRoot}}` to choose `/account` or `/admin`. The server checks permissions for each route.

If your theme calls `noteTitle`, pass the title's origin as the second argument in `{{noteTitle .Title .GeneratedNoteTitle ($.Tr.T "date_format")}}`.

The three site themes, personal workspace and admin area share a browser preference for system (default), light or dark appearance. The `solitudes_theme` key keeps tabs on the same origin in sync. Cactus has one light and one dark palette and no colour-scheme setting. Folio additionally loads Tailwind 2 for utility classes in owner-written content, but its own layout does not depend on that request.

After changing a bundled site theme, regenerate its `screenshot.png` from the real templates:

```bash
SOLITUDES_CAPTURE_SITE_THEME=1 go test -tags 'e2e postgres_test' ./router -run TestCaptureSiteThemeScreenshots -count=1
```

Site themes share the permission-filtered `.Queries` interface; see [query definitions](router/template_queries.go) and built-in templates for usage. Only install trusted themes. Never bypass content filtering or apply `unsafe` to user input.

## Development and tests

Requires Go 1.26+, a C/C++ compiler and PostgreSQL 15+. Configure `data/conf.yml`, then run:

```bash
go build -o solitudes cmd/web/main.go
./solitudes init-admin --email you@example.com --nickname Administrator  # First installation only
./solitudes
```

Use a dedicated database for integration/browser tests, which start isolated services, a local SMTP catcher and temporary schemas:

```bash
go test ./...
export SOLITUDES_TEST_POSTGRES_DSN='postgres://postgres@127.0.0.1:5432/solitudes_test?sslmode=disable'
go test -p 2 -timeout 20m -tags postgres_test ./...

cd e2e
bun install --frozen-lockfile
bunx playwright install chromium
cd ..
go test -tags 'e2e postgres_test' ./router -run '^TestBrowserPollPublishing$' -count=1 -v -timeout 4m
go test -tags 'e2e postgres_test' ./router -run TestBrowserThemeMatrix -count=1 -v -timeout 20m
```

The standalone poll test uses the default admin theme and Indie to publish, search, embed, vote on and close polls in Chromium. PostgreSQL integration tests check voting controls and results before and after the deadline in all three site themes.

CI builds images after tests pass. The browser matrix covers core flows in every bundled site theme. WebAuthn uses a virtual authenticator. Real upstream OAuth providers and physical authenticators require separate testing.

## Credits and license

[Bleve](https://github.com/blevesearch/bleve) · [Lute](https://github.com/88250/lute) · [Vditor](https://github.com/Vanessa219/Vditor) · [Cactus](https://github.com/probberechts/hexo-theme-cactus)

[AGPL-3.0](LICENSE)


## Generative search and machine-readable content

- `/llms.txt` provides a site overview, navigation and a paginated public-content directory (50 entries per page). Follow “Next page” to discover older content. It is a discovery aid, not a ranking guarantee or an additional training/content license.
- Public articles and standalone pages advertise `/read/{articleID}/article.md` through HTML alternate links and HTTP `Link` headers. Stable IDs avoid article-slug collisions. Markdown includes the title, public author profile, publication/update timestamps, version and canonical original URL.
- Exports always use anonymous permissions, including requests from signed-in administrators. Restricted fragments, comments, historical revisions and author email addresses are excluded. Executable HTML, forms and embeds are removed; tables, code, images and captions remain static content.
- All exported outbound navigation links use `/r/go`, including reference links, autolinks and HTML anchors. External images remain media resources, not navigation links. The interstitial remains client-only: the server must not echo arbitrary request targets into HTML. Robots continues to disallow `/r/`, and the interstitial remains noindex. Source traversal through it requires JavaScript; this deliberate safety boundary takes precedence over agent convenience.
- Machine endpoints send `Cache-Control: no-store` and recheck public visibility on every request. Do not override this with CDN caching. Markdown points to the original using canonical and sends `noindex, follow` to avoid indexing a duplicate representation.
- Verify that CDN/WAF challenges do not block intended search crawlers. Search discovery, user-requested retrieval and model training are separate purposes; this feature does not change training permissions. Verify official crawler IP ranges rather than trusting User-Agent strings alone.

Prefer original experience, explicit conclusions and conditions, real software versions, verifiable evidence and references. Do not fabricate quotes, credentials, FAQs or freshness. An optional writing structure is “conclusion → environment/conditions → steps/evidence → limitations → sources”. Monitor a fixed set of real questions, recording the platform, cited URL, accuracy and useful visits. Crawls, mentions, citations and clicks are different metrics; passing technical tests does not establish AI-search inclusion.
