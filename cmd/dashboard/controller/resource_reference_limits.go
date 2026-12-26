package controller

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/net/idna"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// 写入侧的资源引用规范化与上限（GHSA-8fgr-wx8p-v6q7）。
//
// 低权限成员曾可以用以下方式把落库 JSON 撑到任意大小：
//   - 值为 false 的 skip_servers / rule.ignore 条目（权限校验只看 true）
//   - 重复的 ddns_profiles / trigger task / cron servers ID（存在性校验不去重）
//   - 不存在的 server / cron ID（通用 class.CheckPermission 跳过缺失 ID）
//   - 完全未校验的 override_ddns_domains、无数量上限的 domains / rules
//
// 规范化必须发生在权限校验之前，后续校验与落库都基于规范化后的集合，
// 这样集合大小被真实对象数量约束，而不是被请求体大小约束。

const (
	// restAPIRequestMaxBodyBytes 是 /api/v1 下所有请求体的上限。最大的合法
	// 请求是管理员的自定义代码设置，远小于该值。
	restAPIRequestMaxBodyBytes = 1 << 20
	// maxDomainsPerDDNSProfile 同时约束 DDNS profile 的 domains 与 server 的
	// 单个 profile 覆盖域名列表；每个域名都会触发一次外部 DNS 更新。
	maxDomainsPerDDNSProfile = 256
	// maxRulesPerAlertRule 约束单条告警的子规则数；每个上报样本都会为每条
	// 子规则保存一份数据并逐条求值。
	maxRulesPerAlertRule = 64
)

// restRequestBodyReadTimeout bounds reading an /api/v1 request body.
var restRequestBodyReadTimeout = 60 * time.Second

// restRequestBodyLimitMiddleware limits the request body and reads it
// completely before the next middlewares run. It must be mounted on the
// /api/v1 group, ahead of authentication.
//
// Reading the body here is what makes authentication see the request as a
// whole: the credential (PAT or JWT session) used to be checked when the
// request head arrived, while the handler read the body later. A client
// could send the head, hold the body back across a password change that
// revoked its token, and still have the request executed.
func restRequestBodyLimitMiddleware(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil && c.Request.Body != http.NoBody {
			// The restore upload carries a whole backup file; it streams the
			// body to disk with its own limit instead of binding it, so it
			// cannot be buffered here. It only accepts administrators' login
			// sessions (no API tokens), and applying a restore re-verifies the
			// administrator.
			if c.Request.Method == http.MethodPost && c.FullPath() == backupUploadPath {
				c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, backupUploadBodyLimit())
				c.Next()
				return
			}
			// The dashboard clears the connection read deadline once the head
			// is read (long-lived streams share the port), so bound this read
			// itself: a client must not hold the connection, and the buffered
			// body, open forever. Normal bodies are small JSON documents.
			// Writers without deadline support (tests) simply read without one.
			deadline := http.NewResponseController(c.Writer)
			_ = deadline.SetReadDeadline(time.Now().Add(restRequestBodyReadTimeout))
			body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes))
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, os.ErrDeadlineExceeded) {
					status = http.StatusRequestTimeout
				}
				// The rest of the body was not read. Close the connection after
				// the reply: otherwise the server first tries to drain the body
				// to reuse the connection and, with a client that stopped
				// sending, never writes this reply at all.
				c.Header("Connection", "close")
				c.AbortWithStatusJSON(status, model.CommonResponse[any]{Error: err.Error()})
				return
			}
			_ = deadline.SetReadDeadline(time.Time{})
			c.Request.Body = io.NopCloser(bytes.NewReader(body))
		}
		c.Next()
	}
}

// Check ownership before other form validation so unknown and foreign IDs
// always follow the same path. An edit can discard a previously stored
// reference after deletion or transfer. Admins can prune unknown allow-list IDs.
func keepServerReference(c *gin.Context, id uint64, stored, denyList bool) (bool, error) {
	if server, ok := singleton.ServerShared.Get(id); ok && server != nil && server.Common.HasPermission(c) {
		return true, nil
	}
	if stored || (!denyList && callerIsAdmin(c)) {
		return false, nil
	}
	return false, singleton.Localizer.ErrorT("permission denied")
}

// existingCronIDs 去重并丢弃不存在的 cron：SendTriggerTasks 本就跳过缺失 ID。
func existingCronIDs(ids []uint64) []uint64 {
	ids = model.UniqueIDs(ids)
	if ids == nil {
		return nil
	}
	existing := make([]uint64, 0, len(ids))
	for _, id := range ids {
		if cr, ok := singleton.CronShared.Get(id); ok && cr != nil {
			existing = append(existing, id)
		}
	}
	return existing
}

// normalizeDDNSDomains 做 IDN→ASCII、去重并限制数量。
func normalizeDDNSDomains(domains []string) ([]string, error) {
	if len(domains) > maxDomainsPerDDNSProfile {
		return nil, singleton.Localizer.ErrorT("too many domains, at most %d", maxDomainsPerDDNSProfile)
	}
	if domains == nil {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(domains))
	normalized := make([]string, 0, len(domains))
	for _, domain := range domains {
		ascii, err := idna.Lookup.ToASCII(domain)
		if err != nil {
			return nil, singleton.Localizer.ErrorT("error parsing %s: %v", domain, err)
		}
		if _, ok := seen[ascii]; ok {
			continue
		}
		seen[ascii] = struct{}{}
		normalized = append(normalized, ascii)
	}
	return normalized, nil
}

// normalizeOverrideDDNSDomains 只保留已绑定 profile 的覆盖域名，并按 profile
// 域名同样的规则校验。此前该字段完全未校验，绕过了 createDDNS 的 IDN 校验。
func normalizeOverrideDDNSDomains(overrides map[uint64][]string, profiles []uint64) (map[uint64][]string, error) {
	pruned := model.PruneOverrideDDNSDomains(overrides, profiles)
	for id, domains := range pruned {
		normalized, err := normalizeDDNSDomains(domains)
		if err != nil {
			return nil, err
		}
		pruned[id] = normalized
	}
	return pruned, nil
}

func normalizeServiceReferences(c *gin.Context, m *model.Service, stored map[uint64]bool) error {
	m.SkipServers = model.EnabledIDSet(m.SkipServers)
	for id := range m.SkipServers {
		keep, err := keepServerReference(c, id, stored[id], m.Cover == model.ServiceCoverAll)
		if err != nil {
			return err
		}
		if !keep {
			delete(m.SkipServers, id)
		}
	}
	m.FailTriggerTasks = existingCronIDs(m.FailTriggerTasks)
	m.RecoverTriggerTasks = existingCronIDs(m.RecoverTriggerTasks)
	return nil
}

func normalizeAlertRuleReferences(c *gin.Context, r *model.AlertRule) error {
	if len(r.Rules) > maxRulesPerAlertRule {
		return singleton.Localizer.ErrorT("too many rules, at most %d", maxRulesPerAlertRule)
	}
	for _, rule := range r.Rules {
		if rule != nil && rule.Ignore != nil {
			// Drop foreign and missing IDs alike. A CoverAll exclusion can
			// legitimately name an owned server outside the PAT whitelist.
			rule.Ignore = model.EnabledIDSet(rule.Ignore)
			for id := range rule.Ignore {
				server, ok := singleton.ServerShared.Get(id)
				if !ok || server == nil || !server.Common.HasPermission(c) {
					delete(rule.Ignore, id)
				}
			}
		}
	}
	r.FailTriggerTasks = existingCronIDs(r.FailTriggerTasks)
	r.RecoverTriggerTasks = existingCronIDs(r.RecoverTriggerTasks)
	return nil
}

func normalizeCronServers(c *gin.Context, form *model.CronForm, stored []uint64) error {
	previous := make(map[uint64]bool, len(stored))
	for _, id := range stored {
		previous[id] = true
	}
	unique := model.UniqueIDs(form.Servers)
	form.Servers = unique[:0]
	for _, id := range unique {
		keep, err := keepServerReference(c, id, previous[id], form.Cover == model.CronCoverAll)
		if err != nil {
			return err
		}
		if keep {
			form.Servers = append(form.Servers, id)
		}
	}
	return nil
}
