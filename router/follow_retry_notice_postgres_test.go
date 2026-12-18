//go:build postgres_test

package router

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// A refused follow asked again while another request changes it (asks
// again, or removes it) is decided again and told as it is: it was
// answered "not sent, nothing changed", though the follow had been asked.
func TestPostgresAFollowAskedAgainWhileItChangesIsToldAsItIs(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	source := followBob(t, site, remote)
	if err := site.db.Model(&model.FollowedSource{}).Where("id = ?", source.ID).Update("state", model.FollowStateRefused).Error; err != nil {
		t.Fatal(err)
	}
	called := false
	changeBeforeWriting(t, site.db, "update", "followed_sources", func(db *gorm.DB) {
		called = true
		if result := db.Model(&model.FollowedSource{}).Where("id = ?", source.ID).Update("state", model.FollowStatePending); result.Error != nil || result.RowsAffected != 1 {
			t.Fatal(result.Error, result.RowsAffected)
		}
	})
	status, _, location := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {"@bob@" + remote.host()}})
	if !called || status != http.StatusSeeOther || !strings.Contains(location, "notice=follow_requested") {
		t.Fatalf("asking again while the follow changed: %d %s, want follow_requested", status, location)
	}
	var stored model.FollowedSource
	if err := site.db.Take(&stored, "id = ?", source.ID).Error; err != nil || stored.State != model.FollowStatePending {
		t.Fatalf("the follow: %+v %v", stored, err)
	}
	if q := queuedPayloads(t, site.db, "Follow", source.Target); stored.FollowActivityID == "" || stored.FollowActivityID == source.FollowActivityID || len(q) != 1 || q[0]["id"] != stored.FollowActivityID || q[0]["object"] != source.Target {
		t.Fatal(stored, q)
	}
	if err := site.db.Take(&model.FediverseDelivery{}, "activity='Follow' AND inbox=? AND object_id=?", source.Target+"/inbox", source.Target).Error; err != nil {
		t.Fatal(err)
	}
}

func TestPostgresFollowRenewalNeedsActor(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	r := newFollowableServer(t)
	f := followBob(t, s, r)
	if err := s.db.Model(&f).Update("state", model.FollowStateRefused).Error; err != nil {
		t.Fatal(err)
	}
	var actor model.RemoteActor
	if err := s.db.Take(&actor, "id=?", f.Target).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Delete(&actor).Error; err != nil {
		t.Fatal(err)
	}
	candidate := &followCandidate{Kind: f.Kind, Target: f.Target}
	before := queuedPayloads(t, s.db, "Follow", f.Target)
	if notice, err := followResolvedCandidate(&s.reader, candidate); err == nil || err.Error() != "following_error_unavailable" || notice != "" {
		t.Errorf("missing actor: %q %v", notice, err)
	}
	var current model.FollowedSource
	if err := s.db.Take(&current, "id=?", f.ID).Error; err != nil || current.State != model.FollowStateRefused || current.FollowActivityID != f.FollowActivityID {
		t.Fatal(current, err)
	}
	if after := queuedPayloads(t, s.db, "Follow", f.Target); len(after) != len(before) || len(after) > 0 && after[0]["id"] != f.FollowActivityID {
		t.Fatalf("failed renewal changed the queue: %v -> %v", before, after)
	}
	if err := s.db.Create(&actor).Error; err != nil {
		t.Fatal(err)
	}
	if notice, err := followResolvedCandidate(&s.reader, candidate); err != nil || notice != "follow_requested" {
		t.Fatal(notice, err)
	}
	if err := s.db.Take(&current, "id=?", f.ID).Error; err != nil || current.State != model.FollowStatePending || current.FollowActivityID == f.FollowActivityID {
		t.Fatal(current, err)
	}
	if sent := queuedPayloads(t, s.db, "Follow", f.Target); len(sent) != 1 || sent[0]["id"] != current.FollowActivityID || sent[0]["object"] != f.Target {
		t.Fatalf("replacement Follow: %v", sent)
	}
	var d model.FediverseDelivery
	if err := s.db.Take(&d, "object_id=? AND activity='Follow'", f.Target).Error; err != nil || d.Inbox != actor.Inbox {
		t.Fatal(d, err)
	}
}
func TestPostgresUnfollowDuringRenewal(t *testing.T) {
	for _, role := range []string{"member", "admin"} {
		t.Run(role, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			f := followBob(t, s, r)
			if err := s.db.Model(&f).Update("state", model.FollowStateRefused).Error; err != nil {
				t.Fatal(err)
			}

			renewed := f
			renewed.FollowActivityID = followActivityID(s.reader.ID)
			renewed.State = model.FollowStatePending
			req, err := followDelivery(&renewed, f.Target+"/inbox")
			if err != nil || req == nil {
				t.Fatal(err)
			}
			changeBeforeWriting(t, s.db, "delete", "followed_sources", func(db *gorm.DB) {
				if err := db.Model(&renewed).Select("state", "follow_activity_id").Updates(&renewed).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Where("activity='Follow'").Delete(&model.FediverseDelivery{}).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&req.rows).Error; err != nil {
					t.Fatal(err)
				}
			})
			if role == "admin" {
				if err := s.db.AutoMigrate(&model.AuditEvent{}); err != nil {
					t.Fatal(err)
				}
				code, _, _ := s.page(t, http.MethodPost, "/admin/users/"+s.reader.ID+"/following/clear", "author-session", nil)
				var successes int64
				if err := s.db.Model(&model.AuditEvent{}).Where("action='user.following.clear' AND outcome='success'").Count(&successes).Error; err != nil || code != http.StatusConflict || successes != 0 {
					t.Error(code, successes, err)
				}
			} else {
				code, _, loc := s.page(t, http.MethodPost, "/following/sources/"+f.ID+"/remove", "reader-session", nil)
				if code != 303 || !strings.Contains(loc, "notice="+errNotSentNotice) {
					t.Error(code, loc)
				}
			}
			var current model.FollowedSource
			if err := s.db.Take(&current, "id=? AND state=?", f.ID, model.FollowStatePending).Error; err != nil || current.FollowActivityID == f.FollowActivityID {
				t.Fatal(err, current)
			}
			if q := queuedPayloads(t, s.db, "Follow", f.Target); len(q) != 1 || q[0]["id"] != current.FollowActivityID || countDeliveries(t, s.db, "Undo", f.Target) != 0 {
				t.Fatal(q)
			}
		})
	}
}
