package notify

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mockTelegram(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	previousEndpoint, previousClient := telegramAPIBaseURL, telegramHTTPClient
	t.Cleanup(func() { server.Close(); telegramAPIBaseURL, telegramHTTPClient = previousEndpoint, previousClient })
	telegramAPIBaseURL = server.URL
	telegramHTTPClient = server.Client
}

func TestTelegramPlainNoticeAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name              string
		status            int
		body              string
		success, rejected bool
	}{
		{"ok", 200, `{"ok":true,"result":{"message_id":1}}`, true, false},
		{"http", 400, "sensitive", false, true},
		{"body", 200, `{"ok":false,"error_code":403,"description":"sensitive"}`, false, true},
		{"temporary", 503, "sensitive", false, false},
		{"rate", 429, "sensitive", false, false},
		{"malformed", 200, "sensitive", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockTelegram(t, func(w http.ResponseWriter, r *http.Request) {
				var msg struct {
					Chat    string `json:"chat_id"`
					Text    string
					Parse   string `json:"parse_mode"`
					Preview struct {
						Disabled bool `json:"is_disabled"`
					} `json:"link_preview_options"`
				}
				if err := json.NewDecoder(r.Body).Decode(&msg); err != nil || msg.Chat != "chat-1" || msg.Text != "snake_case 2*3" || msg.Parse != "" || !msg.Preview.Disabled {
					t.Errorf("unsafe or malformed message: %+v %v", msg, err)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			err := SendTelegram("private-token", "chat-1", "snake_case 2*3")
			if (err == nil) != tc.success || errors.Is(err, ErrRejected) != tc.rejected || err != nil && (strings.Contains(err.Error(), "sensitive") || strings.Contains(err.Error(), "private-token")) {
				t.Errorf("delivery error = %v", err)
			}
		})
	}
}

func TestTelegramSetupProtectsOtherWebhooks(t *testing.T) {
	for _, occupied := range []bool{true, false} {
		t.Run(map[bool]string{true: "occupied", false: "available"}[occupied], func(t *testing.T) {
			calls := make(chan string, 4)
			mockTelegram(t, func(w http.ResponseWriter, r *http.Request) {
				method := strings.TrimPrefix(r.URL.Path, "/botkey/")
				calls <- method
				switch method {
				case "getWebhookInfo":
					address := ""
					if occupied {
						address = "https://other.test/hook"
					}
					json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]string{"url": address}})
				case "getMe":
					io.WriteString(w, `{"ok":true,"result":{"username":"test_bot"}}`)
				case "setWebhook":
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["secret_token"] != "secret" || body["url"] != "https://example.test/hook" || body["drop_pending_updates"] != nil {
						t.Errorf("webhook setup %v: %v", body, err)
					}
					io.WriteString(w, `{"ok":true,"result":true}`)
				default:
					t.Errorf("unexpected method %s", method)
				}
			})
			name, err := NotificationBot(t.Context(), "key", "https://example.test/hook", "secret")
			if occupied {
				if !errors.Is(err, ErrWebhookInUse) || len(calls) != 1 || <-calls != "getWebhookInfo" {
					t.Fatalf("existing webhook changed: %v", err)
				}
			} else if err != nil || name != "test_bot" || len(calls) != 3 || <-calls != "getWebhookInfo" || <-calls != "getMe" || <-calls != "setWebhook" {
				t.Fatalf("setup failed %v", err)
			}
		})
	}
}
