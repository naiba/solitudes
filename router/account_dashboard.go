package router

import (
	"net/http"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

const dashboardPreviewLimit = 5

type personalOverview struct {
	Articles, Notes, Comments, Likes       int64
	Following, Followers, Requests, Quotes int64
	Recent                                 []model.Article  `gorm:"-"`
	Reading                                []readingPreview `gorm:"-"`
}

type readingPreview struct {
	ID, AuthorName, Label string
	ListedAt              time.Time
}

func accountPage(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	a := currentAccount(w, r)
	db := solitudes.System.DB.WithContext(r.Context())
	problems, err := loadDeliveryProblems(a.ID)
	if err != nil {
		return err
	}
	notices, err := readerNotifications(db, a)
	if err != nil {
		return err
	}
	var overview personalOverview
	if a.Role.CanPublish() {
		if err := overview.loadWriting(db, a); err != nil {
			return err
		}
	}
	if isFederated(a) {
		if err := overview.loadReading(db, a); err != nil {
			return err
		}
	}
	var quotes []model.QuoteGrant
	var nav pageNavigation
	if isReaderActor(a) {
		quotes, nav, err = quoteRequests(w, r, db, a)
		if err != nil {
			return err
		}
	}
	var question *remotePostView
	if id := queryValue(r, "poll"); id != "" && isReaderActor(a) {
		question, err = readerQuestion(r, a, id)
		if err != nil {
			return readerPollError(r, err)
		}
	}
	return renderPage(w, r, http.StatusOK, "admin/account", injectSiteData(w, r, viewData{
		"title": followingTr(r).T("personal_dashboard"), "noindex": true,
		"overview": overview, "delivery_problems": problems,
		"notices": notices[:min(dashboardPreviewLimit, len(notices))],
		"unread":  unreadNotifications(a, notices), "private_unread": privateUnreadCount(a),
		"reader_actor": isReaderActor(a), "reader_poll": question,
		"quotes": quotes, "quote_navigation": nav,
	}))
}

func (o *personalOverview) loadWriting(db *gorm.DB, a *model.Account) error {
	// Even an administrator sees only their own titles here. Never select
	// article bodies or use private visibility as a proxy for draft status.
	if err := db.Model(&model.Article{}).Where("author_id=?", a.ID).
		Select("count(*) FILTER (WHERE object_type='Article') AS articles, count(*) FILTER (WHERE object_type IN ('Note','Question')) AS notes").Scan(o).Error; err != nil {
		return err
	}
	if err := db.Select("id, title, slug, created_at, generated_note_title, visibility").Where("author_id=?", a.ID).Order("created_at DESC, id DESC").Limit(dashboardPreviewLimit).Find(&o.Recent).Error; err != nil {
		return err
	}
	if err := notificationReplies(db, a).Where("a.author_id=?", a.ID).Count(&o.Comments).Error; err != nil {
		return err
	}
	var local int64
	if err := localArticleLikes(db, a).Count(&local).Error; err != nil {
		return err
	}
	if err := notificationReactions(db, a).Where("webmentions.type='like'").Count(&o.Likes).Error; err != nil {
		return err
	}
	o.Likes += local
	return nil
}

func (o *personalOverview) loadReading(db *gorm.DB, a *model.Account) error {
	var err error
	o.Followers, err = fediverseFollowerCount(db.Statement.Context, a.ID)
	if err != nil {
		return err
	}
	if err := pendingFollowRequests(db, a).Count(&o.Requests).Error; err != nil {
		return err
	}
	if err := visibleQuoteRequests(db, a).Where("state='pending'").Count(&o.Quotes).Error; err != nil {
		return err
	}
	if err := db.Model(&model.FollowedSource{}).Where("account_id=? AND state IN ('active','failing')", a.ID).Count(&o.Following).Error; err != nil {
		return err
	}
	// Use the same grants and most recent arrival as the timeline. Keep
	// bodies, source URLs and titles behind a content warning out of the
	// preview. Opening the dashboard never acknowledges private messages.
	var rows []timelineRow
	if err := db.Raw(`SELECT p.id,p.author_name,p.title,p.summary,p.sensitive,
    CASE WHEN NOT p.sensitive AND coalesce(p.summary,'')='' THEN left(p.content, 2048) END AS content, page.listed_at
    FROM (`+timelineArrivals("f.account_id = ?")+` ORDER BY listed_at DESC, o.post_id DESC LIMIT ?) page
    JOIN remote_posts p ON p.id=page.post_id ORDER BY page.listed_at DESC,p.id DESC`, a.ID, dashboardPreviewLimit).Scan(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		label := clipText(row.Summary, 80)
		if label == "" && !row.Sensitive {
			label = remotePostLabel(&row.RemotePost)
		}
		o.Reading = append(o.Reading, readingPreview{row.ID, row.AuthorName, label, row.ListedAt})
	}
	return nil
}
