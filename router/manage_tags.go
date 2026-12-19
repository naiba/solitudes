package router

import (
	"errors"
	"fmt"
	"log"
	"net/http"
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
	if newTagName == "" {
		return errors.New("empty tag name")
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
			var tags []string
			for _, tag := range article.Tags {
				switch {
				case tag != name:
					tags = append(tags, tag)
				case rename != "":
					tags = append(tags, rename)
				}
			}
			// IsTopic parses RawTags even for a change prepared in memory.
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
		return saveAndSend(work, func(tx *gorm.DB) error {
			var change *gorm.DB
			if rename == "" {
				change = tx.Exec("UPDATE articles SET tags = array_remove(tags, ?), updated_at = ? WHERE id IN ?", name, editedAt, ids)
			} else {
				change = tx.Exec("UPDATE articles SET tags = array_replace(tags, ?, ?), updated_at = ? WHERE id IN ?", name, rename, editedAt, ids)
			}
			if change.Error != nil {
				return change.Error
			}
			var left int64
			if err := tx.Model(&model.Article{}).Where("? = ANY(tags)", name).Count(&left).Error; err != nil {
				return err
			}
			if left > 0 {
				return errChangedMeanwhile
			}
			return nil
		})
	})
}

// searchTags 搜索标签
func searchTags(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	query := strings.TrimSpace(queryValue(httpRequest, "q"))
	var tags []string
	rows, err := readableArticles(solitudes.System.DB, account).Model(&model.Article{}).
		Select("DISTINCT unnest(tags) AS tag").Where("array_to_string(tags, ',') ILIKE ?", "%"+query+"%").Order("tag").Limit(20).Rows()
	if err != nil {
		return fmt.Errorf("failed to search tags: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return fmt.Errorf("failed to scan searched tag: %w", err)
		}
		tags = append(tags, tag)
	}
	return writeJSON(writer, http.StatusOK, tags)
}

// searchBooks 搜索专栏
func searchBooks(writer http.ResponseWriter, httpRequest *http.Request) error {
	query := strings.TrimSpace(queryValue(httpRequest, "q"))
	var books []model.Article
	if err := readableArticles(solitudes.System.DB, currentAccount(writer, httpRequest)).Where("is_book = ? AND (title ILIKE ? OR slug ILIKE ?)", true, "%"+query+"%", "%"+query+"%").
		Select("id", "title", "slug").
		Order("created_at DESC").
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
