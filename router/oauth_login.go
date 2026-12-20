package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-uuid"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"golang.org/x/oauth2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
)

const oauthStateCookie = "solitudes_oauth_state"

// The proxy may spend several seconds selecting a working exit for each
// host. A single 12s deadline used to expire between token and profile.
const loginProviderTimeout = 25 * time.Second

var errLoginProviderUnavailable = newHTTPError(http.StatusServiceUnavailable, "sign-in provider temporarily unavailable")

type upstreamIdentity struct {
	Login    string
	Subject  string
	Email    string
	Name     string
	Verified bool
}

func upstreamConfig(provider string) (*oauth2.Config, error) {
	cfg := solitudes.System.Config().Auth
	callback := publicBaseURL() + "/auth/" + provider + "/callback"
	// Both providers accept credentials in the form. Auto-detection retries
	// a one-use code on any error, including a lost response from the proxy.
	switch provider {
	case "github":
		if cfg.GitHub.ClientID == "" || cfg.GitHub.ClientSecret == "" {
			break
		}
		return &oauth2.Config{
			ClientID: cfg.GitHub.ClientID, ClientSecret: cfg.GitHub.ClientSecret,
			RedirectURL: callback, Scopes: []string{"read:user", "user:email"},
			Endpoint: oauth2.Endpoint{AuthURL: "https://github.com/login/oauth/authorize", TokenURL: "https://github.com/login/oauth/access_token", AuthStyle: oauth2.AuthStyleInParams},
		}, nil
	case "google":
		if cfg.Google.ClientID == "" || cfg.Google.ClientSecret == "" {
			break
		}
		return &oauth2.Config{
			ClientID: cfg.Google.ClientID, ClientSecret: cfg.Google.ClientSecret,
			RedirectURL: callback, Scopes: []string{"openid", "email", "profile"},
			Endpoint: oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token", AuthStyle: oauth2.AuthStyleInParams},
		}, nil
	}
	return nil, newHTTPError(http.StatusNotFound)
}

func upstreamOIDC(ctx context.Context) (rp.RelyingParty, error) {
	cfg := solitudes.System.Config().Auth.OIDC
	u, err := url.Parse(cfg.Issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, newHTTPError(http.StatusNotFound)
	}
	return rp.NewRelyingPartyOIDC(ctx, cfg.Issuer, cfg.ClientID, cfg.ClientSecret,
		publicBaseURL()+"/auth/oidc/callback", []string{"openid", "email", "profile"}, rp.WithHTTPClient(loginProviderClient()))
}

func beginOAuthLogin(writer http.ResponseWriter, httpRequest *http.Request) error {
	return startOAuthLogin(writer, httpRequest, false)
}

func beginOAuthLink(writer http.ResponseWriter, httpRequest *http.Request) error {
	return startOAuthLogin(writer, httpRequest, true)
}

func startOAuthLogin(writer http.ResponseWriter, httpRequest *http.Request, link bool) error {
	if !validSiteDomain() {
		return newHTTPError(http.StatusServiceUnavailable, "external login requires a public site domain")
	}
	provider := routeParam(httpRequest, "provider")
	verifier := oauth2.GenerateVerifier()
	state, err := newSecret()
	if err != nil {
		return err
	}
	nonce, err := newSecret()
	if err != nil {
		return err
	}
	attempt := model.OAuthAttempt{
		Provider: provider, StateHash: secretHash(state), Verifier: verifier, Nonce: nonce,
		ExpiresAt: time.Now().Add(10 * time.Minute), ReturnTo: safeReturnPath(queryValue(httpRequest, "return_to")),
	}
	if link {
		if currentAccount(writer, httpRequest) == nil {
			return newHTTPError(http.StatusUnauthorized)
		}
		attempt.AccountID = &currentAccount(writer, httpRequest).ID
	}
	var target string
	if provider == "oidc" {
		ctx, cancel := context.WithTimeout(httpRequest.Context(), loginProviderTimeout)
		defer cancel()
		party, err := upstreamOIDC(ctx)
		if err != nil {
			if providerUnavailable(err) {
				return errLoginProviderUnavailable
			}
			return err
		}
		target = rp.AuthURL(state, party, rp.WithCodeChallenge(oidc.NewSHACodeChallenge(verifier)),
			func() []oauth2.AuthCodeOption { return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("nonce", nonce)} })
	} else {
		config, err := upstreamConfig(provider)
		if err != nil {
			return err
		}
		target = config.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier))
	}
	if err := solitudes.System.DB.Create(&attempt).Error; err != nil {
		return err
	}
	http.SetCookie(writer, &http.Cookie{
		Name: oauthStateCookie, Value: state, Path: "/auth/", MaxAge: 600,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: requestScheme(httpRequest) == "https",
	})
	// Starting the flow does not mean an external identity was linked.
	if link {
		requestValue(httpRequest, "audit_no_change", true)
	}
	return redirectResponse(writer, httpRequest, target, http.StatusFound)
}

func oauthCallback(writer http.ResponseWriter, httpRequest *http.Request) error {
	state := queryValue(httpRequest, "state")
	if len(state) != 64 || state != requestCookie(httpRequest, oauthStateCookie) {
		return newHTTPError(http.StatusBadRequest, "invalid OAuth state")
	}
	http.SetCookie(writer, &http.Cookie{Name: oauthStateCookie, Value: "", Path: "/auth/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: requestScheme(httpRequest) == "https"})
	var attempt model.OAuthAttempt
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("state_hash = ? AND provider = ? AND expires_at > ?", secretHash(state), routeParam(httpRequest, "provider"), time.Now()).
			Take(&attempt).Error; err != nil {
			return err
		}
		return tx.Delete(&attempt).Error
	})
	if err != nil {
		return newHTTPError(http.StatusBadRequest, "expired OAuth state")
	}
	if queryValue(httpRequest, "error") != "" || queryValue(httpRequest, "code") == "" {
		return newHTTPError(http.StatusBadRequest, "OAuth authorization declined")
	}
	ctx, cancel := context.WithTimeout(httpRequest.Context(), 2*loginProviderTimeout)
	defer cancel()
	identity, err := exchangeUpstreamIdentity(ctx, attempt.Provider, queryValue(httpRequest, "code"), attempt.Verifier, attempt.Nonce)
	// Transport failures say nothing about ownership of the email address.
	// Never return the raw exchange error, which can include provider data.
	if providerUnavailable(err) {
		recordOperation(func(c *runtimeCounters) { c.ProviderUnavailable++ })
		return errLoginProviderUnavailable
	}
	if err != nil || !identity.Verified || identity.Subject == "" {
		recordOperation(func(c *runtimeCounters) { c.IdentityRejected++ })
		return newHTTPError(http.StatusUnauthorized, "unable to verify external identity and email")
	}
	recordOperation(func(c *runtimeCounters) { c.IdentityVerified++ })
	account, err := findOrLinkExternalIdentity(&attempt, identity, currentAccount(writer, httpRequest))
	if err != nil {
		return err
	}
	if attempt.AccountID == nil {
		if err := issueLoginSession(writer, httpRequest, account, false); err != nil {
			return err
		}
	}
	if attempt.AccountID != nil && attempt.ReturnTo == "" {
		return redirectResponse(writer, httpRequest, "/account/security", http.StatusFound)
	}
	if attempt.ReturnTo != "" {
		return redirectResponse(writer, httpRequest, attempt.ReturnTo, http.StatusFound)
	}
	return redirectResponse(writer, httpRequest, "/account", http.StatusFound)
}

// Reveal at most the endpoints, without disclosing the length or the
// entire identifier for one- or two-character logins.
func maskedLogin(value string) string {
	chars := []rune(strings.TrimSpace(value))
	if len(chars) < 3 {
		return "•••"
	}
	return string(chars[0]) + "•••" + string(chars[len(chars)-1])
}

func findOrLinkExternalIdentity(attempt *model.OAuthAttempt, identity upstreamIdentity, loggedIn *model.Account) (*model.Account, error) {
	email := strings.ToLower(strings.TrimSpace(identity.Email))
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || len(email) > 254 {
		return nil, newHTTPError(http.StatusUnauthorized)
	}
	if attempt.AccountID != nil && (loggedIn == nil || loggedIn.ID != *attempt.AccountID) {
		return nil, newHTTPError(http.StatusForbidden)
	}
	// Keep only a display hint from the verified login. A display name
	// is not a login and can describe an unrelated person.
	local, _, _ := strings.Cut(email, "@")
	hint := maskedLogin(local)
	if attempt.Provider == "github" {
		hint = ""
		if identity.Login != "" {
			hint = maskedLogin(identity.Login)
		}
	}
	var account model.Account
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var linked model.ExternalIdentity
		err := tx.Where("provider = ? AND subject = ?", attempt.Provider, identity.Subject).Take(&linked).Error
		if err == nil {
			if attempt.AccountID != nil && linked.AccountID != *attempt.AccountID {
				return newHTTPError(http.StatusConflict)
			}
			if err := tx.Take(&account, "id = ? AND disabled_at IS NULL AND email_verified_at IS NOT NULL", linked.AccountID).Error; err != nil {
				return err
			}
			if hint != "" && hint != linked.LoginHint {
				return tx.Model(&linked).UpdateColumn("login_hint", hint).Error
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if attempt.AccountID != nil {
			account = *loggedIn
		} else {
			// Another account's address waiting for confirmation is taken
			// too, as the sign-up form takes it (see registration): given to
			// a new account, the other account's confirmation failed for good.
			if err := lockEmailAddress(tx, email); err != nil {
				return err
			}
			err = tx.Where("email = ? OR pending_email = ?", email, email).Take(&account).Error
			if err == nil {
				return newHTTPError(http.StatusConflict, "email already registered; sign in and link this provider")
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			now := time.Now()
			name := strings.TrimSpace(identity.Name)
			id, err := uuid.GenerateUUID()
			if err != nil {
				return err
			}
			account = model.Account{ID: id, Email: email, Nickname: name, Role: model.RoleUser, EmailVerifiedAt: &now}
			handle, err := model.ReaderHandle(tx, &account)
			if err != nil {
				return err
			}
			account.Username, account.ReaderIdentity = &handle, true
			// A new reader's display name is public on other servers too.
			// Never derive it from a login address when the provider omits it.
			if name == "" || strings.EqualFold(name, email) {
				account.Nickname = handle
			}
			if err := tx.Create(&account).Error; err != nil {
				return err
			}
		}
		id, err := uuid.GenerateUUID()
		if err != nil {
			return err
		}
		return tx.Create(&model.ExternalIdentity{ID: id, AccountID: account.ID, Provider: attempt.Provider, Subject: identity.Subject, LoginHint: hint}).Error
	})
	if err != nil {
		return nil, err
	}
	return &account, nil
}

func providerUnavailable(err error) bool {
	var requestErr *url.Error
	var tokenErr *oauth2.RetrieveError
	if errors.As(err, &tokenErr) {
		return tokenErr.ErrorCode == "temporarily_unavailable" || tokenErr.ErrorCode == "server_error" ||
			tokenErr.Response != nil && transientStatus(tokenErr.Response.StatusCode)
	}
	return errors.Is(err, errLoginProviderUnavailable) || egress.IsLocal(err) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &requestErr)
}

func exchangeUpstreamIdentity(ctx context.Context, provider, code, verifier, nonce string) (upstreamIdentity, error) {
	if provider == "oidc" {
		party, err := upstreamOIDC(ctx)
		if err != nil {
			return upstreamIdentity{}, err
		}
		tokens, err := rp.CodeExchange[*oidc.IDTokenClaims](ctx, code, party, rp.WithCodeVerifier(verifier))
		if err != nil || tokens.IDTokenClaims == nil {
			return upstreamIdentity{}, fmt.Errorf("verify OIDC ID token: %w", err)
		}
		claims := tokens.IDTokenClaims
		if claims.Nonce != nonce {
			return upstreamIdentity{}, errors.New("OIDC nonce mismatch")
		}
		return upstreamIdentity{Subject: claims.Subject, Email: claims.Email,
			Name: claims.Name, Verified: bool(claims.EmailVerified)}, nil
	}
	config, err := upstreamConfig(provider)
	if err != nil {
		return upstreamIdentity{}, err
	}
	client := loginProviderClient()
	defer client.CloseIdleConnections()
	token, err := config.Exchange(context.WithValue(ctx, oauth2.HTTPClient, client), code, oauth2.VerifierOption(verifier))
	if err != nil {
		return upstreamIdentity{}, err
	}
	if provider == "google" {
		var user struct {
			Sub           string `json:"sub"`
			Email         string `json:"email"`
			Name          string `json:"name"`
			EmailVerified bool   `json:"email_verified"`
		}
		if err := oauthGetJSON(ctx, client, "https://openidconnect.googleapis.com/v1/userinfo", token.AccessToken, &user); err != nil {
			return upstreamIdentity{}, err
		}
		return upstreamIdentity{Subject: user.Sub, Email: user.Email, Name: user.Name, Verified: user.EmailVerified}, nil
	}
	var user struct {
		ID    int64  `json:"id"`
		Name  string `json:"name"`
		Login string `json:"login"`
	}
	if err := oauthGetJSON(ctx, client, "https://api.github.com/user", token.AccessToken, &user); err != nil {
		return upstreamIdentity{}, err
	}
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := oauthGetJSON(ctx, client, "https://api.github.com/user/emails", token.AccessToken, &emails); err != nil {
		return upstreamIdentity{}, err
	}
	for _, e := range emails {
		if e.Primary && e.Verified {
			name := user.Name
			if name == "" {
				name = user.Login
			}
			return upstreamIdentity{Subject: strconv.FormatInt(user.ID, 10), Email: e.Email, Name: name, Verified: true, Login: user.Login}, nil
		}
	}
	return upstreamIdentity{}, errors.New("GitHub has no verified primary email")
}

func oauthGetJSON(ctx context.Context, client *http.Client, endpoint, accessToken string, target interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if transientStatus(resp.StatusCode) {
		return errLoginProviderUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("identity endpoint status %d", resp.StatusCode)
	}
	start := time.Now()
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(target)
	egress.RecordParsing(start, err)
	return err
}

// loginProviderClient reaches GitHub, Google and the configured OIDC issuer
// through the outgoing proxy, like every other request to another server.
func loginProviderClient() *http.Client {
	client := egress.LoginClient(loginProviderTimeout)
	// Discovery and key sets can move. Never replay a code exchange or
	// forward bearer credentials, even when the redirect changes POST to GET.
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if next.URL.Scheme != "https" || via[0].Method != http.MethodGet || via[0].Header.Get("Authorization") != "" {
			return http.ErrUseLastResponse
		}
		return egress.CheckRedirectCount(via)
	}
	return client
}
