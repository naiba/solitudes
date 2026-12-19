package router

import (
	"context"
	"errors"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
)

const maxMentionAttempts = 6

// The editor spends six seconds across all handles. A slow account must
// neither lose the remaining mentions nor keep them behind it on retry.
func deferMention(a *model.Article, job model.ArticleMentionRetry, err error, now time.Time) {
	local, since := takeLocalFailure(err, job.LocalFailureSince, now)
	job.LocalFailureSince = since
	delay := localFailureRetryDelay
	if !local {
		job.Attempts++
		if job.Attempts >= maxMentionAttempts {
			a.MentionFailures++
			return
		}
		delay = time.Minute << (job.Attempts - 1)
	}
	job.Next = now.Add(delay).UTC().Truncate(time.Microsecond)
	a.MentionRetries = append(a.MentionRetries, job)
	scheduleMention(a)
}

func scheduleMention(a *model.Article) {
	a.MentionNextAttemptAt = nil
	if len(a.MentionRetries) == 0 {
		return
	}
	slices.SortStableFunc(a.MentionRetries, func(left, right model.ArticleMentionRetry) int { return left.Next.Compare(right.Next) })
	next := a.MentionRetries[0].Next
	a.MentionNextAttemptAt = &next
}

func runMentionDiscovery() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if egress.Configured() && activityPubEnabled() {
			discoverDueMentions(time.Now())
		}
		<-ticker.C
	}
}

// One handle per publication and pass, serialized by WebFinger host.
// Paused authors retain their work without consuming this pass's slots.
func discoverDueMentions(now time.Time) {
	var articles []model.Article
	err := solitudes.System.DB.Where(`mention_next_attempt_at<=? AND visibility='public' AND template_id=?
 AND EXISTS (SELECT 1 FROM accounts WHERE id=articles.author_id AND role IN ('admin','editor')
 AND disabled_at IS NULL AND federation_paused_at IS NULL AND username<>'')`, now, solitudes.ArticleTemplateID).
		Order("mention_next_attempt_at,id").Limit(queueBatchSize).Find(&articles).Error
	if err != nil {
		log.Printf("read pending mentions: %v", err)
		return
	}
	var groups queueGroups[*model.Article]
	for i := range articles {
		a := &articles[i]
		if len(a.MentionRetries) == 0 {
			continue
		}
		_, host, _ := strings.Cut(strings.TrimPrefix(a.MentionRetries[0].Handle, "@"), "@")
		groups.add(queueHost("https://"+host), a)
	}
	groups.run(4, newQueuePass(), func(a *model.Article) {
		if err := retryArticleMention(a, now); err != nil && !errors.Is(err, errChangedMeanwhile) {
			log.Printf("discover mention for article %s: %T", a.ID, err)
		}
	})
}

func retryArticleMention(a *model.Article, now time.Time) error {
	if !federatesAsArticle(a) || a.AuthorID == nil || len(a.MentionRetries) == 0 || a.MentionNextAttemptAt == nil {
		return nil
	}
	author, err := readPreparedAccount(solitudes.System.DB, *a.AuthorID, false)
	if err != nil || !isFederated(author) || author.FederationPausedAt != nil {
		return err
	}
	state := &preparedState{accountID: author.ID, account: accountFingerprint(author), articleID: a.ID, article: articleFingerprint(a)}
	work := &outgoingWork{}
	work.dependsOn(state)
	due := *a.MentionNextAttemptAt
	job := a.MentionRetries[0]
	a.MentionRetries = a.MentionRetries[1:]
	scheduleMention(a)
	// Never discover a handle from queue data alone. Recheck the anonymous
	// HTML (including the ten-handle cap), policy and the publication identity.
	blocks, err := loadFediverseBlockList()
	if err != nil {
		return err
	}
	visible := false
	linkArticleMentions(articleBodyObject(a), func(handle string) string {
		if handle == job.Handle && allowedMention(handle, blocks) {
			visible = true
		}
		return ""
	})
	var recipient *model.RemoteActor
	if visible && a.FederationMentions[job.Handle] == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		actor, fetchErr, storageErr := discoverMention(ctx, &job, blocks)
		cancel()
		if storageErr != nil {
			fetchErr = outgoingDatabaseFailure(storageErr)
		}
		switch {
		case retryDocumentFetch(fetchErr):
			deferMention(a, job, fetchErr, now)
		case actor == nil:
			a.MentionFailures++
		default:
			recipient = actor
		}
	}
	fields := []string{"MentionRetries", "MentionNextAttemptAt", "MentionFailures"}
	if recipient != nil {
		previous := a.FederationMentions
		if previous == nil {
			previous = map[string]string{}
		}
		a.FederationMentions = maps.Clone(previous)
		a.FederationMentions[job.Handle] = recipient.ID
		// An edit has to be newer at ActivityPub's millisecond precision.
		a.UpdatedAt = nextMentionRevision(a.UpdatedAt)
		delivery, err := prepareArticleDelivery(a, "Update", false)
		if err != nil {
			return err
		}
		if delivery == nil || a.FederationMentions[job.Handle] != recipient.ID {
			return errChangedMeanwhile
		}
		delivery.previousMentions = previous
		work.deliver(delivery)
		fields = append(fields, "FederationMentions", "UpdatedAt")
	}
	// Lock account then article, after network I/O. An edit, withdrawal,
	// concurrent worker or lost write must not enqueue a stale Create.
	return saveAndSend(work, func(tx *gorm.DB) error {
		if !activityPubEnabled() {
			return errChangedMeanwhile
		}
		if recipient != nil {
			current, err := readFediverseBlocks(tx)
			if err != nil {
				return err
			}
			if !allowedMention(job.Handle, current) || !allowedMentionActor(recipient.ID, current) {
				return errChangedMeanwhile
			}
		}
		result := tx.Model(a).Where("mention_next_attempt_at=?", due).Select(fields).UpdateColumns(a)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errChangedMeanwhile
		}
		return nil
	})
}

func nextMentionRevision(previous time.Time) time.Time {
	now := time.Now().Truncate(time.Microsecond)
	earliest := previous.Truncate(time.Millisecond).Add(time.Millisecond)
	if now.Before(earliest) {
		return earliest
	}
	return now
}
