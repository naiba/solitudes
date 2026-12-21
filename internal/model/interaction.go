package model

import "time"

// A save, a muted conversation and a report are visible only to the member
// (and for reports, moderators). Only Announce has a public activity ID.
type ArticleAction struct {
	ID         string   `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	ArticleID  string   `gorm:"type:uuid;not null;uniqueIndex:idx_article_action"`
	Article    *Article `gorm:"constraint:OnDelete:CASCADE"`
	AccountID  string   `gorm:"type:uuid;not null;index;uniqueIndex:idx_article_action"`
	Account    *Account `gorm:"constraint:OnDelete:CASCADE"`
	Kind       string   `gorm:"not null;uniqueIndex:idx_article_action"`
	Reason     string
	ActivityID string
	Target     string `gorm:"index"`
	CreatedAt  time.Time
}

// Keep the original remote activity IDs so Undo of one replay cannot remove
// another actor's reaction or the last remaining activity from this actor.
type CommentReaction struct {
	Kind            string   `gorm:"not null;default:like;uniqueIndex:idx_comment_liker"`
	ID              string   `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	CommentID       string   `gorm:"type:uuid;not null;uniqueIndex:idx_comment_liker"`
	Comment         *Comment `gorm:"constraint:OnDelete:CASCADE"`
	AccountID       *string  `gorm:"type:uuid;uniqueIndex:idx_comment_liker"`
	Account         *Account `gorm:"constraint:OnDelete:CASCADE"`
	RemoteActorID   string   `gorm:"index"`
	Source          *string  `gorm:"uniqueIndex:idx_comment_activity"`
	AuthorName      string
	HeldWhileClosed bool `gorm:"not null;default:false"`
	CreatedAt       time.Time
}
