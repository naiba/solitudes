package router

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes/internal/model"
)

type libraryGroup struct {
	ID, Name        string
	Position, Count int
	Last            bool
}

func selectionIDs(r *http.Request) ([]string, error) {
	ids := r.PostForm["id"]
	if len(ids) == 0 {
		return nil, newHTTPError(400)
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if uuid.Validate(id) != nil || seen[id] {
			return nil, newHTTPError(400)
		}
		seen[id] = true
	}
	return ids, nil
}

// A category uses the emoji catalog's writer lock. Subscription group edits
// lock the owner before reading the order, including an initially empty list.
func editLibraryGroup(tx *gorm.DB, owner, action, id, name string) error {
	scope := tx.Model(&model.EmojiCategory{})
	limit := 48
	if owner != "" {
		scope = tx.Model(&model.SourceGroup{}).Where("account_id=?", owner)
		limit = 60
	}
	scope = scope.Session(&gorm.Session{})
	if uuid.Validate(id) != nil {
		return newHTTPError(400)
	}
	name = strings.TrimSpace(name)
	var groups []libraryGroup
	if err := scope.Select("id,name,position").Order("position,name").Scan(&groups).Error; err != nil {
		return err
	}
	index := slices.IndexFunc(groups, func(g libraryGroup) bool { return g.ID == id })
	if action != "group_create" && index < 0 {
		return newHTTPError(404)
	}
	if action == "group_create" || action == "group_rename" {
		if name == "" || !validLibraryText(name, limit) {
			return newHTTPError(400)
		}
		for _, g := range groups {
			if g.Name == name && g.ID != id {
				return newHTTPError(409)
			}
		}
	}
	switch action {
	case "group_create":
		position := 1
		if len(groups) > 0 {
			position = groups[len(groups)-1].Position + 1
		}
		if owner != "" {
			return tx.Create(&model.SourceGroup{ID: id, AccountID: owner, Name: name, Position: position}).Error
		}
		return tx.Create(&model.EmojiCategory{ID: id, Name: name, Position: position}).Error
	case "group_rename":
		return scope.Where("id=?", id).Update("name", name).Error
	case "group_delete":
		// ON DELETE SET NULL moves every item to the ungrouped view.
		return scope.Where("id=?", id).Delete(scope.Statement.Model).Error
	case "group_up", "group_down":
		other := index - 1
		if action == "group_down" {
			other = index + 1
		}
		if other < 0 || other >= len(groups) {
			return newHTTPError(400)
		}
		neighbor := groups[other]
		return scope.Where("id IN ?", []string{id, neighbor.ID}).Update("position", gorm.Expr("CASE WHEN id=? THEN ?::int ELSE ?::int END", id, neighbor.Position, groups[index].Position)).Error
	}
	return newHTTPError(400)
}

const sourcesPath = "/following/sources"

// Imports carry names. A form refers to an existing ID, and must never
// recreate a group removed while an external lookup was in progress.
type sourceDestination struct{ id, importName string }

func (d sourceDestination) assign(tx *gorm.DB, source *model.FollowedSource) error {
	if d.id == "" && d.importName == "" {
		return nil
	}
	var group model.SourceGroup
	q := tx.Where("account_id=?", source.AccountID)
	if d.id != "" {
		if uuid.Validate(d.id) != nil {
			return newHTTPError(400)
		}
		q = q.Where("id=?", d.id)
	} else {
		q = q.Where("name=?", d.importName)
	}
	err := q.Take(&group).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if d.id != "" {
			return newHTTPError(404)
		}
		group.ID = uuid.NewString()
		if err := editLibraryGroup(tx, source.AccountID, "group_create", group.ID, d.importName); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	source.GroupID = &group.ID
	return nil
}

func changeSourceGroups(db *gorm.DB, r *http.Request, owner, action, id string) (string, error) {
	destination := sourcesPath
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Take(&model.Account{}, "id=?", owner).Error; err != nil {
			return err
		}
		if action != "group" {
			if action == "group_create" {
				id = uuid.NewString()
			}
			return editLibraryGroup(tx, owner, action, id, formValue(r, "name"))
		}
		ids, err := selectionIDs(r)
		if err != nil {
			return err
		}
		target := formValue(r, "group")
		var groupID *string
		if target != "ungrouped" {
			if uuid.Validate(target) != nil {
				return newHTTPError(400)
			}
			var g model.SourceGroup
			if err := tx.Take(&g, "id=? AND account_id=?", target, owner).Error; errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(404)
			} else if err != nil {
				return err
			}
			groupID = &g.ID
		}
		result := tx.Model(&model.FollowedSource{}).Where("account_id=? AND id IN ?", owner, ids).Update("group_id", groupID)
		if result.Error != nil {
			return result.Error
		}
		// A stale or foreign selection must roll back the whole batch.
		if result.RowsAffected != int64(len(ids)) {
			return newHTTPError(404)
		}
		destination += "?group=" + target
		return nil
	})
	return destination, err
}
