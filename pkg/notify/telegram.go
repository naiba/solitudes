package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/naiba/solitudes/pkg/egress"
)

var telegramAPIBaseURL = "https://api.telegram.org"
var telegramHTTPClient = func() *http.Client { return egress.Client(15*time.Second, false) }
var ErrRejected = errors.New("notification rejected")
var ErrWebhookInUse = errors.New("another webhook is configured")
var botName = regexp.MustCompile(`^[A-Za-z0-9_]{5,32}$`)

// Never log an API URL, a Telegram error body, or a network error containing
// the token. Telegram can return ok=false even for a successful HTTP request.
func telegramCall(ctx context.Context, token, method string, input, result any) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, telegramAPIBaseURL+"/bot"+token+"/"+method, bytes.NewReader(data))
	if err != nil {
		return ErrRejected
	}
	req.Header.Set("Content-Type", "application/json")
	client := *telegramHTTPClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("telegram request failed")
	}
	defer resp.Body.Close()
	var envelope struct {
		OK        bool            `json:"ok"`
		Result    json.RawMessage `json:"result"`
		ErrorCode int             `json:"error_code"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&envelope)
	status := resp.StatusCode
	if status == 200 && !envelope.OK {
		status = envelope.ErrorCode
	}
	if status >= 400 && status < 500 && status != 408 && status != 429 {
		return fmt.Errorf("%w (%d)", ErrRejected, status)
	}
	if status != 200 || err != nil || !envelope.OK || len(envelope.Result) == 0 {
		return errors.New("telegram unavailable")
	}
	if result != nil && json.Unmarshal(envelope.Result, result) != nil {
		return errors.New("invalid telegram response")
	}
	return nil
}

func SendTelegram(token, chat, text string) error {
	return telegramCall(context.Background(), token, "sendMessage", map[string]any{
		"chat_id": chat, "text": text, "link_preview_options": map[string]bool{"is_disabled": true},
	}, nil)
}

// Only an explicit admin action may register a webhook. Never take over a
// different site's bot, consume its updates or drop pending messages.
func NotificationBot(ctx context.Context, token, callback, secret string) (string, error) {
	var hook struct{ URL string }
	if err := telegramCall(ctx, token, "getWebhookInfo", struct{}{}, &hook); err != nil {
		return "", err
	}
	if hook.URL != "" && hook.URL != callback {
		return "", ErrWebhookInUse
	}
	if hook.URL == "" && secret == "" {
		return "", errors.New("webhook not configured")
	}
	var bot struct{ Username string }
	if err := telegramCall(ctx, token, "getMe", struct{}{}, &bot); err != nil {
		return "", err
	}
	if !botName.MatchString(bot.Username) {
		return "", ErrRejected
	}
	if secret != "" {
		var enabled bool
		if err := telegramCall(ctx, token, "setWebhook", map[string]any{"url": callback, "secret_token": secret, "allowed_updates": []string{"message"}}, &enabled); err != nil {
			return "", err
		}
		if !enabled {
			return "", ErrRejected
		}
	}
	return bot.Username, nil
}
