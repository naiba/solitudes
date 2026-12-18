package router

import (
	"context"
	"log"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// runRemoteContentMaintenance removes, every hour, followed content and
// cached remote accounts nothing needs any more. It runs here, beside the
// image cache: the database cleanup of the solitudes package removed the
// rows but could not forget their pictures, whose cached copies stayed.
func runRemoteContentMaintenance() {
	remoteContentMaintenanceLoop(time.Hour, nil)
}

// remoteContentFirstPassDelay is how long after the start the first
// cleanup runs.
var remoteContentFirstPassDelay = time.Minute

// remoteContentMaintenanceLoop cleans every interval until stop closes.
//
// The first cleanup runs soon after the start: run only on the hour, a
// site restarted more often than hourly never ran it.
func remoteContentMaintenanceLoop(interval time.Duration, stop <-chan struct{}) {
	select {
	case <-time.After(remoteContentFirstPassDelay):
	case <-stop:
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for first := true; ; first = false {
		if !first {
			select {
			case <-ticker.C:
			case <-stop:
				return
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		if err := pruneRemoteContent(ctx, time.Now().UTC()); err != nil {
			log.Printf("remote content cleanup: %v", err)
		}
		cancel()
		// A pause or resume that could not be saved with its notice (the
		// queue failed) is made again here, not only at the next start.
		syncFederationStates()
		// So is the cleanup of a block that failed (see
		// FediverseBlock.CleanedAt).
		if err := cleanUpAfterBlocks(); err != nil {
			log.Printf("fediverse block cleanup: %v", err)
		}
	}
}

// pruneRemoteContent removes followed posts and cached remote accounts
// nothing refers to any more, then the pictures only they showed.
func pruneRemoteContent(ctx context.Context, now time.Time) error {
	db := solitudes.System.DB
	removed, posts, err := model.PruneFollowedContent(ctx, db, now)
	var pictures []string
	for _, post := range posts {
		pictures = append(append(pictures, remotePostImages(post)...), post.AuthorIcon)
	}
	if err != nil {
		forgetCachedImages(pictures)
		return err
	}
	icons, err := model.PruneUnusedRemoteActors(ctx, db, now)
	pictures = append(pictures, icons...)
	forgetCachedImages(pictures)
	if err != nil {
		return err
	}
	log.Printf("remote content cleanup removed %d followed records and %d cached accounts", removed, len(icons))
	return nil
}
