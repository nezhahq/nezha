package controller

import (
	"errors"
	"log"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/goccy/go-json"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/tsdb"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/singleton"
)

// List server
// @Summary List server
// @Security BearerAuth
// @Security APITokenAuth
// @Schemes
// @Description List server. PAT scope required: nezha:inventory:read.
// @Tags auth required
// @Param id query uint false "Resource ID"
// @Produce json
// @Success 200 {object} model.CommonResponse[[]model.Server]
// @Router /server [get]
func listServer(c *gin.Context) ([]*model.Server, error) {
	slist := singleton.ServerShared.GetSortedList()
	ssl := make([]*model.Server, 0, len(slist))
	for _, server := range slist {
		if server == nil {
			continue
		}
		runtime := server.RuntimeSnapshot()
		ssl = append(ssl, server.RuntimeCopy(runtime))
	}
	return ssl, nil
}

// Enabling a binding can write DNS records even without a domain override.
func canWriteServerDDNS(c *gin.Context) bool {
	tok := APITokenFromContext(c)
	return tok == nil || tok.HasScope(model.ScopeDDNSWrite)
}

// Edit server
// @Summary Edit server
// @Security BearerAuth
// @Schemes
// @Description Edit server
// @Tags auth required
// @Accept json
// @Param id path uint true "Server ID"
// @Param body body model.ServerForm true "ServerForm"
// @Produce json
// @Success 200 {object} model.CommonResponse[any]
// @Router /server/{id} [patch]
func updateServer(c *gin.Context) (any, error) {
	idStr := c.Param("id")
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return nil, err
	}
	var sf model.ServerForm
	if err := c.ShouldBindJSON(&sf); err != nil {
		return nil, err
	}
	// DDNSShared.CheckPermission 不去重；重复 ID 会让 UpdateDDNS 重复外呼
	// （GHSA-8fgr-wx8p-v6q7）。必须在权限校验前规范化。
	sf.DDNSProfiles = model.UniqueIDs(sf.DDNSProfiles)
	overrideDomains, err := normalizeOverrideDDNSDomains(sf.OverrideDDNSDomains, sf.DDNSProfiles)
	if err != nil {
		return nil, err
	}
	sf.OverrideDDNSDomains = overrideDomains

	var s model.Server
	// For members, unknown and foreign IDs share one response so server IDs
	// cannot be enumerated across tenants. Administrators see every server.
	if err := singleton.DB.First(&s, id).Error; err != nil {
		if callerIsAdmin(c) {
			return nil, singleton.Localizer.ErrorT("server id %d does not exist", id)
		}
		return nil, singleton.Localizer.ErrorT("permission denied")
	}
	if !s.HasPermission(c) || !serverRecordWritable(c, s.ID) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}

	writeDDNS := canWriteServerDDNS(c)
	if !writeDDNS {
		if s.EnableDDNS != sf.EnableDDNS || !slices.Equal(s.DDNSProfiles, sf.DDNSProfiles) ||
			!maps.EqualFunc(s.OverrideDDNSDomains, sf.OverrideDDNSDomains, slices.Equal[[]string]) {
			return nil, singleton.Localizer.ErrorT("permission denied")
		}
	} else if !singleton.DDNSShared.CheckPermission(c, slices.Values(sf.DDNSProfiles)) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}

	s.Name = sf.Name
	s.DisplayIndex = sf.DisplayIndex
	s.Note = sf.Note
	s.PublicNote = sf.PublicNote
	s.HideForGuest = sf.HideForGuest
	columns := []string{"Name", "DisplayIndex", "Note", "PublicNote", "HideForGuest", "UpdatedAt"}
	if writeDDNS {
		columns = append(columns, "EnableDDNS", "DDNSProfilesRaw", "OverrideDDNSDomainsRaw")
		s.EnableDDNS = sf.EnableDDNS
		s.DDNSProfiles = sf.DDNSProfiles
		s.OverrideDDNSDomains = sf.OverrideDDNSDomains

		ddnsProfilesRaw, err := json.Marshal(s.DDNSProfiles)
		if err != nil {
			return nil, err
		}
		s.DDNSProfilesRaw = string(ddnsProfilesRaw)

		overrideDomainsRaw, err := json.Marshal(sf.OverrideDDNSDomains)
		if err != nil {
			return nil, err
		}
		s.OverrideDDNSDomainsRaw = string(overrideDomainsRaw)
	}

	// Only update form fields. A concurrent transfer may have changed user_id,
	// and a deleted server must never be inserted again.
	saved := singleton.DB.Select(columns).Updates(&s)
	if saved.Error != nil {
		return nil, newGormError("%v", saved.Error)
	}
	if saved.RowsAffected == 0 {
		return nil, singleton.Localizer.ErrorT("server id %d does not exist", id)
	}
	if err := singleton.ServerShared.PublishSavedEdit(&s, writeDDNS); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, singleton.Localizer.ErrorT("server id %d does not exist", id)
		}
		return nil, newGormError("%v", err)
	}

	return nil, nil
}

// Batch delete server
// @Summary Batch delete server
// @Security BearerAuth
// @Schemes
// @Description Batch delete server
// @Tags auth required
// @Accept json
// @param request body []uint64 true "id list"
// @Produce json
// @Success 200 {object} model.CommonResponse[any]
// @Router /batch-delete/server [post]
func batchDeleteServer(c *gin.Context) (any, error) {
	var servers []uint64
	if err := c.ShouldBindJSON(&servers); err != nil {
		return nil, err
	}

	if !singleton.ServerShared.CheckPermission(c, slices.Values(servers)) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}
	// Deleting a server mid-transfer cancels the transfer and frees its UUID
	// for re-enrolment; the destination user does not own it until the agent
	// has rotated.
	if slices.ContainsFunc(servers, func(id uint64) bool { return !serverRecordWritable(c, id) }) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}

	// Only the caller's rows: see deletableRowIDs. Everything below works on
	// the deleted IDs, so another user's server is never dropped from memory.
	// Serialize with service/cron/alert-rule writes in a fixed order so
	// concurrent edits cannot reintroduce deleted IDs after cleanup.
	var (
		deleted            []uint64
		serviceSkipServers map[uint64]map[uint64]bool
		cronServers        map[uint64][]uint64
		alertRules         map[uint64]singleton.AlertRuleRevision
	)
	serviceWriteMu.Lock()
	cronWriteMu.Lock()
	alertRuleWriteMu.Lock()
	err := singleton.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		if deleted, err = deletableRowIDs(tx, c, &model.Server{}, servers); err != nil {
			return err
		}
		if len(deleted) == 0 {
			return nil
		}
		if err := tx.Unscoped().Delete(&model.Server{}, "id in (?)", deleted).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Delete(&model.ServerGroupServer{}, "server_id in (?)", deleted).Error; err != nil {
			return err
		}
		if serviceSkipServers, err = removeDeletedServiceSkipServers(tx, deleted); err != nil {
			return err
		}
		if cronServers, err = removeDeletedCronServers(tx, deleted); err != nil {
			return err
		}
		if alertRules, err = removeDeletedAlertRuleServers(tx, deleted); err != nil {
			return err
		}
		return nil
	})

	if err != nil {
		alertRuleWriteMu.Unlock()
		cronWriteMu.Unlock()
		serviceWriteMu.Unlock()
		return nil, batchDeleteError(err)
	}

	// Retire targets before dropping their exclusions. Keep the resource
	// writers locked until they can only validate against the new server set.
	singleton.ServerTransferShared.OnServersDeleted(deleted)
	singleton.ServerShared.Delete(deleted)
	singleton.InvalidateServiceGroups()
	if len(serviceSkipServers) > 0 && singleton.ServiceSentinelShared != nil {
		singleton.ServiceSentinelShared.UpdateSkipServers(serviceSkipServers)
	}
	if len(deleted) > 0 && singleton.CronShared != nil {
		singleton.CronShared.UpdateServers(cronServers, deleted)
	}
	singleton.OnServersDeleted(alertRules, deleted)
	alertRuleWriteMu.Unlock()
	cronWriteMu.Unlock()
	serviceWriteMu.Unlock()

	if len(deleted) > 0 {
		singleton.DB.Unscoped().Delete(&model.Transfer{}, "server_id in (?)", deleted)
	}

	singleton.DeleteServerSnapshots(deleted)
	if err := singleton.Conf.RemoveIgnoredIPNotificationServers(deleted); err != nil {
		log.Printf("NEZHA>> Failed to remove deleted servers from ignored_ip_notification: %v", err)
	}
	return nil, nil
}

// Clean up deleted server IDs across all owners' services, crons, and alert
// rules: a member deleting their own server may remove an ID referenced by an
// admin's resource.
func removeDeletedServiceSkipServers(tx *gorm.DB, deleted []uint64) (map[uint64]map[uint64]bool, error) {
	if !tx.Migrator().HasTable(&model.Service{}) {
		return nil, nil
	}
	var services []model.Service
	if err := tx.Session(&gorm.Session{SkipHooks: true}).
		Select("id", "skip_servers_raw").
		Where("skip_servers_raw IS NOT NULL AND skip_servers_raw <> '' AND skip_servers_raw <> '{}' AND skip_servers_raw <> 'null'").
		Find(&services).Error; err != nil {
		return nil, err
	}
	changed := make(map[uint64]map[uint64]bool)
	for _, svc := range services {
		var rawMap map[uint64]bool
		if err := json.Unmarshal([]byte(svc.SkipServersRaw), &rawMap); err != nil {
			continue
		}
		modified := false
		for _, id := range deleted {
			if _, ok := rawMap[id]; ok {
				delete(rawMap, id)
				modified = true
			}
		}
		if !modified {
			continue
		}
		remaining := model.EnabledIDSet(rawMap)
		data, err := json.Marshal(remaining)
		if err != nil {
			return nil, err
		}
		if err := tx.Model(&model.Service{Common: model.Common{ID: svc.ID}}).
			UpdateColumn("skip_servers_raw", string(data)).Error; err != nil {
			return nil, err
		}
		changed[svc.ID] = remaining
	}
	return changed, nil
}

func removeDeletedCronServers(tx *gorm.DB, deleted []uint64) (map[uint64][]uint64, error) {
	if !tx.Migrator().HasTable(&model.Cron{}) {
		return nil, nil
	}
	var crons []model.Cron
	if err := tx.Session(&gorm.Session{SkipHooks: true}).
		Select("id", "servers_raw").
		Where("servers_raw IS NOT NULL AND servers_raw <> '' AND servers_raw <> '[]' AND servers_raw <> 'null'").
		Find(&crons).Error; err != nil {
		return nil, err
	}
	removed := make(map[uint64]bool, len(deleted))
	for _, id := range deleted {
		removed[id] = true
	}
	changed := make(map[uint64][]uint64)
	for _, cr := range crons {
		var rawServers []uint64
		if err := json.Unmarshal([]byte(cr.ServersRaw), &rawServers); err != nil {
			continue
		}
		remaining := slices.DeleteFunc(slices.Clone(rawServers), func(id uint64) bool { return removed[id] })
		if len(remaining) == len(rawServers) {
			continue
		}
		remaining = model.UniqueIDs(remaining)
		if len(remaining) == 0 {
			remaining = []uint64{}
		}
		data, err := json.Marshal(remaining)
		if err != nil {
			return nil, err
		}
		if err := tx.Model(&model.Cron{Common: model.Common{ID: cr.ID}}).
			UpdateColumn("servers_raw", string(data)).Error; err != nil {
			return nil, err
		}
		changed[cr.ID] = remaining
	}
	return changed, nil
}

func removeDeletedAlertRuleServers(tx *gorm.DB, deleted []uint64) (map[uint64]singleton.AlertRuleRevision, error) {
	if !tx.Migrator().HasTable(&model.AlertRule{}) {
		return nil, nil
	}
	var alertRules []model.AlertRule
	if err := tx.Session(&gorm.Session{SkipHooks: true}).
		Select("id", "rules_raw", "updated_at").
		Where("rules_raw IS NOT NULL AND rules_raw <> '' AND rules_raw <> '[]' AND rules_raw <> 'null'").
		Find(&alertRules).Error; err != nil {
		return nil, err
	}
	changed := make(map[uint64]singleton.AlertRuleRevision)
	for _, ar := range alertRules {
		var rules []*model.Rule
		if err := json.Unmarshal([]byte(ar.RulesRaw), &rules); err != nil {
			continue
		}
		modified := false
		for _, rule := range rules {
			if rule == nil {
				continue
			}
			ignoreModified := false
			for _, id := range deleted {
				if _, ok := rule.Ignore[id]; ok {
					delete(rule.Ignore, id)
					ignoreModified = true
					modified = true
				}
				if _, ok := rule.CycleAdjustments[id]; ok {
					delete(rule.CycleAdjustments, id)
					modified = true
				}
			}
			if ignoreModified {
				rule.Ignore = model.EnabledIDSet(rule.Ignore)
			}
		}
		if !modified {
			continue
		}
		data, err := json.Marshal(rules)
		if err != nil {
			return nil, err
		}
		// Cleanup changes the rule just like an edit. Publish its exact
		// revision with the in-memory copy under the existing write lock.
		revision := tx.NowFunc()
		if !revision.After(ar.UpdatedAt) {
			revision = ar.UpdatedAt.Add(time.Nanosecond)
		}
		if err := tx.Model(&model.AlertRule{Common: model.Common{ID: ar.ID}}).
			UpdateColumns(map[string]any{"rules_raw": string(data), "updated_at": revision}).Error; err != nil {
			return nil, err
		}
		// Keep unaffected Docker incidents on the new revision, even when the
		// Dashboard restarts before the next monitoring tick.
		if len(rules) == 1 && rules[0] != nil && rules[0].Docker != nil {
			if err := tx.Model(&model.DockerAlertState{}).
				Where("rule_id = ? AND revision = ? AND server_id NOT IN ?", ar.ID, ar.UpdatedAt.UnixNano(), deleted).
				UpdateColumn("revision", revision.UnixNano()).Error; err != nil {
				return nil, err
			}
		}
		changed[ar.ID] = singleton.AlertRuleRevision{Rules: rules, UpdatedAt: revision}
	}
	return changed, nil
}

// Force update Agent
// @Summary Force update Agent
// @Security BearerAuth
// @Schemes
// @Description Instruct each Agent to download its own update. Success confirms dispatch only.
// @Tags auth required
// @Accept json
// @param request body []uint64 true "id list"
// @Produce json
// @Success 200 {object} model.CommonResponse[model.ForceUpdateResponse]
// @Router /force-update/server [post]
func forceUpdateServer(c *gin.Context) (*model.ForceUpdateResponse, error) {
	var forceUpdateServers []uint64
	if err := c.ShouldBindJSON(&forceUpdateServers); err != nil {
		return nil, err
	}

	if c.DefaultQuery("mode", "agent") != "agent" {
		return nil, errors.New("unknown agent update mode")
	}

	forceUpdateResp := new(model.ForceUpdateResponse)

	for _, sid := range forceUpdateServers {
		server, _ := singleton.ServerShared.Get(sid)
		// Per-ID ownership check. Foreign servers (online or offline) and
		// unknown IDs MUST be indistinguishable in the response — otherwise the
		// response shape leaks server-ID existence/online-state, letting a
		// RoleMember enumerate other users' machines. We drop them into the
		// Offline bucket without actually dispatching the upgrade task.
		if server == nil || !server.HasPermission(c) {
			forceUpdateResp.Offline = append(forceUpdateResp.Offline, sid)
			continue
		}
		if server.GetTaskStream() != nil {
			// Upgrade is a control operation too; recheck ownership and pending
			// transitions at the actual send, including timeout cleanup.
			if err := server.SendTaskGuarded(&pb.Task{
				Type: model.TaskTypeUpgrade,
			}, serverTaskAdmission(c, sid)); err != nil {
				if errors.Is(err, model.ErrTaskStreamOffline) {
					forceUpdateResp.Offline = append(forceUpdateResp.Offline, sid)
				} else {
					forceUpdateResp.Failure = append(forceUpdateResp.Failure, sid)
				}
			} else {
				forceUpdateResp.Success = append(forceUpdateResp.Success, sid)
			}
		} else {
			forceUpdateResp.Offline = append(forceUpdateResp.Offline, sid)
		}
	}

	return forceUpdateResp, nil
}

// Get server config
// @Summary Get server config
// @Security BearerAuth
// @Schemes
// @Description Get server config
// @Tags auth required
// @Produce json
// @Success 200 {object} model.CommonResponse[string]
// @Router /server/config/{id} [get]
func getServerConfig(c *gin.Context) (string, error) {
	idStr := c.Param("id")
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return "", err
	}

	s, ok := singleton.ServerShared.Get(id)
	// Foreign and unknown IDs deliberately share one response so sequential
	// server IDs cannot be enumerated across tenants.
	if !ok || !s.HasPermission(c) || !patAllowsServer(c, id) {
		return "", singleton.Localizer.ErrorT("permission denied")
	}
	releaseControl, controlErr := beginServerControl(c, id)
	if controlErr != nil {
		return "", controlErr
	}
	releaseControl() // Waiting for ConfigCache must not block ownership rollback.
	if s.GetTaskStream() == nil {
		return "", nil
	}

	// ConfigCache is one slot per server, not per request: a report whose
	// reader disconnected or timed out stays in it. Drop it, so the answer can
	// only be a report received after this caller was admitted. An older one
	// may predate an ownership transfer and carry the previous owner's secret.
	select {
	case <-s.ConfigCache:
	default:
	}

	if err := s.SendTaskGuarded(&pb.Task{
		Type: model.TaskTypeReportConfig,
	}, serverTaskAdmission(c, id)); err != nil {
		if errors.Is(err, model.ErrTaskStreamOffline) {
			return "", nil
		}
		return "", err
	}

	timeout := time.NewTimer(time.Second * 10)
	defer timeout.Stop()
	select {
	case <-c.Request.Context().Done():
		return "", c.Request.Context().Err()
	case <-timeout.C:
		return "", singleton.Localizer.ErrorT("operation timeout")
	case data := <-s.ConfigCache:
		// Control was released for the wait, so ownership may have moved on
		// and the report may already hold the next owner's credential.
		releaseControl, controlErr := beginServerControl(c, id)
		if controlErr != nil {
			return "", controlErr
		}
		releaseControl()
		switch data := data.(type) {
		case string:
			return data, nil
		case error:
			return "", singleton.Localizer.ErrorT("get server config failed: %v", data)
		}
	}

	return "", singleton.Localizer.ErrorT("get server config failed")
}

// Set server config
// @Summary Set server config
// @Security BearerAuth
// @Schemes
// @Description Set server config
// @Tags auth required
// @Accept json
// @Param body body model.ServerConfigForm true "ServerConfigForm"
// @Produce json
// @Success 200 {object} model.CommonResponse[model.ServerTaskResponse]
// @Router /server/config [post]
func setServerConfig(c *gin.Context) (*model.ServerTaskResponse, error) {
	var configForm model.ServerConfigForm
	if err := c.ShouldBindJSON(&configForm); err != nil {
		return nil, err
	}
	// 重复 ID 会向同一 agent 重复下发配置。
	configForm.Servers = model.UniqueIDs(configForm.Servers)

	var resp model.ServerTaskResponse
	slist := singleton.ServerShared.GetList()
	servers := make([]*model.Server, 0, len(configForm.Servers))
	for _, sid := range configForm.Servers {
		s, ok := slist[sid]
		// Match getServerConfig: do not reveal whether a denied ID exists.
		if !ok || !s.HasPermission(c) || !patAllowsServer(c, sid) {
			return nil, singleton.Localizer.ErrorT("permission denied")
		}
		// The agent configuration controls the address reported to DDNS.
		if s.EnableDDNS && !canWriteServerDDNS(c) {
			return nil, singleton.Localizer.ErrorT("permission denied")
		}
		if s.GetTaskStream() == nil {
			resp.Offline = append(resp.Offline, s.ID)
			continue
		}
		servers = append(servers, s)
	}

	var wg sync.WaitGroup
	var respMu sync.Mutex

	for i := 0; i < len(servers); i += 10 {
		end := min(i+10, len(servers))
		group := servers[i:end]

		wg.Add(1)
		go func(srvGroup []*model.Server) {
			defer wg.Done()
			for _, s := range srvGroup {
				task := &pb.Task{
					Type: model.TaskTypeApplyConfig,
					Data: configForm.Config,
				}
				if s.GetTaskStream() == nil {
					respMu.Lock()
					resp.Offline = append(resp.Offline, s.ID)
					respMu.Unlock()
					continue
				}
				// The transport can still be sending after its deadline returns.
				// Keep ownership admission with the actual Send, not the HTTP call.
				sendErr := s.SendTaskGuarded(task, serverConfigAdmission(c, s.ID))
				if err := sendErr; err != nil {
					respMu.Lock()
					if errors.Is(err, model.ErrTaskStreamOffline) {
						resp.Offline = append(resp.Offline, s.ID)
					} else {
						resp.Failure = append(resp.Failure, s.ID)
					}
					respMu.Unlock()
					continue
				}
				respMu.Lock()
				resp.Success = append(resp.Success, s.ID)
				respMu.Unlock()
			}
		}(group)
	}

	wg.Wait()
	return &resp, nil
}

// batchMoveServerMaxIDs caps the id list of one batch-move request. Every
// listed id, including unknown, foreign and repeated ones, is answered with
// its own BatchMoveServerResult, so an unbounded list lets a small request
// hold a response many times its size in memory. Matches the server_ids cap
// of an API token.
const batchMoveServerMaxIDs = 1000

// Batch move servers to other user
// @Summary Batch move servers to other user
// @Security BearerAuth
// @Schemes
// @Description Initiates one ServerTransfer per requested server and returns a
// @Description per-server result. The old behaviour flipped Server.UserID in
// @Description a single SQL UPDATE without telling the agent, so the agent
// @Description kept presenting its old AgentSecret — which now belonged to a
// @Description different user — and authorizeAgentForUUID dropped it. The
// @Description current flow writes a Pending ServerTransfer row and flips
// @Description Server.UserID to the target owner immediately; that row keeps
// @Description the old owner's AgentSecret acceptable for this UUID until the
// @Description agent reconnects under the new secret (MarkVerified clears the
// @Description pending window) or the transfer Cancel/Fail/Timeout-out and
// @Description reverts Server.UserID to the source owner.
// @Description At most 1000 server ids are accepted per request.
// @Tags auth required
// @Accept json
// @Param request body model.BatchMoveServerForm true "BatchMoveServerForm"
// @Produce json
// @Success 200 {object} model.CommonResponse[[]model.BatchMoveServerResult]
// @Router /batch-move/server [post]
func batchMoveServer(c *gin.Context) ([]model.BatchMoveServerResult, error) {
	var moveForm model.BatchMoveServerForm
	if err := c.ShouldBindJSON(&moveForm); err != nil {
		return nil, err
	}

	if len(moveForm.Ids) > batchMoveServerMaxIDs {
		return nil, singleton.Localizer.ErrorT("too many server ids (max %d)", batchMoveServerMaxIDs)
	}

	if moveForm.ToUser == 0 {
		return nil, singleton.Localizer.ErrorT("user id is required")
	}

	if !callerIsAdmin(c) && moveForm.ToUser != getUid(c) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}

	singleton.UserLock.RLock()
	_, toUserExists := singleton.UserInfoMap[moveForm.ToUser]
	singleton.UserLock.RUnlock()
	if !toUserExists {
		return nil, singleton.Localizer.ErrorT("user id %d does not exist", moveForm.ToUser)
	}

	results := make([]model.BatchMoveServerResult, 0, len(moveForm.Ids))
	uid := getUid(c)
	isAdmin := callerIsAdmin(c)

	for _, sid := range moveForm.Ids {
		res := model.BatchMoveServerResult{ServerID: sid}

		srv, ok := singleton.ServerShared.Get(sid)
		if !ok || srv == nil {
			res.Status = model.BatchMoveServerResultServerNotFound
			results = append(results, res)
			continue
		}

		// PAT server_ids 白名单优先于 admin/owner 早返回：admin 给自己签发的
		// 限定 server_ids PAT 必须只能 move 白名单内 server。前面的 admin/owner
		// 检查只看 currentOwner，不会触达白名单，这里显式补一道。返回
		// ServerNotFound 与未知/外部 server 的语义对齐，避免泄露白名单外
		// server 是否存在。
		if !patAllowsServer(c, sid) {
			res.Status = model.BatchMoveServerResultServerNotFound
			results = append(results, res)
			continue
		}

		// Per-server permission: admin or current owner. We do NOT use the
		// bulk CheckPermission because we want a partial-success response
		// rather than rejecting the whole batch on the first unauthorized id.
		//
		// 必须走 GetUserID() 而不是裸读 srv.UserID — ServerTransfer.Register
		// 和 revertTransition 会通过 atomic.StoreUint64 改写当前 Server.UserID
		// 以反映新所有者。batchMoveServer 与 transfer 流程并发时（典型场景：两
		// 个 operator 几乎同时发起 move），裸读会与 SetUserID 形成 data race，
		// 且可能在 transfer 切换瞬间读到过期值并据此做权限/同所有者/fromUser
		// 判断。
		currentOwner := srv.GetUserID()
		if !isAdmin && currentOwner != uid {
			// Match the unknown-id response for members. A distinct
			// permission_denied result lets callers enumerate foreign server IDs.
			res.Status = model.BatchMoveServerResultServerNotFound
			results = append(results, res)
			continue
		}

		if currentOwner == moveForm.ToUser {
			res.Status = model.BatchMoveServerResultSameOwner
			results = append(results, res)
			continue
		}

		// One active ServerTransfer per server. InitiateExclusive serializes
		// the HasPending guard, the DB transaction, and the in-memory
		// Register under a per-server claim so two concurrent operators
		// can't both observe "no pending", both insert, and silently end up
		// with two Pending rows for the same server.
		fromUser := currentOwner
		created, err := singleton.ServerTransferShared.InitiateExclusive(sid, fromUser, moveForm.ToUser, uid)
		if err != nil {
			switch {
			case errors.Is(err, singleton.ErrServerAlreadyTransferring):
				res.Status = model.BatchMoveServerResultAlreadyTransferring
			case errors.Is(err, singleton.ErrAgentTooOldForTransfer):
				res.Status = model.BatchMoveServerResultAgentTooOld
				res.Error = err.Error()
			default:
				res.Status = model.BatchMoveServerResultServerNotFound
				res.Error = err.Error()
			}
			results = append(results, res)
			continue
		}

		singleton.ServerTransferShared.PushIfOnline(created)

		res.Status = model.BatchMoveServerResultPending
		res.TransferID = created.ID
		results = append(results, res)
	}

	return results, nil
}

var serverMetricMap = map[string]tsdb.MetricType{
	"cpu":              tsdb.MetricServerCPU,
	"memory":           tsdb.MetricServerMemory,
	"swap":             tsdb.MetricServerSwap,
	"disk":             tsdb.MetricServerDisk,
	"net_in_speed":     tsdb.MetricServerNetInSpeed,
	"net_out_speed":    tsdb.MetricServerNetOutSpeed,
	"net_in_transfer":  tsdb.MetricServerNetInTransfer,
	"net_out_transfer": tsdb.MetricServerNetOutTransfer,
	"load1":            tsdb.MetricServerLoad1,
	"load5":            tsdb.MetricServerLoad5,
	"load15":           tsdb.MetricServerLoad15,
	"tcp_conn":         tsdb.MetricServerTCPConn,
	"udp_conn":         tsdb.MetricServerUDPConn,
	"process_count":    tsdb.MetricServerProcessCount,
	"temperature":      tsdb.MetricServerTemperature,
	"uptime":           tsdb.MetricServerUptime,
	"gpu":              tsdb.MetricServerGPU,
}

// Get server metrics history
// @Summary Get server metrics history
// @Security BearerAuth
// @Schemes
// @Description Get server metrics history for a specific server
// @Tags common
// @param id path uint true "Server ID"
// @param metric query string true "Metric name: cpu, memory, swap, disk, net_in_speed, net_out_speed, net_in_transfer, net_out_transfer, load1, load5, load15, tcp_conn, udp_conn, process_count, temperature, uptime, gpu"
// @param period query string false "Time period: 1d, 7d, 30d (default: 1d)"
// @Produce json
// @Success 200 {object} model.CommonResponse[model.ServerMetricsResponse]
// @Router /server/{id}/metrics [get]
func getServerMetrics(c *gin.Context) (*model.ServerMetricsResponse, error) {
	idStr := c.Param("id")
	serverID, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return nil, err
	}

	server, ok := singleton.ServerShared.Get(serverID)
	// Hidden and unknown IDs deliberately share one response so sequential
	// server IDs cannot be enumerated by callers who may not view them.
	if !ok || server == nil || !userCanViewServer(c, server) {
		return nil, singleton.Localizer.ErrorT("server not found")
	}
	_, isMember := c.Get(model.CtxKeyAuthorizedUser)

	metricName := c.Query("metric")
	metricType, ok := serverMetricMap[metricName]
	if !ok {
		return nil, singleton.Localizer.ErrorT("invalid metric name")
	}

	periodStr := c.DefaultQuery("period", "1d")
	period, err := tsdb.ParseQueryPeriod(periodStr)
	if err != nil {
		return nil, err
	}

	if !isMember && period != tsdb.Period1Day {
		return nil, singleton.Localizer.ErrorT("unauthorized: only 1d data available for guests")
	}

	response := &model.ServerMetricsResponse{
		ServerID:   serverID,
		ServerName: server.Name,
		Metric:     metricName,
		DataPoints: make([]model.ServerMetricsDataPoint, 0),
	}

	if !singleton.TSDBEnabled() {
		return response, nil
	}

	points, err := singleton.TSDBShared.QueryServerMetrics(serverID, metricType, period)
	if err != nil {
		return nil, err
	}

	response.DataPoints = points

	return response, nil
}
