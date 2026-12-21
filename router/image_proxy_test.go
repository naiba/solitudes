package router

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

func pngBytes(t *testing.T) []byte {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, 2, 2))
	picture.Set(0, 0, color.RGBA{255, 0, 0, 255})
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, picture); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// imageHost serves a PNG, an SVG, an oversized file and a mislabelled HTML
// page, and counts requests.
func imageHost(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	picture := pngBytes(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/cat.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(picture)
		case "/vector.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
		case "/huge.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(picture)
			w.Write(bytes.Repeat([]byte{0}, int(remoteImageLimitBytes())))
		case "/page.png":
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, "<html><body>not an image</body></html>")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

func imageProxyApp(t *testing.T) *testHTTPRouter {
	t.Helper()
	previousDir, previousClient, previousSystem := imageCacheDir, imageFetchClient, solitudes.System
	imageCacheDir = t.TempDir()
	// Fetches name the site in their User-Agent, which reads its domain.
	config := &model.Config{}
	config.Site.Domain = "example.test"
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(config)
	// The test host is on loopback, which public fetches refuse; fetch it as
	// a configured service instead, still through the test proxy.
	imageFetchClient = func() *http.Client { return egress.Client(5*time.Second, false) }
	t.Cleanup(func() {
		imageCacheDir, imageFetchClient, solitudes.System = previousDir, previousClient, previousSystem
	})
	app := newTestRouter()
	app.Get(imageProxyPath, serveProxiedImage)
	app.Post("/admin/image-cache/{name}/{action}", moderateImageCache)
	return app
}

func getImage(t *testing.T, app *testHTTPRouter, path string) *http.Response {
	t.Helper()
	response, err := testRequest(app, httptest.NewRequest(http.MethodGet, path, nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { response.Body.Close() })
	return response
}

// A remote image is fetched once through the outgoing proxy, checked by its
// bytes and served from the cache with headers that keep it a picture.
func TestImageProxyFetchesThroughTheProxyAndCaches(t *testing.T) {
	host, hits := imageHost(t)
	app := imageProxyApp(t)
	proxy := egresstest.Use(t, nil, nil)
	path := proxiedImageURL(host.URL + "/cat.png")
	if !strings.HasPrefix(path, imageProxyPath+"?") {
		t.Fatalf("proxied address %q", path)
	}
	for i := 0; i < 2; i++ {
		response := getImage(t, app, path)
		body, _ := io.ReadAll(response.Body)
		if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "image/png" || !bytes.Equal(body, pngBytes(t)) ||
			response.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(response.Header.Get("Content-Security-Policy"), "sandbox") {
			t.Fatalf("request %d: %d %v", i, response.StatusCode, response.Header)
		}
	}
	if hits.Load() != 1 || len(proxy.Targets()) != 1 || proxy.Targets()[0] != strings.TrimPrefix(host.URL, "http://") {
		t.Fatalf("image host hit %d times, proxy targets %v", hits.Load(), proxy.Targets())
	}
}

func TestImageProxyConcurrentReadersShareOneFetch(t *testing.T) {
	host, hits := imageHost(t)
	app := imageProxyApp(t)
	egresstest.Use(t, nil, nil)
	path := proxiedImageURL(host.URL + "/cat.png")
	want := pngBytes(t)
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 24)
	for range cap(results) {
		go func() {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, path, nil)
			<-start
			app.ServeHTTP(w, r)
			results <- w
		}()
	}
	close(start)
	for range cap(results) {
		w := <-results
		if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), want) {
			t.Errorf("concurrent response: status %d, bytes %d", w.Code, w.Body.Len())
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("one image was requested %d times", hits.Load())
	}
}

// Only signed addresses are fetched: the proxy is not open to anyone.
func TestImageProxyRefusesUnsignedAddresses(t *testing.T) {
	host, hits := imageHost(t)
	app := imageProxyApp(t)
	egresstest.Use(t, nil, nil)
	raw := host.URL + "/cat.png"
	encoded := base64.RawURLEncoding.EncodeToString([]byte(raw))
	for _, path := range []string{
		imageProxyPath + "?u=" + encoded,
		imageProxyPath + "?u=" + encoded + "&s=" + strings.Repeat("0", 32),
		imageProxyPath + "?u=" + base64.RawURLEncoding.EncodeToString([]byte(host.URL+"/other.png")) + "&s=" + imageSignature(raw),
	} {
		if response := getImage(t, app, path); response.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", path, response.StatusCode)
		}
	}
	if proxiedImageURL("javascript:alert(1)") != "" || proxiedImageURL("/local.png") != "" || hits.Load() != 0 {
		t.Fatal("an unsigned or unsafe address was accepted")
	}
}

// SVG, oversized files and pages that only claim to be images are refused,
// and the refusal is remembered so the host is not asked again at once.
func TestImageProxyRefusesWhatIsNotASmallPicture(t *testing.T) {
	host, hits := imageHost(t)
	app := imageProxyApp(t)
	egresstest.Use(t, nil, nil)
	for _, name := range []string{"/vector.svg", "/huge.png", "/page.png"} {
		path := proxiedImageURL(host.URL + name)
		before := hits.Load()
		for i := 0; i < 2; i++ {
			if response := getImage(t, app, path); response.StatusCode != http.StatusBadGateway {
				t.Errorf("%s: %d, want 502", name, response.StatusCode)
			}
		}
		if hits.Load()-before != 1 {
			t.Errorf("%s: fetched %d times, want once", name, hits.Load()-before)
		}
		entry, err := readImageEntry(imageCacheName(host.URL + name))
		if err != nil || entry.Failure == "" || entry.Type != "" {
			t.Errorf("%s: failure not recorded: %+v %v", name, entry, err)
		}
	}
}

// Without a proxy nothing is fetched: the server never connects directly.
func TestImageProxyNeedsTheOutgoingProxy(t *testing.T) {
	host, hits := imageHost(t)
	app := imageProxyApp(t)
	egress.Configure("")
	if response := getImage(t, app, proxiedImageURL(host.URL+"/cat.png")); response.StatusCode != http.StatusServiceUnavailable || hits.Load() != 0 {
		t.Fatalf("without a proxy: %d, host hit %d times", response.StatusCode, hits.Load())
	}
}

// A blocked image is deleted and never fetched or served again; lifting the
// block lets it be fetched anew.
func TestImageCacheBlockDeleteAndUnblock(t *testing.T) {
	host, hits := imageHost(t)
	app := imageProxyApp(t)
	ledger := useAuditLedger(t)
	egresstest.Use(t, nil, nil)
	raw := host.URL + "/cat.png"
	path := proxiedImageURL(raw)
	name := imageCacheName(raw)
	moderate := func(action string) int {
		response, err := testRequest(app, httptest.NewRequest(http.MethodPost, "/admin/image-cache/"+name+"/"+action, nil))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if moderate("block") != http.StatusNotFound {
		t.Fatal("blocking an image that was never cached")
	}
	getImage(t, app, path)
	if moderate("block") != http.StatusNoContent {
		t.Fatal("block failed")
	}
	if response := getImage(t, app, path); response.StatusCode != http.StatusGone || hits.Load() != 1 {
		t.Fatalf("a blocked image: %d, host hit %d times", response.StatusCode, hits.Load())
	}
	entries, _, _ := listImageCache()
	if len(entries) != 1 || !entries[0].Blocked || entries[0].URL != raw {
		t.Fatalf("blocked entry %+v", entries)
	}
	if moderate("unblock") != http.StatusNoContent {
		t.Fatal("unblock failed")
	}
	if response := getImage(t, app, path); response.StatusCode != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("after unblocking: %d, host hit %d times", response.StatusCode, hits.Load())
	}
	if moderate("delete") != http.StatusNoContent {
		t.Fatal("delete failed")
	}
	if entries, _, _ := listImageCache(); len(entries) != 0 {
		t.Fatalf("deleted entry still listed: %+v", entries)
	}
	if moderate("rename") != http.StatusNotFound {
		t.Fatal("an unknown action was accepted")
	}
	// Blocking decides what readers see and is on record; clearing a copy is
	// upkeep, fetched again when next shown, and is not.
	if actions := auditedActions(t, ledger, name); strings.Join(actions, ",") != "image.block,image.unblock" {
		t.Fatalf("moderation on record: %v", actions)
	}
}

// A block covers the image's address with any query or fragment, and
// with its scheme or host written in capitals: blocked by the exact address, the
// same picture was signed again under "cat.png?1" (any member's comment
// preview signs one) and shown.
func TestABlockedImageCannotBeShownUnderAnotherQuery(t *testing.T) {
	host, hits := imageHost(t)
	app := imageProxyApp(t)
	useAuditLedger(t)
	egresstest.Use(t, nil, nil)
	moderate := func(raw, action string) {
		t.Helper()
		response, err := testRequest(app, httptest.NewRequest(http.MethodPost, "/admin/image-cache/"+imageCacheName(raw)+"/"+action, nil))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("%s %s: %d", action, raw, response.StatusCode)
		}
	}
	shown := func(raw string) int {
		t.Helper()
		return getImage(t, app, proxiedImageURL(raw)).StatusCode
	}
	plain := host.URL + "/cat.png"
	shown(plain)
	moderate(plain, "block")
	before := hits.Load()
	for _, variant := range []string{plain + "?1", plain + "#x", strings.Replace(plain, "http://", "HTTP://", 1) + "?size=large"} {
		if status := shown(variant); status != http.StatusGone {
			t.Fatalf("%s after blocking %s: %d", variant, plain, status)
		}
	}
	if hits.Load() != before {
		t.Fatal("a blocked image was fetched again under another address")
	}
	moderate(plain, "unblock")
	if status := shown(plain + "?1"); status != http.StatusOK {
		t.Fatalf("after unblocking: %d", status)
	}
	// Blocked under a query, the other queries and the bare address are
	// blocked too, and unblocking lifts them all.
	queried := host.URL + "/cat.png?size=2"
	shown(queried)
	moderate(queried, "block")
	for _, variant := range []string{plain, host.URL + "/cat.png?size=3"} {
		if status := shown(variant); status != http.StatusGone {
			t.Fatalf("%s after blocking %s: %d", variant, queried, status)
		}
	}
	moderate(queried, "unblock")
	if status := shown(host.URL + "/cat.png?size=3"); status != http.StatusOK {
		t.Fatalf("after unblocking %s: %d", queried, status)
	}
}

// The address a block covers names its server once, however it was
// written: a final dot on the host name showed a blocked picture again.
func TestAnImageBlockCoversTheServerHoweverItIsWritten(t *testing.T) {
	want := imageBlockAddress("https://images.example/cat.png")
	for _, variant := range []string{"http://images.example/cat.png", "https://images.example./cat.png", "HTTPS://Images.Example.:443/cat.png?1", "https://images.example/cat.png#x"} {
		if got := imageBlockAddress(variant); got != want {
			t.Errorf("%s covers %s, want %s", variant, got, want)
		}
	}
}

// Unblocking one address keeps the block of its bare address while other
// blocks need it: removed with the first variant unblocked, the picture
// was shown again under any other query, though another variant was
// still listed as blocked, and so was the bare address blocked itself.
func TestUnblockingOneVariantKeepsTheOthersBlocked(t *testing.T) {
	host, _ := imageHost(t)
	app := imageProxyApp(t)
	useAuditLedger(t)
	egresstest.Use(t, nil, nil)
	moderate := func(raw, action string) {
		t.Helper()
		response, err := testRequest(app, httptest.NewRequest(http.MethodPost, "/admin/image-cache/"+imageCacheName(raw)+"/"+action, nil))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("%s %s: %d", action, raw, response.StatusCode)
		}
	}
	shown := func(raw string) int {
		t.Helper()
		return getImage(t, app, proxiedImageURL(raw)).StatusCode
	}
	plain := host.URL + "/cat.png"
	for _, variant := range []string{plain + "?1", plain + "?2"} {
		shown(variant)
	}
	for _, variant := range []string{plain + "?1", plain + "?2"} {
		moderate(variant, "block")
	}
	moderate(plain+"?1", "unblock")
	if status := shown(plain + "?3"); status != http.StatusGone {
		t.Fatalf("?3 while ?2 is blocked: %d", status)
	}
	moderate(plain+"?2", "unblock")
	if status := shown(plain + "?3"); status != http.StatusOK {
		t.Fatalf("?3 once no variant is blocked: %d", status)
	}
	// The bare address blocked itself stays blocked.
	shown(plain)
	shown(plain + "?4")
	shown(plain + "?7")
	moderate(plain, "block")
	moderate(plain+"?4", "block")
	moderate(plain+"?4", "unblock")
	if status := shown(plain + "?5"); status != http.StatusGone {
		t.Fatalf("?5 while the bare address is blocked: %d", status)
	}
	if entry, err := readImageEntry(imageCacheName(plain)); err != nil || !entry.Blocked {
		t.Fatalf("the bare address blocked itself: %+v %v", entry, err)
	}
	moderate(plain+"?7", "block")
	moderate(plain, "unblock")
	if shown(plain+"?6") != http.StatusGone {
		t.Fatal("unblocking the bare address lost the surviving variant")
	}
}

// Hosts such as Wikimedia answer 403 to Go's default User-Agent, so every
// such image failed. The proxy names the site like the other fetchers.
func TestImageProxyIdentifiesTheSite(t *testing.T) {
	picture := pngBytes(t)
	var agents []string
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents = append(agents, r.UserAgent())
		if !strings.HasPrefix(r.UserAgent(), "Solitudes/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(picture)
	}))
	t.Cleanup(host.Close)
	app := imageProxyApp(t)
	egresstest.Use(t, nil, nil)
	if response := getImage(t, app, proxiedImageURL(host.URL+"/strict.png")); response.StatusCode != http.StatusOK {
		t.Fatalf("a host that wants a named client: %d, User-Agent %q", response.StatusCode, agents)
	}
	if len(agents) != 1 || !strings.Contains(agents[0], "(+") {
		t.Fatalf("User-Agent %q does not name the site", agents)
	}
}

// The cache is held to its limit as images arrive: checking only once an
// hour let a page of new images run far past it in between. The limit
// counts what an image takes on disk, picture and record together.
func TestImageCacheStaysWithinItsLimitAsImagesArrive(t *testing.T) {
	host, _ := imageHost(t)
	app := imageProxyApp(t)
	egresstest.Use(t, nil, nil)
	limit := int64(1 << 30)
	previousLimit := imageCacheLimitBytes
	imageCacheLimitBytes = func() int64 { return limit }
	t.Cleanup(func() { imageCacheLimitBytes = previousLimit })
	var addresses []string
	for i := 1; i <= 3; i++ {
		raw := fmt.Sprintf("%s/cat.png?n=%d", host.URL, i)
		addresses = append(addresses, raw)
		if response := getImage(t, app, proxiedImageURL(raw)); response.StatusCode != http.StatusOK {
			t.Fatalf("image %d: %d", i, response.StatusCode)
		}
		if i == 1 {
			// Room for two images like the first.
			_, one, err := listImageCache()
			if err != nil || one <= int64(len(pngBytes(t))) {
				t.Fatalf("one image takes %d bytes: %v", one, err)
			}
			limit = 2*one + one/2
		}
		// Seen in order, so the first is the least recently viewed.
		time.Sleep(10 * time.Millisecond)
	}
	entries, total, err := listImageCache()
	if err != nil {
		t.Fatal(err)
	}
	if total > limit || len(entries) != 2 {
		t.Fatalf("cache holds %d bytes in %d images, limit %d", total, len(entries), limit)
	}
	for _, entry := range entries {
		if entry.URL == addresses[0] {
			t.Fatal("the least recently viewed image was kept")
		}
	}
}

// Records of images that could not be fetched count towards the limit: a
// page of broken images once left any number of them behind.
func TestImageCacheHoldsFailureRecordsToItsLimit(t *testing.T) {
	host, _ := imageHost(t)
	app := imageProxyApp(t)
	egresstest.Use(t, nil, nil)
	const limit = 4 << 10
	previousLimit := imageCacheLimitBytes
	imageCacheLimitBytes = func() int64 { return limit }
	t.Cleanup(func() { imageCacheLimitBytes = previousLimit })
	const requests = 40
	for i := 1; i <= requests; i++ {
		getImage(t, app, proxiedImageURL(fmt.Sprintf("%s/missing.png?n=%d", host.URL, i)))
		if _, total, err := listImageCache(); err != nil || total > limit {
			t.Fatalf("after %d broken images the cache holds %d bytes, limit %d: %v", i, total, limit, err)
		}
	}
	entries, _, err := listImageCache()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 || len(entries) >= requests {
		t.Fatalf("%d failure records kept of %d", len(entries), requests)
	}
	for _, entry := range entries {
		if entry.Type != "" || entry.FailureKind != "gone" {
			t.Fatalf("unexpected record %+v", entry)
		}
	}
}

// A block made while the image is being fetched again holds: the fetch
// started from the record read before the block and wrote it back, so the
// image came back.
func TestImageBlockedDuringAFetchStaysBlocked(t *testing.T) {
	picture := pngBytes(t)
	held := make(chan struct{})
	release := make(chan struct{})
	var requests atomic.Int32
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 2 {
			close(held)
			<-release
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(picture)
	}))
	t.Cleanup(host.Close)
	app := imageProxyApp(t)
	ledger := useAuditLedger(t)
	egresstest.Use(t, nil, nil)
	raw := host.URL + "/slow.png"
	path := proxiedImageURL(raw)
	name := imageCacheName(raw)
	if response := getImage(t, app, path); response.StatusCode != http.StatusOK {
		t.Fatalf("first view: %d", response.StatusCode)
	}
	// Make the copy stale so the next view fetches it again.
	entry, err := readImageEntry(name)
	if err != nil {
		t.Fatal(err)
	}
	entry.FetchedAt = time.Now().Add(-imageCacheFreshFor - time.Hour)
	if err := writeImageEntry(entry); err != nil {
		t.Fatal(err)
	}
	refetched := make(chan int)
	go func() {
		response, err := testRequest(app, httptest.NewRequest(http.MethodGet, path, nil))
		if err != nil {
			refetched <- 0
			return
		}
		response.Body.Close()
		refetched <- response.StatusCode
	}()
	<-held
	block, err := testRequest(app, httptest.NewRequest(http.MethodPost, "/admin/image-cache/"+name+"/block", nil))
	if err != nil {
		t.Fatal(err)
	}
	block.Body.Close()
	if block.StatusCode != http.StatusNoContent {
		t.Fatalf("block: %d", block.StatusCode)
	}
	close(release)
	if status := <-refetched; status != http.StatusGone {
		t.Errorf("the view that was fetching answered %d, want 410", status)
	}
	if response := getImage(t, app, path); response.StatusCode != http.StatusGone {
		t.Fatalf("after the fetch the blocked image answered %d", response.StatusCode)
	}
	if entry, err := readImageEntry(name); err != nil || !entry.Blocked || entry.Type != "" {
		t.Fatalf("record after the fetch: %+v %v", entry, err)
	}
	if _, err := os.Stat(imageDataPath(name)); !os.IsNotExist(err) {
		t.Fatalf("the blocked picture is on disk again: %v", err)
	}
	if actions := auditedActions(t, ledger, name); strings.Join(actions, ",") != "image.block" {
		t.Fatalf("moderation on record: %v", actions)
	}
}

// A stale copy whose refresh fails is served meanwhile and tried again
// after the transient failure cooldown. A failed
// fetch does not advance the timestamp of a successful one.
func TestAFailedRefreshIsTriedAgainSoon(t *testing.T) {
	picture := pngBytes(t)
	var down atomic.Bool
	var requests atomic.Int32
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(picture)
	}))
	t.Cleanup(host.Close)
	app := imageProxyApp(t)
	egresstest.Use(t, nil, nil)
	raw := host.URL + "/cat.png"
	name := imageCacheName(raw)
	if response := getImage(t, app, proxiedImageURL(raw)); response.StatusCode != http.StatusOK {
		t.Fatalf("first view: %d", response.StatusCode)
	}
	entry, err := readImageEntry(name)
	if err != nil {
		t.Fatal(err)
	}
	fetchedLongAgo := time.Now().Add(-imageCacheFreshFor - time.Hour).Truncate(time.Second)
	entry.FetchedAt = fetchedLongAgo
	if err := writeImageEntry(entry); err != nil {
		t.Fatal(err)
	}

	down.Store(true)
	if response := getImage(t, app, proxiedImageURL(raw)); response.StatusCode != http.StatusOK {
		t.Fatalf("host down: %d, want the old copy", response.StatusCode)
	}
	entry, _ = readImageEntry(name)
	if !entry.FetchedAt.Equal(fetchedLongAgo) || entry.FailedAt.IsZero() || entry.Type == "" {
		t.Fatalf("after the failed refresh: fetched %v (want %v), failed %v", entry.FetchedAt, fetchedLongAgo, entry.FailedAt)
	}
	// Within the retry wait the host is left alone.
	before := requests.Load()
	getImage(t, app, proxiedImageURL(raw))
	if requests.Load() != before {
		t.Fatal("tried again within the retry wait")
	}
	// After it, the next view tries again and gets the new copy.
	down.Store(false)
	entry, _ = readImageEntry(name)
	entry.FailedAt = time.Now().Add(-2 * time.Minute)
	writeImageEntry(entry)
	if response := getImage(t, app, proxiedImageURL(raw)); response.StatusCode != http.StatusOK || requests.Load() != before+1 {
		t.Fatalf("after the retry wait: %d, %d requests", response.StatusCode, requests.Load()-before)
	}
	if entry, _ = readImageEntry(name); entry.FetchedAt.Before(time.Now().Add(-time.Minute)) || !entry.FailedAt.IsZero() || entry.Failure != "" {
		t.Fatalf("after a successful refresh: %+v", entry)
	}
}

// An image removed at its origin stops being served once its copy is due
// for a refresh, and its copy is deleted. Other failures (the host down for
// a while) keep serving the copy.
func TestImageProxyDropsImagesRemovedAtTheirOrigin(t *testing.T) {
	picture := pngBytes(t)
	var removed, down atomic.Bool
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		case removed.Load() && r.URL.Path == "/cat.png":
			w.WriteHeader(http.StatusGone)
		case removed.Load():
			http.NotFound(w, r)
		default:
			w.Header().Set("Content-Type", "image/png")
			w.Write(picture)
		}
	}))
	t.Cleanup(host.Close)
	app := imageProxyApp(t)
	egresstest.Use(t, nil, nil)
	age := func(raw string) {
		t.Helper()
		entry, err := readImageEntry(imageCacheName(raw))
		if err != nil {
			t.Fatal(err)
		}
		entry.FetchedAt = time.Now().Add(-imageCacheFreshFor - time.Hour)
		// Time passes for a failed refresh too.
		if !entry.FailedAt.IsZero() {
			entry.FailedAt = time.Now().Add(-imageFailureRetry - time.Minute)
		}
		if err := writeImageEntry(entry); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"/cat.png", "/dog.png"} {
		raw := host.URL + path
		if response := getImage(t, app, proxiedImageURL(raw)); response.StatusCode != http.StatusOK {
			t.Fatalf("%s first view: %d", path, response.StatusCode)
		}
	}

	down.Store(true)
	age(host.URL + "/cat.png")
	if response := getImage(t, app, proxiedImageURL(host.URL+"/cat.png")); response.StatusCode != http.StatusOK {
		t.Fatalf("host down: %d, want the cached copy", response.StatusCode)
	}

	down.Store(false)
	removed.Store(true)
	for _, path := range []string{"/cat.png", "/dog.png"} {
		raw := host.URL + path
		age(raw)
		if response := getImage(t, app, proxiedImageURL(raw)); response.StatusCode != http.StatusNotFound {
			t.Errorf("%s removed at its origin: %d, want 404", path, response.StatusCode)
		}
		if _, err := os.Stat(imageDataPath(imageCacheName(raw))); !os.IsNotExist(err) {
			t.Errorf("%s: the copy is still stored (%v)", path, err)
		}
		entry, err := readImageEntry(imageCacheName(raw))
		if err != nil || entry.Type != "" || entry.Size != 0 || entry.FailureKind != "gone" {
			t.Errorf("%s: record %+v %v", path, entry, err)
		}
	}
	// The record of a removed image goes at the next cleanup like any failure.
	gone := imageCacheName(host.URL + "/cat.png")
	entry, _ := readImageEntry(gone)
	entry.FailedAt = time.Now().Add(-imageFailureRetry - time.Minute)
	writeImageEntry(entry)
	pruneImageCache()
	if _, err := readImageEntry(gone); !os.IsNotExist(err) {
		t.Fatalf("the record of a removed image stayed: %v", err)
	}
}

// The image proxy fetches public addresses only, after a redirect too.
// The other tests of the proxy fetch from loopback with a client that
// checks no address, so this was never exercised.
//
// The private address is on the web port, routed to the private server:
// on any other port the port check refused it first, and the test passed
// without the address check.
func TestImagesFromPrivateAddressesAreRefused(t *testing.T) {
	var privateHits atomic.Int32
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		privateHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngBytes(t))
	}))
	t.Cleanup(private.Close)
	privateImage := "http://private.example/cat.png"
	var redirects atomic.Int32
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirects.Add(1)
		http.Redirect(w, r, privateImage, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)
	app := imageProxyApp(t)
	imageFetchClient = publicFetchClient
	// public.example stands for a public server (its address passes the
	// check) that redirects to an address on this machine.
	proxy := egresstest.UseRouted(t, map[string][]string{"private.example": {"127.0.0.1"}, "public.example": {"93.184.215.14"}}, nil,
		map[string]string{"93.184.215.14:80": redirector.Listener.Addr().String(), "127.0.0.1:80": private.Listener.Addr().String()})
	for _, raw := range []string{privateImage, "http://public.example/redirect.png"} {
		response, err := publicFetchClient().Get(raw)
		if response != nil {
			response.Body.Close()
		}
		if !errors.Is(err, egress.ErrUnsafeAddress) {
			t.Errorf("%s: %v, want the private address refused", raw, err)
		}
		if response := getImage(t, app, proxiedImageURL(raw)); response.StatusCode == http.StatusOK {
			t.Errorf("%s was served", raw)
		}
	}
	// The public server was reached and its redirect refused.
	if hits := privateHits.Load(); hits != 0 || redirects.Load() == 0 {
		t.Fatalf("the private server was asked %d times, the public one %d", hits, redirects.Load())
	}
	for _, target := range proxy.Targets() {
		if target != "93.184.215.14:80" {
			t.Fatalf("the proxy was asked for %s", target)
		}
	}
}

func TestRedirectedImageHonorsDestinationBlockOnCachedCopies(t *testing.T) {
	app := imageProxyApp(t)
	egresstest.Use(t, nil, nil)
	host, hits := imageHost(t)
	target := host.URL + "/cat.png"
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target, 302) }))
	defer alias.Close()
	view := func(path string) int {
		t.Helper()
		resp := getImage(t, app, proxiedImageURL(alias.URL+path))
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if status := view("/cached"); status != 200 {
		t.Fatal(status)
	}
	if err := blockImageAddress(target); err != nil {
		t.Fatal(err)
	}
	if status := view("/cached"); status != http.StatusGone {
		t.Errorf("cached redirect status %d", status)
	}
	if status := view("/fresh"); status != http.StatusGone {
		t.Errorf("fresh redirect status %d", status)
	}
	if hits.Load() != 1 {
		t.Errorf("blocked destination fetched %d times", hits.Load())
	}
}

type imageLimitChangeReader struct{ io.Reader }

func (r imageLimitChangeReader) Read(p []byte) (int, error) {
	solitudes.System.Config().Limits.RemoteImageMB = 4
	return r.Reader.Read(p)
}
func TestImageDownloadKeepsInitialLimit(t *testing.T) {
	imageProxyApp(t)
	egresstest.Use(t, nil, nil)
	solitudes.System.Config().Limits.RemoteImageMB = 1
	data := append(pngBytes(t), make([]byte, 2<<20)...)
	before := imageFetchClient
	defer func() { imageFetchClient = before }()
	imageFetchClient = func() *http.Client {
		return &http.Client{Transport: requestTransport(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Request: req, Header: http.Header{}, ContentLength: -1, Body: io.NopCloser(imageLimitChangeReader{bytes.NewReader(data)})}, nil
		})}
	}
	raw := "https://image.example/photo.png"
	entry := &imageCacheEntry{Name: imageCacheName(raw)}
	if err := fetchProxiedImage(t.Context(), raw, entry); err == nil || entry.FailureKind != "size" || entry.Size != 0 {
		t.Errorf("truncated download size %d failure %s %v", entry.Size, entry.FailureKind, err)
	}
}

func TestImageProxyColdFailureCooldown(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status, want int
		transient    bool
	}{
		{"timeout", 0, http.StatusBadGateway, true},
		{"rate limited", 429, http.StatusBadGateway, true},
		{"unavailable", 503, http.StatusBadGateway, true},
		{"gone", 404, http.StatusNotFound, false},
		{"invalid", 200, http.StatusBadGateway, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := imageProxyApp(t)
			egresstest.Use(t, nil, nil)
			picture := pngBytes(t)
			var requests atomic.Int32
			var healthy atomic.Bool
			imageFetchClient = func() *http.Client {
				return &http.Client{Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
					requests.Add(1)
					status, data := tc.status, []byte("unavailable")
					if healthy.Load() {
						status, data = http.StatusOK, picture
					} else if status == 0 {
						return nil, context.DeadlineExceeded
					}
					return &http.Response{Request: r, StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(data))}, nil
				})}
			}
			raw := "https://images.example/blossoms.png"
			path := proxiedImageURL(raw)
			if got := getImage(t, app, path).StatusCode; got != tc.want {
				t.Fatalf("first request %d", got)
			}
			entry, err := readImageEntry(imageCacheName(raw))
			if err != nil || entry.Transient != tc.transient || entry.FailedAt.IsZero() {
				t.Fatalf("failure record %+v, %v", entry, err)
			}
			healthy.Store(true)
			before := requests.Load()
			if got := getImage(t, app, path).StatusCode; got != tc.want || requests.Load() != before {
				t.Fatalf("ignored cooldown: %d", got)
			}
			entry.FailedAt = time.Now().Add(-2 * time.Minute)
			if err := writeImageEntry(entry); err != nil {
				t.Fatal(err)
			}
			if !tc.transient {
				if got := getImage(t, app, path).StatusCode; got != tc.want || requests.Load() != before {
					t.Fatalf("premature retry: %d", got)
				}
				entry.FailedAt = time.Now().Add(-imageFailureRetry - time.Minute)
				if err := writeImageEntry(entry); err != nil {
					t.Fatal(err)
				}
			}
			if got := getImage(t, app, path).StatusCode; got != http.StatusOK || requests.Load() != before+1 {
				t.Fatalf("recovery: %d, requests %d", got, requests.Load()-before)
			}
			if fresh, err := readImageEntry(entry.Name); err != nil || fresh.Transient || fresh.Failure != "" || fresh.Type != "image/png" {
				t.Errorf("stale failure %+v, %v", fresh, err)
			}
		})
	}
}

func TestImageCacheSharesBytesWithIndependentLifetimes(t *testing.T) {
	imageProxyApp(t)
	data := pngBytes(t)
	var entries []*imageCacheEntry
	for _, address := range []string{"https://example.test/a.png", "https://cdn.test/alias.png", "https://other.test/image.png"} {
		entries = append(entries, &imageCacheEntry{Name: imageCacheName(address), URL: address})
	}
	outcomes := make(chan error, len(entries))
	for _, entry := range entries {
		go func() { outcomes <- storeFetchedImage(entry, "image/png", data) }()
	}
	for range entries {
		if err := <-outcomes; err != nil {
			t.Fatal(err)
		}
	}
	info := func(e *imageCacheEntry) os.FileInfo {
		t.Helper()
		st, err := os.Stat(imageDataPath(e.Name))
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	want := int64(len(data))
	for _, entry := range entries {
		if !os.SameFile(info(entries[0]), info(entry)) {
			t.Error("same image stored multiple times")
		}
		meta, err := os.Stat(imageMetaPath(entry.Name))
		if err != nil {
			t.Fatal(err)
		}
		want += meta.Size()
	}
	if items, used, err := listImageCache(); err != nil || len(items) != 3 || used != want {
		t.Errorf("cache %d items, %d bytes, want 3 URLs sharing %d bytes: %v", len(items), used, want, err)
	}
	if err := removeImageCacheEntry(entries[0].Name, true); err != nil {
		t.Fatal(err)
	}
	if err := storeFetchedImage(entries[1], "image/png", append(data, 1)); err != nil {
		t.Fatal(err)
	}
	if os.SameFile(info(entries[1]), info(entries[2])) {
		t.Error("refresh modified an alias")
	}
	if body, err := os.ReadFile(imageDataPath(entries[2].Name)); err != nil || !bytes.Equal(body, data) {
		t.Fatalf("other address lost original data after block/refresh: %v", err)
	}
	if err := storeFetchedImage(entries[0], "image/png", data); !errors.Is(err, errImageBlocked) {
		t.Fatalf("shared data bypassed moderation: %v", err)
	}
	// Cleanup must rebuild the index from the remaining, unblocked copy.
	pruneImageCache()
	raw := "https://new.example.test/alias.png"
	alias := &imageCacheEntry{Name: imageCacheName(raw), URL: raw}
	if err := storeFetchedImage(alias, "image/png", data); err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(info(alias), info(entries[2])) {
		t.Error("a new alias after cleanup did not reuse the surviving copy")
	}
}
