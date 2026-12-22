package router

import (
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// A cached profile is not evidence that its owner may be suggested. Search
// outside this article only in public discussions or the viewer's own contacts.
// Keep stable identity keys: local account UUIDs and remote actor URLs, just
// like mention_targets. Never infer a relationship from text or a display name.
var commentMentionContacts = `WITH RECURSIVE discussion_articles AS (
	SELECT id, author_id, visibility FROM articles
	WHERE id = @article OR (visibility IN ('public','') AND (author_id = @viewer OR id IN (
		SELECT article_id FROM comments WHERE account_id = @viewer
		   OR (@remote AND @query <> '' AND source = 'activitypub')
	)))
), ` + model.ArticleDiscussionCTE + `, participants AS (
	SELECT c.id, c.account_id, c.created_at, c.remote_author_url, c.mention_targets,
	       a.visibility IN ('public','') AS public_article, coalesce(c.article_id = @article, false) AS here,
	       a.author_id = @viewer OR parent.account_id = @viewer AS responding,
	       CASE WHEN c.reply_to IS NULL THEN a.author_id::text
	            WHEN parent.source = '' THEN parent.account_id::text
	            WHEN parent.source = 'activitypub' AND parent.account_id IS NULL THEN parent.remote_author_url END AS addressed
	FROM visible_comments v JOIN comments c ON c.id = v.id JOIN discussion_articles a ON a.id = v.article_id
	LEFT JOIN comments parent ON parent.id = c.reply_to
	WHERE (c.source = '' AND c.account_id IS NOT NULL) OR
	      (@remote AND c.source = 'activitypub' AND c.account_id IS NULL)
), events(target, priority, happened_at, replying) AS (
	SELECT CAST(@author AS text), 1, NULL::timestamptz, false
	UNION ALL
	SELECT coalesce(account_id::text, remote_author_url),
	       CASE WHEN here THEN 2 WHEN responding THEN 3 ELSE 6 END, created_at, here AND id = @reply
	FROM participants WHERE account_id IS DISTINCT FROM @viewer
	  AND (here OR responding OR (@query <> '' AND account_id IS NULL))
	UNION ALL
	SELECT addressed, 3, created_at, false FROM participants WHERE account_id = @viewer AND NOT here
	UNION ALL
	SELECT mentioned.value, 3, d.created_at, false
	FROM participants d CROSS JOIN LATERAL jsonb_each_text(d.mention_targets) mentioned
	WHERE d.account_id = @viewer AND d.public_article AND jsonb_typeof(d.mention_targets) = 'object'
	UNION ALL
	SELECT target, 4, created_at, false FROM followed_sources
	WHERE @publisher AND account_id = @viewer AND kind = 'fediverse' AND state = 'active'
	UNION ALL
	SELECT actor_id, 5, created_at, false FROM fediverse_followers
	WHERE @publisher AND account_id = @viewer AND NOT pending
	UNION ALL
	SELECT p.author_id, 3, r.received_at, false
	FROM remote_post_recipients r JOIN remote_posts p ON p.id = r.post_id
	WHERE @publisher AND r.account_id = @viewer AND NOT r.held_as_spam AND p.kind = 'fediverse'
	  AND (r.mentioned OR r.public_mention) AND (NOT r.public_mention OR p.visibility IN ('public','unlisted'))
	  AND p.deleted_at IS NULL AND NOT ` + hiddenPostBranch("p.id") + `
), contacts AS (
	SELECT target, min(priority) AS priority, bool_or(replying) AS replying, bool_or(priority = 4) AS following,
	       coalesce(max(happened_at) FILTER (WHERE priority = 2),
	                max(happened_at) FILTER (WHERE priority = 3), max(happened_at)) AS latest
	FROM events WHERE target <> '' GROUP BY target
)`

// A bare @ is not a directory listing. Typed text is literal (including %
// and _), and the two parts of a qualified address must match independently.
const commentMentionProfiles = `, profiles AS (
	SELECT a.id::text, a.username, a.nickname AS name, '' AS host, '' AS inbox, '' AS shared_inbox, '' AS icon,
	       c.priority, c.latest, c.replying, c.following
	FROM accounts a LEFT JOIN contacts c ON c.target = a.id::text
	WHERE @local AND NOT @qualified AND (@query <> '' OR c.target IS NOT NULL)
	  AND ` + listedReaderCondition + ` AND a.id <> @viewer AND a.username <> ''
	  AND NOT coalesce(@viewerActor = ANY(a.blocked_actors), false)
	UNION ALL
	SELECT r.id, r.preferred_username, coalesce(r.name, ''), split_part(r.id, '/', 3), r.inbox,
	       coalesce(r.shared_inbox, ''), coalesce(r.icon, ''),
	       c.priority, c.latest, c.replying, c.following
	FROM remote_actors r JOIN contacts c ON c.target = r.id
	WHERE @remote AND r.preferred_username <> '' AND r.inbox <> '' AND split_part(r.id, '/', 3) <> ''
)`

// All account pickers use the same literal matches. Their permission checks
// and the set of profiles to rank differ between publishing and messaging.
const accountMatches = `, matches AS (
	SELECT *, CASE
		WHEN @query = '' THEN 0
		WHEN @qualified THEN CASE
			WHEN lower(username) = @user AND lower(host) = @domain THEN 0
			WHEN @user <> '' AND starts_with(lower(username), @user) AND starts_with(lower(host), @domain) THEN 3 END
		WHEN lower(username) = @query THEN CASE WHEN host = '' THEN 0 ELSE 1 END
		WHEN lower(name) = @query THEN 2
		WHEN starts_with(lower(username), @query) THEN 3
		WHEN starts_with(lower(name), @query) THEN 4
		WHEN strpos(lower(name), @query) > 0 THEN 5
		WHEN starts_with(lower(host), @query) THEN 6
	END AS quality FROM profiles
)`

const rankedMentions = `
SELECT id, username, name, host, inbox, shared_inbox, icon,
       CASE WHEN priority = 1 THEN 'author' WHEN priority = 2 THEN 'participant' WHEN following THEN 'following' ELSE '' END
FROM matches WHERE quality IS NOT NULL
ORDER BY quality, replying DESC NULLS LAST, priority, latest DESC NULLS LAST, lower(username), lower(host), id`

func accountMatchParameters(account *model.Account, query string) map[string]any {
	user, domain, qualified := strings.Cut(query, "@")
	return map[string]any{"viewer": account.ID, "query": query, "user": user, "domain": domain, "qualified": qualified}
}

// A publisher without an article context can mention remote accounts only.
func (result *commentMentionResults) search(db *gorm.DB, account *model.Account, article *model.Article, query string, reply uuid.UUID) error {
	args := accountMatchParameters(account, query)
	args["viewerActor"], args["reply"] = actorID(account.ID), reply
	args["local"], args["remote"], args["publisher"] = article != nil, result.Remote, result.Remote && isFederated(account)
	var author model.Account
	args["author"], args["article"] = nil, nil
	if article != nil {
		args["author"], args["article"] = article.AuthorID, article.ID
		author = article.Author
	}
	blocks, err := commentMentionBlocks(db, account, &author)
	if err != nil {
		return err
	}
	rows, err := db.Raw(commentMentionContacts+commentMentionProfiles+accountMatches+rankedMentions, args).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	// Count only usable, distinct handles. A run of blocked or obsolete
	// matches must not crowd out the next eligible account.
	seen := make(map[string]bool)
	for len(result.Candidates) < maxRecipientSuggestions && rows.Next() {
		var actor model.RemoteActor
		var host, role string
		if err := rows.Scan(&actor.ID, &actor.PreferredUsername, &actor.Name, &host, &actor.Inbox, &actor.SharedInbox, &actor.Icon, &role); err != nil {
			return err
		}
		var candidate commentMentionCandidate
		if host == "" {
			if !usernamePattern.MatchString(actor.PreferredUsername) || blocks.actor(actorID(actor.ID)) {
				continue
			}
			candidate = commentMentionCandidate{Handle: "@" + actor.PreferredUsername, Name: firstNonEmpty(actor.Name, actor.PreferredUsername), Avatar: avatarPNG(actor.ID)}
		} else {
			remote := remoteCommentCandidate(&actor, remoteHandle(&actor), blocks)
			if remote == nil {
				continue
			}
			candidate = *remote
		}
		key := strings.ToLower(candidate.Handle)
		if !seen[key] {
			seen[key] = true
			candidate.Role = role
			result.Candidates = append(result.Candidates, candidate)
		}
	}
	return rows.Err()
}
