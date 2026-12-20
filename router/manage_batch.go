package router

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// maxBatchItems bounds one batch request: at most a page or two of a list.
const maxBatchItems = 100

// batchOperation acts on one item of a workspace list. audit names the
// security audit action recorded per changed item; empty means upkeep that
// is not recorded (see auditRoutine).
type batchOperation struct {
	audit string
	// authors may use it on what they may edit (articles); everything
	// else needs an administrator.
	authors bool
	// run acts on one item. record makes the item's audit record (nil for
	// upkeep), which run writes with the change (see moderationRecord).
	run func(account *model.Account, id string, record batchRecord) error
}

// batchRecord makes the audit record of one item, named by target and
// details (see auditModeration); its records are nil for upkeep.
type batchRecord func(target, details string) moderationRecord

func batchComment(spam *bool) func(*model.Account, string, batchRecord) error {
	return func(_ *model.Account, id string, record batchRecord) error {
		cm, err := commentForModeration(id, "")
		if err != nil {
			return err
		}
		if spam == nil {
			return deleteCommentAndWithdraw(cm, record(cm.ID, ""))
		}
		changed, err := setCommentSpam(cm, *spam, "", record(cm.ID, ""))
		if err == nil && !changed {
			err = errBatchUnchanged
		}
		return err
	}
}

// batchByID acts on an item named by its id, which its record names too.
func batchByID(run func(id string, record moderationRecord) error) func(*model.Account, string, batchRecord) error {
	return func(_ *model.Account, id string, record batchRecord) error { return run(id, record(id, "")) }
}

// batchUpkeep is upkeep on an item named by its id: nothing to record.
func batchUpkeep(run func(id string) error) func(*model.Account, string, batchRecord) error {
	return func(_ *model.Account, id string, _ batchRecord) error { return run(id) }
}

var (
	batchSpam, batchHam = true, false
	// errBatchUnchanged: the item already had that state; not a failure,
	// and nothing to record. The single actions answer it as done.
	errBatchUnchanged = errors.New("unchanged")
)

var batchOperations = map[string]map[string]batchOperation{
	"comments": {
		"delete":  {audit: "comment.delete", run: batchComment(nil)},
		"spam":    {audit: "comment.spam", run: batchComment(&batchSpam)},
		"restore": {audit: "comment.restore", run: batchComment(&batchHam)},
	},
	"articles": {
		"delete": {audit: "article.delete", authors: true, run: func(account *model.Account, id string, record batchRecord) error {
			if _, err := uuid.Parse(id); err != nil {
				return newHTTPError(http.StatusNotFound)
			}
			return deleteArticleByID(account, id, record(id, ""))
		}},
	},
	"webmentions": {
		"hide": {audit: "webmention.hide", run: batchByID(func(id string, record moderationRecord) error {
			return moderateWebmentionByID(id, "hide", record)
		})},
		"show": {audit: "webmention.show", run: batchByID(func(id string, record moderationRecord) error {
			return moderateWebmentionByID(id, "show", record)
		})},
		"delete": {audit: "webmention.delete", run: batchByID(deleteWebmentionByID)},
	},
	"outgoing-webmentions": {
		"resend": {run: batchUpkeep(resendOutgoingWebmentionByID)},
		"delete": {run: batchUpkeep(func(id string) error { return deleteByUUID(&model.OutgoingWebmention{}, id) })},
	},
	"fediverse-followers": {
		// A follower is named "<local account ID> <remote actor ID>".
		"remove": {audit: "fediverse.follower.remove", run: func(_ *model.Account, id string, record batchRecord) error {
			accountID, actor, _ := strings.Cut(id, " ")
			return removeFollower(accountID, actor, record(accountID, auditHost(actor)))
		}},
	},
	"fediverse-deliveries": {
		"retry": {run: batchUpkeep(func(id string) error {
			return updateByUUID(&model.FediverseDelivery{}, id, deliveryRestart(), wakeDeliveryWorker, "NOT held_for_parent")
		})},
		"discard": {run: batchUpkeep(func(id string) error {
			if id == "" {
				return newHTTPError(http.StatusNotFound)
			}
			return discardDelivery(id)
		})},
	},
	"fediverse-blocks": {
		"unblock": {audit: "fediverse.block.delete", run: func(_ *model.Account, id string, record batchRecord) error {
			return deleteFediverseBlockByID(id, func(block *model.FediverseBlock) moderationRecord {
				return record(block.ID, blockAuditHost(block.Target))
			})
		}},
	},
	"fediverse-following": {
		"remove": {audit: "fediverse.following.remove", run: func(_ *model.Account, id string, record batchRecord) error {
			return removeMemberFollow(id, func(source *model.FollowedSource) moderationRecord {
				return record(source.AccountID, auditHost(source.Target))
			})
		}},
	},
	"remote-posts": {
		"delete": {audit: "fediverse.post.delete", run: func(_ *model.Account, id string, record batchRecord) error {
			return deleteRemotePostByID(id, func(post *model.RemotePost) moderationRecord { return record(post.ID, auditHost(post.URL)) })
		}},
		"release": {audit: "fediverse.post.release", run: batchByID(releaseRemotePost)},
	},
	"media": {
		"delete": {audit: "media.delete", run: batchByID(deleteMediaFile)},
	},
	"image-cache": {
		// A blocked image is left as it is: deleting it is not unblocking
		// it (see moderateImageCacheEntry).
		"delete": {run: batchUpkeep(func(name string) error {
			if err := moderateImageCacheEntry(name, "delete", nil); err != errImageBlockKept {
				return err
			}
			return errBatchUnchanged
		})},
		"block": {audit: "image.block", run: batchByID(func(name string, record moderationRecord) error {
			return moderateImageCacheEntry(name, "block", record)
		})},
		"unblock": {audit: "image.unblock", run: batchByID(func(name string, record moderationRecord) error {
			return moderateImageCacheEntry(name, "unblock", record)
		})},
	},
	"tags": {
		"delete": {run: batchUpkeep(deleteTagByName)},
	},
}

type batchRequest struct {
	Action string   `json:"action"`
	IDs    []string `json:"ids"`
}

type batchResult struct {
	Done      int      `json:"done"`
	Unchanged int      `json:"unchanged"`
	Failed    []string `json:"failed"`
}

func batchOperator(db *gorm.DB, id string, authors, lock bool) (*model.Account, error) {
	current, err := readPreparedAccount(db, id, lock)
	if err == nil && (current == nil || current.DisabledAt != nil || !current.Role.IsAdmin() && !(authors && current.Role.CanPublish())) {
		err = newHTTPError(http.StatusForbidden)
	}
	return current, err
}

// batchHandler applies one action to the items selected on a workspace list.
// Items are handled one by one with the same code as the single actions;
// one failing does not stop the rest, and the answer lists which failed.
func batchHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	operations, ok := batchOperations[routeParam(httpRequest, "kind")]
	if !ok {
		return newHTTPError(http.StatusNotFound)
	}
	var input batchRequest
	if err := decodeRequestBody(httpRequest, &input); err != nil {
		return newHTTPError(http.StatusBadRequest)
	}
	operation, ok := operations[input.Action]
	if !ok {
		return newHTTPError(http.StatusBadRequest)
	}
	account := currentAccount(writer, httpRequest)
	if account == nil || !account.Role.IsAdmin() && !(operation.authors && account.Role.CanPublish()) {
		return newHTTPError(http.StatusForbidden)
	}
	if len(input.IDs) == 0 || len(input.IDs) > maxBatchItems {
		return newHTTPError(http.StatusBadRequest)
	}
	seen := make(map[string]bool, len(input.IDs))
	for _, id := range input.IDs {
		// The composite key includes a UUID in addition to the full actor URI.
		tooLong := len(id) > 2048
		if routeParam(httpRequest, "kind") == "fediverse-followers" {
			owner, actor, ok := strings.Cut(id, " ")
			tooLong = !ok || len(owner) > 36 || len(actor) > 2048
		}
		if id == "" || tooLong || seen[id] {
			return newHTTPError(http.StatusBadRequest)
		}
		seen[id] = true
	}
	result := batchResult{Failed: []string{}}
	// PostgreSQL accepts noncanonical UUIDs that the audit sanitizer drops.
	auditID := func(raw string) string {
		if routeParam(httpRequest, "kind") == "fediverse-followers" {
			raw, _, _ = strings.Cut(raw, " ")
		}
		if id, err := uuid.Parse(raw); err == nil {
			return id.String()
		}
		return raw
	}
	record := func(target, details string) moderationRecord {
		if operation.audit == "" {
			return nil
		}
		return auditModeration(writer, httpRequest, operation.audit, auditID(target), details)
	}
	for _, id := range input.IDs {
		// A long-running batch can outlive the operator's privileges.
		current, err := batchOperator(solitudes.System.DB, account.ID, operation.authors, false)
		if err == nil {
			err = operation.run(current, id, record)
		}
		switch {
		case errors.Is(err, errBatchUnchanged):
			result.Unchanged++
			continue
		case err != nil:
			var known *httpError
			if !errors.As(err, &known) {
				log.Printf("batch %s %s: %v", routeParam(httpRequest, "kind"), input.Action, err)
			}
			result.Failed = append(result.Failed, id)
			// A refused or failed item is recorded (see auditRefusal): a
			// batch of items refused, used to probe what exists, left no
			// record.
			// Routine upkeep is quiet on success only.
			action := operation.audit
			details := ""
			if action == "" {
				action = "admin.operation"
				details = routeParam(httpRequest, "kind") + "." + input.Action
			}
			status := http.StatusInternalServerError
			if known != nil {
				status = known.Code
			}
			if err := auditRefusal(writer, httpRequest, action, auditID(id), status, details); err != nil {
				return err
			}
			continue
		}
		result.Done++
	}
	// Upkeep, and a batch that changed and refused nothing, are routine;
	// a batch whose items all failed was marked routine too, and left no
	// trace of what was tried.
	if len(result.Failed) == 0 {
		finishModeration(httpRequest)
	}
	return writeJSON(writer, http.StatusOK, result)
}
