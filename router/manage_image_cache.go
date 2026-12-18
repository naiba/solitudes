package router

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/pkg/translator"
)

const imageCachePageSize = 30

var imageCacheNamePattern = regexp.MustCompile("^[0-9a-f]{64}$")

// listView is the admin file view: a plain list, or previews with the same
// details for quick review.
func listView(httpRequest *http.Request) string {
	if queryValue(httpRequest, "view") == "gallery" {
		return "gallery"
	}
	return "list"
}

// imageCachePage lists the remote images the site has cached, for review:
// where each came from, when, how large, and whether it is blocked.
func imageCachePage(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	entries, total, err := listImageCache()
	if err != nil {
		return err
	}
	counts := map[string]int{"all": len(entries)}
	filter := queryValue(httpRequest, "filter")
	// Use the same fallback for both the results and the selected tab.
	if filter != "cached" && filter != "blocked" && filter != "failed" {
		filter = "all"
	}
	var shown []*imageCacheEntry
	for _, entry := range entries {
		state := "cached"
		switch {
		case entry.Blocked:
			state = "blocked"
		case entry.Type == "":
			state = "failed"
		}
		counts[state]++
		if filter == "all" || filter == state {
			shown = append(shown, entry)
		}
	}
	start := min((page-1)*imageCachePageSize, len(shown))
	end := min(start+imageCachePageSize, len(shown))
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	writer.Header().Set("Cache-Control", "private, no-store")
	return renderPage(writer, httpRequest, http.StatusOK, "admin/image_cache", injectSiteData(writer, httpRequest, viewData{
		"title": tr.T("image_cache"), "noindex": true, "entries": shown[start:end], "counts": counts, "filter": filter,
		"total_bytes": total, "limit_bytes": imageCacheLimitBytes(), "view": listView(httpRequest), "view_links": viewSwitchLinks(httpRequest),
		"navigation": countedNavigation(writer, httpRequest, "page", page, int64(len(shown)), imageCachePageSize, ""),
	}))
}

// imageCachePreview shows a cached image to administrators, without
// fetching anything and without counting as a reader's view.
func imageCachePreview(writer http.ResponseWriter, httpRequest *http.Request) error {
	name := routeParam(httpRequest, "name")
	if !imageCacheNamePattern.MatchString(name) {
		return writeStatus(writer, http.StatusNotFound)
	}
	entry, err := readImageEntry(name)
	if err != nil || entry.Type == "" {
		return writeStatus(writer, http.StatusNotFound)
	}
	return serveCachedImage(writer, httpRequest, entry, "private, no-store")
}

// moderateImageCache deletes a cached image (it is fetched again when next
// shown), blocks it (never fetched or shown again) or lifts a block.
func moderateImageCache(writer http.ResponseWriter, httpRequest *http.Request) error {
	name := routeParam(httpRequest, "name")
	action := routeParam(httpRequest, "action")
	// Blocking decides what readers may see; clearing a copy is upkeep.
	var record moderationRecord
	if action != "delete" {
		record = auditModeration(writer, httpRequest, "image."+action, name, "")
	}
	if err := moderateImageCacheEntry(name, action, record); err != nil && !errors.Is(err, errBatchUnchanged) {
		return err
	}
	finishModeration(httpRequest)
	return writeStatus(writer, http.StatusNoContent)
}

// Each moderation changes both a variant and the block shared by its aliases.
// Serialize those rare edits so the last unblock cannot race a new block.
var imageBlockChanges sync.Mutex

// moderateImageCacheEntry deletes, blocks or unblocks a cached image.
// record, the audit record of blocking or unblocking it, is written before
// the change: the cache is files, which a transaction cannot undo (see
// moderationRecord). errBatchUnchanged when it already was so: blocking a
// blocked image, or unblocking one not blocked, was recorded as a change
// that never was.
func moderateImageCacheEntry(name, action string, record moderationRecord) error {
	if !imageCacheNamePattern.MatchString(name) {
		return newHTTPError(http.StatusNotFound)
	}
	if action == "block" || action == "unblock" {
		imageBlockChanges.Lock()
		defer imageBlockChanges.Unlock()
	}
	entry, err := readImageEntry(name)
	if err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	switch action {
	case "delete":
		// A blocked image has no copy to delete, only the record that
		// blocks it: deleting removed the block, and the image was fetched
		// and shown again without the audited unblocking.
		if entry.Blocked {
			return errImageBlockKept
		}
		return removeImageCacheEntry(name, false)
	case "unblock":
		// A derived block belongs to its query variants. Removing it alone
		// would rebuild it immediately and audit a change that never took effect.
		if !entry.Blocked || entry.Covering {
			return errBatchUnchanged
		}
		if err := record.writeFirst(); err != nil {
			return err
		}
		if err := changeImageEntry(name, false, true); err != nil {
			return err
		}
		// The block of its bare address came with it (see "block"), and
		// goes with the last address that needs it. Removed at once, the
		// picture was shown again under any other query while another
		// address was still listed as blocked, or the bare address had
		// been blocked itself.
		return releaseImageAddress(imageBlockAddress(entry.URL))
	case "block":
		if entry.Blocked && !entry.Covering {
			return errBatchUnchanged
		}
		if err := record.writeFirst(); err != nil {
			return err
		}
		if err := removeImageCacheEntry(name, true); err != nil {
			return err
		}
		// The address without its query is blocked too, so the picture is
		// not shown again under another query (see imageBlockAddress).
		if address := imageBlockAddress(entry.URL); address != entry.URL {
			return blockImageAddress(address)
		}
		return nil
	}
	return newHTTPError(http.StatusNotFound)
}

// blockImageAddress keeps a blocking record for an address, cached or not.
func blockImageAddress(address string) error {
	name := imageCacheName(address)
	lock := imageEntryLock(name)
	lock.Lock()
	defer lock.Unlock()
	entry, err := readImageEntry(name)
	if err != nil {
		now := time.Now()
		entry = &imageCacheEntry{Name: name, URL: address, FetchedAt: now, AccessedAt: now}
	}
	if entry.Blocked && !entry.Covering {
		return nil
	}
	_ = os.Remove(imageDataPath(name))
	entry.Blocked, entry.Covering, entry.Type, entry.Size = true, true, "", 0
	return writeImageEntry(entry)
}

// releaseImageAddress lifts the block of a bare address that only covered
// blocked addresses, once none of them is blocked any more.
func releaseImageAddress(address string) error {
	name := imageCacheName(address)
	entry, err := readImageEntry(name)
	if err == nil && entry.Blocked && !entry.Covering {
		return nil
	}
	entries, _, err := listImageCache()
	if err != nil {
		return err
	}
	for _, other := range entries {
		if other.Blocked && !other.Covering && other.Name != name && imageBlockAddress(other.URL) == address {
			// Unblocking the bare URL first must keep coverage for other variants.
			return blockImageAddress(address)
		}
	}
	if entry == nil || !entry.Covering {
		return nil
	}
	// Releasing the last covering record is part of the explicit unblock.
	// Ordinary cache deletion must still refuse to remove a blocked entry.
	return changeImageEntry(name, false, true)
}

// errImageBlockKept refuses to delete a blocked image (see
// moderateImageCacheEntry).
var errImageBlockKept = newHTTPError(http.StatusConflict, "this image is blocked; unblock it instead")

// viewSwitchLinks are the addresses of the list and preview views of the
// current admin page, keeping its other query parameters.
func viewSwitchLinks(httpRequest *http.Request) viewData {
	link := func(view string) string {
		values, _ := url.ParseQuery(httpRequest.URL.RawQuery)
		values.Set("view", view)
		return requestPath(httpRequest) + "?" + values.Encode()
	}
	return viewData{"list": link("list"), "gallery": link("gallery")}
}

// byteSize reads a size in bytes the way people do.
func byteSize(size int64) string {
	units := []string{"B", "KB", "MB", "GB"}
	value := float64(size)
	unit := 0
	for value >= 1024 && unit < len(units)-1 {
		value /= 1024
		unit++
	}
	if unit == 0 {
		return strconv.FormatInt(size, 10) + " B"
	}
	return strconv.FormatFloat(value, 'f', 1, 64) + " " + units[unit]
}
