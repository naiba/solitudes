package router

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
)

// Bound discovery for the entire save, including nonexistent handles.
const maxArticleMentions = 10

var articleHandle = regexp.MustCompile("@[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,63}@[a-zA-Z0-9-]+(?:[.][a-zA-Z0-9-]+)+(?::[0-9]+)?")

func standaloneHandle(text string, start, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(text[:start])
	after, _ := utf8.DecodeRuneInString(text[end:])
	// Exclude email addresses and URL paths even if Markdown did not link them.
	if start != 0 && !unicode.IsSpace(before) && !strings.ContainsRune("([{<\"'“‘（【「『，。！？：、；,;!?:", before) && !unicode.Is(unicode.Han, before) {
		return false
	}
	if strings.ContainsRune("@_/-", after) || strings.HasPrefix(text[end:], "..") {
		return false
	}
	return true
}

func linkArticleMentions(obj map[string]any, lookup func(string) string) {
	content, _ := obj["content"].(string)
	tags, _ := obj["tag"].([]any)
	cc := activitypub.IDs(obj["cc"])
	seen := map[string]string{}
	linked := replaceArticleMentions(content, func(text string) string {
		handle := strings.ToLower(text)
		actor, known := seen[handle]
		if !known {
			if len(seen) >= maxArticleMentions {
				return ""
			}
			actor = lookup(handle)
			seen[handle] = actor
		}
		if actor == "" {
			return ""
		}
		mention := fediverseMention{handle: handle, actor: actor}
		if !slices.Contains(cc, actor) {
			cc = append(cc, actor)
			tags = append(tags, mention.tag())
		}
		return mention.link()
	})
	if linked != content {
		obj["content"], obj["tag"], obj["cc"] = linked, tags, cc
	}
}

// Match text after audience filtering and Markdown rendering. Web pages and
// ActivityPub must agree about explicit links, code and hidden text. Only
// publication may use the callback to discover new accounts.
func replaceArticleMentions(content string, link func(string) string) string {
	if strings.Count(content, "@") < 2 {
		return content
	}
	return replaceRenderedHandles(content, articleHandle, standaloneHandle, link)
}

// Discovery and display must inspect the same text nodes. Never treat a
// destination, a code sample or an existing anchor as an addressee.
func replaceRenderedHandles(content string, pattern *regexp.Regexp, valid func(string, int, int) bool, link func(string) string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + content + "</body>"))
	if err != nil {
		return content
	}
	body := doc.Find("body")
	changed := false
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.ElementNode:
			switch n.Data {
			case "a", "code", "pre", "script", "style", "template", "textarea", "svg", "math", "noscript", "iframe", "figcaption":
				return
			}
			for _, attr := range n.Attr {
				if attr.Key == "hidden" {
					return
				}
			}
			for child := n.FirstChild; child != nil; {
				next := child.NextSibling
				walk(child)
				child = next
			}
		case html.TextNode:
			if !strings.Contains(n.Data, "@") {
				return
			}
			last := 0
			for _, loc := range pattern.FindAllStringIndex(n.Data, -1) {
				start, end := loc[0], loc[1]
				if !valid(n.Data, start, end) {
					continue
				}
				markup := link(n.Data[start:end])
				if markup == "" {
					continue
				}
				nodes, err := html.ParseFragment(strings.NewReader(markup), body.Get(0))
				if err != nil || len(nodes) == 0 {
					continue
				}
				if last < start {
					n.Parent.InsertBefore(&html.Node{Type: html.TextNode, Data: n.Data[last:start]}, n)
				}
				for _, link := range nodes {
					n.Parent.InsertBefore(link, n)
				}
				last = end
				changed = true
			}
			n.Data = n.Data[last:]
		}
	}
	walk(body.Get(0))
	if changed {
		if linked, err := body.Html(); err == nil {
			return linked
		}
	}
	return content
}

// Resolve new handles only during an explicit publication. An edit keeps
// the original actor identity even if the handle has since changed hands.
func prepareArticleMentions(article *model.Article, obj map[string]any, discover bool) (map[string]string, error) {
	raw := obj["content"].(string)
	prior := article.FederationMentions
	article.FederationMentions = nil
	if strings.Count(raw, "@") < 2 || (!discover && len(prior) == 0) {
		return nil, nil
	}
	blocks, err := loadFediverseBlockList()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	inboxes := map[string]string{}
	var storageErr error
	linkArticleMentions(obj, func(handle string) string {
		if storageErr != nil || !allowedMention(handle, blocks) {
			return ""
		}
		id := prior[handle]
		var actor *model.RemoteActor
		if id != "" {
			if !allowedMentionActor(id, blocks) {
				return ""
			}
			actor, storageErr = cachedRemoteActor(id)
		} else if discover {
			var fetchErr error
			job := model.ArticleMentionRetry{Handle: handle}
			actor, fetchErr, storageErr = discoverMention(ctx, &job, blocks)
			if retryDocumentFetch(fetchErr) {
				deferMention(article, job, fetchErr, time.Now())
			}
		}
		if actor == nil || storageErr != nil || slices.Contains(article.Author.BlockedActors, actor.ID) {
			return ""
		}
		if article.FederationMentions == nil {
			article.FederationMentions = map[string]string{}
		}
		article.FederationMentions[handle] = actor.ID
		inboxes[actor.ID] = actor.Inbox
		return actor.ID
	})
	return inboxes, storageErr
}

func allowedMention(handle string, blocks *fediverseBlockList) bool {
	_, host, _ := strings.Cut(handle[1:], "@")
	domain, port, hasPort := strings.Cut(host, ":")
	if hasPort {
		if num, err := strconv.ParseUint(port, 10, 16); err != nil || num == 0 {
			return false
		}
	}
	_, err := model.NormalizeBlockHost(domain)
	return err == nil && !blocks.host(domain) && !strings.EqualFold(domain, inboxHost(publicBaseURL()))
}

func allowedMentionActor(id string, blocks *fediverseBlockList) bool {
	return !blocks.actor(id) && !strings.EqualFold(inboxHost(publicBaseURL()), inboxHost(id))
}

// Keep remote unavailability distinct from a failed local write: a failed
// write must abort the save. Invalid documents leave the handle as text.
func discoverMention(ctx context.Context, job *model.ArticleMentionRetry, blocks *fediverseBlockList) (actor *model.RemoteActor, fetchErr, storageErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err, nil
	}
	handle := job.Handle
	user, host, _ := strings.Cut(handle[1:], "@")
	id, subject, err := webfingerActor(ctx, user, host)
	if err != nil {
		return nil, err, nil
	}
	if (subject != "" && !strings.EqualFold(subject, "acct:"+handle[1:])) ||
		(strings.HasPrefix(webfingerBase(host), "https://") && !strings.HasPrefix(id, "https://")) || !allowedMentionActor(id, blocks) {
		return nil, nil, nil
	}
	// An actor lookup can fail after WebFinger already named the owner.
	// Never send the old publication to a subsequent owner of this handle.
	if job.ActorID != "" && job.ActorID != id {
		return nil, nil, nil
	}
	job.ActorID = id
	// WebFinger must still confirm this handle. Reuse only a document we
	// verified here, while its exact cache revision and trusted inbox survive.
	cache := solitudes.System.Cache
	key := "verified-mention:" + id
	if cache != nil {
		if stamp, ok := cache.Get(key); ok {
			actor, err := cachedRemoteActor(id)
			if err != nil {
				return nil, nil, err
			}
			if actor != nil && stamp == actor.FetchedAt.UnixMicro() && strings.EqualFold(actor.PreferredUsername, user) {
				return actor, nil, nil
			}
		}
	}
	document, _, err := signedFetch(ctx, id)
	if err != nil {
		return nil, err, nil
	}
	if !actorTypes[document.Type()] || !strings.EqualFold(document.String("preferredUsername"), user) {
		return nil, nil, nil
	}
	stored, err := storeRemoteActorDocument(id, document)
	if err != nil {
		if egress.IsLocal(err) {
			return nil, nil, err
		}
		return nil, nil, nil
	}
	actor, err = cachedRemoteActor(id)
	if err != nil || actor == nil {
		return nil, nil, err
	}
	// A concurrent refresh or deletion can invalidate our verification.
	if actor.FetchedAt.UnixMicro() != stored.FetchedAt.UnixMicro() || !strings.EqualFold(actor.PreferredUsername, user) {
		return nil, nil, nil
	}
	if cache != nil {
		cache.Set(key, actor.FetchedAt.UnixMicro(), 10*time.Minute)
	}
	return actor, nil, err
}
