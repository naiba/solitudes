package router

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

type connectionActions struct {
	ActorID, Name, URL, FollowID  string
	SourceID, SourceFollow, State string
	Mutual, Muted                 bool
}

func (s followedSourceView) Actions() connectionActions {
	return connectionActions{
		ActorID: s.Target, Name: firstNonEmpty(s.Name, s.Handle, s.Target), URL: firstNonEmpty(s.URL, s.Target),
		SourceID: s.ID, SourceFollow: s.FollowActivityID, State: s.State, Mutual: s.Mutual, Muted: s.Muted,
	}
}

// Resolve the row again for the signed-in member. An incoming Follow, an
// outgoing Follow and a feed at the same URL are independent relationships.
func changeAccountConnection(w http.ResponseWriter, r *http.Request) error {
	account, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	db := solitudes.System.DB.WithContext(r.Context())
	actor, action := formValue(r, "actor"), formValue(r, "action")
	if actor == "" {
		return newHTTPError(http.StatusBadRequest)
	}
	var follower model.FediverseFollower
	var source model.FollowedSource
	var page int
	var destination string
	list := formValue(r, "list")
	switch list {
	case "followers":
		page, err = listPage(formValue(r, "page"))
		if err != nil {
			return err
		}
		if err := acceptedFollowers(db, account.ID).Take(&follower, "actor_id = ?", actor).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(http.StatusNotFound)
			}
			return err
		}
		if follower.FollowID != formValue(r, "follow") {
			return newHTTPError(http.StatusConflict)
		}
		destination = "/account/followers"
	case "following":
		group := formValue(r, "group", "all")
		if group != "all" && group != "ungrouped" && uuid.Validate(group) != nil {
			return newHTTPError(http.StatusBadRequest)
		}
		destination = sourcesPath + "?group=" + url.QueryEscape(group)
	default:
		return newHTTPError(http.StatusBadRequest)
	}
	if list == "following" || action == "unfollow" {
		id := formValue(r, "source")
		if uuid.Validate(id) != nil {
			return newHTTPError(http.StatusBadRequest)
		}
		if err := db.Take(&source, "id=? AND account_id=? AND kind=? AND target=?", id, account.ID, model.FollowKindFediverse, actor).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(http.StatusNotFound)
			}
			return err
		}
		if source.FollowActivityID != formValue(r, "source_follow") {
			return newHTTPError(http.StatusConflict)
		}
	}
	var notice string
	switch action {
	case "follow_back":
		if list == "following" {
			return newHTTPError(http.StatusBadRequest)
		}
		notice, err = followBack(r.Context(), account, &follower)
	case "remove_follower":
		if list == "following" {
			return newHTTPError(http.StatusBadRequest)
		}
		err = removeFollowerOnce(account.ID, actor, nil, blockedHostsAmong, &follower)
		notice = "follower_removed"
	case "unfollow":
		err = unfollowSource(&source, nil)
		notice = "unfollowed"
		if source.State == model.FollowStatePending {
			notice = "connection_withdrawn"
		}
	case "mute", "unmute", "block":
		err = updateReaderList(db, account, action, actor)
		notice = map[string]string{"mute": "connection_muted", "unmute": "connection_unmuted", "block": "connection_blocked"}[action]
	default:
		return newHTTPError(http.StatusBadRequest)
	}
	if key, ok := noticeFor(err); ok {
		notice = key
	} else if err != nil {
		var formError *httpError
		if errors.As(err, &formError) {
			return err
		}
		log.Printf("account connection %s: %T", action, err)
		notice = errNotSentNotice
	}
	if page > 1 && err == nil && (action == "remove_follower" || action == "block") {
		// Removing the last item on a page should leave a usable list.
		total, err := fediverseFollowerCount(r.Context(), account.ID)
		if err != nil {
			return err
		}
		page = min(page, max(1, (int(total)+connectionPageSize-1)/connectionPageSize))
	}
	if page > 1 {
		destination += "?page=" + strconv.Itoa(page)
	}
	return redirectWithNotice(w, r, destination, notice)
}

// A follower is already identified by its actor ID. Do not run general
// discovery, which could subscribe to a feed or follow a different actor.
func followBack(ctx context.Context, account *model.Account, follower *model.FediverseFollower) (string, error) {
	if err := checkOutgoingQuota(solitudes.System.DB, account, time.Now()); err != nil {
		return "", err
	}
	if err := validateFollowActor(follower.ActorID); err != nil {
		return "", err
	}
	if !allowFollowLookup(account.ID, time.Now()) {
		return "", errOutgoingLimit
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	actor, err := remoteActor(ctx, follower.ActorID, false)
	if err != nil {
		return "", errFollowNotFound
	}
	candidate := remoteFollowCandidate(actor)
	candidate.followBack = follower
	notice, err := followResolvedCandidate(account, candidate)
	if errors.Is(err, errChangedMeanwhile) {
		return "", &followError{errNotSentNotice}
	}
	return notice, err
}

func (candidate *followCandidate) confirmFollow(tx *gorm.DB, actor *model.RemoteActor, request *preparedDelivery) error {
	if err := confirmFollow(tx, actor, request); err != nil {
		return err
	}
	if f := candidate.followBack; f != nil {
		// A delayed form must not follow a withdrawn or replaced request.
		err := acceptedFollowers(tx, request.accountID).Clauses(clause.Locking{Strength: "SHARE"}).
			Select("actor_id").Take(&model.FediverseFollower{}, "actor_id=? AND follow_id=?", actor.ID, f.FollowID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &followError{errNotSentNotice}
		}
		return err
	}
	return nil
}
