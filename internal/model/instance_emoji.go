package model

import (
	"embed"
	"path"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The image ID changes on replacement. An old federated post must never
// retrieve different artwork using a previously published URL.
type InstanceEmoji struct {
	ID        string `gorm:"type:uuid;primaryKey"`
	Code      string `gorm:"uniqueIndex;not null"`
	Category  string
	Disabled  bool
	MediaType string
	Image     []byte
	Still     []byte
}

//go:embed blobfox/*.png blobhaj/*.png
var emojiArtwork embed.FS

type emojiIndex struct {
	entries []InstanceEmoji
	byCode  map[string]InstanceEmoji
}

// EmojiLibrary publishes metadata only. Rendering a timeline or preparing
// a delivery inside a transaction must not open another database connection.
type EmojiLibrary struct {
	write sync.Mutex
	index atomic.Pointer[emojiIndex]
}

func (lib *EmojiLibrary) Initialize(db *gorm.DB) error {
	var defaults []InstanceEmoji
	for _, pack := range []string{"Blobfox", "Blobhaj"} {
		dir := strings.ToLower(pack)
		files, err := emojiArtwork.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, f := range files {
			data, err := emojiArtwork.ReadFile(path.Join(dir, f.Name()))
			if err != nil {
				return err
			}
			defaults = append(defaults, InstanceEmoji{ID: uuid.NewString(), Code: strings.TrimSuffix(f.Name(), ".png"), Category: pack, MediaType: "image/png", Image: data})
		}
	}
	return lib.Update(db, func(tx *gorm.DB) error {
		// A deleted default keeps its shortcode as a tombstone. A restart
		// must not silently undo an administrator's choice.
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&defaults).Error
	})
}

// Update serializes the commit and publication together. A slow writer
// cannot publish a stale list after a later change or a failed audit.
func (lib *EmojiLibrary) Update(db *gorm.DB, change func(*gorm.DB) error) error {
	lib.write.Lock()
	defer lib.write.Unlock()
	var rows []struct {
		InstanceEmoji
		Removed bool
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := change(tx); err != nil {
			return err
		}
		return tx.Model(&InstanceEmoji{}).
			Select("id, code, category, disabled, media_type, image IS NULL AS removed").
			Order("category, code").Find(&rows).Error
	})
	if err != nil {
		return err
	}
	next := &emojiIndex{byCode: make(map[string]InstanceEmoji, len(rows))}
	for _, row := range rows {
		if row.Removed {
			row.Disabled = true
		} else {
			next.entries = append(next.entries, row.InstanceEmoji)
		}
		next.byCode[row.Code] = row.InstanceEmoji
	}
	lib.index.Store(next)
	return nil
}

// Owns keeps disabled and deleted shortcodes literal in existing Markdown,
// even when a built-in Unicode alias has the same name.
func (lib *EmojiLibrary) Owns(code string) bool {
	if current := lib.index.Load(); current != nil {
		_, ok := current.byCode[code]
		return ok
	}
	return false
}

// Entries returns the read-only catalog, including disabled entries.
func (lib *EmojiLibrary) Entries() []InstanceEmoji {
	if current := lib.index.Load(); current != nil {
		return current.entries
	}
	return nil
}

func (lib *EmojiLibrary) Lookup() func(string) (InstanceEmoji, bool) {
	snapshot := lib.index.Load()
	return func(code string) (InstanceEmoji, bool) {
		if snapshot == nil {
			return InstanceEmoji{}, false
		}
		e, ok := snapshot.byCode[code]
		return e, ok && !e.Disabled
	}
}
