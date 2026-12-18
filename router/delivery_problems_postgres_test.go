//go:build postgres_test

package router

import (
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func addDelivery(t *testing.T, accountID, host, activity string, failed bool, status, attempts int, age time.Duration) {
	t.Helper()
	row := model.FediverseDelivery{AccountID: accountID, Inbox: "https://" + host + "/inbox", Payload: "{}", Activity: activity,
		Attempts: attempts, NextAttemptAt: time.Now().Add(time.Hour), Failed: failed, LastStatus: status}
	if err := solitudes.System.DB.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := solitudes.System.DB.Model(&row).UpdateColumn("updated_at", time.Now().Add(-age)).Error; err != nil {
		t.Fatal(err)
	}
}

// An author learns which servers refused or have not taken their content
// in the last 30 days: the latest profile separately, other content the
// latest per server, at most five named, and how many are being retried.
func TestPostgresDeliveryProblemsForTheAuthor(t *testing.T) {
	db, admin, _, _ := batchFixture(t)
	other := model.Account{Email: "other@example.test", Nickname: "Other", Role: model.RoleUser}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	addDelivery(t, admin.ID, "mastodon.example", profileUpdateActivity, true, 413, 1, time.Hour)
	addDelivery(t, admin.ID, "slow.example", profileUpdateActivity, false, 503, 2, time.Minute)
	addDelivery(t, admin.ID, "queued.example", profileUpdateActivity, false, 0, 0, 0)
	for i := 0; i < 7; i++ {
		addDelivery(t, admin.ID, fmt.Sprintf("dead%d.example", i), "Create Note", true, 410, 1, time.Duration(i)*time.Hour)
	}
	addDelivery(t, admin.ID, "dead0.example", "Create Article", true, 403, 1, 2*time.Hour)
	addDelivery(t, admin.ID, "retrying.example", "Create Note", false, 502, 3, time.Hour)
	addDelivery(t, admin.ID, "old.example", "Create Note", true, 403, 1, 40*24*time.Hour)
	addDelivery(t, other.ID, "elsewhere.example", "Create Note", true, 403, 1, time.Hour)

	for range 201 {
		addDelivery(t, admin.ID, "dead0.example", "Create Note", true, 410, 1, time.Second)
	}
	problems, err := loadDeliveryProblems(admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems.Profile) != 2 || problems.Profile[0].Host != "slow.example" || !problems.Profile[0].Retrying ||
		problems.Profile[1].Host != "mastodon.example" || problems.Profile[1].Reason != "delivery_reason_too_large" {
		t.Fatalf("profile problems %+v", problems.Profile)
	}
	if len(problems.Failed) != deliveryProblemsListed || problems.FailedMore != 2 || problems.Failed[0].Host != "dead0.example" || problems.Failed[0].Status != 410 {
		t.Fatalf("content problems %+v (more %d)", problems.Failed, problems.FailedMore)
	}
	for _, problem := range problems.Failed {
		if problem.Host == "old.example" || problem.Host == "elsewhere.example" || problem.Host == "retrying.example" {
			t.Fatalf("listed %s", problem.Host)
		}
	}
	if problems.Retrying != 2 {
		t.Fatalf("retrying servers %d, want 2 (slow, retrying)", problems.Retrying)
	}
	if none, _ := loadDeliveryProblems(other.ID); len(none.Failed) != 1 || none.Any() == false {
		t.Fatalf("other account %+v", none)
	}
}

// Saving the profile again replaces the earlier copy still queued or refused,
// so a warning about it ends once the author has fixed and saved it.
func TestPostgresNewProfileReplacesRefusedCopies(t *testing.T) {
	db, admin, _, _ := batchFixture(t)
	username := "batch_admin"
	if err := db.Model(&admin).Update("username", username).Error; err != nil {
		t.Fatal(err)
	}
	addDelivery(t, admin.ID, "mastodon.example", profileUpdateActivity, true, 413, 1, time.Hour)
	addDelivery(t, admin.ID, "strict.example", "Create Note", true, 403, 1, time.Hour)
	var saved model.Account
	if err := db.Take(&saved, "id = ?", admin.ID).Error; err != nil {
		t.Fatal(err)
	}
	update, err := profileUpdateDelivery(&saved)
	if err != nil {
		t.Fatal(err)
	}
	work := &outgoingWork{}
	work.deliver(update)
	if err := saveAndSend(work, func(*gorm.DB) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var profileRows, noteRows int64
	if err := db.Model(&model.FediverseDelivery{}).Where("account_id = ? AND activity = ?", admin.ID, profileUpdateActivity).Count(&profileRows).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := db.Model(&model.FediverseDelivery{}).Where("account_id = ? AND activity = ?", admin.ID, "Create Note").Count(&noteRows).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if profileRows != 0 || noteRows != 1 {
		t.Fatalf("after a new profile: %d profile rows (want 0, no followers), %d note rows (want 1)", profileRows, noteRows)
	}
}
