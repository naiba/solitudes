//go:build fediverse_interop && postgres_test

package router

// TestFediverseInteropWithGoToSocial federates with a real GoToSocial server:
// both sides speak HTTPS on port 443 through a local proxy, with certificates
// from a CA made for the test. Requirements (see e2e/fediverse/README.md):
// GOTOSOCIAL_BIN, blog.test and gts.test resolving to 127.0.0.1, and the right
// to bind 127.0.0.1:443. A missing requirement fails the test: this is the
// only check against a real implementation, so it must not quietly skip.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

const (
	interopBlogHost = "blog.test"
	interopGTSHost  = "gts.test"
	interopAddress  = "127.0.0.1:443"
)

type interopCA struct {
	pool    *x509.CertPool
	pemPath string
	leaf    tls.Certificate
}

func newInteropCA(t *testing.T, dir string) *interopCA {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "solitudes interop CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: interopBlogHost},
		DNSNames: []string{interopBlogHost, interopGTSHost}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pemPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return &interopCA{pool: pool, pemPath: pemPath, leaf: tls.Certificate{Certificate: [][]byte{leafDER, caDER}, PrivateKey: leafKey}}
}

// interopClient reaches both test hosts through the local proxy and trusts
// only the test CA.
func interopClient(ca *interopCA, jar http.CookieJar) *http.Client {
	return &http.Client{Timeout: 20 * time.Second, Jar: jar, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: ca.pool},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(address)
			if host != interopBlogHost && host != interopGTSHost {
				return nil, fmt.Errorf("interop test refuses to dial %s", address)
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", interopAddress)
		},
	}}
}

func requireInteropHosts(t *testing.T) {
	t.Helper()
	for _, host := range []string{interopBlogHost, interopGTSHost} {
		addresses, err := net.LookupHost(host)
		if err != nil || len(addresses) == 0 || addresses[0] != "127.0.0.1" {
			t.Fatalf("%s must resolve to 127.0.0.1 (add it to /etc/hosts): %v %v", host, addresses, err)
		}
	}
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

type gotosocial struct {
	client *http.Client
	token  string
}

func startGoToSocial(t *testing.T, ca *interopCA, dir string, port int) {
	t.Helper()
	binary := os.Getenv("GOTOSOCIAL_BIN")
	if binary == "" {
		t.Fatal("GOTOSOCIAL_BIN is not set; run e2e/fediverse/install-gotosocial.sh")
	}
	config := fmt.Sprintf(`host: %q
protocol: "https"
bind-address: "127.0.0.1"
port: %d
trusted-proxies: ["127.0.0.1/32"]
db-type: "sqlite"
db-address: %q
storage-local-base-path: %q
web-template-base-dir: %q
web-asset-base-dir: %q
accounts-registration-open: false
advanced-rate-limit-requests: 0
advanced-throttling-multiplier: 0
http-client:
  allow-ips: ["127.0.0.1/32"]
log-level: "info"
`, interopGTSHost, port, filepath.Join(dir, "gts.db"), filepath.Join(dir, "storage"),
		filepath.Join(filepath.Dir(binary), "web", "template")+"/", filepath.Join(filepath.Dir(binary), "web", "assets")+"/")
	configPath := filepath.Join(dir, "gts.yaml")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(dir, "gts.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		logFile.Close()
		if t.Failed() {
			if logs, err := os.ReadFile(filepath.Join(dir, "gts.log")); err == nil {
				t.Logf("GoToSocial log (tail):\n%s", tailText(string(logs), 200000))
			}
		}
	})
	run := func(args ...string) {
		t.Helper()
		command := exec.Command(binary, append([]string{"--config-path", configPath}, args...)...)
		command.Env = append(os.Environ(), "SSL_CERT_FILE="+ca.pemPath)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("gotosocial %v: %v\n%s", args, err, output)
		}
	}
	server := exec.Command(binary, "--config-path", configPath, "server", "start")
	server.Env = append(os.Environ(), "SSL_CERT_FILE="+ca.pemPath)
	server.Stdout, server.Stderr = logFile, logFile
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { server.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			server.Process.Kill()
		}
	})
	// Users can only be created once the server has set itself up.
	deadline := time.Now().Add(60 * time.Second)
	for {
		response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/v1/instance", port))
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("GoToSocial did not start")
		}
		time.Sleep(300 * time.Millisecond)
	}
	run("admin", "account", "create", "--username", "alice", "--email", "alice@gts.test", "--password", "Interop-passphrase-2026!")
	run("admin", "account", "confirm", "--username", "alice")
	// A second account, for a conversation of several people.
	run("admin", "account", "create", "--username", "bea", "--email", "bea@gts.test", "--password", "Interop-passphrase-2026!")
	run("admin", "account", "confirm", "--username", "bea")
}

func tailText(text string, limit int) string {
	if len(text) > limit {
		return text[len(text)-limit:]
	}
	return text
}

// signIn runs GoToSocial's OAuth authorization-code flow for the given member.
func (g *gotosocial) signIn(t *testing.T, username string) {
	t.Helper()
	base := "https://" + interopGTSHost
	var app struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	redirect := "urn:ietf:wg:oauth:2.0:oob"
	g.postForm(t, "/api/v1/apps", url.Values{"client_name": {"solitudes-interop"}, "redirect_uris": {redirect}, "scopes": {"read write"}}, &app)
	authorize := base + "/oauth/authorize?" + url.Values{"client_id": {app.ClientID}, "redirect_uri": {redirect}, "response_type": {"code"}, "scope": {"read write"}}.Encode()
	if response, err := g.client.Get(authorize); err != nil {
		t.Fatal(err)
	} else {
		response.Body.Close()
	}
	response, err := g.client.PostForm(base+"/auth/sign_in", url.Values{"username": {username + "@gts.test"}, "password": {"Interop-passphrase-2026!"}})
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if !strings.Contains(response.Request.URL.Path, "/oauth/oob") {
		// The consent page: submit its form to grant access.
		response, err = g.client.PostForm(base+"/oauth/authorize", url.Values{})
		if err != nil {
			t.Fatal(err)
		}
		page, _ = io.ReadAll(response.Body)
		response.Body.Close()
	}
	code := response.Request.URL.Query().Get("code")
	if code == "" {
		if match := regexp.MustCompile(`<code>([^<]+)</code>`).FindSubmatch(page); match != nil {
			code = string(match[1])
		}
	}
	if code == "" {
		t.Fatalf("no authorization code at %s:\n%s", response.Request.URL, tailText(string(page), 2000))
	}
	var token struct {
		AccessToken string `json:"access_token"`
	}
	g.postForm(t, "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {app.ClientID},
		"client_secret": {app.ClientSecret}, "redirect_uri": {redirect}, "scope": {"read write"}}, &token)
	if token.AccessToken == "" {
		t.Fatal("no access token")
	}
	g.token = token.AccessToken
}

func (g *gotosocial) request(t *testing.T, method, path string, form url.Values) (int, []byte) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	request, _ := http.NewRequest(method, "https://"+interopGTSHost+path, body)
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if g.token != "" {
		request.Header.Set("Authorization", "Bearer "+g.token)
	}
	response, err := g.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return response.StatusCode, data
}

func (g *gotosocial) postForm(t *testing.T, path string, form url.Values, into any) {
	t.Helper()
	status, data := g.request(t, http.MethodPost, path, form)
	if status/100 != 2 {
		t.Fatalf("POST %s: %d %s", path, status, data)
	}
	if into != nil {
		if err := json.Unmarshal(data, into); err != nil {
			t.Fatalf("POST %s: %v %s", path, err, data)
		}
	}
}

func (g *gotosocial) getJSON(t *testing.T, path string, into any) int {
	t.Helper()
	status, data := g.request(t, http.MethodGet, path, nil)
	if status == http.StatusOK && into != nil {
		if err := json.Unmarshal(data, into); err != nil {
			t.Fatalf("GET %s: %v %s", path, err, data)
		}
	}
	return status
}

// eventually retries a check while both servers process their queues; our
// queue is drained on every attempt, as the delivery worker would.
func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		deliverDueActivities()
		if check() {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

type gtsPoll struct {
	ExpiresAt *string `json:"expires_at"`
	Expired   bool    `json:"expired"`
	ID        string  `json:"id"`
	Multiple  bool    `json:"multiple"`
	Options   []struct {
		Title string `json:"title"`
		Votes int    `json:"votes_count"`
	} `json:"options"`
}

type gtsStatus struct {
	Poll       *gtsPoll `json:"poll"`
	ID         string   `json:"id"`
	Visibility string   `json:"visibility"`
	URI        string   `json:"uri"`
	URL        string   `json:"url"`
	Content    string   `json:"content"`
	Account    struct {
		Acct string `json:"acct"`
	} `json:"account"`
}

func TestFediverseInteropWithGoToSocial(t *testing.T) {
	requireInteropHosts(t)
	dir := t.TempDir()
	ca := newInteropCA(t, dir)

	site := newFediverseTestSite(t)
	// The outbound follow reserves quota before contacting GoToSocial.
	if err := site.db.AutoMigrate(&model.OutgoingCharge{}, &model.LoginSession{}); err != nil {
		t.Fatal(err)
	}
	solitudes.System.Config().Site.Domain = interopBlogHost
	site.app.Get("/ap/actor", instanceActor)
	site.app.Get("/ap/actor/:collection", instanceActorCollection)
	site.app.Get("/ap/articles/:id/activity", fediverseArticleCreate)
	site.app.Get("/ap/articles/:id/:generation/activity", fediverseArticleCreate)
	site.app.Get("/ap/users/:id/:collection", fediverseCollection)
	site.app.Get("/.well-known/nodeinfo", nodeinfoDiscovery)
	site.app.Get("/nodeinfo/2.1", nodeinfo)
	previousClient := newFediverseClient
	newFediverseClient = func() *http.Client { return interopClient(ca, nil) }
	t.Cleanup(func() { newFediverseClient = previousClient })

	gtsPort := freeLoopbackPort(t)
	gtsBackend, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", gtsPort))
	gtsProxy := httputil.NewSingleHostReverseProxy(gtsBackend)
	proxyToGTS := gtsProxy.Director
	gtsProxy.Director = func(request *http.Request) {
		proxyToGTS(request)
		request.Host = interopGTSHost
		request.Header.Set("X-Forwarded-Proto", "https")
	}
	listener, err := tls.Listen("tcp", interopAddress, &tls.Config{Certificates: []tls.Certificate{ca.leaf}})
	if err != nil {
		t.Fatalf("cannot listen on %s (needs root or net.ipv4.ip_unprivileged_port_start=443): %v", interopAddress, err)
	}
	acceptedLikes := make(chan activitypub.Object, 1)
	front := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch strings.Split(request.Host, ":")[0] {
		case interopBlogHost:
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/inbox") {
				var body bytes.Buffer
				request.Body = io.NopCloser(io.TeeReader(request.Body, &body))
				response := middleware.NewWrapResponseWriter(writer, request.ProtoMajor)
				site.app.ServeHTTP(response, request)
				if a, err := decodeObject(body.Bytes()); err == nil && a.Type() == "Like" && response.Status() == http.StatusAccepted {
					select {
					case acceptedLikes <- a:
					default:
					}
				}
				return
			}
			site.app.ServeHTTP(writer, request)
		case interopGTSHost:
			gtsProxy.ServeHTTP(writer, request)
		default:
			http.Error(writer, "unknown host", http.StatusMisdirectedRequest)
		}
	})}
	go front.Serve(listener)
	t.Cleanup(func() { front.Close() })

	startGoToSocial(t, ca, dir, gtsPort)
	jar, _ := cookiejar.New(nil)
	gts := &gotosocial{client: interopClient(ca, jar)}
	eventually(t, "GoToSocial is up", func() bool {
		status, _ := gts.request(t, http.MethodGet, "/api/v1/instance", nil)
		return status == http.StatusOK
	})
	gts.signIn(t, "alice")

	// Discovery: alice finds @ada@blog.test through WebFinger and our actor document.
	var found struct {
		Accounts []struct {
			ID          string `json:"id"`
			Acct        string `json:"acct"`
			DisplayName string `json:"display_name"`
		} `json:"accounts"`
	}
	if status := gts.getJSON(t, "/api/v2/search?"+url.Values{"q": {"@ada@" + interopBlogHost}, "resolve": {"true"}, "type": {"accounts"}}.Encode(), &found); status != http.StatusOK ||
		len(found.Accounts) != 1 || found.Accounts[0].Acct != "ada@"+interopBlogHost || found.Accounts[0].DisplayName != "Ada" {
		t.Fatalf("resolving @ada@%s: %d %+v", interopBlogHost, status, found)
	}
	adaID := found.Accounts[0].ID

	// Follow: GoToSocial sends Follow, we store the follower and answer Accept.
	gts.postForm(t, "/api/v1/accounts/"+adaID+"/follow", url.Values{}, nil)
	eventually(t, "alice follows ada", func() bool {
		var relationships []struct {
			Following bool `json:"following"`
		}
		gts.getJSON(t, "/api/v1/accounts/relationships?id[]="+adaID, &relationships)
		var followers int64
		if err := site.db.Model(&model.FediverseFollower{}).Where("account_id = ?", site.author.ID).Count(&followers).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return len(relationships) == 1 && relationships[0].Following && followers == 1
	})

	// A published article reaches alice's home timeline.
	if err := federateArticle(&site.post, "Create"); err != nil {
		t.Errorf("federate article: %v", err)
	}
	var article gtsStatus
	eventually(t, "the article reaches the home timeline", func() bool {
		var timeline []gtsStatus
		gts.getJSON(t, "/api/v1/timelines/home", &timeline)
		for _, status := range timeline {
			if status.URI == publicBaseURL()+"/ap/articles/"+site.post.ID {
				article = status
				return true
			}
		}
		return false
	})
	if article.Account.Acct != "ada@"+interopBlogHost || !strings.Contains(article.Content, "Body text.") {
		t.Fatalf("article as GoToSocial shows it: %+v", article)
	}

	// A short post arrives as a post, shown whole.
	short := model.Article{Title: "20261215093000", Slug: "20261215093000", Content: "Coffee by the **river**.", TemplateID: solitudes.ArticleTemplateID,
		Version: 1, Visibility: model.VisibilityPublic, AuthorID: &site.author.ID, ObjectType: "Note"}
	if err := site.db.Create(&short).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Take(&short, "id = ?", short.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := federateArticle(&short, "Create"); err != nil {
		t.Errorf("federate article: %v", err)
	}
	// Looked up by its address: GoToSocial's home timeline (a cached window)
	// left out a second post arriving right after the first in most runs,
	// an ordinary article as well, though the post was stored.
	eventually(t, "the short post reaches GoToSocial whole", func() bool {
		var found map[string][]gtsStatus
		gts.getJSON(t, "/api/v2/search?"+url.Values{"q": {publicBaseURL() + "/ap/articles/" + short.ID}, "resolve": {"false"}, "type": {"statuses"}}.Encode(), &found)
		if len(found["statuses"]) != 1 {
			return false
		}
		status := found["statuses"][0]
		if !strings.Contains(status.Content, "<strong>river</strong>") || strings.Contains(status.Content, "20261215093000") || status.Account.Acct != "ada@"+interopBlogHost {
			t.Fatalf("short post as GoToSocial shows it: %+v", status)
		}
		return true
	})

	// An actual client sees the options, sends one private Note per choice
	// and receives the aggregate Update after a local reader votes too.
	// The fifth option and absent deadline exceed Mastodon's local composer limits.
	poll, err := newPoll("Tea\nCoffee\nJuice\nMilk\nWater", "", "unlimited", true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	question := model.Article{Title: "Drinks", Slug: "drinks", Content: "What would you like?", TemplateID: solitudes.ArticleTemplateID, Version: 1, Visibility: model.VisibilityPublic, AuthorID: &site.author.ID, ObjectType: "Question", NotePoll: poll}
	if err := site.db.Create(&question).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateArticle(&question, "Create"); err != nil {
		t.Fatal(err)
	}
	var pollID string
	eventually(t, "public poll reaches GoToSocial", func() bool {
		var found map[string][]gtsStatus
		gts.getJSON(t, "/api/v2/search?"+url.Values{"q": {articleObjectIDOf(&question)}, "resolve": {"false"}, "type": {"statuses"}}.Encode(), &found)
		if len(found["statuses"]) != 1 {
			return false
		}
		p := found["statuses"][0].Poll
		if p == nil || p.ID == "" || !p.Multiple || len(p.Options) != 5 || p.Options[0].Title != "Tea" || p.Options[4].Title != "Water" || p.ExpiresAt != nil || p.Expired {
			t.Fatalf("poll on GoToSocial: %+v", p)
		}
		pollID = p.ID
		return true
	})
	gts.postForm(t, "/api/v1/polls/"+pollID+"/votes", url.Values{"choices[]": {"0", "4"}}, nil)
	eventually(t, "GoToSocial ballot counts once for two choices", func() bool {
		var post model.Article
		if err := site.db.Take(&post, "id=?", question.ID).Error; err != nil {
			t.Fatal(err)
		}
		return post.NotePoll.Voters == 1 && post.NotePoll.Counts[0] == 1 && post.NotePoll.Counts[4] == 1
	})
	if err := site.db.Model(&site.reader).Update("email_verified_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := (noteBallot{id: question.ID, choices: []string{"Tea"}, accountID: site.reader.ID}).submit(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "GoToSocial receives the tally including the local ballot", func() bool {
		var tally gtsPoll
		return gts.getJSON(t, "/api/v1/polls/"+pollID, &tally) == http.StatusOK && len(tally.Options) == 5 && tally.Options[0].Votes == 2 && tally.Options[4].Votes == 1
	})

	// A reader can open a permalink and vote without following Alice.
	if err := model.InitializeReaderIdentities(site.db, site.reader.ID); err != nil {
		t.Fatal(err)
	}
	var reader model.Account
	if err := site.db.Take(&reader, "id=?", site.reader.ID).Error; err != nil || !isReaderActor(&reader) || isFederated(&reader) {
		t.Fatalf("expected restricted reader identity: %v", err)
	}
	var colours gtsStatus
	gts.postForm(t, "/api/v1/statuses", url.Values{"status": {"Pick a colour"}, "visibility": {"public"}, "poll[options][]": {"Blue", "Green"}, "poll[expires_in]": {"3600"}}, &colours)
	if colours.Poll == nil || colours.URL == "" {
		t.Fatalf("missing public poll: %+v", colours)
	}
	const readerToken = "reader-session"
	if err := site.db.Create(&model.LoginSession{AccountID: reader.ID, TokenHash: secretHash(readerToken), ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	pages := newTestRouter()
	pages.Use(auth, csrfGuard)
	pages.Post("/account/poll", requireAccount, openReaderPoll)
	pages.Post("/following/library", requireAccount, updateLibrary)
	submitReaderForm := func(path string, form url.Values) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, publicBaseURL()+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", publicBaseURL())
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: readerToken})
		result := httptest.NewRecorder()
		pages.ServeHTTP(result, req)
		if result.Code != http.StatusSeeOther {
			t.Fatalf("reader %s: %d %s", path, result.Code, result.Body.String())
		}
		return result.Header().Get("Location")
	}
	location, err := url.Parse(submitReaderForm("/account/poll", url.Values{"url": {colours.URL}}))
	if err != nil || location.Query().Get("poll") == "" {
		t.Fatalf("poll redirect %v: %v", location, err)
	}
	submitReaderForm("/following/library", url.Values{"action": {"vote"}, "id": {location.Query().Get("poll")}, "choice": {"Green"}})
	eventually(t, "GoToSocial counts the reader's ballot", func() bool {
		var tally gtsPoll
		return gts.getJSON(t, "/api/v1/polls/"+colours.Poll.ID, &tally) == http.StatusOK && len(tally.Options) == 2 && tally.Options[0].Votes == 0 && tally.Options[1].Votes == 1
	})

	// Alice's public reply becomes a comment.
	var reply gtsStatus
	gts.postForm(t, "/api/v1/statuses", url.Values{"status": {"@ada@" + interopBlogHost + " Thanks for writing this."},
		"in_reply_to_id": {article.ID}, "visibility": {"public"}}, &reply)
	var remoteComment model.Comment
	eventually(t, "the reply becomes a comment", func() bool {
		return site.db.Where("article_id = ? AND source = ?", site.post.ID, "activitypub").Take(&remoteComment).Error == nil
	})
	if !strings.Contains(remoteComment.Content, "Thanks for writing this.") || remoteComment.RemoteID == nil || *remoteComment.RemoteID != reply.URI {
		t.Fatalf("remote comment %+v", remoteComment)
	}
	gts.postForm(t, "/api/v1/statuses/"+article.ID+"/favourite", url.Values{}, nil)
	// GoToSocial addresses a Like to the author. Wait for its actual
	// acceptance before checking that it never became a public reaction.
	select {
	case received := <-acceptedLikes:
		if activitypub.ID(received["actor"]) != "https://"+interopGTSHost+"/users/alice" || activitypub.ID(received["object"]) != article.URI ||
			activitypub.ID(received["to"]) != actorID(site.author.ID) || received.IsPublic() {
			t.Fatalf("unexpected GoToSocial Like: %v", received)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("GoToSocial Like was not accepted")
	}
	var likes int64
	if err := site.db.Model(&model.Webmention{}).Where("article_id = ? AND type = ?", site.post.ID, "like").Count(&likes).Error; err != nil || likes != 0 {
		t.Fatalf("restricted Like on article: count=%d err=%v", likes, err)
	}

	// ada answers on the blog; the answer appears under alice's reply.
	answer := model.Comment{Nickname: "Ada", Content: "Glad it helped.", Version: 1, ArticleID: &site.post.ID,
		AccountID: &site.author.ID, ReplyTo: &remoteComment.ID}
	if err := site.db.Omit("Account").Create(&answer).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(answer.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the blog answer appears under the reply", func() bool {
		var context struct {
			Descendants []gtsStatus `json:"descendants"`
		}
		gts.getJSON(t, "/api/v1/statuses/"+reply.ID+"/context", &context)
		for _, status := range context.Descendants {
			if strings.Contains(status.Content, "Glad it helped.") && status.Account.Acct == "ada@"+interopBlogHost {
				return true
			}
		}
		return false
	})

	// A reader signs a reply as themselves, even when the article author
	// has already replied in the same thread.
	readerReply := model.Comment{ReaderReply: true, Nickname: reader.Nickname, Content: "I enjoyed this too.", Version: 1, ArticleID: &site.post.ID, AccountID: &reader.ID, ReplyTo: &remoteComment.ID}
	if err := site.db.Omit("Account").Create(&readerReply).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(readerReply.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the reader's comment appears under Alice's reply", func() bool {
		var thread struct {
			Descendants []gtsStatus `json:"descendants"`
		}
		gts.getJSON(t, "/api/v1/statuses/"+reply.ID+"/context", &thread)
		for _, status := range thread.Descendants {
			if strings.Contains(status.Content, readerReply.Content) && status.Account.Acct == "morgan@"+interopBlogHost {
				return true
			}
		}
		return false
	})

	// An edit updates the post; a deletion removes it.
	site.post.Content = "Body text, revised."
	site.db.Model(&site.post).Update("content", site.post.Content)
	if err := federateArticle(&site.post, "Update"); err != nil {
		t.Errorf("federate article: %v", err)
	}
	eventually(t, "the edit reaches GoToSocial", func() bool {
		var status gtsStatus
		return gts.getJSON(t, "/api/v1/statuses/"+article.ID, &status) == http.StatusOK && strings.Contains(status.Content, "revised")
	})
	// Deletion is checked on a piece without replies. GoToSocial (0.22.6 and
	// 0.23.0-rc2) fails to delete a remote status that has replies: stubbing
	// it violates its own statuses.thread_id NOT NULL constraint.
	note := model.Article{Title: "Short note", Slug: "short-note", Content: "Gone soon.", TemplateID: solitudes.ArticleTemplateID,
		Version: 1, Visibility: model.VisibilityPublic, AuthorID: &site.author.ID}
	if err := site.db.Create(&note).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateArticle(&note, "Create"); err != nil {
		t.Errorf("federate article: %v", err)
	}
	var noteStatus gtsStatus
	// resolve=false: GoToSocial answers only from what it already stored, so a
	// hit proves the Create was pushed to it rather than fetched on demand.
	eventually(t, "GoToSocial stores the pushed note", func() bool {
		var found map[string][]gtsStatus
		gts.getJSON(t, "/api/v2/search?"+url.Values{"q": {publicBaseURL() + "/ap/articles/" + note.ID}, "resolve": {"false"}, "type": {"statuses"}}.Encode(), &found)
		if len(found["statuses"]) == 1 {
			noteStatus = found["statuses"][0]
			return true
		}
		return false
	})
	if err := federateArticle(&note, "Delete"); err != nil {
		t.Errorf("federate article: %v", err)
	}
	eventually(t, "the deletion reaches GoToSocial", func() bool {
		return gts.getJSON(t, "/api/v1/statuses/"+noteStatus.ID, nil) == http.StatusNotFound
	})

	// An article that leaves the public and comes back is published under
	// a new id: Mastodon keeps a tombstone for a deleted id and drops a
	// later Create with it. GoToSocial takes the new id as a new post.
	again := model.Article{Title: "Back again", Slug: "back-again", Content: "Public, then not, then again.", TemplateID: solitudes.ArticleTemplateID,
		Version: 1, Visibility: model.VisibilityPublic, AuthorID: &site.author.ID}
	if err := site.db.Create(&again).Error; err != nil {
		t.Fatal(err)
	}
	searchStatus := func(uri string) (gtsStatus, bool) {
		var found map[string][]gtsStatus
		gts.getJSON(t, "/api/v2/search?"+url.Values{"q": {uri}, "resolve": {"false"}, "type": {"statuses"}}.Encode(), &found)
		if len(found["statuses"]) != 1 {
			return gtsStatus{}, false
		}
		return found["statuses"][0], true
	}
	reloadAgain := func() model.Article {
		var stored model.Article
		if err := site.db.Take(&stored, "id = ?", again.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return stored
	}
	firstURI := publicBaseURL() + "/ap/articles/" + again.ID
	if err := federateArticle(&again, "Create"); err != nil {
		t.Errorf("federate article: %v", err)
	}
	var firstStatus gtsStatus
	eventually(t, "GoToSocial stores the article", func() bool {
		var ok bool
		firstStatus, ok = searchStatus(firstURI)
		return ok
	})
	before := reloadAgain()
	// Saved as publishHandler saves it: leaving the public, with the next
	// generation.
	site.db.Model(&model.Article{}).Where("id = ?", again.ID).
		Updates(map[string]any{"visibility": model.VisibilityPrivate, "federation_generation": before.FederationGeneration + 1})
	announceArticleChange(before, reloadAgain())
	eventually(t, "the article leaving the public reaches GoToSocial", func() bool {
		return gts.getJSON(t, "/api/v1/statuses/"+firstStatus.ID, nil) == http.StatusNotFound
	})
	before = reloadAgain()
	site.db.Model(&model.Article{}).Where("id = ?", again.ID).Update("visibility", model.VisibilityPublic)
	announceArticleChange(before, reloadAgain())
	eventually(t, "the article public again reaches GoToSocial under its new id", func() bool {
		status, ok := searchStatus(firstURI + "/g1")
		return ok && strings.Contains(status.Content, "then again") && status.Account.Acct == "ada@"+interopBlogHost
	})
	// GoToSocial keeps a "deleted status" stub under a deleted id. A Create
	// reusing that id was answered 2xx and showed nothing (tried once):
	// the stub stays a stub.
	if status, ok := searchStatus(firstURI); ok && strings.Contains(status.Content, "then again") {
		t.Fatalf("the withdrawn id shows the article again: %+v", status)
	}

	// Unfollow removes the follower.
	gts.postForm(t, "/api/v1/accounts/"+adaID+"/unfollow", url.Values{}, nil)
	eventually(t, "the unfollow removes the follower", func() bool {
		var followers int64
		if err := site.db.Model(&model.FediverseFollower{}).Where("account_id = ?", site.author.ID).Count(&followers).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return followers == 0
	})

	// No follow in either direction. Searching for the URI could fetch the
	// object on demand, so require an unsolicited mention notification.
	for _, post := range []struct{ slug, tags string }{{"short-greeting", "Note"}, {"article-greeting", "Article"}} {
		mention := model.Article{Title: "Hello from Ada", Slug: post.slug, Content: "Hello @alice@" + interopGTSHost + "!", TemplateID: solitudes.ArticleTemplateID, Visibility: model.VisibilityPublic, AuthorID: &site.author.ID, ObjectType: post.tags}
		if err := site.db.Create(&mention).Error; err != nil {
			t.Fatal(err)
		}
		if err := federateArticle(&mention, "Create"); err != nil {
			t.Fatal(err)
		}
		var mentionedStatus string
		eventually(t, "alice receives a mention without following ada in "+post.slug, func() bool {
			var notices []struct {
				Type   string
				Status gtsStatus
			}
			gts.getJSON(t, "/api/v1/notifications", &notices)
			for _, n := range notices {
				if n.Type == "mention" && n.Status.URI == articleObjectIDOf(&mention) && n.Status.Visibility == "public" && strings.Contains(n.Status.Content, "Hello") {
					mentionedStatus = n.Status.ID
					return mentionedStatus != ""
				}
			}
			return false
		})
		if err := federateArticle(&mention, "Delete"); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the mentioned copy is withdrawn for "+post.slug, func() bool {
			return gts.getJSON(t, "/api/v1/statuses/"+mentionedStatus, nil) == http.StatusNotFound
		})
	}

	// Following the other way: ada follows alice from the blog, reads her
	// posts, replies, likes and boosts, then unfollows.
	if notice, err := followSource(context.Background(), &site.author, "@alice@"+interopGTSHost); err != nil || notice != "follow_requested" {
		t.Fatalf("ada follows alice: %q %v", notice, err)
	}
	var followed model.FollowedSource
	// GoToSocial accounts approve followers by hand: the follow waits as
	// pending until alice authorizes it, then her server sends Accept.
	eventually(t, "alice sees ada's follow request", func() bool {
		var requests []struct {
			ID   string `json:"id"`
			Acct string `json:"acct"`
		}
		gts.getJSON(t, "/api/v1/follow_requests", &requests)
		for _, request := range requests {
			if request.Acct == "ada@"+interopBlogHost {
				gts.postForm(t, "/api/v1/follow_requests/"+request.ID+"/authorize", url.Values{}, nil)
				return true
			}
		}
		return false
	})
	eventually(t, "alice accepts ada's follow", func() bool {
		return site.db.Take(&followed, "account_id = ? AND state = ?", site.author.ID, model.FollowStateActive).Error == nil
	})
	if followed.Handle != "@alice@"+interopGTSHost {
		t.Fatalf("followed as %+v", followed)
	}
	var aliceStatus gtsStatus
	gts.postForm(t, "/api/v1/statuses", url.Values{"status": {"Spring is here."}, "visibility": {"public"}}, &aliceStatus)
	var remotePost model.RemotePost
	eventually(t, "alice's post reaches ada's reading list", func() bool {
		return site.db.Take(&remotePost, "object_id = ?", aliceStatus.URI).Error == nil
	})
	if !strings.Contains(remotePost.Content, "Spring is here.") || remotePost.AuthorHandle != "@alice@"+interopGTSHost {
		t.Fatalf("stored post %+v", remotePost)
	}
	// A followers-only post reaches ada, an accepted follower, and only her.
	var followersOnly gtsStatus
	gts.postForm(t, "/api/v1/statuses", url.Values{"status": {"Only for followers."}, "visibility": {"private"}}, &followersOnly)
	var followersPost model.RemotePost
	// The post and its recipients are written one after the other by the
	// inbox: waiting for the post only, the check could read in between and
	// find no recipient.
	eventually(t, "alice's followers-only post reaches ada", func() bool {
		var recipients int64
		return site.db.Take(&followersPost, "object_id = ?", followersOnly.URI).Error == nil &&
			site.db.Model(&model.RemotePostRecipient{}).Where("post_id = ?", followersPost.ID).Count(&recipients).Error == nil && recipients > 0
	})
	var followersRecipients []model.RemotePostRecipient
	site.db.Find(&followersRecipients, "post_id = ?", followersPost.ID)
	if followersPost.Visibility != model.AudienceFollowers || len(followersRecipients) != 1 || followersRecipients[0].AccountID != site.author.ID {
		t.Fatalf("followers-only post stored as %s for %+v", followersPost.Visibility, followersRecipients)
	}

	// ada replies; the reply appears in alice's thread, mentioning her.
	adaComment := model.Comment{Nickname: "Ada", Content: "Enjoy the **sun**.", Markdown: true, AccountID: &site.author.ID, RemotePostID: &remotePost.ID}
	if err := site.db.Omit("Account", "RemotePost").Create(&adaComment).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(adaComment.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "ada's reply appears in alice's thread", func() bool {
		var context struct {
			Descendants []gtsStatus `json:"descendants"`
		}
		gts.getJSON(t, "/api/v1/statuses/"+aliceStatus.ID+"/context", &context)
		for _, status := range context.Descendants {
			if strings.Contains(status.Content, "<strong>sun</strong>") && status.Account.Acct == "ada@"+interopBlogHost && status.URL == publicBaseURL()+"/replies/"+adaComment.ID {
				return true
			}
		}
		return false
	})
	// GoToSocial makes the notification after the status is in the thread:
	// checked once, right after, it was sometimes not there yet.
	eventually(t, "alice is told about the reply", func() bool {
		var notifications []struct {
			Type   string    `json:"type"`
			Status gtsStatus `json:"status"`
		}
		gts.getJSON(t, "/api/v1/notifications", &notifications)
		for _, notification := range notifications {
			if notification.Type == "mention" && strings.Contains(notification.Status.Content, "sun") {
				return true
			}
		}
		return false
	})

	// alice answers on GoToSocial: the answer joins the reply page.
	var aliceAnswer gtsStatus
	var adaReply struct {
		Statuses []gtsStatus `json:"statuses"`
	}
	gts.getJSON(t, "/api/v2/search?"+url.Values{"q": {commentObjectID(adaComment.ID)}, "resolve": {"true"}, "type": {"statuses"}}.Encode(), &adaReply)
	if len(adaReply.Statuses) != 1 {
		t.Fatalf("GoToSocial does not find ada's reply: %+v", adaReply)
	}
	gts.postForm(t, "/api/v1/statuses", url.Values{"status": {"@ada@" + interopBlogHost + " Thank you!"}, "in_reply_to_id": {adaReply.Statuses[0].ID}, "visibility": {"public"}}, &aliceAnswer)
	eventually(t, "alice's answer joins the conversation", func() bool {
		var answer model.Comment
		return site.db.Take(&answer, "remote_id = ? AND reply_to = ? AND remote_post_id = ?", aliceAnswer.URI, adaComment.ID, remotePost.ID).Error == nil
	})

	// alice continues her thread: the discussion fetcher reads it from
	// GoToSocial's replies collection and files it under her post.
	var aliceMore gtsStatus
	gts.postForm(t, "/api/v1/statuses", url.Values{"status": {"And the tulips are out."}, "in_reply_to_id": {aliceStatus.ID}, "visibility": {"public"}}, &aliceMore)
	eventually(t, "the discussion of alice's post is fetched", func() bool {
		if err := fetchThread(context.Background(), &remotePost); err != nil {
			t.Logf("fetch the discussion: %v", err)
			return false
		}
		var more model.RemotePost
		return site.db.Take(&more, "object_id = ? AND thread_root_id = ?", aliceMore.URI, remotePost.ID).Error == nil &&
			strings.Contains(more.Content, "tulips")
	})
	var discussionComments int64
	if err := site.db.Model(&model.RemotePost{}).Where("object_id = ?", commentObjectID(adaComment.ID)).Count(&discussionComments).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if discussionComments != 0 {
		t.Fatal("ada's own reply was stored as a remote post")
	}

	// ada answers the followers-only post: alice receives a private message.
	privateReply := model.Comment{Nickname: "Ada", Content: "Thanks for **trusting** me.", Markdown: true, AccountID: &site.author.ID,
		RemotePostID: &followersPost.ID, Private: true}
	// Direct inserts need the same recipient snapshot as form submissions.
	if err := fixPrivateReplyRecipients(&privateReply); err != nil {
		t.Fatal(err)
	}
	if privateReply.PrivateTo != followersPost.AuthorID {
		t.Fatalf("private reply addressed to %q, want %q", privateReply.PrivateTo, followersPost.AuthorID)
	}
	if err := site.db.Omit("Account", "RemotePost").Create(&privateReply).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(privateReply.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	var privateNotification gtsStatus
	eventually(t, "ada's private reply reaches alice as a direct message", func() bool {
		var notifications []struct {
			Type   string    `json:"type"`
			Status gtsStatus `json:"status"`
		}
		gts.getJSON(t, "/api/v1/notifications", &notifications)
		for _, notification := range notifications {
			if notification.Type == "mention" && strings.Contains(notification.Status.Content, "trusting") {
				privateNotification = notification.Status
				return true
			}
		}
		return false
	})
	if privateNotification.Visibility != "direct" {
		t.Fatalf("GoToSocial shows ada's private reply as %q", privateNotification.Visibility)
	}
	// alice answers privately: the answer joins the discussion for ada.
	var aliceWhisper gtsStatus
	gts.postForm(t, "/api/v1/statuses", url.Values{"status": {"@ada@" + interopBlogHost + " Of course."}, "in_reply_to_id": {privateNotification.ID},
		"visibility": {"direct"}}, &aliceWhisper)
	eventually(t, "alice's private answer reaches ada's discussion", func() bool {
		var whisper model.RemotePost
		return site.db.Take(&whisper, "object_id = ? AND visibility = ? AND thread_root_id = ?", aliceWhisper.URI, model.AudienceDirect, followersPost.ID).Error == nil
	})
	// A private message out of the blue lands on ada's messages page.
	var aliceMessage gtsStatus
	gts.postForm(t, "/api/v1/statuses", url.Values{"status": {"@ada@" + interopBlogHost + " Lunch on Friday?"}, "visibility": {"direct"}}, &aliceMessage)
	eventually(t, "alice's private message reaches ada", func() bool {
		var message model.RemotePost
		if site.db.Take(&message, "object_id = ?", aliceMessage.URI).Error != nil {
			return false
		}
		var recipient model.RemotePostRecipient
		return message.Visibility == model.AudienceDirect && site.db.Take(&recipient, "post_id = ? AND account_id = ? AND mentioned", message.ID, site.author.ID).Error == nil
	})
	// ada writes to alice first, by her handle: GoToSocial shows a direct
	// message, and alice's answer is known as an answer to it.
	recipient, err := messageRecipient(context.Background(), "@alice@"+interopGTSHost)
	if err != nil {
		t.Fatalf("looking up alice to write to her: %v", err)
	}
	adaMessage := model.Comment{Nickname: "Ada", Content: "Are you coming to the **meetup**?", Markdown: true, AccountID: &site.author.ID,
		Private: true, DirectTo: recipient.ID}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&adaMessage).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(adaMessage.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	var adaMessageAtAlice gtsStatus
	eventually(t, "ada's message reaches alice as a direct message", func() bool {
		var notifications []struct {
			Type   string    `json:"type"`
			Status gtsStatus `json:"status"`
		}
		gts.getJSON(t, "/api/v1/notifications", &notifications)
		for _, notification := range notifications {
			if notification.Type == "mention" && strings.Contains(notification.Status.Content, "<strong>meetup</strong>") {
				adaMessageAtAlice = notification.Status
				return true
			}
		}
		return false
	})
	if adaMessageAtAlice.Visibility != "direct" {
		t.Fatalf("GoToSocial shows ada's message as %q", adaMessageAtAlice.Visibility)
	}
	var aliceYes gtsStatus
	gts.postForm(t, "/api/v1/statuses", url.Values{"status": {"@ada@" + interopBlogHost + " Yes, see you there."}, "in_reply_to_id": {adaMessageAtAlice.ID},
		"visibility": {"direct"}}, &aliceYes)
	eventually(t, "alice's answer reaches ada's messages as an answer to her message", func() bool {
		var answer model.RemotePost
		if site.db.Take(&answer, "object_id = ?", aliceYes.URI).Error != nil {
			return false
		}
		var recipient model.RemotePostRecipient
		return site.db.Take(&recipient, "post_id = ? AND account_id = ? AND mentioned", answer.ID, site.author.ID).Error == nil &&
			privateContextOf(&answer, site.author.ID).Kind == "direct"
	})
	// A conversation of several: ada writes to alice and bea together.
	// GoToSocial shows alice a direct message that names bea too; alice
	// answers both, and ada's answer goes to both again.
	bea, err := messageRecipient(context.Background(), "@bea@"+interopGTSHost)
	if err != nil {
		t.Fatalf("looking up bea: %v", err)
	}
	groupMessage := model.Comment{Nickname: "Ada", Content: "Picnic for the **three** of us?", Markdown: true, AccountID: &site.author.ID,
		Private: true, DirectTo: recipient.ID + " " + bea.ID}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&groupMessage).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(groupMessage.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	var groupAtAlice gtsStatus
	eventually(t, "ada's message to alice and bea reaches alice", func() bool {
		var notifications []struct {
			Type   string    `json:"type"`
			Status gtsStatus `json:"status"`
		}
		gts.getJSON(t, "/api/v1/notifications", &notifications)
		for _, notification := range notifications {
			if notification.Type == "mention" && strings.Contains(notification.Status.Content, "<strong>three</strong>") {
				groupAtAlice = notification.Status
				return true
			}
		}
		return false
	})
	if groupAtAlice.Visibility != "direct" || !strings.Contains(groupAtAlice.Content, "bea") {
		t.Fatalf("GoToSocial shows the conversation as %q: %s", groupAtAlice.Visibility, groupAtAlice.Content)
	}
	// Seeing Bea named in Alice's copy does not prove she received it.
	beaJar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	beaSite := &gotosocial{client: interopClient(ca, beaJar)}
	beaSite.signIn(t, "bea")
	eventually(t, "Bea receives the same private message", func() bool {
		var notices []struct {
			Type   string
			Status gtsStatus
		}
		beaSite.getJSON(t, "/api/v1/notifications", &notices)
		for _, notice := range notices {
			if notice.Type == "mention" && notice.Status.Visibility == "direct" && notice.Status.URI == groupAtAlice.URI && notice.Status.URI != "" {
				return true
			}
		}
		return false
	})
	var aliceToBoth gtsStatus
	gts.postForm(t, "/api/v1/statuses", url.Values{"status": {"@ada@" + interopBlogHost + " @bea Sounds lovely."}, "in_reply_to_id": {groupAtAlice.ID},
		"visibility": {"direct"}}, &aliceToBoth)
	var aliceGroupAnswer model.RemotePost
	eventually(t, "alice's answer to both reaches ada, naming bea", func() bool {
		return site.db.Take(&aliceGroupAnswer, "object_id = ?", aliceToBoth.URI).Error == nil
	})
	if !strings.Contains(aliceGroupAnswer.Addressees, bea.ID) {
		t.Fatalf("alice's answer was sent to %q besides ada", aliceGroupAnswer.Addressees)
	}
	answerAll, err := privateReplyRecipients(nil, &aliceGroupAnswer)
	if err != nil || len(answerAll) != 2 || answerAll[0].actor != recipient.ID || answerAll[1].actor != bea.ID {
		t.Fatalf("ada's answer would go to %+v", answerAll)
	}

	// Like, boost, and the like taken back.
	like := model.RemoteReaction{AccountID: site.author.ID, PostID: remotePost.ID, Kind: model.ReactionLike, ActivityID: newActivityID(site.author.ID), CreatedAt: time.Now()}
	boost := model.RemoteReaction{AccountID: site.author.ID, PostID: remotePost.ID, Kind: model.ReactionAnnounce, ActivityID: newActivityID(site.author.ID), CreatedAt: time.Now()}
	for _, reaction := range []*model.RemoteReaction{&like, &boost} {
		if err := site.db.Create(reaction).Error; err != nil {
			t.Fatal(err)
		}
		if err := sendReaction(reaction, &remotePost, false); err != nil {
			t.Fatal(err)
		}
	}
	reactedBy := func(path string) []string {
		var accounts []struct {
			Acct string `json:"acct"`
		}
		gts.getJSON(t, "/api/v1/statuses/"+aliceStatus.ID+"/"+path, &accounts)
		var accts []string
		for _, account := range accounts {
			accts = append(accts, account.Acct)
		}
		return accts
	}
	eventually(t, "the like and the boost reach GoToSocial", func() bool {
		return strings.Join(reactedBy("favourited_by"), ",") == "ada@"+interopBlogHost && strings.Join(reactedBy("reblogged_by"), ",") == "ada@"+interopBlogHost
	})
	if err := sendReaction(&like, &remotePost, true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the like is taken back", func() bool { return len(reactedBy("favourited_by")) == 0 })

	// Unfollow: alice's server stops listing ada as a follower.
	if err := unfollowSource(&followed, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "ada's unfollow reaches GoToSocial", func() bool {
		var relationships []struct {
			FollowedBy bool `json:"followed_by"`
		}
		gts.getJSON(t, "/api/v1/accounts/relationships?id[]="+adaID, &relationships)
		return len(relationships) == 1 && !relationships[0].FollowedBy
	})
	// What alice sent privately was never shown to anyone else here.
	var exposed int64
	if err := site.db.Model(&model.RemotePostRecipient{}).Where("account_id <> ?", site.author.ID).Count(&exposed).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if exposed != 0 {
		t.Fatal("alice's private posts reached someone she did not send them to")
	}
}
