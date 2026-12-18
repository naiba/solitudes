package router

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

func validateMediaFilename(name string) (string, error) {
	if name == "" {
		return "", errors.New("missing filename")
	}
	if name == "." || name == ".." || filepath.Base(name) != name ||
		strings.ContainsAny(name, `/\`+"\x00") {
		return "", errors.New("invalid filename")
	}
	return name, nil
}

func mediaHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	name := queryValue(httpRequest, "name")
	return deleteMediaFile(name, auditModeration(writer, httpRequest, "media.delete", name, ""))
}

// deleteMediaFile removes one uploaded file; the name cannot leave the
// upload directory. record, its audit record, is written before the file
// is removed: a file's removal cannot be undone with a transaction (see
// moderationRecord).
func deleteMediaFile(name string, record moderationRecord) error {
	cleanName, err := validateMediaFilename(name)
	if err != nil {
		return newHTTPError(http.StatusBadRequest, err.Error())
	}
	root, err := os.OpenRoot("data/upload")
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := root.Stat(cleanName); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return newHTTPError(http.StatusNotFound)
		}
		return err
	}
	if err := record.writeFirst(); err != nil {
		return err
	}
	if err := root.Remove(cleanName); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return newHTTPError(http.StatusNotFound)
		}
		return err
	}
	return nil
}

type mediaInfo struct {
	Filename   string
	Article    model.Article
	UploadedAt time.Time
}

func media(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	var files []os.FileInfo
	start := (page - 1) * 15
	end := page*15 + 1
	fileIndex := 0
	err = filepath.Walk("data/upload", func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == "data/upload" {
			return nil
		}
		if info.IsDir() {
			return filepath.SkipDir
		}
		if fileIndex >= start && fileIndex < end {
			files = append(files, info)
		}
		// Keep walking to count every file, so the page jump knows the last page.
		fileIndex++
		return nil
	})
	// A fresh installation may not have an upload directory yet. Treat it as
	// an empty library instead of making the entire media page a 500.
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(files) > 15 {
		files = files[:15]
	}
	var innerMedias []mediaInfo
	for _, f := range files {
		var item mediaInfo
		item.UploadedAt = f.ModTime()
		item.Filename = f.Name()
		if err := solitudes.System.DB.Take(&item.Article, "content like ?", "%/upload/"+item.Filename+"%").Error; err == gorm.ErrRecordNotFound {
			var ah model.ArticleHistory
			if solitudes.System.DB.Take(&ah, "content like ?", "%/upload/"+item.Filename+"%").Error == nil {
				solitudes.System.DB.Take(&item.Article, "id = ?", ah.ArticleID)
				item.Article.Version = ah.Version
			}
		}
		innerMedias = append(innerMedias, item)
	}
	return renderPage(writer, httpRequest, http.StatusOK, "admin/media", injectSiteData(writer, httpRequest, viewData{
		"title":      requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator).T("manage_media"),
		"medias":     innerMedias,
		"page":       page,
		"navigation": countedNavigation(writer, httpRequest, "page", page, int64(fileIndex), 15, ""),
		"view":       listView(httpRequest),
		"view_links": viewSwitchLinks(httpRequest),
	}))

}
