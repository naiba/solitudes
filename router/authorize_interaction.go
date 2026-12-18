package router

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// This GET is a handoff from another site, not consent to contact it. Only
// the existing same-origin follow POST resolves a new address or sends a Follow.
func authorizeInteraction(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["uri"])+len(query["acct"]) != 1 {
		return newHTTPError(http.StatusBadRequest)
	}
	target := firstNonEmpty(query.Get("uri"), query.Get("acct"))
	if target == "" || len(target) > 2048 || !utf8.ValidString(target) || strings.ContainsFunc(target, unicode.IsControl) || strings.ContainsAny(target, " \\") {
		return newHTTPError(http.StatusBadRequest)
	}
	if validateFetchURL(target) == nil {
		u, _ := url.Parse(target)
		if strings.EqualFold(u.Host, siteHost()) {
			return localInteractionProfile(w, r, u.Path)
		}
		if account := currentAccount(w, r); isFederated(account) {
			path, err := readableInteractionPost(account, target)
			if err != nil {
				return err
			}
			if path != "" {
				return redirectResponse(w, r, path, http.StatusFound)
			}
		}
	} else {
		if len(target) >= 5 && strings.EqualFold(target[:5], "acct:") {
			target = target[5:]
		}
		match := fediverseHandlePattern.FindStringSubmatch(target)
		if match == nil || strings.ContainsAny(match[1], ":?#%") || strings.ContainsAny(match[2], "?#%") || validateFetchURL("https://"+match[2]) != nil {
			return newHTTPError(http.StatusBadRequest)
		}
		if strings.EqualFold(match[2], siteHost()) {
			return localInteractionProfile(w, r, "/@"+match[1])
		}
		target = "@" + match[1] + "@" + match[2]
		if len(target) > 2048 {
			return newHTTPError(http.StatusBadRequest)
		}
	}
	return renderFollowingSources(w, r, target)
}

// Build local destinations from known route shapes, never from a raw URI.
func localInteractionProfile(w http.ResponseWriter, r *http.Request, path string) error {
	if name, ok := strings.CutPrefix(path, "/@"); ok && usernamePattern.MatchString(strings.ToLower(name)) {
		return redirectResponse(w, r, "/@"+strings.ToLower(name), http.StatusFound)
	}
	for _, prefix := range []string{"/ap/users/", "/users/"} {
		if value, ok := strings.CutPrefix(path, prefix); ok {
			if id, err := uuid.Parse(value); err == nil {
				return redirectResponse(w, r, "/users/"+id.String(), http.StatusFound)
			}
		}
	}
	return newHTTPError(http.StatusNotFound)
}

// A stored post's public permalink can differ from its ActivityPub id. Use
// the same grants as the discussion page and never reveal other members' posts.
func readableInteractionPost(account *model.Account, target string) (string, error) {
	db := solitudes.System.DB
	var posts []model.RemotePost
	lookup := func(condition string) error {
		return db.Select("id, object_id").Where("kind = ? AND deleted_at IS NULL", model.FollowKindFediverse).
			Where(condition, target).Limit(2).Find(&posts).Error
	}
	if err := lookup("object_id = ?"); err != nil {
		return "", err
	}
	if len(posts) == 0 {
		if err := lookup("url = ?"); err != nil {
			return "", err
		}
		if len(posts) != 1 || !sameHost(posts[0].ObjectID, target) {
			return "", nil
		}
	}
	if _, err := remotePostFor(db, account, posts[0].ID); err != nil {
		var failure *httpError
		if errors.As(err, &failure) && failure.Code == http.StatusNotFound {
			return "", nil
		}
		return "", err
	}
	return "/following/posts/" + posts[0].ID, nil
}
