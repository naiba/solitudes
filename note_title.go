package solitudes

import (
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// Older posts did not record who supplied the title. Infer it once, before
// AutoMigrate adds the column, and only when the original local publication
// time matches both values. Historical revisions have no slug or tags.
func migrateNoteTitles(db *gorm.DB) error {
	if !db.Migrator().HasTable(&model.Article{}) || db.Migrator().HasColumn(&model.Article{}, "GeneratedNoteTitle") {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Migrator().AddColumn(&model.Article{}, "GeneratedNoteTitle"); err != nil {
			return err
		}
		var notes []struct {
			ID        string
			Title     string
			CreatedAt time.Time
		}
		return tx.Table("articles").Select("id, title, created_at").
			Where("template_id = ? AND object_type IN ('Note','Question') AND title = slug AND length(title) IN (12,14)", ArticleTemplateID).
			FindInBatches(&notes, 500, func(batch *gorm.DB, _ int) error {
				var ids []string
				for _, note := range notes {
					published := note.CreatedAt.Local()
					if note.Title == published.Format("20060102150405") || note.Title == published.Format("200601021504") {
						ids = append(ids, note.ID)
					}
				}
				if len(ids) == 0 {
					return nil
				}
				return batch.Table("articles").Where("id IN ?", ids).UpdateColumn("generated_note_title", true).Error
			}).Error
	})
}
