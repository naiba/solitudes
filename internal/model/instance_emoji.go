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
	ID         string         `gorm:"type:uuid;primaryKey"`
	Code       string         `gorm:"uniqueIndex;not null"`
	CategoryID *string        `gorm:"type:uuid;index"`
	Collection *EmojiCategory `gorm:"foreignKey:CategoryID;constraint:OnDelete:SET NULL" json:"-"`
	Category   string         `gorm:"-"`
	BuiltIn    bool           `gorm:"not null;default:false"`
	Disabled   bool
	MediaType  string
	Image      []byte
	Still      []byte
}

//go:embed blobfox/*.png blobhaj/*.png
var emojiArtwork embed.FS

type emojiIndex struct {
	categories []EmojiCategory
	entries    []InstanceEmoji
	byCode     map[string]InstanceEmoji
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
			defaults = append(defaults, InstanceEmoji{ID: uuid.NewString(), Code: strings.TrimSuffix(f.Name(), ".png"), Category: pack, BuiltIn: true, MediaType: "image/png", Image: data})
		}
	}
	return lib.Update(db, func(tx *gorm.DB) error {
		// Before built-in flags existed a deleted shortcode could be reused
		// for other artwork. Only the original bytes identify a live default.
		var legacy bool
		if err := tx.Raw("SELECT EXISTS (SELECT FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='instance_emojis' AND column_name='category')").Scan(&legacy).Error; err != nil {
			return err
		}
		if legacy {
			if err := tx.Exec(`INSERT INTO emoji_categories(name,position)
				SELECT category,row_number() OVER (ORDER BY category) FROM instance_emojis
				WHERE category<>'' AND image IS NOT NULL GROUP BY category`).Error; err != nil {
				return err
			}
			if err := tx.Exec("UPDATE instance_emojis e SET category_id=c.id FROM emoji_categories c WHERE e.category=c.name").Error; err != nil {
				return err
			}
			for _, e := range defaults {
				// Restore old deletions disabled, with a fresh image URL. Never
				// expose artwork under the ID of a deleted replacement.
				if err := tx.Exec(`UPDATE instance_emojis SET built_in=true,
					id=CASE WHEN image IS NULL THEN ?::uuid ELSE id END,
					disabled=disabled OR image IS NULL, image=?,media_type='image/png'
					WHERE code=? AND (image IS NULL OR image=?)`, e.ID, e.Image, e.Code, e.Image).Error; err != nil {
					return err
				}
			}
			if err := tx.Exec("ALTER TABLE instance_emojis DROP COLUMN category").Error; err != nil {
				return err
			}
		}
		// Only a genuinely new pack needs a category. Empty, moved or renamed
		// packs must keep the administrator's choices on subsequent starts.
		var codes []string
		if err := tx.Model(&InstanceEmoji{}).Pluck("code", &codes).Error; err != nil {
			return err
		}
		existing := make(map[string]bool, len(codes))
		for _, code := range codes {
			existing[code] = true
		}
		packs := map[string]*EmojiCategory{}
		var added []InstanceEmoji
		for _, e := range defaults {
			if existing[e.Code] {
				continue
			}
			pack := packs[e.Category]
			if pack == nil {
				pack = &EmojiCategory{Name: e.Category}
				// Existing categories may have gaps after a deletion. Give a
				// new pack its own position so moving it up or down works.
				if err := tx.Model(&EmojiCategory{}).Select("COALESCE(max(position),0)+1").Scan(&pack.Position).Error; err != nil {
					return err
				}
				if err := tx.Where("name=?", e.Category).FirstOrCreate(pack).Error; err != nil {
					return err
				}
				packs[e.Category] = pack
			}
			e.CategoryID = &pack.ID
			added = append(added, e)
		}
		if len(added) == 0 {
			return nil
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&added).Error
	})
}

// Update serializes the commit and publication together. A slow writer
// cannot publish a stale list after a later change or a failed audit.
func (lib *EmojiLibrary) Update(db *gorm.DB, change func(*gorm.DB) error) error {
	lib.write.Lock()
	defer lib.write.Unlock()
	var categories []EmojiCategory
	var rows []struct {
		InstanceEmoji
		Removed bool
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := change(tx); err != nil {
			return err
		}
		if err := tx.Order("position,name").Find(&categories).Error; err != nil {
			return err
		}
		return tx.Table("instance_emojis e").Joins("LEFT JOIN emoji_categories c ON c.id=e.category_id").
			Select("e.id,e.code,e.category_id,e.built_in,e.disabled,e.media_type,e.image IS NULL AS removed").
			Order("c.position,c.name,e.code").Scan(&rows).Error
	})
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, c := range categories {
		names[c.ID] = c.Name
	}
	next := &emojiIndex{categories: categories, byCode: make(map[string]InstanceEmoji, len(rows))}
	for _, row := range rows {
		if row.CategoryID != nil {
			row.Category = names[*row.CategoryID]
		}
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

// Catalog reads category order and membership from one committed snapshot.
func (lib *EmojiLibrary) Catalog() ([]EmojiCategory, []InstanceEmoji) {
	if current := lib.index.Load(); current != nil {
		return current.categories, current.entries
	}
	return nil, nil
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
