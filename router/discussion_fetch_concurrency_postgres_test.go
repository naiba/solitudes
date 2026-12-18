//go:build postgres_test

package router

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

func followedRootOn(t *testing.T, site *followingTestSite, remote *followableServer, id string) model.RemotePost {
	t.Helper()
	root := remote.note("bob", id, "<p>Root "+id+"</p>", true)
	post := model.RemotePost{ObjectID: root["id"].(string), Kind: model.FollowKindFediverse, AuthorID: remote.actor("bob"),
		Content: "<p>Root</p>", Visibility: model.AudiencePublic, PublishedAt: time.Now()}
	if err := site.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	return post
}

// The replies a page of a discussion lists are fetched several at once.
// One after the other, a discussion of 70 replies on servers answering in
// 60 ms took four seconds, and a member opening a post waited for it.
func TestPostgresDiscussionRepliesAreFetchedSeveralAtOnce(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	tracker := &fetchTracker{}
	remote.noteDelay, remote.noteFetches = 50*time.Millisecond, tracker
	post := followedRootOn(t, site, remote, "root")
	var replies []any
	for i := 0; i < 8; i++ {
		reply := remote.note("carol", fmt.Sprintf("reply-%d", i), fmt.Sprintf("<p>Answer %d</p>", i), true)
		reply["inReplyTo"] = post.ObjectID
		replies = append(replies, reply["id"])
	}
	remote.otherReplies[post.ObjectID] = replies
	if err := fetchThread(context.Background(), &post); err != nil {
		t.Fatal(err)
	}
	var stored int64
	if err := site.db.Model(&model.RemotePost{}).Where("thread_root_id = ?", post.ID).Count(&stored).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if stored != 8 {
		t.Fatalf("%d of 8 replies stored", stored)
	}
	if most := tracker.mostAtOnce(); most < 2 || most > threadReplyFetchConcurrency {
		t.Fatalf("at most %d replies fetched at once, want between 2 and %d", most, threadReplyFetchConcurrency)
	}
}

// A discussion is read once per pass. When marking it read failed (a lock
// timeout), the next read of the queue found it again and fetched it from
// its server at once, over and over until the database came back.
func TestPostgresDiscussionIsNotFetchedAgainWhenItsResultCannotBeWritten(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	tracker := &fetchTracker{}
	remote := newFollowableServer(t)
	remote.noteFetches = tracker
	root := followedRootOn(t, site, remote, "root-unwritable")
	if err := site.db.Model(&model.RemotePost{}).Where("id = ?", root.ID).Update("thread_fetch_pending", true).Error; err != nil {
		t.Fatal(err)
	}
	failWrites(t, site.db, "remote_posts")
	fetchPendingThreads()
	if fetches := tracker.started(); fetches != 1 {
		t.Fatalf("the discussion was fetched %d times in one pass", fetches)
	}
}

// Discussions waiting to be read are read several at once: one after the
// other, a member opening a post waited behind every discussion opened
// before, each up to three minutes.
func TestPostgresWaitingDiscussionsAreReadSeveralAtOnce(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	tracker := &fetchTracker{}
	var roots []model.RemotePost
	for i := 0; i < 4; i++ {
		remote := newFollowableServer(t)
		remote.noteDelay, remote.noteFetches = 50*time.Millisecond, tracker
		root := followedRootOn(t, site, remote, fmt.Sprintf("root-%d", i))
		reply := remote.note("carol", fmt.Sprintf("reply-%d", i), "<p>Answer</p>", true)
		reply["inReplyTo"] = root.ObjectID
		remote.otherReplies[root.ObjectID] = []any{reply["id"]}
		if err := site.db.Model(&model.RemotePost{}).Where("id = ?", root.ID).Update("thread_fetch_pending", true).Error; err != nil {
			t.Fatal(err)
		}
		roots = append(roots, root)
	}
	fetchPendingThreads()
	for _, root := range roots {
		var replies, pending int64
		if err := site.db.Model(&model.RemotePost{}).Where("thread_root_id = ?", root.ID).Count(&replies).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if err := site.db.Model(&model.RemotePost{}).Where("id = ? AND thread_fetch_pending", root.ID).Count(&pending).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if replies != 1 || pending != 0 {
			t.Fatalf("discussion of %s: %d replies, still waiting %v", root.ObjectID, replies, pending == 1)
		}
	}
	if most := tracker.mostAtOnce(); most < 2 {
		t.Fatalf("at most %d discussions read at once, want several", most)
	}
}

func TestPostgresDiscussionLeafBudget(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	r := newFollowableServer(t)
	r.noteFetches = &fetchTracker{}
	p := followedRootOn(t, s, r, "root")
	var list []any
	for i := 0; i < 101; i++ {
		n := r.note("carol", fmt.Sprintf("leaf-%d", i), "leaf", true)
		n["inReplyTo"] = p.ObjectID
		list = append(list, n["id"])
	}
	tail := r.note("bob", "tail", "last", true)
	tail["inReplyTo"] = list[100]
	r.otherReplies[list[100].(string)] = []any{tail["id"]}
	r.otherReplies[p.ObjectID] = list
	if err := fetchThread(t.Context(), &p); err != nil {
		t.Fatal(err)
	}
	if n := r.noteFetches.started(); n != 103 {
		t.Error("note requests", n)
	}
	if err := s.db.Take(&model.RemotePost{}, "thread_root_id=? AND object_id=?", p.ID, tail["id"]).Error; err != nil {
		t.Error(err)
	}
}
