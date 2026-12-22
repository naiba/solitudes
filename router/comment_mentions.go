package router

import (
	"context"
	"html"
	"html/template"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// Try the whole federated address before a local name. A malformed or
// incomplete domain must never turn @name@host into a notice for @name.
var commentHandlePattern = regexp.MustCompile(articleHandle.String() + `|@[a-zA-Z0-9_]+`)

func completeCommentHandle(text string, start, end int) bool {
	if !standaloneHandle(text, start, end) || end-start > maxCommentMentionLength {
		return false
	}
	rest := text[end:]
	if len(rest) > 1 && rest[0] == '.' && (rest[1] >= 'a' && rest[1] <= 'z' || rest[1] >= 'A' && rest[1] <= 'Z' || rest[1] >= '0' && rest[1] <= '9') {
		return false
	}
	return true
}

func commentHandles(cm *model.Comment) []string {
	if cm.Source != "" || !strings.Contains(cm.Content, "@") {
		return nil
	}
	var handles []string
	replaceRenderedHandles(fediverseCommentContent(cm), commentHandlePattern, completeCommentHandle, func(text string) string {
		if len(handles) < maxArticleMentions {
			if handle := strings.ToLower(text); !slices.Contains(handles, handle) {
				handles = append(handles, handle)
			}
		}
		return ""
	})
	return handles
}

// Resolve only submitted text, before opening the save transaction. A
// suggestion is neither proof of identity nor authorization to deliver.
func prepareCommentMentions(ctx context.Context, cm *model.Comment, article *model.Article) error {
	previous := cm.MentionTargets
	cm.MentionTargets = nil
	handles := commentHandles(cm)
	if len(handles) == 0 || cm.Private || !article.Public() {
		return nil
	}
	db := solitudes.System.DB.WithContext(ctx)
	localNames := make(map[string][]string)
	var remote []string
	for _, handle := range handles {
		name, host, qualified := strings.Cut(handle[1:], "@")
		if qualified && !strings.EqualFold(host, siteHost()) {
			remote = append(remote, handle)
		} else if usernamePattern.MatchString(name) {
			localNames[name] = append(localNames[name], handle)
		}
	}
	targets := make(map[string]string)
	if len(localNames) != 0 {
		var locals []model.Account
		if err := eligibleReaders(db).Select("id,username,blocked_actors").Where("username IN ?", slices.Collect(maps.Keys(localNames))).Find(&locals).Error; err != nil {
			return err
		}
		for i := range locals {
			a := &locals[i]
			if personalBlock(a, actorID(cm.Account.ID)) || personalBlock(cm.Account, actorID(a.ID)) || personalBlock(&article.Author, actorID(a.ID)) || slices.Contains(cm.Account.MutedActors, actorID(a.ID)) {
				continue
			}
			for _, handle := range localNames[*a.Username] {
				targets[handle] = a.ID
			}
		}
	}
	// Held and local-only comments never cause an outbound lookup. Moderation
	// can restore a pinned audience, not discover a new one from an old draft.
	if len(remote) != 0 && !cm.IsSpam && !cm.LocalOnly && canMentionRemoteInArticle(cm.Account, article) {
		blocks, err := commentMentionBlocks(db, cm.Account, &article.Author)
		if err != nil {
			return err
		}
		budget, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		for _, handle := range remote {
			if !validCommentMentionHandle(handle, blocks) {
				continue
			}
			if id := previous[handle]; id != "" {
				if allowedMentionActor(id, blocks) {
					targets[handle] = id
				}
				continue
			}
			if budget.Err() != nil || !allowFollowLookup(cm.Account.ID, time.Now()) {
				break
			}
			actor, _, err := discoverMention(budget, &model.ArticleMentionRetry{Handle: handle}, blocks)
			if err != nil {
				return err
			}
			if actor != nil && remoteCommentCandidate(actor, handle, blocks) != nil {
				targets[handle] = actor.ID
			}
		}
	}
	if len(targets) != 0 {
		cm.MentionTargets = targets
	}
	return nil
}

func commentHandle(cm model.Comment) string {
	if cm.Account != nil && !cm.Account.DirectoryHidden && cm.Account.DisabledAt == nil && cm.Account.Username != nil && usernamePattern.MatchString(*cm.Account.Username) {
		return "@" + *cm.Account.Username
	}
	return cm.RemoteHandle
}

// Collect pinned identities across a visible page. Excerpts only need the
// targets in their row, while the full discussion also has reply buttons.
type commentMentionLookup struct {
	local  map[string]model.CommentMention
	remote map[string]model.RemoteActor
	blocks *fediverseBlockList
}

func newCommentMentionLookup() *commentMentionLookup {
	return &commentMentionLookup{local: make(map[string]model.CommentMention), remote: make(map[string]model.RemoteActor)}
}

func (m *commentMentionLookup) include(targets map[string]string) {
	for _, id := range targets {
		if _, err := uuid.Parse(id); err == nil {
			m.local[id] = model.CommentMention{}
		} else {
			m.remote[id] = model.RemoteActor{}
		}
	}
}

func (m *commentMentionLookup) load(db *gorm.DB) error {
	if len(m.local) > 0 {
		var users []model.Account
		if err := eligibleReaders(db).Select("id,username,nickname").Where("id IN ?", slices.Collect(maps.Keys(m.local))).Find(&users).Error; err != nil {
			return err
		}
		for i := range users {
			m.local[users[i].ID] = model.CommentMention{Name: users[i].Nickname, URL: profilePath(&users[i])}
		}
	}
	if len(m.remote) > 0 {
		blocks, err := readFediverseBlocks(db)
		if err != nil {
			return err
		}
		m.blocks = blocks
		var actors []model.RemoteActor
		if err := db.Select("id,url,preferred_username,name").Where("id IN ?", slices.Collect(maps.Keys(m.remote))).Find(&actors).Error; err != nil {
			return err
		}
		for _, actor := range actors {
			if allowedMentionActor(actor.ID, blocks) && validateFetchURL(actor.ID) == nil {
				m.remote[actor.ID] = actor
			}
		}
	}
	return nil
}

func (m *commentMentionLookup) profiles(targets map[string]string) map[string]model.CommentMention {
	var profiles map[string]model.CommentMention
	for handle, id := range targets {
		profile := m.local[id]
		if a := m.remote[id]; a.ID != "" && validCommentMentionHandle(handle, m.blocks) {
			profile = model.CommentMention{Name: remoteDisplayName(&a), URL: externalLink(actorProfileURL(a.ID, a.URL))}
		}
		if profile.URL != "" {
			if profiles == nil {
				profiles = make(map[string]model.CommentMention)
			}
			profiles[handle] = profile
		}
	}
	return profiles
}

func loadCommentMentionProfiles(db *gorm.DB, comments []*model.Comment) error {
	mentions := newCommentMentionLookup()
	for _, cm := range comments {
		mentions.include(cm.MentionTargets)
		if cm.RemoteAuthorURL != "" {
			mentions.remote[cm.RemoteAuthorURL] = model.RemoteActor{}
		}
		if cm.ReplyRemoteActor != "" {
			mentions.remote[cm.ReplyRemoteActor] = model.RemoteActor{}
		}
	}
	if err := mentions.load(db); err != nil {
		return err
	}
	for _, cm := range comments {
		cm.MentionProfiles = mentions.profiles(cm.MentionTargets)
		cm.RemoteHandle = ""
		if a := mentions.remote[cm.RemoteAuthorURL]; a.ID != "" {
			if handle := remoteHandle(&a); validCommentMentionHandle(handle, mentions.blocks) {
				cm.RemoteHandle = handle
			}
		}
		if a := mentions.remote[cm.ReplyRemoteActor]; a.ID != "" {
			if handle := remoteHandle(&a); validCommentMentionHandle(handle, mentions.blocks) {
				cm.ReplyHandle = handle
			}
		}
	}
	return nil
}

// Replies to followed posts have their own conversation rather than an
// article, but use the same inline link and the visible parent's name.
func conversationBody(entry conversationEntry) template.HTML {
	cm := entry.Comment
	body := displayedComment(cm.Content, cm.Markdown, cm.Source, cm.RemoteEmojis)
	if cm.ReplyTo == nil || entry.ParentName == "" {
		return body
	}
	return (inlineReply{url: "#comment-" + *cm.ReplyTo, name: entry.ParentName}).render(body, nil, nil, "")
}

// Only the display label changes. The public handle stays in the title,
// the submitted Markdown and the federation snapshot, even after a rename.
func mentionLabel(name, handle string) string {
	if strings.TrimSpace(name) == "" {
		return handle
	}
	return "@" + strings.TrimLeft(strings.TrimSpace(name), "@")
}

func displayedArticleComment(cm model.Comment, missingName ...string) template.HTML {
	var body template.HTML
	if cm.Markdown {
		body = displayedComment(cm.Content, true, cm.Source, cm.RemoteEmojis)
	} else {
		body = displayedPlainComment(cm.Content, cm.Source, cm.RemoteEmojis)
	}
	parent, name := derefOrEmpty(cm.ReplyTo), cm.ReplyAuthor
	if cm.WebmentionID != nil && cm.BlogSource != "" {
		parent, name = *cm.WebmentionID, cm.WebmentionAuthor
	}
	if parent == "" && len(cm.MentionProfiles) == 0 {
		return body
	}
	var parentLink string
	if parent != "" && cm.Article != nil {
		parentLink = publishedArticleCommentPath(cm.Article, parent)
	}
	if name == "" && len(missingName) > 0 {
		name = missingName[0]
	}
	reply := inlineReply{url: parentLink, name: name, handle: cm.ReplyHandle}
	return reply.render(body, cm.MentionProfiles, cm.MentionTargets, firstNonEmpty(cm.ReplyAccountID, cm.ReplyRemoteActor))
}

type inlineReply struct{ url, name, handle string }

// Prefer an explicit mention of the actual parent. A reply without a
// mention (including old comments and blog replies) still has a jump link,
// but its visual prefix is not an additional addressed recipient.
func (reply inlineReply) render(body template.HTML, profiles map[string]model.CommentMention, targets map[string]string, parentIdentity string) template.HTML {
	text := string(body)
	shown := false
	link := func(handle string) string {
		shown = true
		return `<a class="mention discussion-parent" data-testid="comment-parent-link" href="` + html.EscapeString(reply.url) + `" title="` + html.EscapeString(handle) + `">` + html.EscapeString(mentionLabel(reply.name, handle)) + `</a>`
	}
	if strings.Contains(text, "@") {
		text = replaceRenderedHandles(text, commentHandlePattern, completeCommentHandle, func(token string) string {
			key := strings.ToLower(token)
			id := targets[key]
			if reply.url != "" && ((id != "" && id == parentIdentity) || (id == "" && strings.EqualFold(token, reply.handle))) {
				if !shown {
					return link(token)
				}
			}
			profile := profiles[key]
			if profile.URL == "" {
				return ""
			}
			return `<a class="mention" href="` + html.EscapeString(profile.URL) + `" title="` + html.EscapeString(token) + `" rel="nofollow ugc noopener noreferrer">` + html.EscapeString(mentionLabel(profile.Name, token)) + `</a>`
		})
	}
	if !shown && reply.url != "" {
		// Older editors prefixed a nickname rather than an account. Only
		// consume an exact first salutation, not arbitrary matching prose.
		paragraph, rest := "", text
		if strings.HasPrefix(text, "<p>") {
			paragraph, rest = "<p>", text[3:]
		}
		label := mentionLabel(reply.name, reply.handle)
		if label != "" {
			rest = strings.TrimPrefix(rest, html.EscapeString(label)+" ")
		}
		text = paragraph + link(firstNonEmpty(reply.handle, label)) + " " + rest
	}
	return template.HTML(text)
}

func linkFederatedCommentMentions(cm *model.Comment, article *model.Article, obj map[string]any) error {
	if len(cm.MentionTargets) == 0 || cm.Source != "" || cm.Private {
		return nil
	}
	db := solitudes.System.DB
	blocks, err := commentMentionBlocks(db, cm.Account, &article.Author)
	if err != nil {
		return err
	}
	var ids []string
	mentions := make(map[string]fediverseMention)
	for handle, id := range cm.MentionTargets {
		if _, err := uuid.Parse(id); err == nil {
			ids = append(ids, id)
		} else if validCommentMentionHandle(handle, blocks) && allowedMentionActor(id, blocks) && validateFetchURL(id) == nil {
			mentions[handle] = fediverseMention{actor: id, handle: handle}
		}
	}
	if len(ids) > 0 {
		var accounts []model.Account
		if err := eligibleReaders(db).Select("id, username, role, reader_identity, email_verified_at, federation_paused_at, blocked_actors").Where("id IN ?", ids).Find(&accounts).Error; err != nil {
			return err
		}
		for i := range accounts {
			a := &accounts[i]
			if !hasActorIdentity(a) || a.FederationPausedAt != nil || personalBlock(a, actorID(cm.Account.ID)) || blocks.actor(actorID(a.ID)) {
				continue
			}
			for handle, id := range cm.MentionTargets {
				if id == a.ID {
					mentions[handle] = fediverseMention{actor: actorID(id), handle: fediverseHandle(a), page: profileURL(a)}
				}
			}
		}
	}
	cc := obj["cc"].([]string)
	tags, _ := obj["tag"].([]any)
	seen := make(map[string]bool)
	for _, tag := range tags {
		seen[activitypub.ID(tag)] = true
	}
	obj["content"] = replaceRenderedHandles(obj["content"].(string), commentHandlePattern, completeCommentHandle, func(text string) string {
		m, ok := mentions[strings.ToLower(text)]
		if !ok {
			return ""
		}
		if !seen[m.actor] {
			seen[m.actor] = true
			tags = append(tags, m.tag())
			if !slices.Contains(cc, m.actor) {
				cc = append(cc, m.actor)
			}
		}
		return m.link()
	})
	if len(tags) > 0 {
		obj["tag"], obj["cc"] = tags, cc
	}
	return nil
}

// A remote reply is moderated as a comment, not duplicated in the private
// inbox. Only explicit Mention tags for visible local addressees count.
// Neither the rendered nickname nor arbitrary HTML can authorize a notice.
func addressedCommentMentions(db *gorm.DB, note activitypub.Object, sender string) (map[string]string, error) {
	tags, ok := note["tag"].([]any)
	if !ok {
		tags = []any{note["tag"]}
	}
	audience := append(activitypub.IDs(note["to"]), activitypub.IDs(note["cc"])...)
	var ids []string
	for _, tag := range tags {
		mention := activitypub.Object{"tag": tag}.Embedded("tag")
		if mention.Type() != "Mention" {
			continue
		}
		actor := activitypub.ID(mention["href"])
		id, local := strings.CutPrefix(actor, actorID(""))
		if !local || len(id) != 36 || !slices.Contains(audience, actor) || slices.Contains(ids, id) {
			continue
		}
		if parsed, err := uuid.Parse(id); err == nil && parsed.String() == id {
			ids = append(ids, id)
			if len(ids) == maxArticleMentions {
				break
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var users []model.Account
	if err := eligibleReaders(db).Select("id,username,reader_identity,role,email_verified_at,federation_paused_at,blocked_actors,muted_actors").Where("id IN ?", ids).Find(&users).Error; err != nil {
		return nil, err
	}
	targets := make(map[string]string)
	for i := range users {
		a := &users[i]
		if hasFederatedIdentity(a) && a.FederationPausedAt == nil && !personalBlock(a, sender) && !slices.Contains(a.MutedActors, sender) {
			targets["@"+*a.Username] = a.ID
		}
	}
	return targets, nil
}
