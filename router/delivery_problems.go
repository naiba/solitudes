package router

import (
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// profileUpdateActivity is the activity that carries a profile to followers.
const profileUpdateActivity = "Update Person"

// deliveryProblemWindow is how far back an author is told about deliveries
// that did not arrive; failed deliveries are kept 30 days.
const deliveryProblemWindow = 30 * 24 * time.Hour

// activityName names an activity and what it acts on, such as
// "Create Note" or "Update Person".
func activityName(activity map[string]any) string {
	name, _ := activitypub.DeliveryKey(activity)
	return name
}

// deliveryProblem is one server that did not take an author's content.
type deliveryProblem struct {
	Host     string
	Reason   string // translation key, see deliveryReason
	Status   int
	At       time.Time
	Profile  bool // the refused content was the profile
	Retrying bool // still being retried
}

// deliveryProblems is what an author is told about their outgoing
// fediverse deliveries.
type deliveryProblems struct {
	// Profile lists the servers that did not take the latest profile.
	Profile []deliveryProblem
	// Failed lists servers that refused or never took other content, the
	// latest per server.
	Failed []deliveryProblem
	// ProfileMore and FailedMore count servers beyond the ones listed: a
	// long list buried the account page (one site had 40 dead servers).
	ProfileMore, FailedMore int
	// Retrying counts servers that are unreachable for now; the site keeps
	// trying.
	Retrying int
}

// deliveryProblemsListed is how many servers each list names.
const deliveryProblemsListed = 5

func (p deliveryProblems) Any() bool { return len(p.Profile) > 0 || len(p.Failed) > 0 }

// ProfileCount and FailedCount count every server, listed or not, for the
// one-line summary shown while the details are folded.
func (p deliveryProblems) ProfileCount() int { return len(p.Profile) + p.ProfileMore }

func (p deliveryProblems) FailedCount() int { return len(p.Failed) + p.FailedMore }

// deliveryReason explains an HTTP answer to a delivery in words an author
// understands. A 2xx answer means the server accepted the activity; what it
// does with it afterwards (filters, moderation, its own errors) it does not
// tell, so silent discards cannot be reported.
func deliveryReason(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "delivery_reason_signature"
	case status == http.StatusForbidden:
		return "delivery_reason_refused"
	case status == http.StatusNotFound || status == http.StatusGone:
		return "delivery_reason_gone"
	case status == http.StatusRequestEntityTooLarge:
		return "delivery_reason_too_large"
	case status >= 400 && status < 500 && status != http.StatusTooManyRequests:
		return "delivery_reason_rejected"
	}
	return "delivery_reason_unreachable"
}

func deliveryHost(inbox string) string {
	parsed, err := url.Parse(inbox)
	if err != nil || parsed.Hostname() == "" {
		return inbox
	}
	return parsed.Hostname()
}

// loadDeliveryProblems collects the deliveries of an account that failed
// for good, or have failed at least once and are being retried, in the last
// 30 days.
//
// A delivery given up with its server (see putOffServer) failed without an
// attempt of its own: looking for attempts only, the author whose
// deliveries went with a server another author's had worn out was never
// told.
func loadDeliveryProblems(accountID string) (deliveryProblems, error) {
	var problems deliveryProblems
	var rows []model.FediverseDelivery
	// One busy inbox must not crowd other hosts out before grouping.
	// Keep retries separate so a newer retry cannot hide a final failure.
	host := "regexp_replace(" + queueHostSQL("inbox") + ", ':[0-9]+$', '')"
	ranked := solitudes.System.DB.Model(&model.FediverseDelivery{}).Select("inbox,activity,failed,last_status,updated_at,row_number() OVER (PARTITION BY "+host+", (activity=?), failed ORDER BY updated_at DESC,id DESC) AS position", profileUpdateActivity).
		Where("account_id = ? AND (attempts > 0 OR failed) AND updated_at > ?", accountID, time.Now().Add(-deliveryProblemWindow))
	if err := solitudes.System.DB.Table("(?) AS ranked", ranked).Where("position=1").Order("updated_at DESC").Find(&rows).Error; err != nil {
		return problems, err
	}
	seen := map[string]bool{}
	retrying := map[string]bool{}
	for _, row := range rows {
		host := deliveryHost(row.Inbox)
		if !row.Failed {
			retrying[host] = true
		}
		problem := deliveryProblem{Host: host, Reason: deliveryReason(row.LastStatus), Status: row.LastStatus, At: row.UpdatedAt,
			Profile: row.Activity == profileUpdateActivity, Retrying: !row.Failed}
		key := host
		if problem.Profile {
			key = "profile " + host
		}
		if seen[key] || !row.Failed && !problem.Profile {
			continue
		}
		seen[key] = true
		if problem.Profile {
			problems.Profile = append(problems.Profile, problem)
		} else {
			problems.Failed = append(problems.Failed, problem)
		}
	}
	problems.Retrying = len(retrying)
	sort.SliceStable(problems.Failed, func(i, j int) bool { return problems.Failed[i].At.After(problems.Failed[j].At) })
	if extra := len(problems.Profile) - deliveryProblemsListed; extra > 0 {
		problems.Profile, problems.ProfileMore = problems.Profile[:deliveryProblemsListed], extra
	}
	if extra := len(problems.Failed) - deliveryProblemsListed; extra > 0 {
		problems.Failed, problems.FailedMore = problems.Failed[:deliveryProblemsListed], extra
	}
	return problems, nil
}
