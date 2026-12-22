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

// Share one proxy pool across getWebhookInfo, getMe and setWebhook.
var telegramHTTPClient = egress.ClientWithConnectRetry(15 * time.Second)
var ErrRejected = errors.New("notification rejected")
var ErrWebhookInUse = errors.New("another webhook is configured")
var ErrWebhookMissing = errors.New("webhook not configured")
var ErrWebhookRejected = fmt.Errorf("%w: telegram rejected the webhook", ErrRejected)
var ErrTelegramConnection = errors.New("telegram request failed")
var errTelegramPlaintext = fmt.Errorf("%w: non-TLS response", ErrTelegramConnection)
var ErrTelegramToken = fmt.Errorf("%w: invalid telegram token", ErrRejected)
var errInvalidTelegramResponse = errors.New("invalid telegram response")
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
	client := *telegramHTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, egress.ErrNoProxy) {
			return egress.ErrNoProxy
		}
		if egress.UnexpectedTLSResponse(err) {
			return &egress.LocalError{Err: errTelegramPlaintext}
		}
		if egress.IsLocal(err) {
			return &egress.LocalError{Err: ErrTelegramConnection}
		}
		return ErrTelegramConnection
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
	if status == http.StatusUnauthorized || status == http.StatusNotFound {
		return ErrTelegramToken
	}
	if status >= 400 && status < 500 && status != 408 && status != 429 {
		if method == "setWebhook" {
			return ErrWebhookRejected
		}
		return &telegramFailure{status, ErrRejected}
	}
	if status != 200 || err != nil || !envelope.OK || len(envelope.Result) == 0 {
		if status >= 400 && status <= 599 {
			return &telegramFailure{status, errInvalidTelegramResponse}
		}
		return errInvalidTelegramResponse
	}
	if result != nil && json.Unmarshal(envelope.Result, result) != nil {
		return errInvalidTelegramResponse
	}
	return nil
}

func SendTelegram(token, chat, text string) error {
	return telegramCall(context.Background(), token, "sendMessage", map[string]any{
		"chat_id": chat, "text": text, "link_preview_options": map[string]bool{"is_disabled": true},
	}, nil)
}

// TelegramWebhookStatus checks ownership without consuming any updates.
// Only an explicit empty URL means it is safe to register a webhook.
func TelegramWebhookStatus(ctx context.Context, token, callback string) error {
	var hook struct{ URL *string }
	if err := telegramCall(ctx, token, "getWebhookInfo", struct{}{}, &hook); err != nil {
		return err
	}
	if hook.URL == nil {
		return errInvalidTelegramResponse
	}
	if *hook.URL == "" {
		return ErrWebhookMissing
	}
	if *hook.URL != callback {
		return ErrWebhookInUse
	}
	return nil
}

// Only an explicit admin action may register a webhook. Never take over a
// different site's bot, consume its updates or drop pending messages.
func NotificationBot(ctx context.Context, token, callback, secret string) (string, error) {
	ctx = egress.WithRetryBudget(ctx)
	err := TelegramWebhookStatus(ctx, token, callback)
	register := secret != "" && errors.Is(err, ErrWebhookMissing)
	if err != nil && !register {
		return "", err
	}
	var bot struct{ Username string }
	if err := telegramCall(ctx, token, "getMe", struct{}{}, &bot); err != nil {
		return "", err
	}
	if !botName.MatchString(bot.Username) {
		return "", ErrRejected
	}
	if register {
		var enabled bool
		if err := telegramCall(ctx, token, "setWebhook", map[string]any{"url": callback, "secret_token": secret, "allowed_updates": []string{"message"}}, &enabled); err != nil {
			return "", err
		}
		if !enabled {
			return "", ErrWebhookRejected
		}
	}
	return bot.Username, nil
}
