package router

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
)

func TestMentionDiscoveryRetryBudget(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	job := model.ArticleMentionRetry{Handle: "@reader@example.org"}
	schedule := func(err error, at time.Time, attempts int, delay time.Duration) {
		t.Helper()
		a := model.Article{}
		deferMention(&a, job, err, at)
		if delay == 0 {
			if a.MentionFailures != 1 || len(a.MentionRetries) != 0 || a.MentionNextAttemptAt != nil {
				t.Fatalf("exhausted job kept: %+v", a.MentionRetries)
			}
			return
		}
		if a.MentionFailures != 0 || len(a.MentionRetries) != 1 || a.MentionNextAttemptAt == nil || !a.MentionNextAttemptAt.Equal(at.Add(delay)) {
			t.Fatalf("unexpected next retry: %+v", a.MentionRetries)
		}
		job = a.MentionRetries[0]
		if job.Attempts != attempts || !job.Next.Equal(*a.MentionNextAttemptAt) {
			t.Fatalf("attempt %d: %+v", attempts, job)
		}
	}
	schedule(egress.ErrNoProxy, now, 0, 5*time.Minute)
	schedule(egress.ErrNoProxy, now.Add(localFailureGrace-time.Microsecond), 0, 5*time.Minute)
	schedule(egress.ErrNoProxy, now.Add(localFailureGrace), 1, time.Minute)
	now = job.Next
	for attempts := 2; attempts < 6; attempts++ {
		schedule(errors.New("unavailable"), now, attempts, time.Minute<<(attempts-1))
		if job.LocalFailureSince != nil {
			t.Fatal("remote error did not end local grace")
		}
		now = job.Next
	}
	schedule(errors.New("unavailable"), now, 6, 0)
}

func TestRuntimeDeliverySummary(t *testing.T) {
	if got := (runtimeCounters{}).DeliverySummary(); got != "—" {
		t.Fatal(got)
	}
	before := operationSnapshot()
	recordDelivery(time.Second, true, false)
	recordDelivery(2*time.Second, false, true)
	recordDelivery(3*time.Second, false, false)
	c := operationSnapshot()
	delta := runtimeCounters{Delivered: c.Delivered - before.Delivered, Rejected: c.Rejected - before.Rejected, Deferred: c.Deferred - before.Deferred, DeliveryTime: c.DeliveryTime - before.DeliveryTime}
	if delta.Delivered != 1 || delta.Rejected != 1 || delta.Deferred != 1 || delta.DeliverySummary() != "33.3% · 2000 ms" {
		t.Fatal(delta)
	}
}
