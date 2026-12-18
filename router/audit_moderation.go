package router

import (
	"net/http"
	"net/url"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// The security audit records who changed access or other people's content.
// Every admin request without its own record used to become a generic
// "admin.operation" with no target: retrying a queue, testing the proxy or
// clearing a cached image each left one, which buried the events that
// matter. Maintenance is now marked routine and moderation names its action
// and object.

// auditRoutine marks a successful request as maintenance that changes no
// one's content or access, so it is not recorded. Failures still are.
func auditRoutine(httpRequest *http.Request) {
	requestValue(httpRequest, "audit_no_change", true)
}

// moderationRecord writes the audit record of one moderation decision,
// with an action name a reviewer can filter on and the object's
// identifier (see auditModeration).
//
// A change made in one transaction writes its record in that transaction
// (writeIn tx): written after the commit, a change could be saved while its
// record failed, and nobody could tell who made it. Database cleanups
// audit their first committed change (moderateInSteps). Operations on
// files write their record before they start (writeIn
// solitudes.System.DB), so whatever part of it was made is recorded; when
// it then fails, the request's failure is recorded too (see
// auditRequestOutcome). A record not written (nothing changed) leaves
// the request routine (see finishModeration).
type moderationRecord func(tx *gorm.DB) error

// auditModeration is the record of one decision of this request. details
// is a server-derived identifier (a host name), never user text.
func auditModeration(writer http.ResponseWriter, httpRequest *http.Request, action, target, details string) moderationRecord {
	return func(tx *gorm.DB) error {
		if err := auditMutation(writer, httpRequest, tx, action, auditIdentifier(target), "", auditIdentifier(details)); err != nil {
			return err
		}
		requestValue(httpRequest, "audit_recorded", true)
		return nil
	}
}

// A long cleanup can outlive the operator's privileges. Check and lock the
// admin in each transaction. Audit the first committed item once. If a
// later transaction is refused, auditRequestOutcome also records the denial.
func moderateInSteps(w http.ResponseWriter, r *http.Request, action, target, details string) moderationRecord {
	admin := currentAccount(w, r)
	record := auditModeration(w, r, action, target, details)
	return func(tx *gorm.DB) error {
		if admin == nil {
			return newHTTPError(http.StatusForbidden)
		}
		if _, err := batchOperator(tx, admin.ID, false, true); err != nil {
			return err
		}
		if requestValue(r, "audit_recorded") == true {
			return nil
		}
		return record(tx)
	}
}

// writeIn writes the record in tx; a nil record writes nothing.
func (record moderationRecord) writeIn(tx *gorm.DB) error {
	if record == nil {
		return nil
	}
	return record(tx)
}

// writeFirst writes the record before a change of several steps or of
// files starts (see moderationRecord); a nil record writes nothing.
func (record moderationRecord) writeFirst() error {
	if record == nil {
		return nil
	}
	return record(solitudes.System.DB)
}

// finishModeration marks a request whose decisions changed nothing (no
// record was written) as routine: re-hiding a hidden response or
// unblocking a picture that was not blocked left a record of a change
// that never was.
func finishModeration(httpRequest *http.Request) {
	if requestValue(httpRequest, "audit_recorded") != true {
		auditRoutine(httpRequest)
	}
}

// auditRefusal records an item of a moderation request that was refused
// (not found, not allowed): the request as a whole succeeded, and a batch
// of refused items, used to probe what exists, left no record at all.
func auditRefusal(writer http.ResponseWriter, httpRequest *http.Request, action, target string, status int, details ...string) error {
	event := model.AuditEvent{Action: action, Outcome: "failure", Reason: "request_rejected", TargetID: auditIdentifier(target),
		Method: httpRequest.Method, Route: requestRoute(httpRequest).Path, Status: status}
	if len(details) > 0 {
		event.Details = auditIdentifier(details[0])
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		event.Outcome, event.Reason = "denied", "authentication_or_permission"
	case status >= 500:
		event.Reason = "internal_error"
	}
	if account := currentAccount(writer, httpRequest); account != nil {
		event.ActorID = account.ID
	}
	if err := saveAudit(httpRequest.Context(), solitudes.System.DB, event); err != nil {
		return err
	}
	requestValue(httpRequest, "audit_recorded", true)
	return nil
}

// auditHost is the host of a remote address for audit details.
func auditHost(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}
