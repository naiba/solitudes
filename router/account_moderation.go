package router

import (
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const disabledAccountNickname = "已封禁用户"

func updateUserNickname(w http.ResponseWriter, r *http.Request) error {
	nickname := strings.TrimSpace(formValue(r, "nickname"))
	if nickname == "" || utf8.RuneCountInString(nickname) > 80 || strings.ContainsAny(nickname, "\r\n\x00") {
		return newHTTPError(http.StatusBadRequest, "invalid nickname")
	}
	return moderateAccount(w, r, false, nickname)
}

func disableUser(w http.ResponseWriter, r *http.Request) error {
	if formValue(r, "confirm") != "disable" {
		return newHTTPError(http.StatusBadRequest, "confirmation required")
	}
	return moderateAccount(w, r, true, disabledAccountNickname)
}

func moderateAccount(w http.ResponseWriter, r *http.Request, disable bool, nickname string) error {
	actor := currentAccount(w, r)
	id := routeParam(r, "id")
	if actor == nil {
		return newHTTPError(http.StatusForbidden)
	}
	if disable && actor.ID == id {
		return newHTTPError(http.StatusForbidden, "cannot disable yourself")
	}
	// The nickname endpoint changes the same public actor as the full
	// editor. Prepare outside the locks and commit its Update with the name.
	var read model.Account
	work := &outgoingWork{}
	if !disable {
		if err := solitudes.System.DB.Take(&read, "id=?", id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newHTTPError(http.StatusNotFound)
			}
			return err
		}
		if read.Nickname != nickname && read.DisabledAt == nil {
			edited := read
			edited.Nickname = nickname
			update, err := profileUpdateDelivery(&edited)
			if err != nil {
				return err
			}
			work.deliver(update)
		}
	}
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		target, err := lockModerationTarget(tx, actor, id)
		if err != nil {
			return err
		}
		if target.DisabledAt != nil {
			if disable {
				return nil
			}
			return newHTTPError(http.StatusConflict, "disabled account nickname cannot be changed")
		}
		if !disable && target.Nickname == nickname {
			return nil
		}
		if !disable && profileMovedMeanwhile(&read, target) {
			return newHTTPError(http.StatusConflict)
		}
		updates := map[string]interface{}{"nickname": nickname}
		action := "user.nickname.update"
		if disable {
			// A banned account can no longer confirm or cancel its reservation.
			updates["pending_email"] = ""
			if err := forgetPendingEmailLinks(tx, target); err != nil {
				return err
			}
			updates["disabled_at"] = time.Now()
			action = "user.disable"
		}
		if err := tx.Model(target).Updates(updates).Error; err != nil {
			return err
		}
		if disable {
			// Delete persisted credentials as well as rejecting disabled accounts so old
			// cookies and grants cannot become usable again after a future reinstatement.
			for _, entity := range []interface{}{&model.LoginSession{}, &model.OIDCAuthRequest{}, &model.OIDCAccessToken{}, &model.OIDCRefreshToken{}} {
				if err := tx.Where("account_id = ?", id).Delete(entity).Error; err != nil {
					return err
				}
			}
		}
		if err := work.storeIn(tx); err != nil {
			return err
		}
		return auditMutation(w, r, tx, action, id, "", "")
	})
	if err != nil {
		return err
	}
	requestValue(r, "audit_recorded", true)
	work.wake()
	// A disabled author's fediverse account is paused.
	syncFederationState(id)
	return redirectResponse(w, r, "/admin/users/"+id, http.StatusSeeOther)
}

// Recheck the acting admin under the same locks for role changes and bans.
// Otherwise concurrent demotions can leave the site without an admin.
func lockModerationTarget(tx *gorm.DB, actor *model.Account, id string) (*model.Account, error) {
	// Lock both accounts in stable order: concurrent administrators must not ban
	// each other using permission snapshots taken before either ban committed.
	var accounts []model.Account
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", []string{actor.ID, id}).Order("id").Find(&accounts).Error; err != nil {
		return nil, err
	}
	var owner, target *model.Account
	for i := range accounts {
		if accounts[i].ID == actor.ID {
			owner = &accounts[i]
		}
		if accounts[i].ID == id {
			target = &accounts[i]
		}
	}
	if owner == nil || owner.DisabledAt != nil || owner.Role != model.RoleAdmin {
		return nil, newHTTPError(http.StatusForbidden)
	}
	if target == nil {
		return nil, newHTTPError(http.StatusNotFound)
	}
	return target, nil
}
