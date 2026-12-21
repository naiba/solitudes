package router

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"html"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/idna"
	"golang.org/x/sync/singleflight"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/usercontent"
)

// Remote images shown on the site (in comments, introductions, avatars of
// fediverse and Webmention authors) are fetched by the server through the
// outgoing proxy and cached, so readers' browsers never contact those sites
// and the server's address is never revealed either. Image addresses are
// signed: the proxy only fetches what the site itself put on a page.
const (
	imageCacheFreshFor = 7 * 24 * time.Hour
	imageFailureRetry  = 30 * time.Minute
	imageProxyPath     = "/r/img"
)

var imageCacheDir = filepath.Join("data", "cache", "images")

// proxiedImageTypes are the formats served. SVG is refused: it can carry
// script and is a document, not a picture.
var proxiedImageTypes = map[string]string{
	"image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp", "image/avif": "avif",
}

var (
	imageKeyOnce sync.Once
	imageKey     []byte
	imageFetches singleflight.Group
)

// imageSigningKey is kept in the data directory, created on first use.
func imageSigningKey() []byte {
	imageKeyOnce.Do(func() {
		path := filepath.Join("data", "image-proxy.key")
		if raw, err := os.ReadFile(path); err == nil {
			if key, err := hex.DecodeString(strings.TrimSpace(string(raw))); err == nil && len(key) >= 32 {
				imageKey = key
				return
			}
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			panic(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			if err := os.WriteFile(path, []byte(hex.EncodeToString(key)), 0o600); err != nil {
				log.Printf("image proxy key not saved, links change on restart: %v", err)
			}
		}
		imageKey = key
	})
	return imageKey
}

func imageSignature(raw string) string {
	mac := hmac.New(sha256.New, imageSigningKey())
	mac.Write([]byte(raw))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// imageCacheName is the file name of an image in the cache.
func imageCacheName(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// proxiedImageURL is the site address that serves a remote image, or ""
// when the address is not a public http(s) URL.
func proxiedImageURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || validateFetchURL(raw) != nil {
		return ""
	}
	return imageProxyPath + "?u=" + base64.RawURLEncoding.EncodeToString([]byte(raw)) + "&s=" + imageSignature(raw)
}

// imageCacheEntry is the metadata kept next to a cached image.
type imageCacheEntry struct {
	Name       string    `json:"-"`
	URL        string    `json:"url"`
	Type       string    `json:"type,omitempty"`
	Size       int64     `json:"size,omitempty"`
	Digest     string    `json:"digest,omitempty"`
	FetchedAt  time.Time `json:"fetched_at"`
	AccessedAt time.Time `json:"accessed_at"`
	Failure    string    `json:"failure,omitempty"`
	// FailedAt is when the last fetch failed; FetchedAt stays when the copy
	// was fetched. One time for both made a failed refresh of a stale copy
	// count as a fetch: the old copy was served for another week and the
	// half-hour retry never came.
	FailedAt time.Time `json:"failed_at,omitempty"`
	// FailureKind names the failure for the admin page in its language;
	// Failure keeps the technical detail.
	FailureKind string `json:"failure_kind,omitempty"`
	Transient   bool   `json:"transient,omitempty"`
	Blocked     bool   `json:"blocked,omitempty"`
	// Also check cached aliases against every redirect. Store only cache
	// keys, not signed query strings from a third-party Location header.
	RedirectKeys []string `json:"redirect_keys,omitempty"`
	// Covering marks a block kept only for the bare address of other
	// blocked addresses (see imageBlockAddress), not blocked itself: it
	// goes with the last of them unblocked.
	Covering bool `json:"covering,omitempty"`
	// stored includes the record. Only the most recently viewed alias
	// also carries the size of a shared image for LRU eviction.
	stored int64
}

func imageMetaPath(name string) string { return filepath.Join(imageCacheDir, name+".json") }

// LastAttempt is when the image was last fetched or tried, for the admin
// list.
func (e *imageCacheEntry) LastAttempt() time.Time {
	if e.FailedAt.After(e.FetchedAt) {
		return e.FailedAt
	}
	return e.FetchedAt
}
func imageDataPath(name string) string { return filepath.Join(imageCacheDir, name+".bin") }

func readImageEntry(name string) (*imageCacheEntry, error) {
	raw, err := os.ReadFile(imageMetaPath(name))
	if err != nil {
		return nil, err
	}
	var entry imageCacheEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, err
	}
	entry.Name = name
	return &entry, nil
}

func writeImageEntry(entry *imageCacheEntry) error {
	if err := os.MkdirAll(imageCacheDir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return replaceCacheFile(imageMetaPath(entry.Name), raw)
}

// replaceCacheFile writes a cache file whole, then puts it in place. Each
// write has its own temporary file: a fixed "name.tmp" let a fetch and a
// view that records its time write over each other.
func replaceCacheFile(path string, data []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = temporary.Write(data)
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(temporary.Name(), path)
	}
	if err != nil {
		_ = os.Remove(temporary.Name())
	}
	return err
}

// detectImageType names the format from the bytes, never from the sender's
// header. AVIF is not known to http.DetectContentType.
func detectImageType(data []byte) string {
	if len(data) >= 12 && string(data[4:8]) == "ftyp" && (string(data[8:12]) == "avif" || string(data[8:12]) == "avis") {
		return "image/avif"
	}
	kind := http.DetectContentType(data)
	if _, ok := proxiedImageTypes[kind]; ok {
		return kind
	}
	return ""
}

var errImageBlocked = errors.New("this image is blocked")

// imageFetchClient reaches image hosts through the outgoing proxy; tests
// replace it.
var imageFetchClient = publicFetchClient

// fetchProxiedImage downloads an image into the cache, bounded in size and
// accepted only when its bytes are a supported picture.
func fetchProxiedImage(ctx context.Context, raw string, entry *imageCacheEntry) error {
	// The proxy already retries within a request. Allow the next viewer to
	// recover sooner after transport failures without retrying invalid images.
	entry.Transient = false
	fail := func(kind, detail string) error {
		lock := imageEntryLock(entry.Name)
		lock.Lock()
		if !imageBlockedNow(entry.Name) {
			entry.FailureKind, entry.Failure, entry.FailedAt = kind, detail, time.Now()
			if entry.Failure == "" {
				entry.Failure = kind
			}
			// An image deleted at its origin used to be served from the old
			// copy forever, and cleanup never removed it because the record
			// still had a type. Drop the copy; the record goes like any
			// failure. Other failures keep the copy while the host is away.
			if kind == "gone" {
				_ = os.Remove(imageDataPath(entry.Name))
				entry.Type, entry.Size, entry.Digest = "", 0, ""
			}
			if err := writeImageEntry(entry); err != nil {
				log.Printf("image cache: %v", err)
			}
		}
		lock.Unlock()
		// Failure records count too: a page of broken images once left any
		// number of them behind.
		noteImageCacheWrite(imageEntryAllowance)
		return errors.New("image " + kind + ": " + detail)
	}
	if !egress.Configured() {
		return egress.ErrNoProxy
	}
	client := imageFetchClient()
	defer client.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return fail("address", "")
	}
	request.Header.Set("Accept", "image/avif,image/webp,image/png,image/jpeg,image/gif;q=0.9")
	// Without a User-Agent Go sends "Go-http-client/1.1", which hosts such as
	// Wikimedia refuse with 403; name the site like the other fetchers do.
	request.Header.Set("User-Agent", fediverseUserAgent())
	response, err := guardedFetch(client, true).Do(request)
	if err != nil {
		// This site's failure (no proxy, a proxy down) is not the image's:
		// recorded, the image was not asked for again for half an hour
		// after the proxy came back.
		if errors.Is(err, errImageBlocked) || egress.IsLocal(err) {
			return err
		}
		entry.Transient = retryDocumentFetch(err) || errors.Is(err, io.ErrUnexpectedEOF)
		return fail("fetch", err.Error())
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone {
		return fail("gone", fmt.Sprintf("HTTP %d", response.StatusCode))
	}
	if response.StatusCode != http.StatusOK {
		entry.Transient = transientStatus(response.StatusCode)
		return fail("status", fmt.Sprintf("HTTP %d", response.StatusCode))
	}
	// A concurrent limit increase must not turn the overflow byte of a
	// truncated download into a successful cache entry.
	limit := remoteImageLimitBytes()
	if response.ContentLength > limit {
		return fail("size", "")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		entry.Transient = retryDocumentFetch(err) || errors.Is(err, io.ErrUnexpectedEOF)
		return fail("fetch", err.Error())
	}
	if int64(len(data)) > limit {
		return fail("size", "")
	}
	kind := detectImageType(data)
	if kind == "" {
		return fail("type", http.DetectContentType(data))
	}
	if err := os.MkdirAll(imageCacheDir, 0o700); err != nil {
		return err
	}
	entry.RedirectKeys = nil
	for req := response.Request; req != nil && req.Response != nil; req = req.Response.Request {
		target := req.URL.String()
		entry.RedirectKeys = append(entry.RedirectKeys, imageCacheName(target))
		if base := imageBlockAddress(target); base != target {
			entry.RedirectKeys = append(entry.RedirectKeys, imageCacheName(base))
		}
	}
	if err := storeFetchedImage(entry, kind, data); err != nil {
		return err
	}
	noteImageCacheWrite(int64(len(data)) + imageEntryAllowance)
	return nil
}

// imageEntryLocks let one write at a time change an image's record, in a
// fixed number of stripes. A fetch, or a view recording its time, wrote back
// the record it had read before an administrator blocked the image, and the
// image came back; every writer now reads the record again under the lock.
var imageEntryLocks [64]sync.Mutex

func imageEntryLock(name string) *sync.Mutex {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(name))
	return &imageEntryLocks[hash.Sum32()%uint32(len(imageEntryLocks))]
}

// imageBlockedNow reads the stored record; call it holding the entry lock.
func imageBlockedNow(name string) bool {
	current, err := readImageEntry(name)
	return err == nil && current.Blocked
}

// imageBlockAddress is the address a block of raw also covers: without
// query or fragment, scheme and host in lower case, without the final dot
// of the host name or the default port. Blocked by the exact address
// only, the same picture was signed again under "cat.png?1" (any member's
// comment preview signs one) and shown. A path written another way
// (escaped differently) is still another address; the administrator
// blocks it too.
func imageBlockAddress(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	parsed.RawQuery, parsed.ForceQuery, parsed.Fragment, parsed.RawFragment = "", false, "", ""
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	// "images.example." names the same server as "images.example": kept,
	// the final dot showed a blocked picture again.
	host, port := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), "."), parsed.Port()
	// The resolver sees one address for these different spellings.
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	} else if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = strings.TrimRight(ascii, ".")
	}
	if (parsed.Scheme == "https" && port == "443") || (parsed.Scheme == "http" && port == "80") {
		port = ""
	}
	// Switching between default web schemes must not lift a block.
	if port == "" && parsed.Scheme == "http" {
		parsed.Scheme = "https"
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	parsed.Host = host
	// HTTP sends / for an empty path too. Keep the old slash key canonical.
	if parsed.Path == "" {
		parsed.Path = "/"
	}
	return parsed.String()
}

// imageAddressBlocked reports whether raw falls under a block of its
// address (see imageBlockAddress).
func imageAddressBlocked(raw string) bool {
	address := imageBlockAddress(raw)
	// Also honor bare-host keys saved by previous versions.
	if root, err := url.Parse(address); err == nil && root.EscapedPath() == "/" && imageBlockedNow(imageCacheName(strings.TrimSuffix(address, "/"))) {
		return true
	}
	if address == raw {
		return false
	}
	entry, err := readImageEntry(imageCacheName(address))
	return err == nil && entry.Blocked
}

// A fresh copy must not outlive a block on the actual source.
func (entry *imageCacheEntry) blocked() bool {
	if entry.Blocked || imageAddressBlocked(entry.URL) {
		return true
	}
	for _, key := range entry.RedirectKeys {
		if imageBlockedNow(key) {
			return true
		}
	}
	return false
}

// URL records have independent expiry, redirect checks and moderation. Only
// immutable bytes may be shared. Rebuild the hints at cleanup so deleted
// names disappear and a restart can reuse existing copies.
var imageCopies = struct {
	sync.Mutex
	directory string
	names     map[string][]string
	writers   [64]sync.Mutex
}{}

func indexImageCopies(entries []*imageCacheEntry) {
	imageCopies.directory = imageCacheDir
	imageCopies.names = make(map[string][]string)
	for _, e := range entries {
		if e.Digest != "" && e.Type != "" {
			imageCopies.names[e.Digest] = append(imageCopies.names[e.Digest], e.Name)
		}
	}
}

func imageCopyNames(key string) ([]string, error) {
	imageCopies.Lock()
	defer imageCopies.Unlock()
	if imageCopies.directory != imageCacheDir {
		entries, _, err := listImageCache()
		if err != nil {
			return nil, err
		}
		indexImageCopies(entries)
	}
	return imageCopies.names[key], nil
}

// Never take a second URL lock. A candidate may have been evicted or
// refreshed since indexing. Pin its inode and check the bytes before rename.
func storeImageBytes(entry *imageCacheEntry, data []byte) error {
	digest := sha256.Sum256(data)
	key := hex.EncodeToString(digest[:])
	// Serialize identical images without making unrelated writes wait
	// for the byte comparison or the replacement of a large file.
	writer := &imageCopies.writers[int(digest[0])%len(imageCopies.writers)]
	writer.Lock()
	defer writer.Unlock()
	names, err := imageCopyNames(key)
	if err != nil {
		return err
	}
	path := imageDataPath(entry.Name)
	shared := false
	for len(names) > 0 {
		src := imageDataPath(names[0])
		link := path + "." + rand.Text() + ".tmp"
		if err := os.Link(src, link); err != nil {
			// Hard links are optional. Keep a separate file if unsupported.
			if !errors.Is(err, os.ErrNotExist) {
				break
			}
		} else {
			body, err := os.ReadFile(link)
			shared = err == nil && bytes.Equal(body, data) && os.Rename(link, path) == nil
			_ = os.Remove(link) // rename is a no-op if both names already share an inode.
			if shared {
				break
			}
		}
		names = names[1:]
	}
	if !shared {
		if err := replaceCacheFile(path, data); err != nil {
			return err
		}
	}
	if !slices.Contains(names, entry.Name) {
		names = append(names, entry.Name)
	}
	entry.Digest = key
	if err := writeImageEntry(entry); err != nil {
		return err
	}
	imageCopies.Lock()
	imageCopies.names[key] = names
	imageCopies.Unlock()
	return nil
}

// storeFetchedImage keeps a fetched picture unless the image was blocked
// while it was being fetched.
func storeFetchedImage(entry *imageCacheEntry, kind string, data []byte) error {
	lock := imageEntryLock(entry.Name)
	lock.Lock()
	defer lock.Unlock()
	if imageBlockedNow(entry.Name) || entry.blocked() {
		return errImageBlocked
	}
	entry.Type, entry.Size, entry.Failure, entry.FailureKind, entry.FetchedAt, entry.AccessedAt = kind, int64(len(data)), "", "", time.Now(), time.Now()
	entry.FailedAt = time.Time{}
	return storeImageBytes(entry, data)
}

// touchImageEntry records a view on the stored record, not on a copy read
// before the view started.
func touchImageEntry(name string) {
	lock := imageEntryLock(name)
	lock.Lock()
	defer lock.Unlock()
	current, err := readImageEntry(name)
	if err != nil || current.Blocked || current.Type == "" {
		return
	}
	current.AccessedAt = time.Now()
	_ = writeImageEntry(current)
}

// imageEntryAllowance is counted for each record written; real records are
// a few hundred bytes, so the running count never falls below the cache.
const imageEntryAllowance = 1 << 10

// imageCacheBytes is the cache size as the last cleanup counted it, plus
// what was written since.
var imageCacheBytes atomic.Int64

// noteImageCacheWrite holds the cache to its limit as images arrive: an
// hourly check alone let a page of new images run far past it. Cleaning up
// reads the whole cache, so it runs only once the running count passes the
// limit; a cleanup already running will see this write or leave it to the
// next one.
func noteImageCacheWrite(bytes int64) {
	if imageCacheBytes.Add(bytes) <= imageCacheLimitBytes() || !imageCachePruning.TryLock() {
		return
	}
	defer imageCachePruning.Unlock()
	pruneImageCacheLocked()
}

func (entry *imageCacheEntry) needsFetch() bool {
	if entry.Type != "" && time.Since(entry.FetchedAt) <= imageCacheFreshFor {
		return false
	}
	cooldown := imageFailureRetry
	if entry.Transient {
		cooldown = time.Minute
	}
	return entry.Failure == "" || time.Since(entry.FailedAt) >= cooldown
}

// serveProxiedImage answers /r/img: a signed remote image from the cache,
// fetched through the outgoing proxy when missing or stale.
func serveProxiedImage(writer http.ResponseWriter, httpRequest *http.Request) error {
	decoded, err := base64.RawURLEncoding.DecodeString(queryValue(httpRequest, "u"))
	raw := string(decoded)
	if err != nil || !hmac.Equal([]byte(queryValue(httpRequest, "s")), []byte(imageSignature(raw))) || validateFetchURL(raw) != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	// Another site refusing or losing an image, or no proxy being set, is
	// not this server failing: each view of a broken image used to add a
	// request.error entry to the security audit, for anonymous visitors too.
	requestValue(httpRequest, "audit_upstream_unavailable", true)
	name := imageCacheName(raw)
	entry, err := readImageEntry(name)
	if err != nil {
		entry = &imageCacheEntry{Name: name, URL: raw}
	}
	if entry.blocked() {
		return writeStatus(writer, http.StatusGone)
	}
	if entry.needsFetch() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, fetchErr, _ := imageFetches.Do(name, func() (any, error) {
			// A slow reader may enter singleflight after the first fetch finished.
			if current, err := readImageEntry(name); err == nil {
				if current.blocked() {
					return nil, errImageBlocked
				}
				if !current.needsFetch() {
					return nil, nil
				}
				entry = current
			}
			return nil, fetchProxiedImage(ctx, raw, entry)
		})
		cancel()
		if reread, err := readImageEntry(name); err == nil {
			entry = reread
		}
		if entry.blocked() || errors.Is(fetchErr, errImageBlocked) {
			return writeStatus(writer, http.StatusGone)
		}
		if fetchErr != nil && entry.Type == "" {
			if entry.FailureKind == "gone" {
				return writeStatus(writer, http.StatusNotFound)
			}
			if egress.IsLocal(fetchErr) {
				return writeStatus(writer, http.StatusServiceUnavailable)
			}
			return writeStatus(writer, http.StatusBadGateway)
		}
	}
	if entry.Type == "" && entry.FailureKind == "gone" {
		return writeStatus(writer, http.StatusNotFound)
	}
	if entry.Type == "" {
		return writeStatus(writer, http.StatusBadGateway)
	}
	if time.Since(entry.AccessedAt) > time.Hour {
		touchImageEntry(name)
	}
	return serveCachedImage(writer, httpRequest, entry, "public, max-age=86400")
}

// serveCachedImage sends a cached image with headers that keep a browser
// from treating it as anything but a picture.
func serveCachedImage(writer http.ResponseWriter, httpRequest *http.Request, entry *imageCacheEntry, cacheControl string) error {
	file, err := os.Open(imageDataPath(entry.Name))
	if err != nil {
		return writeStatus(writer, http.StatusNotFound)
	}
	defer file.Close()
	writer.Header().Set("Content-Type", entry.Type)
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	writer.Header().Set("Content-Disposition", "inline")
	writer.Header().Set("Cache-Control", cacheControl)
	http.ServeContent(writer, httpRequest, "", entry.FetchedAt, file)
	return nil
}

// listImageCache reads every cache entry, newest first.
func listImageCache() ([]*imageCacheEntry, int64, error) {
	files, err := os.ReadDir(imageCacheDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	var entries []*imageCacheEntry
	var total int64
	type allocation struct {
		info  os.FileInfo
		owner *imageCacheEntry
	}
	copies := make(map[string]*allocation)
	for _, file := range files {
		name, ok := strings.CutSuffix(file.Name(), ".json")
		if !ok || len(name) != 64 {
			continue
		}
		entry, err := readImageEntry(name)
		if err != nil {
			continue
		}
		entry.stored = entry.Size
		if entry.Digest != "" && entry.Size > 0 {
			if info, err := os.Stat(imageDataPath(name)); err == nil {
				prior := copies[entry.Digest]
				if prior == nil {
					copies[entry.Digest] = &allocation{info, entry}
				} else if os.SameFile(info, prior.info) {
					// The most recently used alias is evicted last. Removing
					// an older name frees only its own metadata.
					if entry.AccessedAt.After(prior.owner.AccessedAt) || (entry.AccessedAt.Equal(prior.owner.AccessedAt) && entry.Name > prior.owner.Name) {
						total -= entry.Size
						prior.owner.stored -= entry.Size
						prior.owner = entry
					} else {
						entry.stored = 0
					}
				}
			}
		}
		if info, err := file.Info(); err == nil {
			entry.stored += info.Size()
		}
		entries = append(entries, entry)
		total += entry.stored
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].LastAttempt().After(entries[j].LastAttempt()) })
	return entries, total, nil
}

// pruneImageCache removes failure records past their retry time and, above
// the size limit, the least recently viewed images. Blocked records stay.
func pruneImageCache() {
	imageCachePruning.Lock()
	entries := pruneImageCacheLocked()
	// Edits and successful Webmention rechecks can remove the last reference
	// without a deletion event. Rotate through stale entries even below quota.
	// Keep database work off the write path and outside the cache lock.
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	var candidates []string
	for _, e := range entries {
		if e.Name <= imageReviewCursor || e.Blocked || e.Type == "" || time.Since(e.FetchedAt) <= imageCacheFreshFor {
			continue
		}
		candidates = append(candidates, e.URL)
		imageReviewCursor = e.Name
		if len(candidates) == imageReferenceBatchSize {
			break
		}
	}
	if len(candidates) < imageReferenceBatchSize {
		imageReviewCursor = ""
	}
	imageCachePruning.Unlock()
	forgetCachedImages(candidates)
}

var imageReviewCursor string // protected by imageCachePruning

// imageCachePruning lets one cleanup run at a time.
var imageCachePruning sync.Mutex

func pruneImageCacheLocked() []*imageCacheEntry {
	removeAbandonedCacheWrites()
	// Publish the snapshot before a concurrent writer registers its new
	// URL. Release the index before eviction takes any URL lock.
	imageCopies.Lock()
	entries, total, err := listImageCache()
	if err == nil {
		indexImageCopies(entries)
	}
	imageCopies.Unlock()
	if err != nil {
		log.Printf("image cache cleanup: %v", err)
		return nil
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].AccessedAt.Equal(entries[j].AccessedAt) {
			return entries[i].Name < entries[j].Name
		}
		return entries[i].AccessedAt.Before(entries[j].AccessedAt)
	})
	for _, entry := range entries {
		if entry.Blocked {
			continue
		}
		expiredFailure := entry.Type == "" && time.Since(entry.FailedAt) > imageFailureRetry
		if !expiredFailure && total <= imageCacheLimitBytes() {
			continue
		}
		if !evictImageCacheEntry(entry.Name) {
			continue
		}
		total -= entry.stored
	}
	imageCacheBytes.Store(total)
	return entries
}

// evictImageCacheEntry removes an image to make room, unless it was blocked
// after the cleanup listed the cache: removing that record lifted the block.
func evictImageCacheEntry(name string) bool {
	lock := imageEntryLock(name)
	lock.Lock()
	defer lock.Unlock()
	if imageBlockedNow(name) {
		return false
	}
	_ = os.Remove(imageDataPath(name))
	return os.Remove(imageMetaPath(name)) == nil
}

// removeImageCacheEntry deletes a cached image; with block, it keeps a
// record so the image is never fetched or shown again.
func removeImageCacheEntry(name string, block bool) error {
	return changeImageEntry(name, block, false)
}
func changeImageEntry(name string, block, unblock bool) error {
	lock := imageEntryLock(name)
	lock.Lock()
	defer lock.Unlock()
	// A block may have won the lock after the administrator listed the file.
	if !block && !unblock && imageBlockedNow(name) {
		return errImageBlockKept
	}
	_ = os.Remove(imageDataPath(name))
	if !block {
		if err := os.Remove(imageMetaPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	entry, err := readImageEntry(name)
	if err != nil {
		return err
	}
	// Blocked here, it is blocked itself, also where it covered others.
	entry.Blocked, entry.Covering, entry.Type, entry.Size, entry.Digest = true, false, "", 0, ""
	return writeImageEntry(entry)
}

// removeAbandonedCacheWrites deletes temporary files left by a write that
// never finished (the process stopped midway); nothing else lists them.
func removeAbandonedCacheWrites() {
	files, err := os.ReadDir(imageCacheDir)
	if err != nil {
		return
	}
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".tmp") {
			continue
		}
		if info, err := file.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
			_ = os.Remove(filepath.Join(imageCacheDir, file.Name()))
		}
	}
}

// forgetCachedImages deletes the cached copy and record of each image that
// content just changed or removed no longer uses, unless something else on
// the site still shows the same address (another member's comment or
// introduction, a followed post, an author's picture). Call it after the
// change is saved, so the check sees only what remains. Blocked records stay.
func forgetCachedImages(addresses []string) {
	seen := map[string]bool{}
	var cached []string
	for _, raw := range addresses {
		raw = strings.TrimSpace(raw)
		if raw == "" || seen[raw] {
			continue
		}
		seen[raw] = true
		if _, err := readImageEntry(imageCacheName(raw)); err != nil {
			continue
		}
		cached = append(cached, raw)
	}
	used := imagesStillUsed(cached)
	for _, raw := range cached {
		if !used[raw] {
			evictImageCacheEntry(imageCacheName(raw))
		}
	}
}

// imageReferenceBatchSize is how many addresses one reference check reads
// the tables for.
const imageReferenceBatchSize = 50

// maxImageReferenceCandidates bounds the rows read to confirm a reference;
// an address found in more rows than this is treated as still used.
const maxImageReferenceCandidates = 200

// imagesStillUsed reports which of the addresses anything stored still
// shows. A failed lookup counts as used: keeping a copy is the safe mistake.
//
// The addresses are checked together, imageReferenceBatchSize at a time:
// each check reads the comments, followed posts and introductions in full,
// and one address at a time, deleting an article answered by a few hundred
// fediverse accounts read them a few hundred times (half a minute).
func imagesStillUsed(addresses []string) map[string]bool {
	used := map[string]bool{}
	for start := 0; start < len(addresses); start += imageReferenceBatchSize {
		batch := addresses[start:min(start+imageReferenceBatchSize, len(addresses))]
		inColumns, err := imageColumnReferences(batch)
		if err != nil {
			log.Printf("image cache: reference lookup: %v", err)
			for _, raw := range batch {
				used[raw] = true
			}
			continue
		}
		var rest []string
		for _, raw := range batch {
			if inColumns[raw] {
				used[raw] = true
			} else {
				rest = append(rest, raw)
			}
		}
		if len(rest) == 0 {
			continue
		}
		inText, complete, err := imageTextReferences(rest)
		if err == nil && !complete && len(rest) > 1 {
			// Too many rows mention the batch to read them all; each
			// address is checked alone, as one in that many rows is kept.
			for _, raw := range rest {
				alone, complete, err := imageTextReferences([]string{raw})
				if err != nil {
					log.Printf("image cache: reference lookup: %v", err)
				}
				used[raw] = err != nil || !complete || alone[raw]
			}
			continue
		}
		if err != nil {
			log.Printf("image cache: reference lookup: %v", err)
		}
		for _, raw := range rest {
			used[raw] = err != nil || !complete || inText[raw]
		}
	}
	return used
}

// imageColumnReferences finds the addresses stored as a picture: a remote
// author's on a comment, an account's, a followed source's, a followed
// post author's or a Webmention author's.
func imageColumnReferences(addresses []string) (map[string]bool, error) {
	var found []string
	if err := solitudes.System.DB.Raw(`SELECT remote_avatar FROM comments WHERE remote_avatar IN @u
		UNION SELECT icon FROM remote_actors WHERE icon IN @u
		UNION SELECT icon FROM followed_sources WHERE icon IN @u
		UNION SELECT author_icon FROM remote_posts WHERE author_icon IN @u
		UNION SELECT author_photo FROM webmentions WHERE author_photo IN @u`, sql.Named("u", addresses)).Scan(&found).Error; err != nil {
		return nil, err
	}
	inColumns := map[string]bool{}
	for _, raw := range found {
		inColumns[raw] = true
	}
	return inColumns, nil
}

// imageTextReferences finds the addresses shown inside text: introductions,
// Markdown comments and followed posts. Rows that contain an address as
// written or HTML-escaped are rendered as the site does, since a longer
// address can contain a shorter one. complete is false when more than
// maxImageReferenceCandidates rows of a table contain one of them.
func imageTextReferences(addresses []string) (found map[string]bool, complete bool, err error) {
	db := solitudes.System.DB
	wanted := map[string]bool{}
	var patterns []string
	for _, raw := range addresses {
		wanted[raw] = true
		patterns = append(patterns, "%"+escapeLikePattern(raw)+"%")
		// JSON attachments escape ampersands differently from HTML.
		encoded, _ := json.Marshal(raw)
		if escaped := string(encoded[1 : len(encoded)-1]); escaped != raw {
			patterns = append(patterns, "%"+escapeLikePattern(escaped)+"%")
		}
		if escaped := html.EscapeString(raw); escaped != raw {
			patterns = append(patterns, "%"+escapeLikePattern(escaped)+"%")
		}
	}
	contains := func(column string) (string, []any) {
		var conditions []string
		var arguments []any
		for _, pattern := range patterns {
			conditions = append(conditions, column+` LIKE ? ESCAPE '\'`)
			arguments = append(arguments, pattern)
		}
		return "(" + strings.Join(conditions, " OR ") + ")", arguments
	}
	found = map[string]bool{}
	note := func(images []string) {
		for _, image := range images {
			if image = strings.TrimSpace(image); wanted[image] {
				found[image] = true
			}
		}
	}
	var accounts []model.Account
	condition, arguments := contains("bio")
	if err := db.Select("id, bio").Where(condition, arguments...).Limit(maxImageReferenceCandidates + 1).Find(&accounts).Error; err != nil {
		return nil, false, err
	}
	if len(accounts) > maxImageReferenceCandidates {
		return nil, false, nil
	}
	for _, account := range accounts {
		note(introductionImages(account.Bio))
	}
	var comments []model.Comment
	condition, arguments = contains("content")
	if err := db.Select("id, content, markdown").Where("markdown = ?", true).Where(condition, arguments...).
		Limit(maxImageReferenceCandidates + 1).Find(&comments).Error; err != nil {
		return nil, false, err
	}
	if len(comments) > maxImageReferenceCandidates {
		return nil, false, nil
	}
	for _, comment := range comments {
		note(commentImages(comment))
	}
	var posts []model.RemotePost
	condition, arguments = contains("content")
	attachments, attachmentArguments := contains("attachments")
	if err := db.Select("id, content, attachments").Where(condition+" OR "+attachments, append(arguments, attachmentArguments...)...).
		Limit(maxImageReferenceCandidates + 1).Find(&posts).Error; err != nil {
		return nil, false, err
	}
	if len(posts) > maxImageReferenceCandidates {
		return nil, false, nil
	}
	for _, post := range posts {
		note(remotePostImages(post))
	}
	return found, true, nil
}

// escapeLikePattern makes a value match itself in LIKE ... ESCAPE '\'.
func escapeLikePattern(value string) string {
	return strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(value)
}

// imagesInRendering lists the image addresses a renderer would proxy.
func imagesInRendering(render func(usercontent.ImageSource) string) []string {
	var addresses []string
	render(func(raw string) string {
		addresses = append(addresses, raw)
		return ""
	})
	return addresses
}

// remotePostImages lists the images of a followed post: its content and its
// attachments. The author's picture belongs to the author.
func remotePostImages(post model.RemotePost) []string {
	addresses := imagesInRendering(func(image usercontent.ImageSource) string { return usercontent.RemoteHTML(post.Content, image) })
	var attachments []remoteAttachment
	if post.Attachments != "" && json.Unmarshal([]byte(post.Attachments), &attachments) == nil {
		for _, attachment := range attachments {
			addresses = append(addresses, attachment.URL)
		}
	}
	return addresses
}

// commentImages lists the images a comment shows: those of a Markdown
// comment and the picture of a remote author.
func commentImages(cm model.Comment) []string {
	var addresses []string
	if cm.Markdown {
		addresses = imagesInRendering(func(image usercontent.ImageSource) string { return usercontent.CommentHTML(cm.Content, image) })
	}
	if cm.RemoteAvatar != "" {
		addresses = append(addresses, cm.RemoteAvatar)
	}
	return addresses
}

// introductionImages lists the images of a member's introduction.
func introductionImages(bio string) []string {
	return imagesInRendering(func(image usercontent.ImageSource) string { return usercontent.IntroductionHTML(bio, image) })
}
