package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A delivery is retried with a growing delay for about a day, then dropped:
// a server that is gone that long has usually gone for good.
const maxDeliveryAttempts = 8

// enqueueDelivery stores one signed POST per distinct inbox. The worker
// signs at send time, so a queued activity survives key rotation.
func enqueueDelivery(accountID string, inboxes []string, activity map[string]any) error {
	payload, err := json.Marshal(activity)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var rows []model.FediverseDelivery
	for _, inbox := range inboxes {
		if inbox == "" || seen[inbox] || validateFetchURL(inbox) != nil {
			continue
		}
		seen[inbox] = true
		rows = append(rows, model.FediverseDelivery{AccountID: accountID, Inbox: inbox, Payload: string(payload), NextAttemptAt: time.Now()})
	}
	if len(rows) == 0 {
		return nil
	}
	if err := solitudes.System.DB.Create(&rows).Error; err != nil {
		return err
	}
	wakeDeliveryWorker()
	return nil
}

// followerInboxes lists where an actor's followers receive posts, one
// shared inbox per server instead of one request per follower.
func followerInboxes(accountID string) ([]string, error) {
	var followers []model.FediverseFollower
	if err := solitudes.System.DB.Where("account_id = ?", accountID).Find(&followers).Error; err != nil {
		return nil, err
	}
	var inboxes []string
	for _, follower := range followers {
		if follower.SharedInbox != "" {
			inboxes = append(inboxes, follower.SharedInbox)
		} else {
			inboxes = append(inboxes, follower.Inbox)
		}
	}
	return inboxes, nil
}

func newActivityID(accountID string) string {
	return actorID(accountID) + "#activities/" + uuid.NewString()
}

// federateArticle tells the author's followers that an article was
// published ("Create"), edited ("Update") or withdrawn ("Delete"). Pages,
// restricted articles and authors without a fediverse identity are skipped.
func federateArticle(article *model.Article, kind string) {
	if article.AuthorID == nil || article.TemplateID != solitudes.ArticleTemplateID {
		return
	}
	var author model.Account
	if solitudes.System.DB.Take(&author, "id = ?", *article.AuthorID).Error != nil || !isFederated(&author) {
		return
	}
	article.Author = author
	inboxes, err := followerInboxes(author.ID)
	if err != nil || len(inboxes) == 0 {
		return
	}
	activity := map[string]any{"@context": "https://www.w3.org/ns/activitystreams", "id": newActivityID(author.ID),
		"type": kind, "actor": actorID(author.ID), "to": []string{activitypub.PublicAudience}, "cc": []string{actorID(author.ID) + "/followers"}}
	if kind == "Delete" {
		activity["object"] = map[string]any{"id": articleObjectID(article.ID), "type": "Tombstone"}
	} else {
		if !article.Public() {
			return
		}
		activity["object"] = articleObject(article)
	}
	if err := enqueueDelivery(author.ID, inboxes, activity); err != nil {
		log.Printf("federate article %s: %v", article.ID, err)
	}
}

// federateComment publishes a comment of a federated account to its
// followers and to whoever it answers, wherever they are. Comments of guests
// and of readers who did not opt in stay on this site.
func federateComment(commentID, kind string) {
	comment, article, err := federatedComment(commentID)
	if err != nil {
		return
	}
	object := commentObject(comment, article)
	inboxes, err := followerInboxes(comment.Account.ID)
	if err != nil {
		return
	}
	for _, addressee := range object["cc"].([]string) {
		if actor, err := remoteActorFromCache(addressee); err == nil {
			inboxes = append(inboxes, actor.Inbox)
		}
	}
	activity := map[string]any{"@context": "https://www.w3.org/ns/activitystreams", "id": newActivityID(comment.Account.ID),
		"type": kind, "actor": actorID(comment.Account.ID), "to": object["to"], "cc": object["cc"], "object": object}
	if kind == "Delete" {
		activity["object"] = map[string]any{"id": commentObjectID(comment.ID), "type": "Tombstone"}
	}
	if err := enqueueDelivery(comment.Account.ID, inboxes, activity); err != nil {
		log.Printf("federate comment %s: %v", comment.ID, err)
	}
}

var deliveryWake = make(chan struct{}, 1)

func wakeDeliveryWorker() {
	select {
	case deliveryWake <- struct{}{}:
	default:
	}
}

func runDeliveryWorker() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		deliverDueActivities()
		select {
		case <-deliveryWake:
		case <-ticker.C:
		}
	}
}

func deliverDueActivities() {
	client := newFediverseClient()
	defer client.CloseIdleConnections()
	for {
		var due []model.FediverseDelivery
		if err := solitudes.System.DB.Where("next_attempt_at <= ?", time.Now()).Order("next_attempt_at").Limit(20).Find(&due).Error; err != nil {
			log.Printf("fediverse delivery queue: %v", err)
			return
		}
		if len(due) == 0 {
			return
		}
		for i := range due {
			deliverActivity(client, &due[i])
		}
	}
}

// deliverActivity sends one queued activity. A 2xx answer or a permanent
// refusal (4xx other than 429) ends the delivery; anything else is retried.
func deliverActivity(client *http.Client, delivery *model.FediverseDelivery) {
	db := solitudes.System.DB
	status, err := postActivity(client, delivery)
	if err == nil && (status < 300 || (status >= 400 && status < 500 && status != http.StatusTooManyRequests)) {
		db.Delete(delivery)
		return
	}
	delivery.Attempts++
	if delivery.Attempts >= maxDeliveryAttempts {
		log.Printf("fediverse delivery to %s dropped after %d attempts (status %d, %v)", delivery.Inbox, delivery.Attempts, status, err)
		db.Delete(delivery)
		return
	}
	delay := time.Duration(delivery.Attempts*delivery.Attempts) * 5 * time.Minute
	db.Model(delivery).Updates(map[string]any{"attempts": delivery.Attempts, "next_attempt_at": time.Now().Add(delay)})
}

func postActivity(client *http.Client, delivery *model.FediverseDelivery) (int, error) {
	key, err := actorKey(delivery.AccountID)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	body := []byte(delivery.Payload)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, delivery.Inbox, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", activitypub.ContentType)
	request.Header.Set("User-Agent", fediverseUserAgent())
	if err := activitypub.Sign(request, body, actorKeyID(delivery.AccountID), key.PrivateKeyPEM); err != nil {
		return 0, err
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxActivityBytes))
	return response.StatusCode, nil
}

// announceProfileUpdate tells followers that a profile changed, so their
// servers refresh the name, bio and avatar they show.
func announceProfileUpdate(accountID string) {
	account, err := federatedAccountByID(accountID)
	if err != nil {
		return
	}
	inboxes, err := followerInboxes(account.ID)
	if err != nil || len(inboxes) == 0 {
		return
	}
	document, err := actorDocument(account)
	if err != nil {
		return
	}
	delete(document, "@context")
	activity := map[string]any{"@context": []any{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"},
		"id": newActivityID(account.ID), "type": "Update", "actor": actorID(account.ID),
		"to": []string{activitypub.PublicAudience}, "object": document}
	if err := enqueueDelivery(account.ID, inboxes, activity); err != nil {
		log.Printf("announce profile update of %s: %v", account.ID, err)
	}
}
