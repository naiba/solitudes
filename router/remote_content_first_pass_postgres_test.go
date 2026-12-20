//go:build postgres_test

package router

import (
	"context"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// The cleanup of followed content and cached accounts runs soon after the
// start: run only on the hour, a site restarted more often never ran it.
func TestPostgresRemoteContentIsCleanedSoonAfterTheStart(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	job := remoteMaintenanceJob()
	if job.initial != time.Minute || job.interval != time.Hour {
		t.Fatal("unexpected cleanup cadence")
	}
	job.initial = 0
	actor := "https://stray.example/users/relay"
	if err := site.db.Create(&model.RemoteActor{ID: actor, Inbox: actor + "/inbox", FetchedAt: time.Now().Add(-60 * 24 * time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	run := job.work
	job.work = func() { run(); stop() }
	job.loop(ctx)
	var left int64
	if err := site.db.Model(&model.RemoteActor{}).Where("id = ?", actor).Count(&left).Error; err != nil || left != 0 {
		t.Fatal("first pass left cached account", left, err)
	}
}
