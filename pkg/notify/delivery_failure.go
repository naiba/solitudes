package notify

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/textproto"
	"strconv"

	"github.com/naiba/solitudes/pkg/egress"
)

// Never persist SMTP replies, recipient addresses, or Telegram URLs. The
// underlying error is available to the sender for retry decisions only.
type smtpFailure struct {
	stage string
	cause error
}

func (e *smtpFailure) Unwrap() error { return e.cause }
func (e *smtpFailure) Error() string { return DeliveryFailureCode(e) }

type telegramFailure struct {
	status int
	cause  error
}

func (e *telegramFailure) Unwrap() error { return e.cause }
func (e *telegramFailure) Error() string { return DeliveryFailureCode(e) }

// DeliveryFailureCode uses only fixed labels and protocol status codes.
func DeliveryFailureCode(err error) string {
	if err == nil {
		return ""
	}
	var smtp *smtpFailure
	var telegram *telegramFailure
	var reply *textproto.Error
	var cert *tls.CertificateVerificationError
	var network net.Error
	prefix := ""
	if errors.As(err, &smtp) {
		prefix = "smtp." + smtp.stage + "."
	}
	switch {
	case errors.As(err, &reply) && reply.Code >= 100 && reply.Code <= 599:
		return prefix + strconv.Itoa(reply.Code)
	case errors.As(err, &telegram) && telegram.status >= 400 && telegram.status <= 599:
		return "telegram." + strconv.Itoa(telegram.status)
	case errors.Is(err, errInvalidTelegramResponse):
		return "telegram.invalid_response"
	case errors.Is(err, errTelegramPlaintext):
		return "telegram.non_tls_response"
	case errors.Is(err, ErrTelegramToken):
		return "telegram.token"
	case errors.Is(err, egress.ErrNoProxy):
		return prefix + "proxy_unconfigured"
	case egress.UnexpectedTLSResponse(err):
		return prefix + "non_tls_response"
	case errors.As(err, &cert):
		return prefix + "certificate"
	case egress.IsLocal(err):
		return prefix + "proxy"
	case errors.Is(err, ErrTelegramConnection):
		return "telegram.connection"
	case errors.Is(err, ErrRejected):
		return "rejected"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout():
		return prefix + "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return prefix + "disconnected"
	case errors.As(err, &network):
		return prefix + "network"
	default:
		return prefix + "unknown"
	}
}
