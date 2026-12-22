package notify

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/pkg/egress"
)

func TestDeliveryFailureCode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{errors.New("sensitive"), "unknown"},
		{&smtpFailure{"auth", &textproto.Error{Code: 535, Msg: "sensitive"}}, "smtp.auth.535"},
		{&smtpFailure{"ack", io.ErrUnexpectedEOF}, "smtp.ack.disconnected"},
		{&smtpFailure{"connect", context.DeadlineExceeded}, "smtp.connect.timeout"},
		{&smtpFailure{"tls", &tls.CertificateVerificationError{Err: errors.New("sensitive")}}, "smtp.tls.certificate"},
		{&smtpFailure{"connect", &egress.LocalError{Err: errors.New("sensitive")}}, "smtp.connect.proxy"},
		{&telegramFailure{429, errors.New("sensitive")}, "telegram.429"},
		{&telegramFailure{999999, errors.New("sensitive")}, "unknown"},
		{ErrTelegramToken, "telegram.token"},
		{egress.ErrNoProxy, "proxy_unconfigured"},
	} {
		if got := DeliveryFailureCode(tc.err); got != tc.want {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
}

func TestSMTPRejectsPlaintextInTLSTunnel(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	if err := server.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	old := DialSMTP
	t.Cleanup(func() { DialSMTP = old })
	DialSMTP = func(context.Context, string, string) (net.Conn, error) { return client, nil }
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		buffer := make([]byte, 16384)
		if _, err := server.Read(buffer); err != nil || buffer[0] != 22 {
			t.Errorf("missing TLS hello: %v", err)
			return
		}
		if _, err := io.WriteString(server, "HTTP/1.1 502 sensitive\r\n\r\n"); err != nil {
			t.Error(err)
		}
	}()
	err := deliverMail("mail.example", 465, "", "", true, "sender@example.test", []string{"reader@example.test"}, strings.NewReader("sensitive"))
	<-done
	if !egress.IsLocal(err) || DeliveryFailureCode(err) != "smtp.tls.non_tls_response" || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("unexpected TLS result: %v", err)
	}
}

type telegramTransportFailure struct{ cause error }

func (tr telegramTransportFailure) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, tr.cause
}

func TestTelegramConnectionFailureRedaction(t *testing.T) {
	previous := telegramHTTPClient
	t.Cleanup(func() { telegramHTTPClient = previous })
	for _, tc := range []struct {
		err   error
		code  string
		local bool
	}{
		{http.ErrSchemeMismatch, "telegram.non_tls_response", true},
		{&egress.LocalError{Err: errors.New("sensitive proxy")}, "proxy", true},
		{errors.New("sensitive network"), "telegram.connection", false},
	} {
		telegramHTTPClient = &http.Client{Transport: telegramTransportFailure{tc.err}}
		err := SendTelegram("sensitive-token", "sensitive-chat", "sensitive-text")
		if !errors.Is(err, ErrTelegramConnection) || egress.IsLocal(err) != tc.local || DeliveryFailureCode(err) != tc.code {
			t.Errorf("wrong classification for %s: %v", tc.code, err)
		}
		for cause := err; cause != nil; cause = errors.Unwrap(cause) {
			if strings.Contains(cause.Error(), "sensitive") {
				t.Fatal("Telegram error retained private request data")
			}
		}
	}
}
