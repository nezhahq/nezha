package singleton

import (
	"cmp"
	"context"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/ddns"
	"github.com/nezhahq/nezha/pkg/utils"
	"gorm.io/gorm"
)

type ServerClass struct {
	class[uint64, *model.Server]

	// lifecycleMu serializes changes to the authoritative server entries with
	// synchronous ServiceSentinel report processing.
	lifecycleMu sync.RWMutex

	// Serialize each server's reload with edits and owner changes. Keep DB
	// reads outside lifecycleMu and independent of in-flight agent sends.
	editLocks [256]sync.Mutex

	uuidToID map[string]uint64

	sortedListForGuest []*model.Server
}

func NewServerClass() *ServerClass {
	sc := &ServerClass{
		class: class[uint64, *model.Server]{
			list: make(map[uint64]*model.Server),
		},
		uuidToID: make(map[string]uint64),
	}

	var servers []model.Server
	now := time.Now()
	DB.Find(&servers)
	snapshots := loadServerSnapshots()
	lastActive := restoredLastActiveTimes(servers, snapshots)
	for i := range servers {
		innerS := &servers[i]
		innerS.LastActive = boundRestoredLastActive(lastActive[innerS.ID], now)
		if row, ok := snapshots[innerS.ID]; ok {
			restoreServerSnapshot(innerS, row)
		}
		model.InitServer(innerS)
		sc.list[innerS.ID] = innerS
		sc.uuidToID[innerS.UUID] = innerS.ID
	}
	sc.sortList()

	model.OwnerServerIDsLookup = sc.ownerServerIDs
	model.AllServerIDsLookup = sc.allServerIDs
	model.OwnerIsAdminLookup = ownerIsAdmin

	return sc
}

// restoredLastActiveTimes returns the last report time to restore for each
// server. LastActive only lives in memory, so without it a server that has not
// reported since the dashboard started would show no last report time at all.
//
// The server snapshot is the source: it is written with every snapshot of the
// runtime state, at once when the Agent disconnects and on graceful shutdown.
// Servers without a snapshot time (no snapshot yet, e.g. right after the
// upgrade, or one written after an Agent restart reset the time) fall back to
// the latest online session, read for all of them in one batch.
//
// Either value is the time of an actual report and never later than the last
// one, so a client judging online by now-last_active <= window still sees the
// server offline no later than it would have without the restart; internal
// online checks require Reporting, which stays false until the Agent reports
// again. After an abnormal exit while the Agent was online, the snapshot time
// can be up to ServerSnapshotStateInterval old.
func restoredLastActiveTimes(servers []model.Server, snapshots map[uint64]model.ServerSnapshot) map[uint64]time.Time {
	times := make(map[uint64]time.Time, len(servers))
	var fallback []uint64
	for i := range servers {
		id := servers[i].ID
		if row, ok := snapshots[id]; ok && !row.LastActive.IsZero() {
			times[id] = row.LastActive
			continue
		}
		fallback = append(fallback, id)
	}
	for id, at := range onlineHistoryLastActive(fallback) {
		times[id] = at
	}
	return times
}

// boundRestoredLastActive drops a time ahead of the clock (e.g. the clock was
// set back), which would show the server online until the clock catches up.
// Reports set LastActive from time.Now(); the restored value uses the same
// location so it is serialized with the dashboard's offset like they are.
func boundRestoredLastActive(at, now time.Time) time.Time {
	if at.IsZero() || at.After(now) {
		return time.Time{}
	}
	return at.Local()
}

// latestOnlineSessionIDsQuery selects the latest online session of each of
// the given servers, served by idx_online_sessions_server_started (server_id,
// started_at). It returns ids only: the times are read through the model so
// that they keep their column type.
const latestOnlineSessionIDsQuery = "SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY server_id ORDER BY started_at DESC, id DESC) AS position" +
	" FROM online_sessions WHERE server_id IN ?) WHERE position = 1"

// onlineHistoryBatchSize keeps the IN lists well below SQLite's limit of bound
// parameters.
const onlineHistoryBatchSize = 500

// onlineHistoryLastActive returns the last report time of the latest online
// session of each server that has one, in two queries per batch of servers.
func onlineHistoryLastActive(serverIDs []uint64) map[uint64]time.Time {
	times := make(map[uint64]time.Time, len(serverIDs))
	for start := 0; start < len(serverIDs); start += onlineHistoryBatchSize {
		batch := serverIDs[start:min(start+onlineHistoryBatchSize, len(serverIDs))]
		var ids []uint64
		if err := DB.Raw(latestOnlineSessionIDsQuery, batch).Scan(&ids).Error; err != nil {
			log.Printf("NEZHA>> Failed to load the last active time of %d server(s): %v", len(batch), err)
			continue
		}
		if len(ids) == 0 {
			continue
		}
		var sessions []model.OnlineSession
		if err := DB.Select("server_id", "last_active_at").Where("id IN ?", ids).Find(&sessions).Error; err != nil {
			log.Printf("NEZHA>> Failed to load the last active time of %d server(s): %v", len(batch), err)
			continue
		}
		for _, s := range sessions {
			times[s.ServerID] = s.LastActiveAt
		}
	}
	return times
}

func (c *ServerClass) ownerServerIDs(ownerUID uint64) []uint64 {
	var ids []uint64
	c.Range(func(id uint64, s *model.Server) bool {
		if s != nil && s.GetUserID() == ownerUID {
			ids = append(ids, id)
		}
		return true
	})
	return ids
}

func (c *ServerClass) allServerIDs() []uint64 {
	var ids []uint64
	c.Range(func(id uint64, s *model.Server) bool {
		if s != nil {
			ids = append(ids, id)
		}
		return true
	})
	return ids
}

func ownerIsAdmin(ownerUID uint64) bool {
	return userIsAdmin(ownerUID)
}

func (c *ServerClass) lockLifecycleRead() {
	c.lifecycleMu.RLock()
}

func (c *ServerClass) unlockLifecycleRead() {
	c.lifecycleMu.RUnlock()
}

func (c *ServerClass) lockLifecycleWrite() {
	c.lifecycleMu.Lock()
}

func (c *ServerClass) unlockLifecycleWrite() {
	c.lifecycleMu.Unlock()
}

// Update registers a new server. Edits go through PublishSavedEdit.
func (c *ServerClass) Update(s *model.Server, uuid string) {
	c.lockLifecycleWrite()
	defer c.unlockLifecycleWrite()

	c.publish(s, uuid, true)
}

func (c *ServerClass) lockEdit(id uint64) func() {
	lock := &c.editLocks[id%uint64(len(c.editLocks))]
	lock.Lock()
	return lock.Unlock
}

// PublishSavedEdit reloads the current row, including its owner, because
// handlers can resume in a different order than their UPDATEs committed.
func (c *ServerClass) PublishSavedEdit(edit *model.Server, writeDDNS bool) error {
	release := c.lockEdit(edit.ID)
	defer release()

	var latest model.Server
	if err := DB.First(&latest, edit.ID).Error; err != nil {
		return err
	}
	// Only the writer of the current binding may start its DNS update. A later
	// rename can change the metadata without superseding that writer.
	publish := c.ReplaceMetadata
	if writeDDNS && latest.EnableDDNS == edit.EnableDDNS &&
		latest.DDNSProfilesRaw == edit.DDNSProfilesRaw &&
		latest.OverrideDDNSDomainsRaw == edit.OverrideDDNSDomainsRaw {
		publish = c.Replace
	}
	if !publish(&latest) {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// Replace publishes s, an edited copy of a registered server, in place of the
// running one and hands it the running server's runtime state. The lookup and
// the swap share one lifecycle lock so a Delete cannot fall in between; if the
// server is no longer registered it reports false and changes nothing, rather
// than bring the deleted server back.
func (c *ServerClass) Replace(s *model.Server) bool {
	return c.replace(s, true)
}

// ReplaceMetadata keeps the current DNS bindings and never starts a DNS update.
func (c *ServerClass) ReplaceMetadata(s *model.Server) bool {
	return c.replace(s, false)
}

func (c *ServerClass) replace(s *model.Server, writeDDNS bool) bool {
	c.lockLifecycleWrite()
	defer c.unlockLifecycleWrite()

	current, ok := c.Get(s.ID)
	if !ok || current == nil {
		return false
	}
	if !writeDDNS {
		s.InheritDDNS(current)
	}
	s.CopyFromRunningServer(current)
	c.publish(s, "", writeDDNS)
	return true
}

// publish must be called with the lifecycle lock held for writing.
func (c *ServerClass) publish(s *model.Server, uuid string, writeDDNS bool) {
	c.listMu.Lock()

	c.list[s.ID] = s
	if uuid != "" {
		c.uuidToID[uuid] = s.ID
	}

	c.listMu.Unlock()

	if writeDDNS && s.EnableDDNS {
		if err := c.UpdateDDNS(s, nil); err != nil {
			log.Printf("NEZHA>> Failed to update DDNS for server %d: %v", s.ID, err)
		}
	}

	c.sortList()
}

func (c *ServerClass) Delete(idList []uint64) {
	c.lockLifecycleWrite()
	defer c.unlockLifecycleWrite()
	cancelAlertDeliveriesForServers(idList)

	c.listMu.Lock()

	for _, id := range idList {
		s, ok := c.list[id]
		if !ok {
			continue
		}
		// Only unmap a UUID that still belongs to this server.
		if c.uuidToID[s.UUID] == id {
			delete(c.uuidToID, s.UUID)
		}
		delete(c.list, id)
	}

	c.listMu.Unlock()

	c.sortList()
	ServerSnapshotShared.Forget(idList)
}

// setUserID updates in-memory ownership under the server lifecycle lock so a
// transfer cannot change authorization during synchronous report processing.
func (c *ServerClass) setUserID(id, userID uint64) {
	release := c.lockEdit(id)
	defer release()
	c.lockLifecycleWrite()
	defer c.unlockLifecycleWrite()

	if s, ok := c.Get(id); ok && s != nil {
		s.SetUserID(userID)
	}
}

func (c *ServerClass) GetSortedListForGuest() []*model.Server {
	c.sortedListMu.RLock()
	defer c.sortedListMu.RUnlock()

	return slices.Clone(c.sortedListForGuest)
}

func (c *ServerClass) UUIDToID(uuid string) (id uint64, ok bool) {
	c.listMu.RLock()
	defer c.listMu.RUnlock()

	id, ok = c.uuidToID[uuid]
	return
}

func (c *ServerClass) UpdateDDNS(server *model.Server, ip *model.IP) error {
	// 地址未知时不能发起更新。服务器的地址只存在内存里：面板重启后、agent 离线时
	// 都是空的，而 DDNS 更新把“地址为空”当成“删除这条记录”。以前在这个窗口里保存
	// 一次服务器，正常机器的 A / AAAA 记录就被删掉了。
	if ip == nil {
		if geo := server.RuntimeSnapshot().GeoIP; geo != nil {
			ip = &geo.IP
		}
	}
	if ip == nil || (ip.IPv4Addr == "" && ip.IPv6Addr == "") {
		return nil
	}
	confServers := strings.Split(Conf.DNSServers, ",")
	ctx := context.WithValue(context.Background(), ddns.DNSServerKey{}, utils.IfOr(confServers[0] != "", confServers, utils.DNSServers))

	providers, err := DDNSShared.GetDDNSProvidersFromProfiles(server.DDNSProfiles, ip, server.GetUserID())
	if err != nil {
		return err
	}

	for _, provider := range providers {
		domains := server.OverrideDDNSDomains[provider.GetProfileID()]
		// The checks above hold for this instant only; the worker outlives the
		// call, so it repeats them against current state as it goes.
		provider.Revoked = func() bool { return !c.ddnsUpdateInForce(server, provider.DDNSProfile) }
		go func(provider *ddns.Provider) {
			provider.UpdateDomain(ctx, domains...)
		}(provider)
	}

	return nil
}

// Metadata edits preserve the DDNS revision. Always check the current
// server owner since a transfer may have happened after such an edit.
func (c *ServerClass) ddnsUpdateInForce(server *model.Server, profile *model.DDNSProfile) bool {
	current, ok := c.Get(server.ID)
	if !ok || current == nil || !current.EnableDDNS || !current.SameDDNSBinding(server) {
		return false
	}
	active, ok := DDNSShared.Get(profile.ID)
	return ok && active == profile && profile.GetUserID() == current.GetUserID()
}

func (c *ServerClass) sortList() {
	c.listMu.RLock()
	defer c.listMu.RUnlock()
	c.sortedListMu.Lock()
	defer c.sortedListMu.Unlock()

	c.sortedList = utils.MapValuesToSlice(c.list)
	// 按照服务器 ID 排序的具体实现（ID越大越靠前）
	slices.SortStableFunc(c.sortedList, func(a, b *model.Server) int {
		if a.DisplayIndex == b.DisplayIndex {
			return cmp.Compare(a.ID, b.ID)
		}
		return cmp.Compare(b.DisplayIndex, a.DisplayIndex)
	})

	c.sortedListForGuest = make([]*model.Server, 0, len(c.sortedList))
	for _, s := range c.sortedList {
		if !s.HideForGuest {
			c.sortedListForGuest = append(c.sortedListForGuest, s)
		}
	}
}
