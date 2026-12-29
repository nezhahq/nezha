package singleton

import (
	"fmt"
	"sync"
	"time"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/utils"
	"gorm.io/gorm"
)

var (
	UserInfoMap         map[uint64]model.UserInfo
	AgentSecretToUserId map[string]uint64

	UserLock sync.RWMutex
)

func initUser() {
	UserInfoMap = make(map[uint64]model.UserInfo)
	AgentSecretToUserId = make(map[string]uint64)

	var users []model.User
	DB.Find(&users)

	// Backward compatibility for pre-user-scoped Agents. AgentSecretKey is a
	// deployment-wide migration/master credential, so user 0 is intentionally
	// not tenant-scoped. Do not remove this mapping until every legacy Agent has
	// rotated to a per-user/per-Agent credential; doing so would disconnect them.
	UserInfoMap[0] = model.UserInfo{
		Role:        model.RoleAdmin,
		AgentSecret: Conf.AgentSecretKey,
	}
	AgentSecretToUserId[Conf.AgentSecretKey] = 0

	for _, u := range users {
		if u.AgentSecret == "" {
			u.AgentSecret = utils.MustGenerateRandomString(model.DefaultAgentSecretLength)
			if err := DB.Save(&u).Error; err != nil {
				panic(fmt.Errorf("update of user %d failed: %v", u.ID, err))
			}
		}

		UserInfoMap[u.ID] = model.UserInfo{
			Role:        u.Role,
			Username:    u.Username,
			AgentSecret: u.AgentSecret,
		}
		AgentSecretToUserId[u.AgentSecret] = u.ID
	}

	model.ServerOwnerLookup = lookupServerOwner
}

// lookupServerOwner resolves Server.UserID into a display-ready owner
// record for model.Server.MarshalJSON. uid=0 is the legacy global agent
// secret (a pseudo-owner with no User row) and intentionally returns
// ok=false with no username; the frontend renders it as "Global". Other
// uids return ok=false when the user has been deleted, so the JSON still
// carries the bare id and the frontend can render an "Unknown (#<uid>)"
// placeholder. RLock is required because OnUserUpdate / OnUserDelete may
// mutate UserInfoMap concurrently with serialization.
func lookupServerOwner(uid uint64) (model.ServerOwnerInfo, bool) {
	if uid == 0 {
		return model.ServerOwnerInfo{}, false
	}
	UserLock.RLock()
	info, ok := UserInfoMap[uid]
	UserLock.RUnlock()
	if !ok {
		return model.ServerOwnerInfo{}, false
	}
	return model.ServerOwnerInfo{ID: uid, Username: info.Username}, true
}

func OnUserUpdate(u *model.User) {
	UserLock.Lock()
	defer UserLock.Unlock()

	publishUserLocked(u)
}

// Commit the version change and session revocations together, serialized with
// account deletion. An old request cannot recreate a deleted account or undo
// another credential change.
func UpdateUserProfile(u *model.User, previousVersion uint64) error {
	UserLock.Lock()
	defer UserLock.Unlock()
	err := DB.Transaction(func(tx *gorm.DB) error {
		saved := tx.Where("token_version = ?", previousVersion).
			Select("Username", "Password", "RejectPassword", "TokenVersion", "AgentSecret").Updates(u)
		if saved.Error != nil {
			return saved.Error
		}
		if saved.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return tx.Model(&model.JWTSession{}).
			Where("user_id = ? AND revoked_at IS NULL", u.ID).
			Update("revoked_at", time.Now()).Error
	})
	if err == nil {
		publishUserLocked(u)
	}
	return err
}

func publishUserLocked(u *model.User) {
	if u == nil {
		return
	}

	UserInfoMap[u.ID] = model.UserInfo{
		Role:        u.Role,
		Username:    u.Username,
		AgentSecret: u.AgentSecret,
	}
	AgentSecretToUserId[u.AgentSecret] = u.ID
}

// WithResourceOwner serializes the ownership write with the deletion check.
// Only perform the database write here. Publishing to server or scheduler
// caches may acquire locks in the opposite order to UserLock.
func WithResourceOwner(uid uint64, write func() error) error {
	UserLock.RLock()
	defer UserLock.RUnlock()
	if _, ok := UserInfoMap[uid]; !ok {
		return fmt.Errorf("target user %d not found", uid)
	}
	return write()
}

func OnUserDelete(ids []uint64, errorFunc func(string, ...any) error) error {
	_, err := DeleteUsers(ids, errorFunc)
	return err
}

// DeleteUsers returns only the accounts actually removed. A missing ID must
// not invalidate connections of a future account assigned that ID.
func DeleteUsers(ids []uint64, errorFunc func(string, ...any) error) ([]uint64, error) {
	if len(ids) == 0 {
		return nil, Localizer.ErrorT("user id not specified")
	}
	for _, id := range ids {
		if id == 0 {
			return nil, Localizer.ErrorT("cannot delete reserved user")
		}
	}

	UserLock.Lock()
	defer UserLock.Unlock()

	// A pending transfer has already changed Server.UserID. Both endpoints
	// must survive until the agent verifies the move or it rolls back.
	var deleted []uint64
	var servers, tasks, pending int64
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Server{}).Where("user_id IN ?", ids).Count(&servers).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.Cron{}).Where("user_id IN ?", ids).Count(&tasks).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.ServerTransfer{}).Where("status = ? AND (from_user_id IN ? OR to_user_id IN ?)",
			model.ServerTransferStatusPending, ids, ids).Count(&pending).Error; err != nil {
			return err
		}
		if servers != 0 || tasks != 0 || pending != 0 {
			return nil
		}
		if err := tx.Model(&model.User{}).Where("id IN ?", ids).Pluck("id", &deleted).Error; err != nil {
			return err
		}
		if len(deleted) == 0 {
			return nil
		}
		if err := tx.Where("user_id IN ?", deleted).Delete(&model.Oauth2Bind{}).Error; err != nil {
			return err
		}
		return tx.Where("id IN ?", deleted).Delete(&model.User{}).Error
	})
	if err != nil {
		return nil, errorFunc("%v", err)
	}
	if servers != 0 || tasks != 0 || pending != 0 {
		return nil, Localizer.ErrorT("Cannot delete users with %d servers, %d scheduled tasks and %d pending transfers. Transfer servers, resolve pending transfers and remove tasks first.", servers, tasks, pending)
	}
	for _, uid := range deleted {
		if info, ok := UserInfoMap[uid]; ok {
			delete(AgentSecretToUserId, info.AgentSecret)
			delete(UserInfoMap, uid)
		}
	}
	return deleted, nil
}
