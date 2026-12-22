package router

import (
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

const connectionPageSize = 20

func publicFollowLists(a *model.Account) bool {
	return a.PublicFollows && isFederated(a) && a.FederationPausedAt == nil
}

func acceptedFollowers(db *gorm.DB, accountID string) *gorm.DB {
	return db.Model(&model.FediverseFollower{}).Where("fediverse_followers.account_id = ? AND NOT pending", accountID)
}

// A failing poll does not unsubscribe the reader. Only the HTML list includes
// feeds: ActivityPub following collections must contain actor IDs.
func followedSources(db *gorm.DB, accountID string) *gorm.DB {
	return db.Model(&model.FollowedSource{}).Where("account_id = ?", accountID).
		Where("(kind = ? AND state = ?) OR (kind = ? AND state IN (?, ?))",
			model.FollowKindFediverse, model.FollowStateActive, model.FollowKindFeed, model.FollowStateActive, model.FollowStateFailing)
}

type profileConnections struct {
	Public               bool
	Following, Followers string
	Tab                  string
	Entries              []profileConnection
	Navigation           pageNavigation
}

type profileConnection struct {
	Name, Handle, URL, Icon string
	Feed                    bool
	CreatedAt               time.Time
	Actions                 *connectionActions
}

func loadProfileConnections(w http.ResponseWriter, r *http.Request, account *model.Account) (*profileConnections, error) {
	tab := queryValue(r, "tab")
	if tab != "following" && tab != "followers" {
		tab = ""
	}
	public := publicFollowLists(account)
	if tab != "" && !public {
		return nil, newHTTPError(http.StatusNotFound)
	}
	if !isFederated(account) {
		return nil, nil
	}
	db := solitudes.System.DB.WithContext(r.Context())
	lists := &profileConnections{Public: public, Tab: tab}
	// Count failures must not turn into zeroes or take the profile offline.
	var following int64
	if err := followedSources(db, account.ID).Count(&following).Error; err != nil {
		if tab == "following" {
			return nil, err
		}
		log.Printf("count profile following: %v", err)
	} else {
		lists.Following = strconv.FormatInt(following, 10)
	}
	followers, err := fediverseFollowerCount(r.Context(), account.ID)
	if err != nil {
		if tab == "followers" {
			return nil, err
		}
		log.Printf("count profile followers: %v", err)
	} else {
		lists.Followers = strconv.FormatInt(followers, 10)
	}
	if tab == "" {
		return lists, nil
	}
	page, err := listPage(queryValue(r, "page"))
	if err != nil {
		return nil, err
	}
	total := followers
	if tab == "following" {
		total = following
		lists.Entries, err = profileFollowingPage(db, account.ID, page)
	} else {
		lists.Entries, err = profileFollowersPage(db, account, page, false)
	}
	lists.Navigation = countedNavigation(w, r, "page", page, total, connectionPageSize, "")
	return lists, err
}

func profileFollowersPage(db *gorm.DB, account *model.Account, page int, personal bool) ([]profileConnection, error) {
	var rows []struct {
		ActorID, PreferredUsername, Name, URL, Icon string
		CreatedAt                                   time.Time
		FollowID, SourceID, SourceFollow, State     string
	}
	q := acceptedFollowers(db, account.ID).
		Joins("LEFT JOIN remote_actors r ON r.id = fediverse_followers.actor_id")
	fields := "fediverse_followers.actor_id, fediverse_followers.created_at, r.preferred_username, r.name, r.url, r.icon"
	if personal {
		// Never send the owner's outgoing requests or mute settings to the public profile.
		q = q.Joins("LEFT JOIN followed_sources s ON s.account_id = fediverse_followers.account_id AND s.kind = ? AND s.target = fediverse_followers.actor_id", model.FollowKindFediverse)
		fields += ", fediverse_followers.follow_id, s.id AS source_id, s.follow_activity_id AS source_follow, s.state"
	}
	err := q.Select(fields).Order("fediverse_followers.created_at DESC, fediverse_followers.actor_id").
		Offset((page - 1) * connectionPageSize).Limit(connectionPageSize).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	entries := make([]profileConnection, 0, len(rows))
	for _, row := range rows {
		handle := remoteHandle(&model.RemoteActor{ID: row.ActorID, PreferredUsername: row.PreferredUsername})
		entry := actorConnection(row.ActorID, row.Name, handle, row.URL, row.Icon)
		entry.CreatedAt = row.CreatedAt
		if personal {
			entry.Actions = &connectionActions{
				ActorID: row.ActorID, Name: entry.Name, FollowID: row.FollowID,
				SourceID: row.SourceID, SourceFollow: row.SourceFollow, State: row.State,
				Mutual: row.State == model.FollowStateActive, Muted: slices.Contains(account.MutedActors, row.ActorID),
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func profileFollowingPage(db *gorm.DB, accountID string, page int) ([]profileConnection, error) {
	var sources []model.FollowedSource
	if err := followedSources(db, accountID).Select("kind, target, name, handle, url, icon").
		Order("created_at DESC, id").Offset((page - 1) * connectionPageSize).Limit(connectionPageSize).Find(&sources).Error; err != nil {
		return nil, err
	}
	entries := make([]profileConnection, 0, len(sources))
	for _, source := range sources {
		if source.Kind == model.FollowKindFeed {
			entries = append(entries, feedConnection(source))
		} else {
			entries = append(entries, actorConnection(source.Target, source.Name, source.Handle, source.URL, source.Icon))
		}
	}
	return entries, nil
}

func actorConnection(id, name, handle, homepage, icon string) profileConnection {
	if handle == "" {
		handle = id
	}
	if webURLOrEmpty(homepage) == "" {
		homepage = webURLOrEmpty(id)
	}
	if name == "" || name == handle {
		name, handle = handle, ""
	}
	return profileConnection{Name: name, Handle: handle, URL: homepage, Icon: icon}
}

// A feed address, its icon and even the path of its advertised homepage can
// contain a private subscription key. Only link to the site's origin.
func feedConnection(source model.FollowedSource) profileConnection {
	entry := profileConnection{Feed: true, Name: strings.TrimSpace(source.Name)}
	if site, err := url.Parse(source.URL); err == nil && webURLOrEmpty(source.URL) != "" {
		entry.URL = site.Scheme + "://" + site.Host + "/"
		entry.Handle = site.Hostname()
	} else {
		entry.Handle = model.FeedHost(source.Target)
	}
	if entry.Name == "" || entry.Name == entry.Handle || strings.Contains(entry.Name, "://") {
		entry.Name, entry.Handle = entry.Handle, ""
	}
	return entry
}

func accountFollowersPage(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	account, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	page, err := listPage(queryValue(r, "page"))
	if err != nil {
		return err
	}
	total, err := fediverseFollowerCount(r.Context(), account.ID)
	if err != nil {
		return err
	}
	entries, err := profileFollowersPage(solitudes.System.DB.WithContext(r.Context()), account, page, true)
	if err != nil {
		return err
	}
	return renderPage(w, r, http.StatusOK, "admin/account_followers", injectSiteData(w, r, viewData{
		"title": followingTr(r).T("fediverse_followers"), "noindex": true,
		"followers": entries, "total": total, "notice": followingNotice(r),
		"navigation": countedNavigation(w, r, "page", page, total, connectionPageSize, ""),
	}))
}
