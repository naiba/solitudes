package router

import (
	"context"
	"log"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// Cleanup runs soon after startup even on sites restarted more than once an hour.
func remoteMaintenanceJob() scheduledJob {
	return scheduledJob{name: "remote content", initial: time.Minute, interval: time.Hour, work: maintainRemoteContent}
}

func maintainRemoteContent() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := pruneRemoteContent(ctx, time.Now().UTC()); err != nil {
		log.Printf("remote content cleanup: %v", err)
	}
	// A pause or resume that could not be saved with its notice (the
	// queue failed) is made again here, not only at the next start.
	syncFederationStates()
	// So is the cleanup of a block that failed (see
	// FediverseBlock.CleanedAt).
	if err := cleanUpAfterBlocks(); err != nil {
		log.Printf("fediverse block cleanup: %v", err)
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
