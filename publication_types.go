package solitudes

import (
	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// The column and the old data move in the same transaction. Once it exists,
// Topic is an ordinary tag and must never be interpreted again.
func migratePublicationTypes(db *gorm.DB) error {
	if !db.Migrator().HasTable("articles") || db.Migrator().HasColumn("articles", "object_type") {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("LOCK TABLE articles IN ACCESS EXCLUSIVE MODE").Error; err != nil {
			return err
		}
		if tx.Migrator().HasColumn("articles", "object_type") {
			return nil
		}
		if err := tx.Migrator().AddColumn(&model.Article{}, "ObjectType"); err != nil {
			return err
		}
		if tx.Migrator().HasColumn("articles", "topic_poll") {
			if err := tx.Exec("ALTER TABLE articles RENAME COLUMN topic_poll TO note_poll").Error; err != nil {
				return err
			}
		}
		if tx.Migrator().HasTable("topic_votes") {
			if err := tx.Exec("ALTER TABLE topic_votes RENAME TO note_votes").Error; err != nil {
				return err
			}
			for _, rename := range []string{"ALTER INDEX IF EXISTS idx_topic_votes_object_id RENAME TO idx_note_votes_object_id", "ALTER INDEX IF EXISTS topic_votes_pkey RENAME TO note_votes_pkey"} {
				if err := tx.Exec(rename).Error; err != nil {
					return err
				}
			}
			if tx.Migrator().HasConstraint("note_votes", "fk_topic_votes_article") {
				if err := tx.Exec("ALTER TABLE note_votes RENAME CONSTRAINT fk_topic_votes_article TO fk_note_votes_article").Error; err != nil {
					return err
				}
			}
		}
		if err := tx.Exec("UPDATE articles SET object_type='Note', tags=array_remove(tags,'Topic') WHERE template_id=? AND NOT coalesce(is_book,false) AND book_refer IS NULL AND 'Topic'=ANY(tags)", ArticleTemplateID).Error; err != nil {
			return err
		}
		if tx.Migrator().HasColumn("articles", "note_poll") {
			if err := tx.Exec("UPDATE articles SET object_type='Question' WHERE template_id=? AND note_poll IS NOT NULL AND note_poll<>'null'::jsonb", ArticleTemplateID).Error; err != nil {
				return err
			}
		}
		if tx.Migrator().HasColumn("accounts", "followed_tags") {
			if !tx.Migrator().HasColumn("accounts", "follow_notes") {
				if err := tx.Migrator().AddColumn(&model.Account{}, "FollowNotes"); err != nil {
					return err
				}
			}
			return tx.Exec("UPDATE accounts SET follow_notes=true, followed_tags=array_remove(followed_tags,'Topic') WHERE 'Topic'=ANY(followed_tags)").Error
		}
		return nil
	})
}
