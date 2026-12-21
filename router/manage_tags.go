package router

import (
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

func tagsManagePage(writer http.ResponseWriter, httpRequest *http.Request) error {
	data, err := pagedTags(writer, httpRequest, solitudes.System.DB)
	if err != nil {
		return err
	}
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	data["title"] = tr.T("manage_tags")
	return renderPage(writer, httpRequest, http.StatusOK, "admin/tags", injectSiteData(writer, httpRequest, data))
}

// Tags are editorial labels, not access or someone else's content: their
// changes are not security events.
func deleteTag(writer http.ResponseWriter, httpRequest *http.Request) error {
	if err := deleteTagByName(queryValue(httpRequest, "tagName")); err != nil {
		return err
	}
	auditRoutine(httpRequest)
	return nil
}

func deleteTagByName(tagName string) error {
	if strings.TrimSpace(tagName) == "" {
		return newHTTPError(http.StatusBadRequest)
	}
	return retag(tagName, "")
}

func renameTag(writer http.ResponseWriter, httpRequest *http.Request) error {
	oldTagName := queryValue(httpRequest, "oldTagName")
	newTagName := strings.TrimSpace(queryValue(httpRequest, "newTagName"))
	// A comma would become two tags on the next edit of the article.
	if strings.TrimSpace(oldTagName) == "" || !validTagParam(newTagName) || strings.Contains(newTagName, ",") {
		return newHTTPError(http.StatusBadRequest, "invalid tag name")
	}
	if err := retag(oldTagName, newTagName); err != nil {
		return err
	}
	auditRoutine(httpRequest)
	return nil
}

// retag renames a tag (to rename) or removes it (rename empty) on every
// article that has it, and sends the public ones again to their
// followers' servers (Update), saved with the change (see saveAndSend):
// changed here alone, Mastodon kept showing the old hashtag on those
// posts. The articles are checked again, locked, in the change (see
// preparedState), in the order of their ids: locked in any order, two
// changes could wait for each other. Only the articles read are changed;
// one given the tag meanwhile makes the change prepared again, or it was
// changed without its Update.
func retag(name, rename string) error {
	// The postcondition that the old tag is gone cannot hold for an identity rename.
	if name == rename {
		return nil
	}
	return untilUnchanged(func() error {
		var articles []model.Article
		if err := solitudes.System.DB.Where("? = ANY(tags)", name).Order("id").Find(&articles).Error; err != nil {
			return fmt.Errorf("find the tag's articles: %w", err)
		}
		work := &outgoingWork{}
		ids := []string{}
		// The articles are edited now: their Updates say so, and the save
		// writes the same time. Sent with the time of their last edit,
		// Mastodon took the Update for one it had and kept the old tags.
		editedAt := time.Now().Truncate(time.Microsecond)
		for i := range articles {
			article := articles[i]
			ids = append(ids, article.ID)
			state, err := articleState(&article, false)
			if err != nil {
				return err
			}
			work.dependsOn(state)
			// A rename to an existing tag is a merge. Keep that tag in
			// its original position both here and in the database below.
			merge := slices.Contains(article.Tags, rename)
			var tags []string
			for _, tag := range article.Tags {
				switch {
				case tag != name:
					tags = append(tags, tag)
				case rename != "" && !merge:
					tags = append(tags, rename)
				}
			}

			article.RawTags = strings.Join(tags, ",")
			article.Tags = tags
			article.UpdatedAt = editedAt
			update, err := prepareArticleDelivery(&article, "Update", false)
			if err != nil {
				log.Printf("retag %s: %v", article.ID, err)
				return errArticleNotAnnounced
			}
			work.deliver(update)
		}
		if err := saveAndSend(work, func(tx *gorm.DB) error {
			tags := gorm.Expr("array_remove(tags, ?)", name)
			if rename != "" {
				tags = gorm.Expr(`CASE WHEN ? = ANY(tags) THEN array_remove(tags, ?)
					ELSE array_replace(tags, ?, ?) END`, rename, name, name, rename)
			}
			changes := map[string]any{"tags": tags, "updated_at": editedAt}
			if err := tx.Model(&model.Article{}).Where("id IN ?", ids).UpdateColumns(changes).Error; err != nil {
				return err
			}
			var left int64
			if err := tx.Model(&model.Article{}).Where("? = ANY(tags)", name).Count(&left).Error; err != nil {
				return err
			}
			if left > 0 {
				return errChangedMeanwhile
			}
			return nil
		}); err != nil {
			return err
		}
		// Retagging bypasses article saves. Re-read committed rows so a
		// concurrent edit cannot be replaced with the pre-rename snapshot.
		if solitudes.System.Search == nil || len(ids) == 0 {
			return nil
		}
		var current []model.Article
		return solitudes.System.DB.Where("id IN ?", ids).FindInBatches(&current, 200, func(*gorm.DB, int) error {
			batch := solitudes.System.Search.NewBatch()
			for i := range current {
				if err := batch.Index(current[i].GetIndexID(), solitudes.CurrentSearchDocument(&current[i])); err != nil {
					return err
				}
			}
			return solitudes.System.Search.Batch(batch)
		}).Error
	})
}

// searchTags 搜索标签
func searchTags(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	query := strings.TrimSpace(queryValue(httpRequest, "q"))
	// Match individual tags before limiting the list. Matching the whole
	// array let unrelated tags displace the ones the editor typed.
	labels := readableArticles(solitudes.System.DB, account).Model(&model.Article{}).Select("unnest(tags) AS tag")
	tags := []string{}
	if err := solitudes.System.DB.Table("(?) AS labels", labels).Distinct("tag").
		Where("tag ILIKE ?", "%"+escapeLikePattern(query)+"%").Order("tag").Limit(20).Pluck("tag", &tags).Error; err != nil {
		return fmt.Errorf("failed to search tags: %w", err)
	}
	return writeJSON(writer, http.StatusOK, tags)
}

// searchBooks 搜索专栏
func searchBooks(writer http.ResponseWriter, httpRequest *http.Request) error {
	query := strings.TrimSpace(queryValue(httpRequest, "q"))
	// Search terms in both editor pickers are literal, including % and _.
	pattern := "%" + escapeLikePattern(query) + "%"
	var books []model.Article
	if err := readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest)).Where("is_book = ? AND (title ILIKE ? OR slug ILIKE ?)", true, pattern, pattern).
		Select("id", "title", "slug").
		Order("created_at DESC, id DESC").
		Limit(20).
		Find(&books).Error; err != nil {
		return fmt.Errorf("failed to search books: %w", err)
	}

	type BookResult struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Slug  string `json:"slug"`
	}
	results := make([]BookResult, len(books))
	for i, book := range books {
		results[i] = BookResult{
			ID:    book.ID,
			Title: book.Title,
			Slug:  book.Slug,
		}
	}
	return writeJSON(writer, http.StatusOK, results)
}
