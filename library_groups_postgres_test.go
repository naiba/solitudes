//go:build postgres_test

package solitudes

import (
	"bytes"
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresLibraryGroupUpgrade(t *testing.T) {
	db := administratorTestDB(t)
	var emojis model.EmojiLibrary
	start := func() {
		t.Helper()
		if err := initializeDatabase(db); err != nil {
			t.Fatal(err)
		}
		if err := emojis.Initialize(db); err != nil {
			t.Fatal(err)
		}
	}
	run := func(query string, args ...any) {
		t.Helper()
		if err := db.Exec(query, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	image := func(code string) model.InstanceEmoji {
		t.Helper()
		var e model.InstanceEmoji
		// Adding columns back in a different order changes SELECT * for the
		// prepared statement on this same connection.
		if err := db.Select("id,code,image,disabled,built_in").Take(&e, "code=?", code).Error; err != nil {
			t.Fatal(err)
		}
		return e
	}
	start()
	fox, wave, custom := image("blobfox"), image("blobfoxwave"), image("blobfoxaww")
	accounts := []model.Account{
		{Email: "one@example.test", Nickname: "One", Role: model.RoleUser},
		{Email: "two@example.test", Nickname: "Two", Role: model.RoleUser},
	}
	if err := db.Create(&accounts).Error; err != nil {
		t.Fatal(err)
	}
	// Recreate the published columns in this test schema, including an old
	// deletion and a shortcode subsequently reused for different artwork.
	run("ALTER TABLE followed_sources DROP COLUMN group_id, ADD COLUMN group_name text NOT NULL DEFAULT ''")
	run("DROP TABLE source_groups")
	for _, account := range accounts {
		run(`INSERT INTO followed_sources(account_id,kind,target,group_name) VALUES
			(?,'feed','https://news.test/feed','Daily'),
			(?,'fediverse','https://social.test/author','Daily'),
			(?,'feed','https://other.test/feed','')`, account.ID, account.ID, account.ID)
	}
	run("ALTER TABLE instance_emojis ADD COLUMN category text")
	run("UPDATE instance_emojis e SET category=c.name FROM emoji_categories c WHERE e.category_id=c.id")
	run("ALTER TABLE instance_emojis DROP COLUMN category_id, DROP COLUMN built_in")
	run("DROP TABLE emoji_categories")
	run("UPDATE instance_emojis SET category='Animals',disabled=true WHERE id=?", fox.ID)
	run("UPDATE instance_emojis SET category='',disabled=true,image=NULL WHERE id=?", wave.ID)
	run("UPDATE instance_emojis SET image=? WHERE id=?", fox.Image, custom.ID)
	// A newly shipped pack must come after the existing categories.
	run("DELETE FROM instance_emojis WHERE category='Blobhaj'")
	start()
	var groups []model.SourceGroup
	if err := db.Find(&groups).Error; err != nil || len(groups) != 2 {
		t.Fatalf("expected one Daily group per account: %v, %v", groups, err)
	}
	for _, g := range groups {
		var count int64
		if err := db.Model(&model.FollowedSource{}).Where("account_id=? AND group_id=? AND target<>?", g.AccountID, g.ID, "https://other.test/feed").Count(&count).Error; err != nil || count != 2 || g.Name != "Daily" {
			t.Fatalf("wrong subscriptions for group %+v: %d, %v", g, count, err)
		}
	}
	categories, _ := emojis.Catalog()
	if len(categories) != 3 || categories[2].Name != "Blobhaj" || categories[2].Position <= categories[1].Position {
		t.Errorf("new pack should be appended: %+v", categories)
	}
	restored := image(wave.Code)
	if !restored.Disabled || !restored.BuiltIn || restored.ID == wave.ID || !bytes.Equal(restored.Image, wave.Image) {
		t.Fatal("deleted default must return disabled with a new URL")
	}
	run("DELETE FROM source_groups WHERE id=?", groups[0].ID)
	run("UPDATE emoji_categories SET name='Pets' WHERE name='Animals'")
	run("DELETE FROM emoji_categories WHERE name='Blobfox'")
	start()
	var ungrouped int64
	if err := db.Model(&model.FollowedSource{}).Where("group_id IS NULL").Count(&ungrouped).Error; err != nil || ungrouped != 4 {
		t.Fatalf("lost ungrouped sources on restart: %d, %v", ungrouped, err)
	}
	var remaining []model.SourceGroup
	if err := db.Find(&remaining).Error; err != nil || len(remaining) != 1 || remaining[0].ID != groups[1].ID {
		t.Fatalf("restart changed subscription groups: %+v, %v", remaining, err)
	}
	categories, _ = emojis.Catalog()
	if len(categories) != 2 || categories[0].Name != "Pets" || categories[1].Name != "Blobhaj" {
		t.Fatalf("restart changed category names or restored a removed category: %+v", categories)
	}
	lookup := emojis.Lookup()
	if e, ok := lookup(fox.Code); ok || !e.Disabled || !e.BuiltIn || e.ID != fox.ID || e.Category != "Pets" {
		t.Fatal("disabled original lost its identity or category")
	}
	if e, ok := lookup(wave.Code); ok || !e.Disabled || e.ID != restored.ID || !e.BuiltIn {
		t.Fatal("restart changed the restored emoji")
	}
	if e, ok := lookup(custom.Code); !ok || e.BuiltIn || e.ID != custom.ID || e.CategoryID != nil || !bytes.Equal(image(e.Code).Image, fox.Image) {
		t.Fatal("migration overwrote or protected a custom replacement")
	}
}
