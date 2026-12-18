//go:build postgres_test

package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/naiba/solitudes/internal/model"
)

// A source whose text is not valid UTF-8 (or holds NUL) is stored with its
// text made valid. PostgreSQL refused the write (SQLSTATE 22021), the row
// stayed due with its attempts and time unchanged, and every pass fetched
// the source again, the row counting against the queue's quota for good:
// enough of them refused every new Webmention with 429.
func TestPostgresAWebmentionWithInvalidTextIsStoredNotStuck(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, replyEntryHTML("https://example.test/story", "Broken \xff\xfe bytes and a \x00 NUL."))
	}))
	t.Cleanup(server.Close)
	mention := queueWebmention(t, db, article, server.URL+"/broken")
	verifyDueWebmentions(server.Client())
	var stored model.Webmention
	if err := db.Take(&stored, "id = ?", mention.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.NeedsCheck || stored.Status != model.WebmentionVerified || !utf8.ValidString(stored.Content) ||
		strings.ContainsRune(stored.Content, 0) || !strings.Contains(stored.Content, "bytes and a") {
		t.Fatalf("a source with invalid text: needs check %v, status %s, content %q", stored.NeedsCheck, stored.Status, stored.Content)
	}
}

// A check whose result the database refuses as data (SQLSTATE class 22:
// a value out of range, too long) counts as a failed check of the source,
// like a source that cannot be read: the row is checked again later and
// given up after the last attempt. Left as it was, it stayed due and was
// fetched again at every pass.
func TestPostgresAWebmentionTheDatabaseRefusesIsCountedNotStuck(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, replyEntryHTML("https://example.test/story", "A reply the database refuses."))
	}))
	t.Cleanup(server.Close)
	for _, statement := range []string{
		`CREATE FUNCTION refuse_verified_webmentions() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF NEW.status = 'verified' THEN RAISE EXCEPTION 'value out of range' USING ERRCODE = '22003'; END IF;
				RETURN NEW;
			END $$`,
		`CREATE TRIGGER refuse_verified_webmentions BEFORE UPDATE ON webmentions FOR EACH ROW EXECUTE FUNCTION refuse_verified_webmentions()`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	mention := queueWebmention(t, db, article, server.URL+"/refused")
	verifyDueWebmentions(server.Client())
	var stored model.Webmention
	if err := db.Take(&stored, "id = ?", mention.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Attempts != 1 || !stored.NextCheckAt.After(time.Now()) {
		t.Fatalf("a refused check: %d attempts, next check %v", stored.Attempts, stored.NextCheckAt)
	}
	// The last attempt gives the notification up.
	if err := db.Model(&stored).Updates(map[string]any{"attempts": maxWebmentionAttempts - 1, "next_check_at": time.Now().Add(-time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	verifyDueWebmentions(server.Client())
	var left int64
	if err := db.Model(&model.Webmention{}).Where("id = ?", mention.ID).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 0 {
		t.Fatal("a notification refused at every check stays queued")
	}
}
