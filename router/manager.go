package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-uuid"
	"golang.org/x/sync/errgroup"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/translator"
)

func manager(writer http.ResponseWriter, httpRequest *http.Request) error {
	overview, err := cachedIdentityOverview()
	if err != nil {
		return err
	}
	var articleNum, commentNum int64
	var lastArticle model.Article
	var lastComment model.Comment
	type tagNum struct {
		Count int
	}
	var tn tagNum

	var g errgroup.Group
	g.Go(func() error {
		return solitudes.System.DB.Model(model.Article{}).Count(&articleNum).Error
	})
	g.Go(func() error {
		return solitudes.System.DB.Model(model.Comment{}).Count(&commentNum).Error
	})
	g.Go(func() error {
		return solitudes.System.DB.Raw(`select count(*) from (select tags,count(tags) from (select unnest(tags) as tags from articles) t group by tags) ts;`).Scan(&tn).Error
	})
	g.Go(func() error {
		return solitudes.System.DB.Select("created_at").Order("created_at DESC").Take(&lastArticle).Error
	})
	g.Go(func() error {
		return solitudes.System.DB.Select("created_at").Order("created_at DESC").Take(&lastComment).Error
	})
	var rssSubscriberCount int64
	type rssSubscriber struct {
		IP    string
		Count int64
	}
	var rssSubscribers []rssSubscriber
	g.Go(func() error {
		var err error
		rssSubscriberCount, err = countFeedSubscribers()
		if err != nil {
			return err
		}
		oneDayAgo := time.Now().Add(-24 * time.Hour)
		return solitudes.System.DB.Raw(`
			SELECT ip, COUNT(*) as count
			FROM feed_visits
			WHERE created_at > ?
			GROUP BY ip
			ORDER BY count DESC
			LIMIT 4
		`, oneDayAgo).Scan(&rssSubscribers).Error
	})
	var health runtimeHealth
	g.Go(func() error {
		health = readRuntimeHealth(httpRequest.Context())
		return nil
	})
	_ = g.Wait()

	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	return renderPage(writer, httpRequest, http.StatusOK, "admin/index", injectSiteData(writer, httpRequest, viewData{
		"health":     health,
		"overview":   overview,
		"title":      requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator).T("dashboard"),
		"articleNum": articleNum,
		"commentNum": commentNum,
		// Whole days: "0.01 days since the last post" told nobody anything.
		"lastArticlePublish": strconv.Itoa(int(time.Since(lastArticle.CreatedAt).Hours() / 24)),
		"lastComment":        strconv.Itoa(int(time.Since(lastComment.CreatedAt).Hours() / 24)),
		"tagNum":             tn.Count,
		"rssSubscriberCount": rssSubscriberCount,
		"rssSubscribers":     rssSubscribers,

		"memoryUsage": bToMb(m.Sys),
		"gcNum":       m.NumGC,
		"routineNum":  runtime.NumGoroutine(),
	}))

}

func bToMb(b uint64) uint64 {
	return b / 1024 / 1024
}

var validExtNames = map[string]string{
	"jpg":  "image/jpeg",
	"jpeg": "image/jpeg",
	"png":  "image/png",
	"gif":  "image/gif",
	"mp4":  "video/mp4",
	"zip":  "application/zip",
	"rar":  "application/x-rar-compressed",
	"wav":  "audio/wav",
	"mp3":  "audio/mpeg",
}

var contentTypeList = map[string]string{
	"image/gif":  "gif",
	"image/png":  "png",
	"image/jpeg": "jpg",
}

func isUploadRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && (r.URL.Path == "/admin/upload" || r.URL.Path == "/account/upload")
}

// errUnsafeFetchURL refuses URLs that are not plain public HTTP(S); the
// outgoing proxy layer refuses private addresses with the same error.
var errUnsafeFetchURL = egress.ErrUnsafeAddress

func validateFetchURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return errUnsafeFetchURL
	}
	return nil
}

// publicFetchClient fetches URLs that come from users or other sites. It
// goes through the outgoing proxy (the server's address is never revealed),
// resolves names through it, refuses private, loopback and reserved
// addresses, including after redirects, and fails while no proxy is set.
func publicFetchClient() *http.Client {
	client := egress.Client(15*time.Second, true)
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Go synthesizes a Referer containing the previous subscription token.
		req.Header.Del("Referer")
		// The one limit every client applies (see egress.MaxRedirects).
		if err := egress.CheckRedirectCount(via); err != nil {
			return err
		}
		return validateFetchURL(req.URL.String())
	}
	return client
}

func fetchImage(ctx context.Context, raw string) ([]byte, string, error) {
	return fetchImageLimited(ctx, raw, uploadLimitBytes())
}

func fetchImageLimited(ctx context.Context, raw string, limit int64) ([]byte, string, error) {
	if err := validateFetchURL(raw); err != nil {
		return nil, "", err
	}
	client := publicFetchClient()
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("remote image returned HTTP %d", resp.StatusCode)
	}
	// Use one limit for the entire transfer, even if settings change mid-read.
	if resp.ContentLength > limit {
		return nil, "", errors.New("remote image exceeds upload limit")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > limit {
		return nil, "", errors.New("remote image exceeds upload limit")
	}
	ext, ok := contentTypeList[http.DetectContentType(data)]
	if !ok {
		return nil, "", errors.New("remote file is not a supported image")
	}
	return data, ext, nil
}

type uploadResp struct {
	Msg  string `json:"msg,omitempty"`
	Code int    `json:"code"`
	Data struct {
		ErrFiles []string          `json:"errFiles,omitempty"`
		SuccMap  map[string]string `json:"succMap,omitempty"`
	} `json:"data,omitempty"`
}

func upload(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := requirePublishRole(writer, httpRequest); err != nil {
		return err
	}
	form, err := multipartForm(httpRequest)
	if err != nil {
		writeJSON(writer, http.StatusOK, uploadResp{
			Msg:  err.Error(),
			Code: http.StatusBadRequest,
		})
		return err
	}

	var errfiles []string
	succMap := make(map[string]string)
	// Uploading to a draft is writing, not a security event.
	auditRoutine(httpRequest)

	files := form.File["file[]"]
	for _, f := range files {
		if f.Size > uploadLimitBytes() {
			errfiles = append(errfiles, f.Filename)
			continue
		}
		fs := strings.Split(f.Filename, ".")
		if len(fs) < 2 {
			errfiles = append(errfiles, f.Filename)
			continue
		}
		extName := strings.ToLower(fs[len(fs)-1])
		expectedMIME, ok := validExtNames[extName]
		if !ok {
			errfiles = append(errfiles, f.Filename)
			continue
		}
		contentType := f.Header.Get("Content-Type")
		if contentType != "" && !strings.HasPrefix(contentType, expectedMIME) && !strings.HasPrefix(contentType, "application/octet-stream") {
			errfiles = append(errfiles, f.Filename)
			continue
		}
		fid, err := uuid.GenerateUUID()
		if err != nil {
			return err
		}
		savePath := fmt.Sprintf("/upload/%s.%s", fid, extName)
		if err := saveUploadedFile(f, "data"+savePath); err != nil {
			errfiles = append(errfiles, f.Filename)
		} else {
			succMap[f.Filename] = savePath
		}
	}
	return writeJSON(writer, http.StatusOK, uploadResp{
		Code: 0,
		Data: struct {
			ErrFiles []string          "json:\"errFiles,omitempty\""
			SuccMap  map[string]string "json:\"succMap,omitempty\""
		}{
			ErrFiles: errfiles,
			SuccMap:  succMap,
		},
	})

}

type fetchRequest struct {
	URL string `json:"url,omitempty" validate:"required,min=11"`
}

type fetchResp struct {
	Msg  string `json:"msg,omitempty"`
	Code int    `json:"code"`
	Data struct {
		OriginalURL string `json:"originalURL,omitempty"`
		URL         string `json:"url,omitempty"`
	} `json:"data,omitempty"`
}

func fetch(writer http.ResponseWriter, httpRequest *http.Request) error {
	var fr fetchRequest
	if err := decodeRequestBody(httpRequest, &fr); err != nil {
		writeJSON(writer, http.StatusOK, fetchResp{
			Code: http.StatusBadRequest,
			Msg:  err.Error(),
		})
		return err
	}
	if err := validator.StructCtx(httpRequest.Context(), &fr); err != nil {
		writeJSON(writer, http.StatusOK, fetchResp{
			Code: http.StatusBadRequest,
			Msg:  err.Error(),
		})
		return err
	}

	fid, err := uuid.GenerateUUID()
	if err != nil {
		return err
	}

	data, ext, err := fetchImage(httpRequest.Context(), fr.URL)
	if err != nil {
		return newHTTPError(http.StatusBadRequest, err.Error())
	}
	filename := fmt.Sprintf("/upload/%s.%s", fid, ext)
	if err := os.WriteFile("data"+filename, data, 0o644); err != nil {
		return err
	}
	// Adding a picture to a draft is writing, not a security event.
	auditRoutine(httpRequest)

	return writeJSON(writer, http.StatusOK, fetchResp{
		Code: 0,
		Data: struct {
			OriginalURL string "json:\"originalURL,omitempty\""
			URL         string "json:\"url,omitempty\""
		}{
			fr.URL,
			filename,
		},
	})

}

func rebuildFullTextSearch(writer http.ResponseWriter, httpRequest *http.Request) error {
	solitudes.BuildArticleIndex()
	auditRoutine(httpRequest)
	return nil
}
