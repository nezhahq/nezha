package model

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/go-viper/mapstructure/v2"
	kmaps "github.com/knadh/koanf/maps"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
	"sigs.k8s.io/yaml"

	"github.com/nezhahq/nezha/pkg/utils"
)

// JWTSecretEnvKey is the canonical environment variable that injects the JWT
// signing key. When set, the dashboard never writes the key to disk and the
// version-driven rotation in RotateJWTSecretKeyIfNeeded is skipped so that
// rotation is fully controlled by the operator / KMS.
const JWTSecretEnvKey = "NZ_JWTSECRETKEY" // #nosec G101 -- environment variable name, not a hardcoded secret value.

const (
	ConfigUsePeerIP                     = "NZ::Use-Peer-IP"
	JWTSecretKeyRotationBaselineVersion = "v2.0.13"
)

const (
	ConfigCoverAll = iota + 1
	ConfigCoverIgnoreAll
)

type ConfigForGuests struct {
	Language            string `koanf:"language" json:"language"` // 系统语言，默认 zh_CN
	SiteName            string `koanf:"site_name" json:"site_name"`
	CustomCode          string `koanf:"custom_code" json:"custom_code,omitempty"`
	CustomCodeDashboard string `koanf:"custom_code_dashboard" json:"custom_code_dashboard,omitempty"`
}

type ConfigDashboard struct {
	DockerVisibility string `koanf:"docker_visibility" json:"docker_visibility,omitempty"`

	InstallHost string `koanf:"install_host" json:"install_host,omitempty"`
	// AgentTLS controls the transport emitted by Agent installation commands.
	// false intentionally supports trusted private networks and does not provide
	// Dashboard peer authentication; Internet-facing control planes must use
	// verified TLS. Changing this compatibility default belongs in the installer
	// migration path, not in the gRPC task authorization model.
	AgentTLS bool `koanf:"tls" json:"tls,omitempty"`

	// DashboardHost 是 dashboard 对外访问的主机名，用于 OAuth2 回调、MCP 文件地址及 NAT 域名保护。
	// 它与 InstallHost（agent 连接用主机名）解耦：两者可以是不同域名。
	// 为空时，OAuth2 回调放行请求 Host（信任请求头），不做强制重写。
	DashboardHost string `koanf:"dashboard_host" json:"dashboard_host,omitempty"`

	WebRealIPHeader   string `koanf:"web_real_ip_header" json:"web_real_ip_header,omitempty"`     // 前端真实IP
	AgentRealIPHeader string `koanf:"agent_real_ip_header" json:"agent_real_ip_header,omitempty"` // Agent真实IP
	UserTemplate      string `koanf:"user_template" json:"user_template,omitempty"`
	AdminTemplate     string `koanf:"admin_template" json:"admin_template,omitempty"`

	EnablePlainIPInNotification bool `koanf:"enable_plain_ip_in_notification" json:"enable_plain_ip_in_notification,omitempty"` // 通知信息IP不打码
	// AllowJWTIPChange disables the IP binding check for browser login sessions.
	// Keep this disabled by default so a stolen JWT remains bound to its issuing IP.
	AllowJWTIPChange bool `koanf:"allow_jwt_ip_change" json:"allow_jwt_ip_change,omitempty"`

	EnableMCP bool `koanf:"enable_mcp" json:"enable_mcp,omitempty"` // 是否启用 MCP 入口（默认关闭；启用前请审视 PAT scope/whitelist）

	// GHSA-x6fg-52vr-hj4w：反代部署下 dashboard 的对外域名进程自身看不到，
	// InstallHost/ListenHost 无法覆盖。运维在此用逗号分隔声明这些对外 host，
	// 成员便无法注册与之冲突的 NAT 域名抢占路由。
	ReservedHosts string `koanf:"reserved_hosts" json:"reserved_hosts,omitempty"`

	// IP变更提醒
	EnableIPChangeNotification  bool   `koanf:"enable_ip_change_notification" json:"enable_ip_change_notification,omitempty"`
	IPChangeNotificationGroupID uint64 `koanf:"ip_change_notification_group_id" json:"ip_change_notification_group_id"`
	Cover                       uint8  `koanf:"cover" json:"cover"`                                               // 覆盖范围（0:提醒未被 IgnoredIPNotification 包含的所有服务器; 1:仅提醒被 IgnoredIPNotification 包含的服务器;）
	IgnoredIPNotification       string `koanf:"ignored_ip_notification" json:"ignored_ip_notification,omitempty"` // 特定服务器IP（多个服务器用逗号分隔）

	DNSServers string `koanf:"dns_servers" json:"dns_servers,omitempty"`

	// OnlineStatsDays 设备在线时间段统计的保留与查询窗口（天）。
	// 取值范围 [MinOnlineStatsDays, MaxOnlineStatsDays]，默认 DefaultOnlineStatsDays。
	OnlineStatsDays int `koanf:"online_stats_days" json:"online_stats_days,omitempty"`
}

type Config struct {
	ConfigForGuests
	ConfigDashboard

	AvgPingCount int `koanf:"avg_ping_count" json:"avg_ping_count,omitempty"`

	// AgentUpdateRepositories lists additional GitHub owner/repo pairs allowed
	// for dashboard delivery. Only the official sources are enabled by default.
	AgentUpdateRepositories []string `koanf:"agent_update_repositories" json:"agent_update_repositories,omitempty"`

	NATMemberDomains []string `koanf:"nat_member_domains" json:"nat_member_domains,omitempty"`

	Debug          bool   `koanf:"debug" json:"debug,omitempty"`           // debug模式开关
	Location       string `koanf:"location" json:"location,omitempty"`     // 时区，默认为 Asia/Shanghai
	ForceAuth      bool   `koanf:"force_auth" json:"force_auth,omitempty"` // 强制要求认证
	AgentSecretKey string `koanf:"agent_secret_key" json:"agent_secret_key,omitempty"`
	JWTTimeout     int    `koanf:"jwt_timeout" json:"jwt_timeout,omitempty"` // JWT token过期时间（小时）

	JWTSecretKey                   string `koanf:"jwt_secret_key" json:"-" yaml:"-"`
	JWTSecretKeyLastRotatedVersion string `koanf:"jwt_secret_key_last_rotated_version" json:"jwt_secret_key_last_rotated_version,omitempty"`
	ListenPort                     uint16 `koanf:"listen_port" json:"listen_port,omitempty"`
	ListenHost                     string `koanf:"listen_host" json:"listen_host,omitempty"`
	// ServiceHistoryRetentionDays configures daily automatic deletion of old
	// SQLite service_histories rows. 0 disables it (the default); enabled
	// values are in [AutoHistoryRetentionMinDays, HistoryCleanupMaxRetentionDays].
	ServiceHistoryRetentionDays int `koanf:"service_history_retention_days" json:"service_history_retention_days,omitempty"`

	jwtSecretFromEnv  bool `koanf:"-" json:"-" yaml:"-"`
	jwtSecretFromYAML bool `koanf:"-" json:"-" yaml:"-"`

	// mcpEnabled：EnableMCP 的并发安全镜像，kill switch 跨 goroutine 读写走
	// MCPEnabled()/SetMCPEnabled()。放外层 Config 而非 ConfigDashboard，避免
	// SettingResponse 按值拷贝 ConfigDashboard 触发 copylocks。
	mcpEnabled atomic.Bool `koanf:"-" json:"-" yaml:"-"`

	// jwtIPChangeAllowed mirrors AllowJWTIPChange for concurrent authentication
	// and setting updates. Keep atomic fields outside ConfigDashboard.
	jwtIPChangeAllowed atomic.Bool `koanf:"-" json:"-" yaml:"-"`

	// serviceHistoryRetentionDays mirrors the persisted
	// ServiceHistoryRetentionDays for concurrent reads from GET
	// /database/usage and the automatic cleanup. Only
	// SaveAutoHistoryRetentionDays changes it, after writing the file, so
	// neither the cleanup nor another save ever sees a value whose save has
	// not succeeded. Keep atomic fields and mutexes outside ConfigDashboard.
	serviceHistoryRetentionDays atomic.Int64 `koanf:"-" json:"-" yaml:"-"`
	// saveMu is the config write lock: every path that changes settings and
	// persists them holds it, so no save marshals fields another request is
	// still writing (WithWriteLock, save, SaveAutoHistoryRetentionDays).
	saveMu sync.RWMutex `koanf:"-" json:"-" yaml:"-"`

	// oauth2 配置
	Oauth2 map[string]*Oauth2Config `koanf:"oauth2" json:"oauth2,omitempty"`

	// HTTPS 配置
	HTTPS HTTPSConf `koanf:"https" json:"https"`

	// TSDB 配置
	TSDB TSDBConf `koanf:"tsdb" json:"tsdb"`

	// 内存配置
	Memory MemoryConf `koanf:"memory" json:"memory"`

	// Agent task queue capacities, see AgentTaskQueueConf.
	AgentTaskQueue AgentTaskQueueConf `koanf:"agent_task_queue" json:"agent_task_queue"`

	k        *koanf.Koanf `json:"-"`
	filePath string       `json:"-"`

	// envKeys holds the top-level settings supplied by NZ_* variables, in the
	// underscore-free spelling of the environment. save() consults it.
	envKeys map[string]any `json:"-"`
}

func (c *Config) HasFilePath() bool {
	return c != nil && c.filePath != ""
}

type HTTPSConf struct {
	InsecureTLS bool   `koanf:"insecure_tls" json:"insecure_tls,omitempty"`
	ListenPort  uint16 `koanf:"listen_port" json:"listen_port,omitempty"`
	TLSCertPath string `koanf:"tls_cert_path" json:"tls_cert_path,omitempty"`
	TLSKeyPath  string `koanf:"tls_key_path" json:"tls_key_path,omitempty"`
}

// TSDBConf TSDB 配置
type TSDBConf struct {
	DataPath                 string  `koanf:"data_path" json:"data_path,omitempty"`
	RetentionDays            uint16  `koanf:"retention_days" json:"retention_days,omitempty"`
	MinFreeDiskSpaceGB       float64 `koanf:"min_free_disk_space_gb" json:"min_free_disk_space_gb,omitempty"`
	MaxMemoryMB              int64   `koanf:"max_memory_mb" json:"max_memory_mb,omitempty"`
	WriteBufferSize          int     `koanf:"write_buffer_size" json:"write_buffer_size,omitempty"`
	WriteBufferFlushInterval int     `koanf:"write_buffer_flush_interval" json:"write_buffer_flush_interval,omitempty"`
}

// MemoryConf 内存配置
type MemoryConf struct {
	// GoMemLimitMB Go 运行时内存限制(MB)，0 表示不限制
	GoMemLimitMB int64 `koanf:"go_mem_limit_mb" json:"go_mem_limit_mb,omitempty"`
}

// Read 读取配置文件并应用
func (c *Config) Read(path string, frontendTemplates []FrontendTemplate) error {
	c.k = koanf.New(".")
	c.filePath = path

	err := c.k.Load(env.Provider("NZ_", ".", func(s string) string {
		return strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(s, "NZ_")), "_", ".")
	}), nil)
	if err != nil {
		return err
	}
	c.envKeys = c.k.Raw()

	if _, err := os.Stat(path); err == nil {
		c.restrictFileMode()
		err = c.k.Load(file.Provider(path), new(utils.KubeYAML), koanf.WithMergeFunc(mergeDedup))
		if err != nil {
			return err
		}
	}

	if err := validateAgentTaskQueueRaw(c.k.Raw()); err != nil {
		return err
	}
	err = c.k.UnmarshalWithConf("", c, koanfConf(c))
	if err != nil {
		return err
	}
	if err := c.AgentTaskQueue.Validate(); err != nil {
		return err
	}

	if c.ListenPort == 0 {
		c.ListenPort = 8008
	}
	if c.Language == "" {
		c.Language = "en_US"
	}
	if c.Location == "" {
		c.Location = "Asia/Shanghai"
	}
	var userTemplateValid, adminTemplateValid bool
	for _, v := range frontendTemplates {
		if !userTemplateValid && v.Path == c.UserTemplate && !v.IsAdmin {
			userTemplateValid = true
		}
		if !adminTemplateValid && v.Path == c.AdminTemplate && v.IsAdmin {
			adminTemplateValid = true
		}
		if userTemplateValid && adminTemplateValid {
			break
		}
	}
	if c.UserTemplate == "" || !userTemplateValid {
		c.UserTemplate = "user-dist"
	}
	if c.AdminTemplate == "" || !adminTemplateValid {
		c.AdminTemplate = "admin-dist"
	}
	if c.AvgPingCount == 0 {
		c.AvgPingCount = 2
	}
	if c.Cover == 0 {
		c.Cover = 1
	}
	if envSecret := os.Getenv(JWTSecretEnvKey); envSecret != "" {
		c.JWTSecretKey = envSecret
		c.jwtSecretFromEnv = true
	} else if c.JWTSecretKey != "" {
		c.jwtSecretFromYAML = true
		log.Printf("NEZHA>> jwt_secret_key loaded from config.yaml; recommend injecting via env %s to keep it off disk", JWTSecretEnvKey)
	}

	if c.JWTSecretKey == "" {
		generated, err := utils.GenerateRandomString(1024)
		if err != nil {
			return err
		}
		c.JWTSecretKey = generated
		c.jwtSecretFromYAML = true
		log.Printf("NEZHA>> generated new jwt_secret_key; wrote to config.yaml. For production, inject via env %s and remove the field from config.yaml.", JWTSecretEnvKey)
		if err := c.patchYAMLField("jwt_secret_key", generated); err != nil {
			return err
		}
	}

	// Add JWTTimeout default check
	if c.JWTTimeout == 0 {
		c.JWTTimeout = 1
	}

	if c.OnlineStatsDays == 0 {
		c.OnlineStatsDays = DefaultOnlineStatsDays
	} else if c.OnlineStatsDays < MinOnlineStatsDays || c.OnlineStatsDays > MaxOnlineStatsDays {
		log.Printf("NEZHA>> online_stats_days %d out of range [%d, %d], reset to %d", c.OnlineStatsDays, MinOnlineStatsDays, MaxOnlineStatsDays, DefaultOnlineStatsDays)
		c.OnlineStatsDays = DefaultOnlineStatsDays
	}

	if c.ServiceHistoryRetentionDays != 0 && !ValidAutoHistoryRetentionDays(c.ServiceHistoryRetentionDays) {
		log.Printf("NEZHA>> service_history_retention_days %d out of range (0 or %d-%d), disabling automatic service history cleanup",
			c.ServiceHistoryRetentionDays, AutoHistoryRetentionMinDays, HistoryCleanupMaxRetentionDays)
		c.ServiceHistoryRetentionDays = 0
	}

	// Mirrors must be loaded before the first-start Save below, which
	// persists them; otherwise it would overwrite loaded settings.
	c.jwtIPChangeAllowed.Store(c.AllowJWTIPChange)
	c.mcpEnabled.Store(c.EnableMCP)
	c.serviceHistoryRetentionDays.Store(int64(c.ServiceHistoryRetentionDays))

	if c.AgentSecretKey == "" {
		c.AgentSecretKey, err = utils.GenerateRandomString(32)
		if err != nil {
			return err
		}
		if err = c.Save(); err != nil {
			return err
		}
	}

	return nil
}

// MCPEnabled 并发安全地读取 MCP kill switch 状态。
func (c *Config) MCPEnabled() bool {
	return c.mcpEnabled.Load()
}

// SetMCPEnabled 并发安全地更新 MCP kill switch 状态。只写 atomic 镜像，不直接
// 写 EnableMCP 明文字段——后者会与 listConfig 的 *singleton.Conf 整体拷贝读发生
// 数据竞争。持久化由 save() 在 marshal 前从 atomic 同步明文字段完成。
func (c *Config) SetMCPEnabled(v bool) {
	c.mcpEnabled.Store(v)
}

// JWTIPChangeAllowed reports whether JWT sessions may change IP concurrently.
func (c *Config) JWTIPChangeAllowed() bool {
	return c.jwtIPChangeAllowed.Load()
}

// SetJWTIPChangeAllowed updates only the atomic mirror. save() synchronizes
// the public field for persistence; authentication must use the accessor.
func (c *Config) SetJWTIPChangeAllowed(v bool) {
	c.jwtIPChangeAllowed.Store(v)
}

// AutoHistoryRetentionDays reports the automatic SQLite service history
// retention in days (0 means disabled): the value loaded from the config file
// or last saved by SaveAutoHistoryRetentionDays.
func (c *Config) AutoHistoryRetentionDays() int {
	return int(c.serviceHistoryRetentionDays.Load())
}

// SetAutoHistoryRetentionDays sets the retention in memory only; the next
// save persists it. Production code changes it with
// SaveAutoHistoryRetentionDays instead.
func (c *Config) SetAutoHistoryRetentionDays(days int) {
	c.serviceHistoryRetentionDays.Store(int64(days))
}

// SaveAutoHistoryRetentionDays writes the config file with days as the
// automatic service history retention and makes it the current value only
// once the file is written. On failure nothing changes: the current value,
// and what any other save writes, stay the previous retention.
func (c *Config) SaveAutoHistoryRetentionDays(days int) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	if err := c.saveLocked(days); err != nil {
		c.ServiceHistoryRetentionDays = c.AutoHistoryRetentionDays()
		return err
	}
	c.serviceHistoryRetentionDays.Store(int64(days))
	return nil
}

// Save 保存配置文件
func (c *Config) Save() error {
	return c.save()
}

// PlainIPInNotification reads the IP visibility setting under the same lock
// as a dashboard settings update.
func (c *Config) PlainIPInNotification() bool {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	return c.EnablePlainIPInNotification
}

// WithReadLock observes one committed settings snapshot. Take this lock
// before the more specific settings locks, just like WithWriteLock.
func (c *Config) WithReadLock(read func()) {
	c.saveMu.RLock()
	defer c.saveMu.RUnlock()
	read()
}

// WithWriteLock runs mutate while holding the config write lock, for a
// handler that assigns several settings and then persists them: a save from
// another request (PUT /database/history-retention, the MCP kill switch)
// would otherwise marshal the half-applied fields. mutate must persist with
// the save it is given — Save would deadlock on the same lock. The write lock
// is taken before any other settings lock (singleton.ConfigClass).
func (c *Config) WithWriteLock(mutate func(save func() error) error) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	return mutate(func() error { return c.saveLocked(c.AutoHistoryRetentionDays()) })
}

func (c *Config) RotateJWTSecretKeyIfNeeded(currentVersion string) (bool, error) {
	if c.jwtSecretFromEnv {
		return false, nil
	}

	currentVersion = strings.TrimSpace(currentVersion)
	if compareVersion(currentVersion, JWTSecretKeyRotationBaselineVersion) < 0 {
		return false, nil
	}

	initialMarker := c.JWTSecretKeyLastRotatedVersion
	shouldRotate := c.JWTSecretKeyLastRotatedVersion == "" || compareVersion(c.JWTSecretKeyLastRotatedVersion, JWTSecretKeyRotationBaselineVersion) < 0
	if shouldRotate {
		secret, err := utils.GenerateRandomString(1024)
		if err != nil {
			return false, err
		}
		c.JWTSecretKey = secret
	}

	c.JWTSecretKeyLastRotatedVersion = currentVersion

	if !shouldRotate && c.JWTSecretKeyLastRotatedVersion == initialMarker {
		return false, nil
	}
	if shouldRotate {
		if err := c.patchYAMLField("jwt_secret_key", c.JWTSecretKey); err != nil {
			return false, err
		}
	}
	if err := c.patchYAMLField("jwt_secret_key_last_rotated_version", c.JWTSecretKeyLastRotatedVersion); err != nil {
		return false, err
	}
	return shouldRotate, nil
}

func (c *Config) patchYAMLField(key string, value any) error {
	dir := filepath.Dir(c.filePath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}

	raw := map[string]any{}
	if data, err := os.ReadFile(c.filePath); err == nil {
		if len(data) > 0 {
			if err := yaml.Unmarshal(data, &raw); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	raw[key] = value

	out, err := yaml.Marshal(raw)
	if err != nil {
		return err
	}
	c.restrictFileMode()
	return writeFileAtomic(c.filePath, out)
}

// restrictFileMode drops group/other access from an existing config file.
// The 0600 given to os.WriteFile only applies when it creates the file, so a
// config.yaml that was there before (seeded by an installer, bind-mounted,
// written by an older version) would otherwise keep its mode while holding
// jwt_secret_key and agent_secret_key. Failure is not fatal: the file may be
// on a read-only mount or owned by another user.
func (c *Config) restrictFileMode() {
	if err := utils.RestrictFileToOwner(c.filePath); err != nil && !os.IsNotExist(err) {
		log.Printf("NEZHA>> config file %s may be readable by other users: %v", c.filePath, err)
	}
}

func (c *Config) save() error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	return c.saveLocked(c.AutoHistoryRetentionDays())
}

// saveLocked writes the config file with retentionDays as
// service_history_retention_days. The caller holds saveMu.
func (c *Config) saveLocked(retentionDays int) error {
	c.EnableMCP = c.mcpEnabled.Load()
	c.AllowJWTIPChange = c.jwtIPChangeAllowed.Load()
	c.ServiceHistoryRetentionDays = retentionDays
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	var persisted map[string]any
	if err := yaml.Unmarshal(data, &persisted); err != nil {
		return err
	}
	// omitempty drops a setting that was switched off or cleared, but on the
	// next start config.yaml overrides an NZ_* variable only for the keys it
	// contains. Write such a setting explicitly, or the environment would
	// silently undo a saved revocation (MCP kill switch, member NAT domains, ...).
	for key, empty := range omitemptySettings(reflect.TypeFor[Config](), map[string]any{}) {
		if _, saved := persisted[key]; saved {
			continue
		}
		if _, fromEnv := c.envKeys[strings.ReplaceAll(key, "_", "")]; fromEnv {
			persisted[key] = empty
		}
	}
	// Public JSON must omit the signing key, but file-backed keys must survive Save.
	if !c.jwtSecretFromEnv && c.JWTSecretKey != "" {
		persisted["jwt_secret_key"] = c.JWTSecretKey
	}
	data, err = yaml.Marshal(persisted)
	if err != nil {
		return err
	}
	return c.write(data)
}

// omitemptySettings collects the empty value of every top-level setting that
// marshalling leaves out of config.yaml while it is empty, by its file key.
func omitemptySettings(t reflect.Type, settings map[string]any) map[string]any {
	for i := range t.NumField() {
		field := t.Field(i)
		if field.Anonymous {
			omitemptySettings(field.Type, settings)
			continue
		}
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" || name == "-" || !strings.Contains(options, "omitempty") {
			continue
		}
		empty := reflect.Zero(field.Type)
		if field.Type.Kind() == reflect.Slice {
			empty = reflect.MakeSlice(field.Type, 0, 0) // "[]" rather than "null"
		}
		settings[name] = empty.Interface()
	}
	return settings
}

func (c *Config) write(data []byte) error {
	dir := filepath.Dir(c.filePath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}

	c.restrictFileMode()
	return writeFileAtomic(c.filePath, data)
}

// writeFileAtomic replaces path through a temporary file in the same directory.
// os.WriteFile truncates before it writes: a write that fails half-way (full
// disk, crash) would leave a cut config.yaml, and the next start would silently
// fill every lost key (listen_host, force_auth, https, ...) with its default.
func writeFileAtomic(path string, data []byte) error {
	// Replace the file a symlink points to, not the symlink itself.
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*") // created 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		if err = os.Rename(tmp.Name(), path); err == nil {
			return nil
		}
		// A bind-mounted single file is a mount point and cannot be renamed over;
		// it can only be rewritten in place.
		if errors.Is(err, syscall.EBUSY) {
			err = os.WriteFile(path, data, 0600)
		}
	}
	_ = os.Remove(tmp.Name())
	return err
}

func compareVersion(left, right string) int {
	leftParts, leftOK := parseVersion(left)
	rightParts, rightOK := parseVersion(right)
	if !leftOK || !rightOK {
		return -1
	}
	for i := range leftParts {
		if leftParts[i] < rightParts[i] {
			return -1
		}
		if leftParts[i] > rightParts[i] {
			return 1
		}
	}
	return 0
}

func parseVersion(version string) ([3]int, bool) {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var parsed [3]int
	for i, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil {
			return [3]int{}, false
		}
		parsed[i] = value
	}
	return parsed, true
}

func koanfConf(c any) koanf.UnmarshalConf {
	return koanf.UnmarshalConf{
		DecoderConfig: &mapstructure.DecoderConfig{
			DecodeHook: mapstructure.ComposeDecodeHookFunc(
				mapstructure.StringToTimeDurationHookFunc(),
				utils.TextUnmarshalerHookFunc()),
			Metadata:         nil,
			Result:           c,
			WeaklyTypedInput: true,
			MatchName: func(mapKey, fieldName string) bool {
				return strings.EqualFold(mapKey, fieldName) ||
					strings.EqualFold(mapKey, strings.ReplaceAll(fieldName, "_", ""))
			},
			Squash: true,
		},
	}
}

func mergeDedup(src, dst map[string]any) error {
	for key := range src {
		if strings.IndexByte(key, '_') == -1 {
			continue
		}

		oldKey := strings.ReplaceAll(key, "_", "")
		if _, ok := dst[oldKey]; ok {
			src[oldKey] = src[key]
			delete(src, key)
		}
	}

	kmaps.Merge(src, dst)
	return nil
}
