package singleton

import (
	"context"
	_ "embed"
	"iter"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"
	"gorm.io/gorm"
	"sigs.k8s.io/yaml"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/utils"
)

var Version = "debug"

var (
	Cache             *cache.Cache
	DB                *gorm.DB
	Loc               *time.Location
	FrontendTemplates []model.FrontendTemplate
	DashboardBootTime = uint64(time.Now().Unix())

	ServerShared          *ServerClass
	ServiceSentinelShared *ServiceSentinel
	DDNSShared            *DDNSClass
	NotificationShared    *NotificationClass
	NATShared             *NATClass
	CronShared            *CronClass
	// ServerTransferShared is initialized in LoadSingleton AFTER ServerShared
	// (so the in-memory pending index can write back into ServerShared.UserID
	// on transitions) and AFTER initUser (so PushIfOnline can read secrets
	// from UserInfoMap).
)

//go:embed frontend-templates.yaml
var frontendTemplatesYAML []byte

func InitTimezoneAndCache() error {
	var err error
	Loc, err = time.LoadLocation(Conf.Location)
	if err != nil {
		return err
	}

	Cache = cache.New(5*time.Minute, 10*time.Minute)
	return nil
}

// LoadSingleton 加载子服务并执行
func LoadSingleton(bus chan<- *model.Service) (err error) {
	initI18n() // 加载本地化服务
	initUser() // 加载用户ID绑定表
	NATShared = NewNATClass()
	DDNSShared = NewDDNSClass()
	NotificationShared = NewNotificationClass()
	ServerShared = NewServerClass()
	CronShared = NewCronClass()
	ServerTransferShared = NewServerTransferClass()
	OnlineHistoryShared = NewOnlineHistoryRecorder()
	// 最后初始化 ServiceSentinel
	ServiceSentinelShared, err = NewServiceSentinel(bus)
	return
}

// InitFrontendTemplates 从内置文件中加载FrontendTemplates
func InitFrontendTemplates() error {
	err := yaml.Unmarshal(frontendTemplatesYAML, &FrontendTemplates)
	if err != nil {
		return err
	}
	return nil
}

// InitDBFromPath 从给出的文件路径中加载数据库
func InitDBFromPath(path string) error {
	var err error
	if err = restrictSQLiteFileMode(path); err != nil {
		log.Printf("NEZHA>> database file %s may be readable by other users: %v", path, err)
	}
	DB, err = gorm.Open(openSQLiteDialector(path), &gorm.Config{
		CreateBatchSize: 200,
	})
	if err != nil {
		return err
	}
	if Conf.Debug {
		DB = DB.Debug()
	}
	if err := enableIncrementalVacuumOnNewDB(context.Background()); err != nil {
		log.Printf("NEZHA>> SQLite: could not enable incremental auto_vacuum on the new database: %v", err)
	}
	// Tokens issued before api_tokens.user_version existed inherit the owner's
	// current version, so an upgrade keeps them valid until the next credential change.
	backfillAPITokenUserVersion := DB.Migrator().HasTable(&model.APIToken{}) && !DB.Migrator().HasColumn(&model.APIToken{}, "user_version")
	err = DB.AutoMigrate(model.Server{}, model.User{}, model.ServerGroup{}, model.NotificationGroup{},
		model.Notification{}, model.AlertRule{}, model.DockerAlertState{}, model.Service{}, model.NotificationGroupNotification{},
		model.Cron{}, model.Transfer{}, model.ServerGroupServer{},
		model.NAT{}, model.DDNSProfile{}, model.NotificationGroupNotification{},
		model.WAF{}, model.Oauth2Bind{}, model.ServerTransfer{}, model.JWTSession{},
		model.APIToken{}, model.MCPAuditLog{}, model.OnlineSession{},
		model.MCPOAuthClient{}, model.MCPOAuthCode{}, model.MCPOAuthGrant{}, model.ServerSnapshot{})
	if err != nil {
		return err
	}
	if backfillAPITokenUserVersion {
		if err := DB.Exec("UPDATE api_tokens SET user_version = COALESCE((SELECT token_version FROM users WHERE users.id = api_tokens.user_id), 0)").Error; err != nil {
			return err
		}
	}
	// Grants issued before mcp_oauth_grants.user_id existed take the owner of
	// their permission identity, so they keep counting towards the per-user cap.
	if err := DB.Exec("UPDATE mcp_oauth_grants SET user_id = COALESCE((SELECT user_id FROM api_tokens WHERE api_tokens.id = mcp_oauth_grants.api_token_id), 0) WHERE user_id = 0").Error; err != nil {
		return err
	}

	// 旧 mcp:* scope 与 nezha:* 并行了一段时间，HasScope 通过别名让 mcp:fs:write
	// 静默扩到 REST nezha:server:write。统一命名后这里把残留旧 scope 一次性
	// 归一化（或在仅剩危险旧 scope 时整张 PAT 删除），保证运行时不再依赖别名。
	if rewritten, deleted, mErr := model.MigrateLegacyMCPScopes(DB); mErr != nil {
		log.Printf("NEZHA>> MigrateLegacyMCPScopes failed: %v", mErr)
	} else if rewritten > 0 || deleted > 0 {
		log.Printf("NEZHA>> Migrated legacy mcp:* api token scopes: rewritten=%d deleted=%d", rewritten, deleted)
	}

	return nil
}

// restrictSQLiteFileMode makes the database owner-only before SQLite opens it.
// SQLite creates the database 0644 and gives its -journal/-wal/-shm files the
// mode of the database, so the file is created here with 0600 and files that
// already exist are tightened. The database holds password hashes, agent
// secrets, session ids and notification / DDNS credentials.
func restrictSQLiteFileMode(dsn string) error {
	// Same DSN handling as go-sqlite3: options follow '?'. file: URIs and
	// in-memory / temporary databases are left to SQLite.
	if strings.HasPrefix(dsn, "file:") {
		return nil
	}
	if pos := strings.IndexRune(dsn, '?'); pos >= 1 {
		dsn = dsn[:pos]
	}
	if dsn == "" || dsn == ":memory:" {
		return nil
	}

	f, err := os.OpenFile(dsn, os.O_RDONLY|os.O_CREATE, 0600) // #nosec G304 -- dsn is the operator-configured database path
	if err != nil {
		return err
	}
	f.Close()

	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		if err := utils.RestrictFileToOwner(dsn + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// RecordTransferHourlyUsage 对流量记录进行打点
func RecordTransferHourlyUsage(servers ...*model.Server) {
	now := time.Now()
	nowTrimSeconds := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), 0, 0, 0, now.Location())

	var slist iter.Seq[*model.Server]
	if len(servers) > 0 {
		slist = slices.Values(servers)
	} else {
		slist = utils.Seq2To1(ServerShared.Range)
	}

	// Serialized with snapshot writes and Agent restarts: the transfer
	// snapshots in memory only move on once the traffic up to them is recorded,
	// and nothing persists them in between.
	transferBaselineMu.Lock()
	defer transferBaselineMu.Unlock()

	var records []hourlyRecord
	for server := range slist {
		advance, runtime, ok := server.PeekTransferAdvance()
		if !ok {
			continue
		}
		moved := advance.PrevIn != advance.In || advance.PrevOut != advance.Out
		if !moved && runtime.Revision == 0 {
			continue
		}
		// The moved transfer snapshots are persisted with the traffic they
		// account for: restoring older ones would record it again.
		runtime.Revision = model.NextServerSnapshotRevision()
		record := hourlyRecord{server: server, advance: advance, snapshot: buildServerSnapshot(server.ID, runtime)}
		if advance.DeltaIn != 0 || advance.DeltaOut != 0 {
			record.transfer = &model.Transfer{Common: model.Common{CreatedAt: nowTrimSeconds}, ServerID: server.ID, In: advance.DeltaIn, Out: advance.DeltaOut}
		}
		records = append(records, record)
	}
	if len(records) == 0 {
		return
	}

	// One transaction for all servers; if it fails, one per server, so that a
	// server whose record cannot be written does not hold back the others.
	saved, err := records, writeHourlyRecords(records)
	if err != nil {
		log.Printf("NEZHA>> Failed to save traffic metrics in one batch, saving them per server: %v", err)
		saved = nil
		for _, record := range records {
			if err := writeHourlyRecords([]hourlyRecord{record}); err != nil {
				log.Printf("NEZHA>> Failed to save traffic metrics of server %d: %v", record.server.ID, err)
				continue
			}
			saved = append(saved, record)
		}
	}
	transfers := 0
	for _, record := range saved {
		// Later snapshot writes must carry a newer revision than the one just
		// written, even where the snapshots did not move.
		if !record.server.ApplyTransferAdvance(record.advance) {
			record.server.TouchSnapshot()
		}
		if record.transfer != nil {
			transfers++
		}
	}
	// What was not saved did not move: the next record includes it.
	if transfers > 0 || len(saved) < len(records) {
		log.Printf("NEZHA>> Saved traffic metrics to database. Affected %d row(s), %d server(s) failed", transfers, len(records)-len(saved))
	}
}

// hourlyRecord is the traffic of a server since its transfer snapshots and the
// snapshot that moves them, written together.
type hourlyRecord struct {
	server   *model.Server
	advance  model.TransferAdvance
	transfer *model.Transfer
	snapshot model.ServerSnapshot
}

func writeHourlyRecords(records []hourlyRecord) error {
	var transfers []model.Transfer
	snapshots := make([]model.ServerSnapshot, 0, len(records))
	for _, record := range records {
		if record.transfer != nil {
			transfers = append(transfers, *record.transfer)
		}
		snapshots = append(snapshots, record.snapshot)
	}
	return DB.Transaction(func(db *gorm.DB) error {
		if len(transfers) > 0 {
			if err := db.Create(transfers).Error; err != nil {
				return err
			}
		}
		return upsertServerSnapshots(db, snapshots)
	})
}

func PersistTransfer(transfer model.Transfer) error {
	if transfer.In == 0 && transfer.Out == 0 {
		return nil
	}
	return DB.Create(&transfer).Error
}

// PruneExpiredWAFBlocks 清理封禁已到期的 WAF 记录
func PruneExpiredWAFBlocks() {
	if DB == nil {
		return
	}
	if err := model.PruneExpiredBlocks(DB); err != nil {
		log.Printf("NEZHA>> Failed to prune expired WAF records: %v", err)
	}
}

// CleanMonitorHistory 清理流量记录（TSDB 有自己的保留策略）
func CleanMonitorHistory() {
	// Audit retention is finite even when MCP was subsequently disabled.
	if err := DB.Where("created_at < ?", time.Now().AddDate(0, 0, -90)).Delete(&model.MCPAuditLog{}).Error; err != nil {
		log.Printf("NEZHA>> audit retention cleanup: %v", err)
	}
	// 清理已被删除的服务器的流量记录
	DB.Unscoped().Delete(&model.Transfer{}, "server_id NOT IN (SELECT `id` FROM servers)")
	// 计算可清理流量记录的时长
	var allServerKeep time.Time
	specialServerKeep := make(map[uint64]time.Time)
	var specialServerIDs []uint64
	var alerts []model.AlertRule
	if err := DB.Find(&alerts).Error; err != nil {
		log.Printf("NEZHA>> Failed to load alert rules while cleaning transfer history: %v", err)
		return
	}
	// Rule.Ignore is user-supplied and unbounded. Transfers of servers that do
	// not exist were removed above, so only IDs of existing servers need their
	// own retention; this bounds the statements below by the number of servers.
	var serverIDs []uint64
	if err := DB.Model(&model.Server{}).Pluck("id", &serverIDs).Error; err != nil {
		log.Printf("NEZHA>> Failed to load servers while cleaning transfer history: %v", err)
		return
	}
	existingServers := make(map[uint64]struct{}, len(serverIDs))
	for _, id := range serverIDs {
		existingServers[id] = struct{}{}
	}
	for _, alert := range alerts {
		for _, rule := range alert.Rules {
			// 是不是流量记录规则
			if !rule.HasSafeCycleConfiguration() {
				continue
			}
			dataCouldRemoveBefore := rule.GetTransferDurationStart().UTC()
			// 判断规则影响的机器范围
			if rule.Cover == model.RuleCoverAll {
				// 更新全局可以清理的数据点
				if allServerKeep.IsZero() || allServerKeep.After(dataCouldRemoveBefore) {
					allServerKeep = dataCouldRemoveBefore
				}
			} else {
				// 更新特定机器可以清理数据点
				for id, included := range rule.Ignore {
					if !included {
						continue
					}
					if _, exists := existingServers[id]; !exists {
						continue
					}
					if specialServerKeep[id].IsZero() || specialServerKeep[id].After(dataCouldRemoveBefore) {
						specialServerKeep[id] = dataCouldRemoveBefore
					}
				}
			}
		}
	}
	for id, couldRemove := range specialServerKeep {
		// One entry per server, however many rules list it.
		specialServerIDs = append(specialServerIDs, id)
		// Retain history required by either a global or server-specific rule.
		if !allServerKeep.IsZero() && allServerKeep.Before(couldRemove) {
			couldRemove = allServerKeep
		}
		DB.Unscoped().Delete(&model.Transfer{}, "server_id = ? AND datetime(`created_at`) < datetime(?)", id, couldRemove)
	}
	if len(specialServerIDs) == 0 {
		if allServerKeep.IsZero() {
			DB.Unscoped().Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&model.Transfer{})
		} else {
			DB.Unscoped().Delete(&model.Transfer{}, "datetime(`created_at`) < datetime(?)", allServerKeep)
		}
		return
	}
	if allServerKeep.IsZero() {
		DB.Unscoped().Delete(&model.Transfer{}, "server_id NOT IN (?)", specialServerIDs)
	} else {
		DB.Unscoped().Delete(&model.Transfer{}, "server_id NOT IN (?) AND datetime(`created_at`) < datetime(?)", specialServerIDs, allServerKeep)
	}
}

// PerformMaintenance 执行系统维护（SQLite 按需回收空闲页和 TSDB 维护）
// It returns ErrDatabaseBusy without doing anything while a service history
// cleanup or another maintenance is running.
func PerformMaintenance() error {
	if !dbMaintenanceMu.TryLock() {
		log.Println("NEZHA>> System maintenance skipped: another database maintenance is in progress")
		return ErrDatabaseBusy
	}
	defer dbMaintenanceMu.Unlock()
	log.Println("NEZHA>> Starting system maintenance...")

	// 1. SQLite 维护：按空闲页决定跳过、增量 vacuum 或短时 VACUUM，
	// 不再无条件执行会长时间锁库的整库 VACUUM（见 maintainSQLite）。
	if DB != nil {
		maintainSQLite(context.Background())
	}

	// 2. TSDB 维护
	if TSDBEnabled() {
		TSDBShared.Maintenance()
	}

	log.Println("NEZHA>> System maintenance completed")
	return nil
}

// IPDesensitize 根据设置选择是否对IP进行打码处理 返回处理后的IP(关闭打码则返回原IP)
func IPDesensitize(ip string) string {
	if Conf.PlainIPInNotification() {
		return ip
	}
	return utils.IPDesensitize(ip)
}

type class[K comparable, V model.CommonInterface] struct {
	list   map[K]V
	listMu sync.RWMutex

	sortedList   []V
	sortedListMu sync.RWMutex
}

func (c *class[K, V]) Get(id K) (s V, ok bool) {
	c.listMu.RLock()
	defer c.listMu.RUnlock()

	s, ok = c.list[id]
	return
}

func (c *class[K, V]) GetList() map[K]V {
	c.listMu.RLock()
	defer c.listMu.RUnlock()

	return maps.Clone(c.list)
}

func (c *class[K, V]) GetSortedList() []V {
	c.sortedListMu.RLock()
	defer c.sortedListMu.RUnlock()

	return slices.Clone(c.sortedList)
}

func (c *class[K, V]) Range(fn func(k K, v V) bool) {
	c.listMu.RLock()
	defer c.listMu.RUnlock()

	for k, v := range c.list {
		if !fn(k, v) {
			break
		}
	}
}

func (c *class[K, V]) CheckPermission(ctx *gin.Context, idList iter.Seq[K]) bool {
	c.listMu.RLock()
	defer c.listMu.RUnlock()

	for id := range idList {
		if s, ok := c.list[id]; ok {
			if !s.HasPermission(ctx) {
				return false
			}
		}
	}
	return true
}
