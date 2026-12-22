package notify

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

func mockTelegram(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	previousEndpoint, previousClient := telegramAPIBaseURL, telegramHTTPClient
	t.Cleanup(func() { server.Close(); telegramAPIBaseURL, telegramHTTPClient = previousEndpoint, previousClient })
	telegramAPIBaseURL = server.URL
	telegramHTTPClient = server.Client()
}

func TestTelegramPlainNoticeAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name              string
		status            int
		body              string
		success, rejected bool
		code              string
	}{
		{"ok", 200, `{"ok":true,"result":{"message_id":1}}`, true, false, ""},
		{"http", 400, "sensitive", false, true, "telegram.400"},
		{"body", 200, `{"ok":false,"error_code":403,"description":"sensitive"}`, false, true, "telegram.403"},
		{"temporary", 503, "sensitive", false, false, "telegram.503"},
		{"rate", 429, "sensitive", false, false, "telegram.429"},
		{"malformed", 200, "sensitive", false, false, "telegram.invalid_response"},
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
			if DeliveryFailureCode(err) != tc.code || (err == nil) != tc.success || errors.Is(err, ErrRejected) != tc.rejected || err != nil && (strings.Contains(err.Error(), "sensitive") || strings.Contains(err.Error(), "private-token")) {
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

func TestTelegramWebhookOwnershipAndFailures(t *testing.T) {
	const callback = "https://example.test/hook"
	for _, tc := range []struct {
		name, body, secret string
		want               error
	}{
		{"existing admin", `{"ok":true,"result":{"url":"https://example.test/hook"}}`, "secret", nil},
		{"existing reader", `{"ok":true,"result":{"url":"https://example.test/hook"}}`, "", nil},
		{"unconfigured reader", `{"ok":true,"result":{"url":""}}`, "", ErrWebhookMissing},
		{"missing URL", `{"ok":true,"result":{}}`, "secret", errInvalidTelegramResponse},
		{"null URL", `{"ok":true,"result":{"url":null}}`, "secret", errInvalidTelegramResponse},
		{"null result", `{"ok":true,"result":null}`, "secret", errInvalidTelegramResponse},
		{"invalid token", `{"ok":false,"error_code":401,"description":"private-response"}`, "secret", ErrTelegramToken},
		{"other webhook", `{"ok":true,"result":{"url":"https://example.test/other"}}`, "", ErrWebhookInUse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var queries, names atomic.Int32
			mockTelegram(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/botprivate-key/getWebhookInfo":
					queries.Add(1)
					io.WriteString(w, tc.body)
				case "/botprivate-key/getMe":
					names.Add(1)
					io.WriteString(w, `{"ok":true,"result":{"username":"sample_bot"}}`)
				default:
					t.Error("unexpected request or webhook mutation")
					w.WriteHeader(500)
				}
			})
			name, err := NotificationBot(t.Context(), "private-key", callback, tc.secret)
			if queries.Load() != 1 || !errors.Is(err, tc.want) || err != nil && strings.Contains(err.Error(), "private-") {
				t.Fatalf("queries=%d, error=%v, want %v", queries.Load(), err, tc.want)
			}
			if err == nil && (names.Load() != 1 || name != "sample_bot") || err != nil && (names.Load() != 0 || name != "") {
				t.Fatalf("name=%q, error=%v, queries=%d, names=%d", name, err, queries.Load(), names.Load())
			}
		})
	}
}

func TestTelegramSetupDoesNotFollowRedirectsOrReplayRejections(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     int
		body     string
		rejected bool
	}{
		{"invalid callback", 400, `{"ok":false,"description":"private-response"}`, true},
		{"not enabled", 200, `{"ok":true,"result":false}`, true},
		{"rate limited", 429, `{"ok":false,"error_code":429}`, false},
		{"redirect", 307, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var setups atomic.Int32
			mockTelegram(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/botprivate-key/getWebhookInfo":
					io.WriteString(w, `{"ok":true,"result":{"url":""}}`)
				case "/botprivate-key/getMe":
					io.WriteString(w, `{"ok":true,"result":{"username":"sample_bot"}}`)
				case "/botprivate-key/setWebhook":
					setups.Add(1)
					if tc.code == 307 {
						w.Header().Set("Location", "/another-service")
					}
					w.WriteHeader(tc.code)
					io.WriteString(w, tc.body)
				default:
					t.Error("unexpected request after rejection")
					w.WriteHeader(500)
				}
			})
			name, err := NotificationBot(t.Context(), "private-key", "https://example.test/hook", "private-secret")
			if name != "" || setups.Load() != 1 || err == nil || strings.Contains(err.Error(), "private-") || errors.Is(err, ErrWebhookRejected) != tc.rejected {
				t.Fatalf("name=%q, setups=%d, error=%v", name, setups.Load(), err)
			}
		})
	}
}

func TestTelegramSetupRecoversBeforeSendingAndReusesTunnel(t *testing.T) {
	var tunnels, calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "api.example:80" {
			t.Error("unexpected tunnel destination")
			w.WriteHeader(403)
			return
		}
		conn, stream, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if tunnels.Add(1) < 3 {
			return
		}
		conn.SetDeadline(time.Now().Add(4 * time.Second))
		io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		for _, step := range []struct{ method, result string }{
			{"getWebhookInfo", `{"url":""}`}, {"getMe", `{"username":"sample_bot"}`}, {"setWebhook", "true"},
		} {
			req, err := http.ReadRequest(stream.Reader)
			if err != nil {
				t.Error(err)
				return
			}
			data, err := io.ReadAll(req.Body)
			req.Body.Close()
			if err != nil || req.Method != "POST" || req.URL.Path != "/botkey/"+step.method || !json.Valid(data) {
				t.Errorf("invalid %s request", step.method)
				return
			}
			calls.Add(1)
			body := `{"ok":true,"result":` + step.result + "}"
			fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		}
	}))
	defer proxy.Close()
	if err := egress.Configure(proxy.URL); err != nil {
		t.Fatal(err)
	}
	defer egress.Configure("")
	old := telegramAPIBaseURL
	defer func() { telegramAPIBaseURL = old }()
	telegramAPIBaseURL = "http://api.example"
	name, err := NotificationBot(t.Context(), "key", "https://example.test/hook", "secret")
	if err != nil || name != "sample_bot" || tunnels.Load() != 3 || calls.Load() != 3 || egress.Snapshot().Recovered != 1 {
		t.Fatalf("bot=%q err=%v tunnels=%d calls=%d", name, err, tunnels.Load(), calls.Load())
	}
}

func TestTelegramDoesNotReplayLostResponse(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}))
	defer server.Close()
	proxy := egresstest.Use(t, nil, func(target string) bool { return target == server.Listener.Addr().String() })
	old := telegramAPIBaseURL
	defer func() { telegramAPIBaseURL = old }()
	telegramAPIBaseURL = server.URL
	err := SendTelegram("private-key", "chat", "text")
	if !errors.Is(err, ErrTelegramConnection) || calls.Load() != 1 || len(proxy.Targets()) != 1 || strings.Contains(err.Error(), "private-key") {
		t.Fatal(err, calls.Load(), proxy.Targets())
	}
}
