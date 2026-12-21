package router

import (
	"html"
	"log"
	"maps"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// Feeds include full articles. Home and archive lists only render short
// post bodies, so the other entries do not need an actor lookup.
func loadListMentionProfiles(db *gorm.DB, articles []model.Article, notesOnly bool) {
	var posts []*model.Article
	for i := range articles {
		if len(articles[i].FederationMentions) != 0 && (!notesOnly || articles[i].IsShortPost()) {
			posts = append(posts, &articles[i])
		}
	}
	loadMentionProfiles(db, posts...)
}

func loadMentionProfiles(db *gorm.DB, articles ...*model.Article) {
	profiles := make(map[string]string)
	var publications []*model.Article
	for _, a := range articles {
		a.MentionProfiles = nil
		if len(a.FederationMentions) == 0 || !federatesAsArticle(a) || !isFederated(&a.Author) {
			continue
		}
		publications = append(publications, a)
		for _, id := range a.FederationMentions {
			profiles[id] = ""
		}
	}
	if len(profiles) == 0 {
		return
	}

	// Reading a page never triggers WebFinger. If either local lookup fails,
	// leave the handle as written, just as for deleted or blocked actors.
	blocks, err := readFediverseBlocks(db)
	if err != nil {
		log.Printf("Loading article mention blocks: %v", err)
		return
	}
	var actors []model.RemoteActor
	if err := db.Select("id", "url").Where("id IN ?", slices.Collect(maps.Keys(profiles))).Find(&actors).Error; err != nil {
		log.Printf("Loading article mention profiles: %v", err)
		return
	}
	for _, actor := range actors {
		if validateFetchURL(actor.ID) == nil && allowedMentionActor(actor.ID, blocks) {
			profiles[actor.ID] = actorProfileURL(actor.ID, actor.URL)
		}
	}
	// Each revision keeps its own verified owner even when two posts use
	// the same handle for different accounts.
	for _, a := range publications {
		for handle, id := range a.FederationMentions {
			if profiles[id] == "" || handle == "" || !allowedMention(handle, blocks) || personalBlock(&a.Author, id) {
				continue
			}
			if a.MentionProfiles == nil {
				a.MentionProfiles = make(map[string]string)
			}
			a.MentionProfiles[handle] = profiles[id]
		}
	}
}

// An actor's advertised profile is optional. Keep the verified actor ID
// when the advertised link would take the reader to another origin.
func actorProfileURL(id, profile string) string {
	if sameHost(id, profile) {
		return profile
	}
	return id
}

func mentionLinks(profiles map[string]string, rendered string) string {
	if len(profiles) == 0 {
		return rendered
	}
	return replaceArticleMentions(rendered, func(text string) string {
		profile := profiles[strings.ToLower(text)]
		if profile == "" {
			return ""
		}
		return `<a class="mention" href="` + html.EscapeString(profile) + `" target="_blank" rel="noopener noreferrer">` + html.EscapeString(text) + `</a>`
	})
}
