package router

import (
	"testing"

	"github.com/naiba/solitudes/pkg/translator"
)

func TestNotificationFailureReason(t *testing.T) {
	t.Chdir("..")
	_, admin := translator.Build("indie", "default")
	en, _ := admin.GetTranslator("en")
	tr := &translator.Translator{Translator: en, Trans: en}
	for code, want := range map[string]string{
		"":                          "No failure reason recorded",
		"smtp.recipient.550":        "Rejected by the service",
		"smtp.data.450":             "Service temporarily unavailable",
		"smtp.auth.535":             "Authentication failed",
		"smtp.connect.proxy":        "Outgoing proxy unavailable",
		"proxy_unconfigured":        "Outgoing proxy unavailable",
		"smtp.tls.certificate":      "Could not establish a secure connection",
		"telegram.non_tls_response": "Could not establish a secure connection",
		"smtp.connect.timeout":      "Connection timed out",
		"smtp.ack.disconnected":     "Connection failed or closed",
		"telegram.400":              "Rejected by the service",
		"telegram.401":              "Authentication failed",
		"telegram.403":              "The bot cannot send to this chat",
		"telegram.408":              "Connection timed out",
		"telegram.429":              "Telegram rate limit reached",
		"telegram.500":              "Service temporarily unavailable",
		"telegram.invalid_response": "Invalid Telegram response",
		"telegram.600":              "Unknown error",
		"unrecognized":              "Unknown error",
	} {
		if got := notificationFailureReason(tr, code); got != want {
			t.Errorf("reason for %q = %q, want %q", code, got, want)
		}
	}
}
