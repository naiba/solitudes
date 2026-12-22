package model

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
