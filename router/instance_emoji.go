package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

const maxEmojiBytes = 256 << 10

var emojiCode = regexp.MustCompile("^[a-zA-Z0-9_]{1,32}$")

func emojiPath(id string) string { return "/api/emoji/" + id }

// The catalog can still contain disabled entries after the last usable
// emoji is removed. In that case omit just the picker from the toolbar.
func hasPickerEmojis() bool {
	if solitudes.System == nil {
		return false
	}
	for _, entry := range solitudes.System.Emojis.Entries() {
		if !entry.Disabled {
			return true
		}
	}
	return false
}

type publicEmoji struct {
	Shortcode string `json:"shortcode"`
	URL       string `json:"url"`
	StaticURL string `json:"static_url"`
	Visible   bool   `json:"visible_in_picker"`
	Category  string `json:"category"`
}

func publicEmojis(w http.ResponseWriter, r *http.Request) error {
	entries := solitudes.System.Emojis.Entries()
	list := make([]publicEmoji, 0, len(entries))
	for _, e := range entries {
		if e.Disabled {
			continue
		}
		src := publicBaseURL() + emojiPath(e.ID)
		static := src
		if e.MediaType == "image/gif" {
			static += "?static=1"
		}
		list = append(list, publicEmoji{Shortcode: e.Code, URL: src, StaticURL: static, Visible: true, Category: e.Category})
	}
	w.Header().Set("Cache-Control", "no-store")
	return writeJSON(w, 200, list)
}

func emojiPreview(w http.ResponseWriter, r *http.Request) error { return serveEmoji(w, r, true) }
func emojiImage(w http.ResponseWriter, r *http.Request) error   { return serveEmoji(w, r, false) }

func serveEmoji(w http.ResponseWriter, r *http.Request, admin bool) error {
	id := routeParam(r, "id")
	if uuid.Validate(id) != nil {
		return newHTTPError(404)
	}
	query := solitudes.System.DB.WithContext(r.Context()).Where("id=? AND image IS NOT NULL", id)
	if !admin {
		query = query.Where("NOT disabled")
	}
	var e model.InstanceEmoji
	if err := query.Take(&e).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(404)
		}
		return err
	}
	if queryValue(r, "static") == "1" && len(e.Still) > 0 {
		e.Image, e.MediaType = e.Still, "image/png"
	}
	w.Header().Set("Content-Type", e.MediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-cache")
	return writeBytes(w, 200, e.Image)
}

func manageEmojis(w http.ResponseWriter, r *http.Request) error {
	return renderPage(w, r, 200, "admin/emojis", injectSiteData(w, r, viewData{"title": translatedOr(r, "manage_emojis", "Custom emoji"), "emojis": solitudes.System.Emojis.Entries()}))
}

// An instance root selects its Mastodon catalog. A direct image URL also
// works for hosts without a catalog. Both requests use the public egress
// policy, including DNS, redirects and certificate checks.
func importEmoji(r *http.Request, raw, code string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || validateFetchURL(raw) != nil || len(raw) > 2048 {
		return nil, errUnsafeFetchURL
	}
	if (u.Path == "" || u.Path == "/") && u.RawQuery == "" {
		u.Path = "/api/v1/custom_emojis"
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		client := publicFetchClient()
		defer client.CloseIdleConnections()
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, errors.New("emoji catalog unavailable")
		}
		const limit = 4 << 20
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		var list []publicEmoji
		if err != nil || len(data) > limit || json.Unmarshal(data, &list) != nil {
			return nil, errors.New("invalid emoji catalog")
		}
		raw = ""
		for _, e := range list {
			if e.Shortcode == code {
				raw = e.URL
				break
			}
		}
		if raw == "" || len(raw) > 2048 {
			return nil, errors.New("emoji not found")
		}
	}
	data, _, err := fetchImageLimited(r.Context(), raw, maxEmojiBytes)
	return data, err
}

func emojiUpload(r *http.Request, code string) ([]byte, error) {
	raw := strings.TrimSpace(formValue(r, "source"))
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		form, err := multipartForm(r)
		if err != nil {
			return nil, err
		}
		files := form.File["image"]
		if len(files) > 0 {
			if len(files) != 1 || raw != "" || files[0].Size > maxEmojiBytes {
				return nil, newHTTPError(400)
			}
			file, err := files[0].Open()
			if err != nil {
				return nil, err
			}
			defer file.Close()
			return io.ReadAll(io.LimitReader(file, maxEmojiBytes+1))
		}
	}
	return importEmoji(r, raw, code)
}

func prepareEmoji(e *model.InstanceEmoji, data []byte) error {
	if len(data) == 0 || len(data) > maxEmojiBytes {
		return newHTTPError(400)
	}
	// A small compressed file may still expand to a very large bitmap.
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 512 || cfg.Height > 512 {
		return newHTTPError(400)
	}
	switch format {
	case "png", "jpeg", "gif":
	default:
		return newHTTPError(400)
	}
	frame, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return newHTTPError(400)
	}
	e.MediaType = "image/" + format
	e.Image = data
	if format == "gif" {
		var still bytes.Buffer
		if err := png.Encode(&still, frame); err != nil {
			return err
		}
		e.Still = still.Bytes()
	}
	return nil
}

func saveEmoji(w http.ResponseWriter, r *http.Request) error {
	action := formValue(r, "action")
	e := model.InstanceEmoji{ID: formValue(r, "id"), Code: strings.TrimSpace(formValue(r, "code")), Category: strings.TrimSpace(formValue(r, "category"))}
	if !validLibraryText(e.Category, 48) {
		return newHTTPError(400)
	}
	changes := map[string]any{}
	switch action {
	case "create":
		if !emojiCode.MatchString(e.Code) {
			return newHTTPError(400)
		}
		data, err := emojiUpload(r, e.Code)
		if err != nil {
			return newHTTPError(400)
		}
		if err := prepareEmoji(&e, data); err != nil {
			return err
		}
		e.ID = uuid.NewString()
	case "category":
		changes["category"] = e.Category
	case "enable", "disable":
		changes["disabled"] = action == "disable"
	case "delete":
		changes = map[string]any{"image": nil, "still": nil, "disabled": true, "category": ""}
	default:
		return newHTTPError(400)
	}
	if uuid.Validate(e.ID) != nil {
		return newHTTPError(400)
	}
	record := moderateInSteps(w, r, "emoji."+action, e.ID, "")
	err := solitudes.System.Emojis.Update(solitudes.System.DB.WithContext(r.Context()), func(tx *gorm.DB) error {
		if err := record.writeIn(tx); err != nil {
			return err
		}
		if action == "create" {
			// Only a tombstone can be replaced. Concurrent uploads or a
			// disabled shortcode must not overwrite existing artwork.
			result := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "code"}},
				DoUpdates: clause.AssignmentColumns([]string{"id", "image", "still", "category", "media_type", "disabled"}),
				Where: clause.Where{Exprs: []clause.Expression{
					clause.Eq{Column: clause.Column{Table: clause.CurrentTable, Name: "image"}, Value: nil},
				}},
			}).Create(&e)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return newHTTPError(409)
			}
			return nil
		}
		result := tx.Model(&model.InstanceEmoji{}).Where("id=? AND image IS NOT NULL", e.ID).Updates(changes)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return newHTTPError(404)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return redirectResponse(w, r, "/admin/emojis", 303)
}
