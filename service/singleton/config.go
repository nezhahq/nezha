package singleton

import (
	"errors"
	"log"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/frontend"
	"github.com/nezhahq/nezha/pkg/utils"
)

var Conf *ConfigClass

// ConfigClass locks, outermost first. A path that persists settings while
// holding one of the inner locks takes the config write lock (WithWriteLock)
// before it and saves with the save WithWriteLock gives it: Save, called
// under an inner lock, would take the write lock in the opposite order of
// PATCH /setting and deadlock with it.
//
//	model.Config write lock (WithWriteLock, Save)
//	  frontendSelectionMu
//	    natDomainPolicyMu
//	      onlineHistoryRetentionMu
//
// serviceHistoryRetentionMu is taken before the write lock
// (CommitAutoHistoryRetention).
type ConfigClass struct {
	*model.Config

	onlineHistoryRetentionMu  sync.RWMutex
	serviceHistoryRetentionMu sync.Mutex
	frontendSelectionMu       sync.RWMutex
	natDomainPolicyMu         sync.RWMutex
	FrontendStore             *frontend.Store `json:"-"`

	IgnoredIPNotificationServerIDs map[uint64]bool `json:"ignored_ip_notification_server_ids,omitempty"`
	Oauth2Providers                []string        `json:"oauth2_providers,omitempty"`
}

// InitConfigFromPath 从给出的文件路径中加载配置
func InitConfigFromPath(path string) error {
	store, err := frontend.NewStore(filepath.Join(filepath.Dir(path), "frontends"), FrontendTemplates)
	if err != nil {
		return err
	}
	Conf = &ConfigClass{
		Config:        &model.Config{},
		FrontendStore: store,
	}
	err = Conf.Read(path, store.Templates())
	if err != nil {
		return err
	}
	model.SetAgentTaskQueueCapacities(Conf.AgentTaskQueue)
	rotated, err := Conf.RotateJWTSecretKeyIfNeeded(Version)
	if err != nil {
		return err
	}
	if rotated {
		log.Printf("NEZHA>> Rotated jwt_secret_key for dashboard version %s", Version)
	}

	Conf.updateIgnoredIPNotificationID()
	Conf.Oauth2Providers = utils.MapKeysToSlice(Conf.Oauth2)
	return nil
}

// Save persists the settings. Do not call it while holding one of the
// ConfigClass locks: use the save of WithWriteLock (see ConfigClass).
func (c *ConfigClass) Save() error {
	return c.WithWriteLock(func(save func() error) error { return save() })
}

// WithWriteLock runs mutate under the config write lock, see
// model.Config.WithWriteLock. The save it gives mutate also refreshes the
// ignored IP notification servers, as Save does.
func (c *ConfigClass) WithWriteLock(mutate func(save func() error) error) error {
	return c.Config.WithWriteLock(func(save func() error) error {
		return mutate(func() error {
			c.updateIgnoredIPNotificationID()
			return save()
		})
	})
}

// updateIgnoredIPNotificationID 更新用于判断服务器ID是否属于特定服务器的map
func (c *ConfigClass) updateIgnoredIPNotificationID() {
	updated := make(map[uint64]bool)
	if c.IgnoredIPNotification != "" {
		for splitedID := range strings.SplitSeq(c.IgnoredIPNotification, ",") {
			id, _ := strconv.ParseUint(strings.TrimSpace(splitedID), 10, 64)
			if id > 0 {
				updated[id] = true
			}
		}
	}
	c.IgnoredIPNotificationServerIDs = updated
}

// RemoveIgnoredIPNotificationServers removes deleted server IDs from
// ignored_ip_notification and refreshes the parsed lookup map.
func (c *ConfigClass) RemoveIgnoredIPNotificationServers(deleted []uint64) error {
	if c == nil || c.Config == nil || len(deleted) == 0 {
		return nil
	}
	removed := make(map[uint64]struct{}, len(deleted))
	for _, id := range deleted {
		removed[id] = struct{}{}
	}
	return c.WithWriteLock(func(save func() error) error {
		if c.IgnoredIPNotification == "" {
			return nil
		}
		var remaining []string
		changed := false
		for part := range strings.SplitSeq(c.IgnoredIPNotification, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			if id, err := strconv.ParseUint(trimmed, 10, 64); err == nil {
				if _, ok := removed[id]; ok {
					changed = true
					continue
				}
			}
			remaining = append(remaining, trimmed)
		}
		if !changed {
			return nil
		}
		previous := c.IgnoredIPNotification
		c.IgnoredIPNotification = strings.Join(remaining, ",")
		c.updateIgnoredIPNotificationID()
		if !c.HasFilePath() {
			return nil
		}
		if err := save(); err != nil {
			c.IgnoredIPNotification = previous
			c.updateIgnoredIPNotificationID()
			return err
		}
		return nil
	})
}

// OnlineHistoryRetentionDays returns the retention policy visible to queries and pruning.
func (c *ConfigClass) OnlineHistoryRetentionDays() int {
	c.onlineHistoryRetentionMu.RLock()
	defer c.onlineHistoryRetentionMu.RUnlock()
	return c.OnlineStatsDays
}

// CommitOnlineHistoryRetention applies a retention change with the settings save.
func (c *ConfigClass) CommitOnlineHistoryRetention(days *int, persist func() error) error {
	// Readers must not capture a shorter cutoff while Save can still fail.
	// Serialize assignment, persistence and rollback with the policy snapshot.
	c.onlineHistoryRetentionMu.Lock()
	defer c.onlineHistoryRetentionMu.Unlock()
	previous := c.OnlineStatsDays
	if days != nil {
		c.OnlineStatsDays = *days
	}
	if err := persist(); err != nil {
		c.OnlineStatsDays = previous
		return err
	}
	return nil
}

// CommitAutoHistoryRetention saves an automatic service history retention
// change with persist, which writes the config file with days and publishes
// it only when the write succeeds (model.Config.SaveAutoHistoryRetentionDays).
// Changes are serialized; while persist runs, and after it fails, the
// automatic cleanup and every other config save keep the previous value.
func (c *ConfigClass) CommitAutoHistoryRetention(days int, persist func(days int) error) error {
	c.serviceHistoryRetentionMu.Lock()
	defer c.serviceHistoryRetentionMu.Unlock()
	return persist(days)
}

// SettingsSnapshot copies response fields without copying the retention mutex.
func (c *ConfigClass) SettingsSnapshot() (settings model.Setting) {
	c.WithReadLock(func() {
		c.frontendSelectionMu.RLock()
		defer c.frontendSelectionMu.RUnlock()
		c.natDomainPolicyMu.RLock()
		defer c.natDomainPolicyMu.RUnlock()
		c.onlineHistoryRetentionMu.RLock()
		defer c.onlineHistoryRetentionMu.RUnlock()
		settings = model.Setting{
			NATMemberDomains:               append([]string(nil), c.NATMemberDomains...),
			ConfigForGuests:                c.ConfigForGuests,
			ConfigDashboard:                c.ConfigDashboard,
			IgnoredIPNotificationServerIDs: maps.Clone(c.IgnoredIPNotificationServerIDs),
			Oauth2Providers:                c.Oauth2Providers,
		}
	})
	return settings
}

// IPChangeNotification reads the target selection, group and visibility
// together. No settings lock is held while delivering the notification.
func (c *ConfigClass) IPChangeNotification(serverID uint64) (groupID uint64, plain, notify bool) {
	c.WithReadLock(func() {
		listed := c.IgnoredIPNotificationServerIDs[serverID]
		notify = c.EnableIPChangeNotification && ((c.Cover == model.ConfigCoverAll && !listed) ||
			(c.Cover == model.ConfigCoverIgnoreAll && listed))
		groupID = c.IPChangeNotificationGroupID
		plain = c.EnablePlainIPInNotification
	})
	return groupID, plain, notify
}

func (c *ConfigClass) AvailableFrontendTemplates() []model.FrontendTemplate {
	if c.FrontendStore != nil {
		return c.FrontendStore.Templates()
	}
	return append([]model.FrontendTemplate(nil), FrontendTemplates...)
}

func (c *ConfigClass) FrontendSelection() (user, admin string) {
	c.frontendSelectionMu.RLock()
	defer c.frontendSelectionMu.RUnlock()
	return c.UserTemplate, c.AdminTemplate
}

// CommitFrontendSelection publishes the selection only after persistence succeeds.
// Previous versions remain installed until explicitly removed.
func (c *ConfigClass) CommitFrontendSelection(user, admin *string, persist func() error) error {
	c.frontendSelectionMu.Lock()
	defer c.frontendSelectionMu.Unlock()
	// Revalidate under the same lock as removal: a handler's earlier catalog
	// snapshot may refer to a version deleted while it waited for this lock.
	if c.FrontendStore != nil {
		for _, selection := range []struct {
			path  *string
			admin bool
		}{{user, false}, {admin, true}} {
			if selection.path == nil {
				continue
			}
			valid := false
			for _, template := range c.FrontendStore.Templates() {
				if template.Path == *selection.path && template.IsAdmin == selection.admin {
					valid = true
					break
				}
			}
			if !valid {
				return errors.New("frontend is not installed for the selected role")
			}
		}
	}
	previousUser, previousAdmin := c.UserTemplate, c.AdminTemplate
	if user != nil {
		c.UserTemplate = *user
	}
	if admin != nil {
		c.AdminTemplate = *admin
	}
	if err := persist(); err != nil {
		c.UserTemplate, c.AdminTemplate = previousUser, previousAdmin
		return err
	}
	return nil
}

// RemoveFrontend keeps active-version protection atomic with activation and settings updates.
func (c *ConfigClass) RemoveFrontend(path string, admin bool) error {
	c.frontendSelectionMu.Lock()
	defer c.frontendSelectionMu.Unlock()
	if c.FrontendStore == nil {
		return errors.New("frontend storage is not initialized")
	}
	if path == c.UserTemplate || path == c.AdminTemplate {
		return errors.New("active frontends cannot be removed")
	}
	return c.FrontendStore.Remove(path, admin)
}
