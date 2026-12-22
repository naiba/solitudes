package notify

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/matcornic/hermes/v2"
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"gopkg.in/gomail.v2"
)

// getDefaultLogoURL returns the default logo URL with cache busting
func getDefaultLogoURL(domain string) string {
	return "https://" + domain + "/logo.png"
}

// getEmailTexts returns email texts based on language
func getEmailTexts(lang string) map[string]string {
	texts := map[string]string{
		"greeting":     "Hi there! 👋",
		"new_reply":    "💬 Someone replied to your comment!",
		"view_article": "Want to continue the conversation? 👇",
		"button_text":  "View & Reply",
		"copyright":    "Copyright © {0}. All rights reserved.",
		"subject":      "💬 New reply to your comment on \"{0}\"",
	}

	// Chinese texts (enhanced with emojis)
	if lang == "zh" {
		texts["greeting"] = "Hi~ 👋"
		texts["new_reply"] = "💬 有人回复了你的评论！"
		texts["view_article"] = "想要继续交流？👇"
		texts["button_text"] = "查看并回复"
		texts["subject"] = "💬 你在「{0}」收到新回复啦"
	}

	return texts
}

// detectLanguage detects user language preference from comment content
func detectLanguage(dist *model.Comment) string {
	// First, try to detect from comment content
	if hasChineseCharacters(dist.Content) {
		return "zh"
	}
	// Fall back to UserAgent detection
	if len(dist.UserAgent) > 0 {
		if hasChineseIndicators(dist.UserAgent) {
			return "zh"
		}
	}
	// Default to English
	return "en"
}

// hasChineseCharacters checks if content contains Chinese characters using unicode.Han
func hasChineseCharacters(content string) bool {
	for _, r := range content {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// hasChineseIndicators checks if UserAgent indicates Chinese locale
func hasChineseIndicators(ua string) bool {
	chineseKeywords := []string{
		"zh-CN",
		"zh_CN",
		"zh-Hans",
		"zh-Hant",
		"zh-TW",
		"zh_TW",
		"Chinese",
	}
	for _, keyword := range chineseKeywords {
		if strings.Contains(ua, keyword) {
			return true
		}
	}
	return false
}

// SendNotice sends only server-authored text and a local link. A private
// message or moderated discussion must never be copied into an inbox.
func SendNotice(recipient, subject, link string) error {
	m := gomail.NewMessage()
	m.SetHeader("From", solitudes.System.Config().Email.User)
	m.SetHeader("To", recipient)
	m.SetHeader("Subject", subject)
	m.SetBody("text/plain", subject+"\n\n"+link)
	return sendEmail(m)
}

// Only a local direct reply has a single private receipt. The article
// author's copy must never mark the parent commenter's message as read.
func SendReplyNotice(dist *model.Comment, trackingToken, lang string) error {
	if lang == "" {
		lang = detectLanguage(dist)
	}
	texts := getEmailTexts(lang)

	domain := solitudes.System.Config().Site.Domain
	// Use tracking redirect URL with secure tracking token (no comment ID needed)
	articleURL := buildTrackingRedirectURL(trackingToken, domain)
	email := hermes.Email{
		Body: hermes.Body{
			Intros: []string{texts["new_reply"]},
			Actions: []hermes.Action{
				{
					Instructions: texts["view_article"],
					Button: hermes.Button{
						Color: "#22BC66",
						Text:  texts["button_text"],
						Link:  articleURL,
					},
				},
			},
		},
	}

	h := hermes.Hermes{
		Product: hermes.Product{
			Name:      solitudes.System.Config().Site.SpaceName,
			Link:      "https://" + domain,
			Logo:      getDefaultLogoURL(domain),
			Copyright: texts["copyright"],
		},
	}

	emailBody, err := h.GenerateHTML(email)
	if err != nil {
		return err
	}

	// Only the direct reply recipient receives the private receipt URL.
	trackingPixelURL := buildTrackingPixelURL(trackingToken, domain)
	trackingPixel := fmt.Sprintf(`<img src="%s" alt="" style="width:1px;height:1px;border:0;" />`, trackingPixelURL)
	// Insert near the end but not at </body> to look more natural
	emailBody = strings.Replace(emailBody, "</body>", trackingPixel+"</body>", 1)

	m := gomail.NewMessage()
	m.SetHeader("From", solitudes.System.Config().Email.User)
	m.SetHeader("To", dist.Email)
	m.SetHeader("Subject", replaceString(texts["subject"], domain))
	m.SetHeader("Content-Language", lang)
	m.SetBody("text/html", emailBody)

	return sendEmail(m)
}

// buildTrackingRedirectURL constructs a tracking redirect URL
// Uses only the secure token to look up comment in database
func buildTrackingRedirectURL(trackingToken, domain string) string {
	return fmt.Sprintf("https://%s/r/%s", domain, trackingToken)
}

// buildTrackingPixelURL constructs the tracking pixel URL for email read tracking
func buildTrackingPixelURL(trackingToken, domain string) string {
	// Use a less obvious path that looks like a regular static resource
	return fmt.Sprintf("https://%s/static/i/%s.gif", domain, trackingToken)
}

// DialSMTP opens the connection to the mail server. It goes through the
// outgoing proxy: a direct connection put the server's address in the
// mail's Received headers. Tests with a local mail catcher dial directly.
var DialSMTP = egress.Dial

// sendEmail sends the message over SMTP. gomail builds the message; the
// delivery is done here because gomail cannot dial through a proxy.
func sendEmail(m *gomail.Message) error {
	cfg := solitudes.System.Config().Email
	// gomail flattens the SMTP error into text. Preserve the response code
	// so a permanent (5xx) rejection is not retried as a transport outage.
	var smtpErr error
	err := gomail.Send(gomail.SendFunc(func(from string, to []string, message io.WriterTo) error {
		smtpErr = deliverMail(cfg.Host, cfg.Port, cfg.User, cfg.Pass, cfg.SSL, from, to, message)
		return smtpErr
	}), m)
	if smtpErr != nil {
		return smtpErr
	}
	return err
}

func deliverMail(host string, port int, user, password string, implicitTLS bool, from string, to []string, message io.WriterTo) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := DialSMTP(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return &smtpFailure{"connect", err}
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))
	tlsConfig := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if implicitTLS {
		secure := tls.Client(conn, tlsConfig)
		if err := secure.HandshakeContext(ctx); err != nil {
			conn.Close()
			return &smtpFailure{"tls", err}
		}
		conn = secure
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return &smtpFailure{"greeting", err}
	}
	defer client.Close()
	if !implicitTLS {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsConfig); err != nil {
				return &smtpFailure{"starttls", err}
			}
		}
	}
	if user != "" {
		if ok, mechanisms := client.Extension("AUTH"); ok {
			var auth smtp.Auth = smtp.PlainAuth("", user, password, host)
			if !strings.Contains(" "+mechanisms+" ", " PLAIN ") && strings.Contains(" "+mechanisms+" ", " LOGIN ") {
				auth = &loginAuth{user: user, password: password}
			}
			if err := client.Auth(auth); err != nil {
				return &smtpFailure{"auth", err}
			}
		}
	}
	if err := client.Mail(from); err != nil {
		return &smtpFailure{"sender", err}
	}
	for _, recipient := range to {
		if err := client.Rcpt(recipient); err != nil {
			return &smtpFailure{"recipient", err}
		}
	}
	writer, err := client.Data()
	if err != nil {
		return &smtpFailure{"data", err}
	}
	if _, err := message.WriteTo(writer); err != nil {
		return &smtpFailure{"body", err}
	}
	if err := writer.Close(); err != nil {
		return &smtpFailure{"ack", err}
	}
	// DATA has already been accepted. Retrying after a failed QUIT would
	// send the same notification or verification link a second time.
	_ = client.Quit()
	return nil
}

// loginAuth is the LOGIN mechanism some servers (Office 365) offer instead
// of PLAIN; like PLAIN it is only used over TLS.
type loginAuth struct{ user, password string }

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("refusing to send the mail password over an unencrypted connection")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(challenge []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(challenge))) {
	case "username:":
		return []byte(a.user), nil
	case "password:":
		return []byte(a.password), nil
	}
	return nil, fmt.Errorf("unexpected LOGIN challenge %q", challenge)
}

// SendVerificationEmail delivers a one-time confirmation link. The caller
// stores only a digest of the token and must never log the raw URL.
func SendVerificationEmail(recipient, verificationURL string) error {
	if solitudes.System.Config().Email.Host == "" || solitudes.System.Config().Email.User == "" {
		return errors.New("SMTP is not configured")
	}
	m := gomail.NewMessage()
	m.SetHeader("From", solitudes.System.Config().Email.User)
	m.SetHeader("To", recipient)
	m.SetHeader("Subject", "Verify your Solitudes email")
	m.SetBody("text/plain", "Confirm your email address to finish registration:\n\n"+verificationURL+"\n\nThis link expires in one hour.")
	return sendEmail(m)
}

// SendEmailChangeConfirmation delivers the link that confirms a new
// address for an existing account. It says what it is for: sent with the
// registration text, its owner could not tell it from a registration
// someone else started with the same address.
func SendEmailChangeConfirmation(recipient, verificationURL string) error {
	if solitudes.System.Config().Email.Host == "" || solitudes.System.Config().Email.User == "" {
		return errors.New("SMTP is not configured")
	}
	m := gomail.NewMessage()
	m.SetHeader("From", solitudes.System.Config().Email.User)
	m.SetHeader("To", recipient)
	m.SetHeader("Subject", "Confirm your new Solitudes email address")
	m.SetBody("text/plain", "This address was given as the new email address of an existing account. Confirm it to use it for that account:\n\n"+
		verificationURL+"\n\nThe account keeps its current address until then. If you did not ask for this, ignore this mail. This link expires in one hour.")
	return sendEmail(m)
}

// replaceString replaces {0} placeholder with value
func replaceString(text, value string) string {
	return strings.ReplaceAll(text, "{0}", value)
}
