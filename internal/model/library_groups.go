package model

import "gorm.io/gorm"

// The two catalogs have different owners and lifetimes. Use separate foreign
// keys so an emoji can never be assigned to a member's subscription group.
type EmojiCategory struct {
	ID       string `gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	Name     string `gorm:"uniqueIndex;not null"`
	Position int    `gorm:"not null"`
}

type SourceGroup struct {
	ID        string   `gorm:"type:uuid;primaryKey;default:gen_random_uuid();uniqueIndex:idx_source_group_owner,priority:2"`
	AccountID string   `gorm:"type:uuid;not null;uniqueIndex:idx_source_group_name;uniqueIndex:idx_source_group_owner,priority:1"`
	Account   *Account `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	Name      string   `gorm:"not null;uniqueIndex:idx_source_group_name"`
	Position  int      `gorm:"not null"`
}

// The old name lived on each source. Move it once, separately per member.
// Dropping the old column in the same transaction prevents a later restart
// from resurrecting a deleted group or undoing a rename.
func MigrateSourceGroups(db *gorm.DB) error {
	return db.Exec(`DO $groups$ BEGIN
	-- AutoMigrate has installed the owner-aware foreign key. Retire the
	-- old reference only after the existing subscriptions passed validation.
	IF EXISTS (SELECT FROM pg_constraint WHERE conrelid='followed_sources'::regclass AND conname='fk_followed_sources_group') THEN
		ALTER TABLE followed_sources DROP CONSTRAINT fk_followed_sources_group;
	END IF;
	IF EXISTS (SELECT FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='followed_sources' AND column_name='group_name') THEN
		INSERT INTO source_groups(account_id,name,position)
			SELECT account_id,group_name,row_number() OVER (PARTITION BY account_id ORDER BY group_name)
			FROM followed_sources WHERE group_name<>'' GROUP BY account_id,group_name;
		UPDATE followed_sources f SET group_id=g.id FROM source_groups g
			WHERE f.account_id=g.account_id AND f.group_name=g.name;
		ALTER TABLE followed_sources DROP COLUMN group_name;
	END IF; END $groups$`).Error
}
