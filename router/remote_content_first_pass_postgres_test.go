//go:build postgres_test

package router

import (
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// The cleanup of followed content and cached accounts runs soon after the
// start: run only on the hour, a site restarted more often never ran it.
func TestPostgresRemoteContentIsCleanedSoonAfterTheStart(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	previousDelay := remoteContentFirstPassDelay
	remoteContentFirstPassDelay = 0
	t.Cleanup(func() { remoteContentFirstPassDelay = previousDelay })
	actor := "https://stray.example/users/relay"
	if err := site.db.Create(&model.RemoteActor{ID: actor, Inbox: actor + "/inbox", FetchedAt: time.Now().Add(-60 * 24 * time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		remoteContentMaintenanceLoop(time.Hour, stop)
		close(stopped)
	}()
	defer func() {
		close(stop)
		<-stopped
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var left int64
		if err := site.db.Model(&model.RemoteActor{}).Where("id = ?", actor).Count(&left).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if left == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no cleanup ran after the start")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
