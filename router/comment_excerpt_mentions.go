package router

import (
	"strings"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/usercontent"
)

func loadCommentListMentions(db *gorm.DB, comments []model.Comment) error {
	mentions := newCommentMentionLookup()
	for i := range comments {
		mentions.include(comments[i].MentionTargets)
	}
	if err := mentions.load(db); err != nil {
		return err
	}
	for i := range comments {
		comments[i].MentionProfiles = mentions.profiles(comments[i].MentionTargets)
	}
	return nil
}

// A listing is often one link to the original comment. Keep display names
// inline, without introducing nested links or reinterpreting a name as Markdown.
func walkExcerptMentions(text string, profiles map[string]model.CommentMention, plain func(string), mention func(string, string)) {
	last := 0
	if len(profiles) > 0 && strings.Contains(text, "@") {
		for _, span := range commentHandlePattern.FindAllStringIndex(text, -1) {
			token := text[span[0]:span[1]]
			profile, ok := profiles[strings.ToLower(token)]
			if !ok || !completeCommentHandle(text, span[0], span[1]) {
				continue
			}
			plain(text[last:span[0]])
			mention(token, mentionLabel(profile.Name, token))
			last = span[1]
		}
	}
	plain(text[last:])
}

func walkCommentExcerpt(content string, markdown bool, profiles map[string]model.CommentMention, plain, prose func(string), mention func(string, string)) {
	visit := func(s string, literal bool) {
		if literal {
			plain(s)
			return
		}
		walkExcerptMentions(s, profiles, prose, mention)
	}
	if markdown {
		usercontent.WalkCommentText(content, visit)
	} else {
		visit(content, false)
	}
}

func commentSummaryText(content string, markdown bool, profiles map[string]model.CommentMention) string {
	if len(profiles) == 0 {
		return commentText(content, markdown)
	}
	var out strings.Builder
	plain := func(s string) { out.WriteString(s) }
	walkCommentExcerpt(content, markdown, profiles, plain, plain, func(_, label string) { plain(label) })
	return strings.Join(strings.Fields(out.String()), " ")
}
