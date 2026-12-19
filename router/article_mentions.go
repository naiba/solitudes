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
	if start != 0 && !unicode.IsSpace(before) && !strings.ContainsRune("([{<\"'“‘（【「『，。！？：、", before) && !unicode.Is(unicode.Han, before) {
		return false
	}
	if strings.ContainsRune("@_/-", after) || strings.HasPrefix(text[end:], "..") {
		return false
	}
	return true
}

// Match only text in the anonymous HTML. A raw Markdown scan would contact
// servers named inside restricted fragments, link destinations and code.
// Reuse this walk when rebuilding a queued delivery or serving the object.
func linkArticleMentions(obj map[string]any, lookup func(string) string) {
	content, _ := obj["content"].(string)
	if strings.Count(content, "@") < 2 {
		return
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + content + "</body>"))
	if err != nil {
		return
	}
	body := doc.Find("body")
	tags, _ := obj["tag"].([]any)
	cc := activitypub.IDs(obj["cc"])
	seen := map[string]string{}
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
			for _, loc := range articleHandle.FindAllStringIndex(n.Data, -1) {
				start, end := loc[0], loc[1]
				if !standaloneHandle(n.Data, start, end) {
					continue
				}
				handle := strings.ToLower(n.Data[start:end])
				actor, known := seen[handle]
				if !known {
					if len(seen) >= maxArticleMentions {
						continue
					}
					actor = lookup(handle)
					seen[handle] = actor
				}
				if actor == "" {
					continue
				}
				mention := fediverseMention{handle: handle, actor: actor}
				if !slices.Contains(cc, actor) {
					cc = append(cc, actor)
					tags = append(tags, mention.tag())
				}
				if last < start {
					n.Parent.InsertBefore(&html.Node{Type: html.TextNode, Data: n.Data[last:start]}, n)
				}
				nodes, _ := html.ParseFragment(strings.NewReader(mention.link()), body.Get(0))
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
			obj["content"], obj["tag"], obj["cc"] = linked, tags, cc
		}
	}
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
	localHost := inboxHost(publicBaseURL())
	var storageErr error
	linkArticleMentions(obj, func(handle string) string {
		if storageErr != nil {
			return ""
		}
		user, host, _ := strings.Cut(handle[1:], "@")
		domain, port, hasPort := strings.Cut(host, ":")
		if hasPort {
			if num, err := strconv.ParseUint(port, 10, 16); err != nil || num == 0 {
				return ""
			}
		}
		if _, err := model.NormalizeBlockHost(domain); err != nil || blocks.host(domain) || strings.EqualFold(domain, localHost) {
			return ""
		}
		id := prior[handle]
		if id == "" {
			if !discover || ctx.Err() != nil {
				return ""
			}
			// A typed mention must not silently follow a different canonical
			// account or an insecure actor URL returned by an HTTPS server.
			var subject string
			id, subject, err = webfingerActor(ctx, user, host)
			if err != nil || (subject != "" && !strings.EqualFold(subject, "acct:"+handle[1:])) ||
				(strings.HasPrefix(webfingerBase(host), "https://") && !strings.HasPrefix(id, "https://")) {
				return ""
			}
		}
		if blocks.actor(id) || strings.EqualFold(localHost, inboxHost(id)) {
			return ""
		}
		if prior[handle] == "" {
			// WebFinger may delegate to a different server. Verify the actor at
			// its own origin before accepting a personal inbox or identifying it.
			document, _, err := signedFetch(ctx, id)
			if err != nil || !actorTypes[document.Type()] || !strings.EqualFold(document.String("preferredUsername"), user) {
				return ""
			}
			if _, err := storeRemoteActorDocument(id, document); err != nil {
				// A failed local write must abort the save. Invalid remote
				// data leaves this handle as plain text.
				if egress.IsLocal(err) {
					storageErr = err
				}
				return ""
			}
		}
		actor, err := cachedRemoteActor(id)
		if err != nil {
			storageErr = err
			return ""
		}
		if actor == nil {
			return ""
		}
		if article.FederationMentions == nil {
			article.FederationMentions = map[string]string{}
		}
		article.FederationMentions[handle] = id
		inboxes[id] = actor.Inbox
		return id
	})
	return inboxes, storageErr
}
