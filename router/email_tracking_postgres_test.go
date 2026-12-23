//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"image/gif"
	"io"
	"mime/quotedprintable"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"strings"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresCommentEmailReceipt(t *testing.T) {
	for _, early := range []bool{false, true} {
		name := "after send"
		if early {
			name = "before SMTP acknowledgement"
		}
		t.Run(name, func(t *testing.T) {
			s := newFollowingTestSite(t, "indie")
			s.pages.Post("/api/comment", commentHandler)
			s.pages.Get("/static/i/{token}", trackEmailRead)
			s.pages.Get("/r/{token}", trackEmailReadRedirect)
			parent := memberCommentOnPost(t, s)
			if err := model.MigrateNotifications(s.db); err != nil {
				t.Fatal(err)
			}
			bindNoticeAccount(t, s, &s.reader, 22, nil)
			telegram := captureTelegram(t)
			var mailBody string
			port, received := startMailCatcherBeforeAck(t, func(raw string) {
				msg, err := mail.ReadMessage(strings.NewReader(raw))
				if err != nil {
					t.Error(err)
					return
				}
				if !strings.Contains(msg.Header.Get("To"), s.reader.Email) {
					t.Error("reply sent to the wrong mailbox")
				}
				data, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
				if err != nil {
					t.Error(err)
					return
				}
				mailBody = string(data)
				if early {
					_, tail, ok := strings.Cut(mailBody, "https://example.test/static/i/")
					token, _, end := strings.Cut(tail, ".gif")
					if !ok || !end || len(token) != 64 {
						t.Error("missing email pixel")
						return
					}
					// Use the mux directly. Waiting for background work here would
					// also wait for this very SMTP transaction.
					pixel := httptest.NewRecorder()
					s.pages.handler.ServeHTTP(pixel, httptest.NewRequest("GET", "https://example.test/static/i/"+token+".gif", nil))
					if pixel.Code != 200 {
						t.Errorf("early pixel: %d", pixel.Code)
					}
				}
			})
			mailFor(t, port)
			body, err := json.Marshal(commentForm{Content: "A reply", Slug: s.post.Slug, Version: 1, ReplyTo: &parent.ID})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "https://example.test/api/comment", bytes.NewReader(body))
			req.Header.Set("Origin", "https://example.test")
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "author-session"})
			result := httptest.NewRecorder()
			s.pages.ServeHTTP(result, req)
			var answer map[string]string
			if result.Code != 200 || json.Unmarshal(result.Body.Bytes(), &answer) != nil || len(answer) != 1 || answer["id"] == "" {
				t.Fatalf("comment response %d: %s", result.Code, result.Body)
			}
			deliverNotifications()
			var delivery model.NotificationDelivery
			if err := s.db.Take(&delivery, "event_id=? AND channel='email' AND kind='reply'", answer["id"]).Error; err != nil || delivery.SentTo != s.reader.Email || delivery.LastFailedTo != "" {
				t.Fatalf("tracked reply destination: %+v, %v", delivery, err)
			}
			location := "/v1?thread=" + answer["id"] + "#comment-" + answer["id"]
			link := articlePathOf(&s.post) + location
			notices, err := readerNotifications(s.db, &s.reader)
			var replies []string
			for _, notice := range notices {
				if notice.Kind == "reply" {
					replies = append(replies, notice.Link)
				}
			}
			if err != nil || len(replies) != 1 || replies[0] != link {
				t.Fatalf("in-app reply links: %v, want %q (%v)", replies, link, err)
			}
			if len(*telegram) != 1 || !strings.HasSuffix((*telegram)[0], "\n"+publicBaseURL()+link) {
				t.Fatalf("Telegram reply link: %v, want %q", *telegram, link)
			}
			check := func(want string) string {
				t.Helper()
				var reply model.Comment
				if err := s.db.Take(&reply, "id=?", answer["id"]).Error; err != nil {
					t.Fatal(err)
				}
				if reply.EmailTrackingToken == nil || reply.EmailReadStatus == nil {
					t.Fatal("reply message not sent")
				}
				if got := *reply.EmailReadStatus; got != want {
					t.Errorf("email status %q, want %q", got, want)
				}
				return *reply.EmailTrackingToken
			}
			want := "unread"
			if early {
				want = "read"
			}
			token := check(want)
			select {
			case <-received:
			default:
				t.Fatal("no message at the SMTP receiver")
			}
			if len(token) != 64 || !strings.Contains(mailBody, "https://example.test/static/i/"+token+".gif") || !strings.Contains(mailBody, "https://example.test/r/"+token) {
				t.Fatal("message missing its pixel or link")
			}
			if err := s.db.Create(&model.ArticleHistory{ArticleID: s.post.ID, Version: 1, Title: s.post.Title, Content: s.post.Content}).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Model(&s.post).UpdateColumns(map[string]any{"slug": "文章?%#", "version": 2}).Error; err != nil {
				t.Fatal(err)
			}
			wantLink := "/" + url.PathEscape("文章?%#") + location
			if code, _, loc := s.page(t, "GET", "/r/"+token, "", nil); code != 302 || loc != wantLink {
				t.Fatalf("tracking redirect after rename: %d %q, want %q", code, loc, wantLink)
			}
			check("read")
			if strings.Contains(mailBody, "A reply") || strings.Contains(mailBody, s.reader.Email) || strings.Contains(mailBody, s.author.Email) || strings.Contains(mailBody, answer["id"]) {
				t.Fatal("private email contained the reply, its identifier or an address")
			}
			if err := s.db.Model(&s.post).UpdateColumn("visibility", "private").Error; err != nil {
				t.Fatal(err)
			}
			if code, _, loc := s.page(t, "GET", "/r/"+token, "", nil); code != 302 || loc != "/" {
				t.Fatalf("tracking link revealed an article after withdrawal: %d %q", code, loc)
			}
		})
	}
}

func TestPostgresTrackingPixelAndRedirectIsolation(t *testing.T) {
	s := newFediverseTestSite(t)
	s.app.Get("/static/i/{token}", trackEmailRead)
	s.app.Get("/r/{token}", trackEmailReadRedirect)
	unread := "unread"
	for _, token := range []string{"opened", "other", "orphan"} {
		cm := model.Comment{EmailTrackingToken: &token, EmailReadStatus: &unread}
		if token != "orphan" {
			cm.ArticleID = &s.post.ID
		}
		if err := s.db.Create(&cm).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, token := range []string{"missing", "orphan"} {
		if code, _, h := s.get(t, "/r/"+token, ""); code != 302 || h.Get("Location") != "/" {
			t.Errorf("%s: %d %v", token, code, h)
		}
	}
	var first []byte
	for _, token := range []string{".gif", "unknown.gif", "opened.gif", "opened.gif"} {
		code, data, h := s.get(t, "/static/i/"+token, "")
		if code != 200 || h.Get("Content-Type") != "image/gif" || !strings.Contains(h.Get("Cache-Control"), "no-store") {
			t.Fatalf("pixel %s: %d %v", token, code, h)
		}
		if first == nil {
			first = data
		}
		img, err := gif.Decode(bytes.NewReader(data))
		if err != nil || !bytes.Equal(first, data) || img.Bounds().Dx() != 1 || img.Bounds().Dy() != 1 {
			t.Fatalf("invalid pixel: %v", err)
		}
		if _, _, _, alpha := img.At(0, 0).RGBA(); alpha != 0 {
			t.Error("pixel is not transparent")
		}
	}
	for token, want := range map[string]string{"opened": "read", "other": "unread", "orphan": "unread"} {
		var cm model.Comment
		if err := s.db.Take(&cm, "email_tracking_token=?", token).Error; err != nil || cm.EmailReadStatus == nil || *cm.EmailReadStatus != want {
			t.Errorf("%s should be %s, got %v: %v", token, want, cm.EmailReadStatus, err)
		}
	}
}
