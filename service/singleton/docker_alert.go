package singleton

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nezhahq/nezha/model"
	"gorm.io/gorm"
)

type dockerWatchKey struct {
	rule, server uint64
	name         string
}
type dockerWatch struct {
	rule                         *model.AlertRule
	owner                        uint64
	dirty, stored                bool
	epoch, loss, revision        uint64
	id, session, notifiedID      string
	since, last, coverage, retry time.Time
	backoff                      time.Duration
	active                       bool
	receipts                     map[uint64]dockerReceipt
	partial                      bool
	incident                     uint64
	incidentStart                time.Time // Observed locally. Never reconstruct a duration after a restart.
	cancel                       context.CancelFunc
	sending                      bool
}
type dockerMonitor struct {
	mu          sync.Mutex
	db          *gorm.DB
	removed     []model.DockerAlertState
	watches     map[dockerWatchKey]*dockerWatch
	slots       chan struct{}
	serial      uint64
	nextWarning time.Time
	skipped     atomic.Pointer[map[uint64]int]
}

const dockerWatchLimit = 4096

type dockerCoverage struct {
	limited, skipped int
}

var dockerBusy atomic.Bool
var dockerAlerts dockerMonitor

func DockerAlertSkipped(serverID uint64) int {
	if counts := dockerAlerts.skipped.Load(); counts != nil {
		return (*counts)[serverID]
	}
	return 0
}

// Share the native cadence. Never hold rule or server locks across scans or HTTP.
func scheduleDockerAlerts() {
	if Conf == nil || !dockerBusy.CompareAndSwap(false, true) {
		return
	}
	var rules []*model.AlertRule
	AlertsLock.RLock()
	for _, r := range Alerts {
		if r != nil && r.Enabled() && r.HasDocker() {
			rules = append(rules, r)
		}
	}
	AlertsLock.RUnlock()
	if len(rules) == 0 {
		dockerAlerts.mu.Lock()
		idle := dockerAlerts.watches != nil && len(dockerAlerts.watches) == 0 && len(dockerAlerts.removed) == 0
		dockerAlerts.mu.Unlock()
		if idle {
			dockerBusy.Store(false)
			return
		}
	}
	go func() {
		defer dockerBusy.Store(false)
		dockerAlerts.tick(rules, time.Now())
	}()
}

func dockerObservation(s *model.Server) model.DockerInventory {
	rt := s.RuntimeSnapshot()
	now := time.Now()
	age := now.Sub(rt.LastActive)
	if !rt.Reporting || rt.State == nil || age < 0 || age > model.AlertSampleMaxAge {
		return model.DockerInventory{}
	}
	return s.DockerInventory(now)
}

// Use the same owner / administrator and include / exclude checks as host alerts.
func dockerCovers(a *model.AlertRule, s *model.Server) bool {
	rule := a.Rules[0]
	if rule.Ignore[s.ID] != (rule.Cover == model.RuleCoverIgnoreAll) {
		return false
	}
	UserLock.RLock()
	user, ok := UserInfoMap[a.UserID]
	UserLock.RUnlock()
	return ok && (user.Role.IsAdmin() || a.UserID == s.GetUserID())
}

type dockerSample struct {
	server                 *model.Server
	view                   model.DockerInventory
	quiet                  []dockerWatchKey
	demand, free, unlisted int
}

// Deleting servers revises the server list without changing the remaining
// targets. All other edits must start a new observation.
func narrowerDockerScope(old, next *model.AlertRule, hosts map[uint64]*model.Server) bool {
	a, b := old.Rules[0], next.Rules[0]
	if old.Name != next.Name || old.UserID != next.UserID || old.NotificationGroupID != next.NotificationGroupID || old.Enabled() != next.Enabled() ||
		a.Duration != b.Duration || *a.Docker != *b.Docker || b.Cover != a.Cover || len(b.Ignore) >= len(a.Ignore) {
		return false
	}
	for id, selected := range b.Ignore {
		if a.Ignore[id] != selected {
			return false
		}
	}
	if a.Cover == model.RuleCoverAll {
		// Removing an exclusion for a live server expands the scope.
		for id, excluded := range a.Ignore {
			if excluded && !b.Ignore[id] && hosts[id] != nil {
				return false
			}
		}
	}
	return true
}

func matchesDocker(p *model.DockerCondition, r model.DockerContainer) bool {
	return (p.Name == "" || p.Name == r.Name) && (p.Image == "" || p.Image == r.Image)
}

func (s *dockerSample) targets(p *model.DockerCondition) []model.DockerContainer {
	if p.Kind == "engine" {
		return []model.DockerContainer{{}}
	}
	if s.view.Status == "ready" {
		return s.view.Containers
	}
	return nil
}

func (m *dockerMonitor) tick(rules []*model.AlertRule, now time.Time) dockerCoverage {
	m.mu.Lock()
	defer m.mu.Unlock()
	var coverage dockerCoverage
	byID := make(map[uint64]*model.AlertRule, len(rules))
	for _, a := range rules {
		if a.ValidDockerRule() {
			byID[a.ID] = a
		}
	}
	if m.watches == nil {
		if m == &dockerAlerts {
			m.db = DB
		}
		if err := m.restore(byID); err != nil {
			log.Printf("NEZHA>> Cannot load Docker alert state: %v", err)
			return coverage
		}
		m.slots = make(chan struct{}, 4)
	}
	hosts := ServerShared.GetList()
	for k, w := range m.watches {
		server, rule := hosts[k.server], byID[k.rule]
		if server == nil || rule == nil || w.owner != server.GetUserID() || !dockerCovers(rule, server) {
			m.drop(k)
			continue
		}
		if !rule.UpdatedAt.Equal(w.rule.UpdatedAt) {
			if !narrowerDockerScope(w.rule, rule, hosts) {
				m.drop(k)
				continue
			}
			w.dirty = true
		}
		w.rule = rule
	}

	servers := make(map[uint64]*dockerSample)
	var ordered []*dockerSample
	for id, server := range hosts {
		if server == nil {
			continue
		}
		for _, a := range byID {
			if !dockerCovers(a, server) {
				continue
			}
			s := servers[id]
			if s == nil {
				s = &dockerSample{server: server, view: dockerObservation(server)}
				servers[id] = s
				ordered = append(ordered, s)
			}
			p := a.Rules[0].Docker
			for _, row := range s.targets(p) {
				if !matchesDocker(p, row) {
					continue
				}
				k := dockerWatchKey{a.ID, id, row.Name}
				if w := m.watches[k]; w != nil {
					m.visit(s, k, w, row, now)
				} else {
					s.demand++
				}
			}
		}
	}
	// Reserve open incidents and pending faults first. Divide remaining space
	// between servers, lending unused shares to busier servers.
	remaining := dockerWatchLimit
	for k, w := range m.watches {
		s := servers[k.server]
		if s == nil {
			m.drop(k)
			continue
		}
		// Evaluate absence before rebalancing. A baseline that just went
		// missing may be the only evidence of a new fault.
		if !w.last.Equal(now) {
			if s.view.Status == "ready" && w.rule.Rules[0].Docker.Kind != "missing" && !w.active && !w.partial && w.cancel == nil {
				m.drop(k)
				continue
			}
			m.visit(s, k, w, model.DockerContainer{}, now)
			if m.watches[k] == nil {
				continue
			}
		}
		if w.active || w.partial || w.cancel != nil || !w.since.IsZero() {
			remaining--
		} else {
			s.quiet = append(s.quiet, k)
			s.demand++
		}
	}
	slices.SortFunc(ordered, func(a, b *dockerSample) int {
		if a.demand != b.demand {
			return a.demand - b.demand
		}
		return cmp.Compare(a.server.ID, b.server.ID)
	})
	for i, s := range ordered {
		share := min(s.demand, remaining/(len(ordered)-i))
		remaining -= share
		for len(s.quiet) > share {
			k := s.quiet[len(s.quiet)-1]
			// Rows in a complete inventory are counted again by scan below.
			if s.view.Status != "ready" && k.name != "" {
				s.unlisted++
			}
			m.drop(k)
			s.quiet = s.quiet[:len(s.quiet)-1]
		}
		s.free = share - len(s.quiet)
	}
	skipped := make(map[uint64]int)
	for _, s := range ordered {
		c := m.scan(s, rules, byID, now)
		c.skipped += s.unlisted
		coverage.skipped += c.skipped
		coverage.limited += c.limited
		if c.skipped > 0 {
			skipped[s.server.ID] = c.skipped
		}
	}
	m.skipped.Store(&skipped)
	m.flush()
	if coverage.skipped > 0 && !now.Before(m.nextWarning) {
		log.Printf("NEZHA>> Docker alert coverage incomplete: tracked=%d limit=%d affected_rules=%d skipped=%d", len(m.watches), dockerWatchLimit, coverage.limited, coverage.skipped)
		m.nextWarning = now.Add(time.Minute)
	} else if coverage.skipped == 0 && !m.nextWarning.IsZero() {
		log.Printf("NEZHA>> Docker alert capacity available: tracked=%d limit=%d", len(m.watches), dockerWatchLimit)
		m.nextWarning = time.Time{}
	}
	return coverage
}

// Admit one new target per rule per round within this server's budget.
func (m *dockerMonitor) scan(s *dockerSample, rules []*model.AlertRule, byID map[uint64]*model.AlertRule, now time.Time) dockerCoverage {
	var coverage dockerCoverage
	type cursor struct {
		a    *model.AlertRule
		rows []model.DockerContainer
	}
	var queue []cursor
	for _, a := range rules {
		if a != nil && byID[a.ID] == a && dockerCovers(a, s.server) {
			queue = append(queue, cursor{a, s.targets(a.Rules[0].Docker)})
		}
	}
	for len(queue) > 0 {
		next := queue[:0]
		for _, c := range queue {
			skipped := 0
			for len(c.rows) > 0 {
				row := c.rows[0]
				c.rows = c.rows[1:]
				if !matchesDocker(c.a.Rules[0].Docker, row) {
					continue
				}
				k := dockerWatchKey{c.a.ID, s.server.ID, row.Name}
				if m.watches[k] != nil {
					continue
				}
				if s.free == 0 {
					skipped++
					continue
				}
				w := &dockerWatch{rule: c.a, owner: s.server.GetUserID()}
				m.watches[k] = w
				s.free--
				m.visit(s, k, w, row, now)
				if len(c.rows) > 0 {
					next = append(next, c)
				}
				break
			}
			if skipped > 0 {
				coverage.skipped += skipped
				coverage.limited++
			}
		}
		queue = next
	}
	return coverage
}

func (m *dockerMonitor) visit(s *dockerSample, k dockerWatchKey, w *dockerWatch, r model.DockerContainer, now time.Time) {
	if paused, deleted := pausedDocker(s.server.ID, k.name, now); k.name != "" && paused {
		if deleted {
			m.drop(k)
		} else {
			if w.cancel != nil {
				w.cancel()
			}
			w.last = now
			w.since = time.Time{}
			w.coverage = time.Time{}
		}
		return
	}
	if w.rule.Rules[0].Docker.Kind == "missing" {
		r.AlertRevision = s.view.LastSeenSeq(k.name, w.rule.Rules[0].Docker.Image)
	}
	known, bad := w.observe(w.rule.Rules[0], s.view, r, now)
	m.transition(k, w, s.server, known, bad, now)
}

// Unknown resets continuity without resolving an incident. Disappearance is
// measured only after a positive match, and only against complete inventories.
func (w *dockerWatch) observe(rule *model.Rule, v model.DockerInventory, r model.DockerContainer, now time.Time) (bool, bool) {
	p := rule.Docker
	ready := v.Status == "ready"
	gap := w.session != v.Session || now.Before(w.last) || now.Sub(w.last) > 2*model.AlertSampleInterval
	// A healthy report followed by failure can arrive entirely between ticks.
	revision := r.AlertRevision
	switch p.Kind {
	case "engine":
		revision = v.EngineRevision
	case "restart":
		revision = 0
	}
	if revision != w.revision && (p.Kind != "missing" || revision != 0) {
		w.since = time.Time{}
		w.revision = revision
	}
	if w.epoch != v.EventEpoch || w.loss != v.EventLoss {
		w.coverage = time.Time{}
		w.epoch = v.EventEpoch
		w.loss = v.EventLoss
	}
	w.last, w.session = now, v.Session
	if r.ID != "" && w.id != r.ID {
		gap = true
		w.id = r.ID
		w.dirty = true
	}
	if gap {
		w.since = time.Time{}
		w.coverage = time.Time{}
	}
	known, bad := false, false
	if p.Kind == "engine" {
		bad = v.Status == "error" && v.EngineDown
		known = ready || bad
	} else if ready {
		running := r.State == "running"
		switch p.Kind {
		case "missing":
			known = w.id != ""
			bad = r.ID == ""
		case "stopped":
			bad = r.Crash && (r.State == "dead" || r.State == "exited")
			known = running || bad
		case "unhealthy":
			known = running && (r.Health == "healthy" || r.Health == "unhealthy")
			bad = r.Health == "unhealthy"
		case "restart":
			if v.EventEpoch != 0 && !v.Polling && (running || r.State == "restarting" || r.State == "exited") {
				if w.coverage.IsZero() {
					w.coverage = now
				}
				count, ok := restartCount(r.Restarts, v.AgentTime(now), int64(rule.Duration))
				if ok {
					bad = count >= p.Count
					known = bad || running && now.Sub(w.coverage) >= time.Duration(rule.Duration)*time.Second
				} else {
					w.coverage = time.Time{}
				}
			} else {
				w.coverage = time.Time{}
			}
		}
	} else {
		w.coverage = time.Time{}
	}
	if !known || !bad {
		w.since = time.Time{}
		return known, false
	}
	if w.since.IsZero() {
		w.since = now
	}
	return p.Kind == "restart" || now.Sub(w.since) >= time.Duration(rule.Duration)*time.Second, true
}

func restartCount(raw string, now, window int64) (int, bool) {
	times := strings.Fields(raw)
	if len(times) > 16 {
		return 0, false
	}
	count := 0
	for _, x := range times {
		t, err := strconv.ParseInt(x, 10, 64)
		if err != nil || t <= 0 || t > now+10 {
			return 0, false
		}
		if t > now-window {
			count++
		}
	}
	return count, true
}

// One delivery owns the ledger until completion under the monitor lock.
// Keep only current group members and never retain webhook configuration.
type dockerReceipt struct {
	Revision  time.Time
	Container string
}

type dockerDelivery struct {
	container string
	recovery  func(string) string
	alert     bool
	receipts  map[uint64]dockerReceipt
	guard     func() bool
	monitor   *dockerMonitor
	ack       func()
}

type dockerDeliveryKey struct{}

func dockerDeliveryFrom(ctx context.Context) dockerDelivery {
	d, _ := ctx.Value(dockerDeliveryKey{}).(dockerDelivery)
	return d
}

func (d dockerDelivery) prune(recipients map[uint64]*model.Notification) {
	if d.monitor != nil {
		d.monitor.mu.Lock()
		defer d.monitor.mu.Unlock()
	}
	for id, receipt := range d.receipts {
		if n := recipients[id]; n == nil || !receipt.Revision.Equal(n.UpdatedAt) {
			delete(d.receipts, id)
		}
	}
}

func (d dockerDelivery) wanted(n *model.Notification) bool {
	receipt, seen := d.receipts[n.ID]
	return d.guard == nil || d.alert != (seen && receipt.Revision.Equal(n.UpdatedAt))
}

func (d dockerDelivery) delivered(n *model.Notification) {
	if d.guard == nil {
		return
	}
	if d.monitor != nil {
		d.monitor.mu.Lock()
		defer d.monitor.mu.Unlock()
	}
	if d.alert {
		d.receipts[n.ID] = dockerReceipt{n.UpdatedAt, d.container}
	} else {
		delete(d.receipts, n.ID)
	}
	if d.ack != nil {
		d.ack()
	}
}

func (d dockerDelivery) allowed() bool {
	return d.guard == nil || d.guard()
}

func (w *dockerWatch) complete(ok bool, now time.Time) {
	w.cancel()
	w.cancel = nil
	w.dirty = true
	w.partial = !ok && len(w.receipts) > 0
	if ok {
		w.active = w.sending
		w.backoff = 0
		w.retry = time.Time{}
		if !w.active {
			w.incident = 0
			w.notifiedID = ""
			w.receipts = nil
		}
	} else {
		w.backoff = notificationRetryDelay(w.backoff)
		w.retry = now.Add(w.backoff)
	}
}

func dockerEvent(kind string, resolved bool) string {
	switch kind {
	case "stopped":
		if resolved {
			return Localizer.T("Container is running again")
		}
		return Localizer.T("Container stopped unexpectedly")
	case "unhealthy":
		if resolved {
			return Localizer.T("Health check passed")
		}
		return Localizer.T("Health check failed")
	case "restart":
		if resolved {
			return Localizer.T("Restart rate back to normal")
		}
		return Localizer.T("Frequent restarts")
	case "missing":
		if resolved {
			return Localizer.T("Container detected again")
		}
		return Localizer.T("Container missing")
	case "engine":
		if resolved {
			return Localizer.T("Engine available again")
		}
		return Localizer.T("Engine unavailable")
	}
	return kind
}

func dockerLabel(name string, id uint64) string {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return fmt.Sprintf("#%d", id)
	}
	return fmt.Sprintf("%s (#%d)", name, id)
}

func (w *dockerWatch) message(server *model.Server, name string, resolved bool, now time.Time) string {
	rule := w.rule.Rules[0]
	event := dockerEvent(rule.Docker.Kind, resolved)
	display := &model.Server{Name: dockerLabel(server.Name, server.ID)}
	lines := []string{FormatAlertNotification(resolved, display, "Docker · "+event)}
	if name != "" {
		if len(w.notifiedID) >= 12 {
			name += " (" + w.notifiedID[:12] + ")"
		}
		lines = append(lines, Localizer.Tf("Container: %s", name))
	}
	lines = append(lines, Localizer.Tf("Rule: %s", dockerLabel(w.rule.Name, w.rule.ID)))
	if rule.Docker.Kind == "restart" && !resolved {
		window := time.Duration(rule.Duration) * time.Second
		lines = append(lines, Localizer.Tf("Restart threshold: %d in %s", rule.Docker.Count, window.String()))
	} else if !w.incidentStart.IsZero() && now.After(w.incidentStart) {
		lines = append(lines, Localizer.Tf("Duration: %s", now.Sub(w.incidentStart).Round(time.Second).String()))
	}
	if Loc != nil {
		now = now.In(Loc)
	}
	lines = append(lines, Localizer.Tf("Time: %s", now.Format("2006-01-02 15:04:05 -0700")))
	return strings.Join(lines, "\n")
}

func (m *dockerMonitor) transition(k dockerWatchKey, w *dockerWatch, server *model.Server, known, bad bool, now time.Time) {
	if w.cancel != nil {
		if !known || bad != w.sending {
			w.cancel()
		}
		return
	}
	if !known {
		return
	}
	switchPhase := w.partial && bad != w.sending
	if !switchPhase {
		if bad == w.active {
			w.retry = time.Time{}
			w.backoff = 0
			if !bad {
				w.incident = 0
				w.notifiedID = ""
			}
			return
		}
		if now.Before(w.retry) {
			return
		}
	}
	select {
	case m.slots <- struct{}{}:
	default:
		return
	}
	// A saturated sender must not consume the retry for the previous phase.
	if switchPhase {
		w.active = !bad
		w.partial = false
		w.retry = time.Time{}
		w.backoff = 0
		if bad {
			w.incident = 0
			w.notifiedID = ""
		}
	}
	if w.incident == 0 {
		m.serial++
		w.incident = m.serial
		w.incidentStart = w.since
	}
	a := w.rule
	if w.notifiedID == "" {
		w.notifiedID = w.id
	}
	message := w.message(server, k.name, !bad, now)
	// Empty GeoIP lets native IP placeholders expand to empty strings without exposing addresses.
	target := NotificationServer(server, model.RuntimeSnapshot{GeoIP: &model.GeoIP{}})
	label := fmt.Sprintf("docker-%d-%d-%d-%t", a.ID, server.ID, w.incident, bad)
	owner := w.owner
	guard := func() bool {
		if paused, _ := pausedDocker(server.ID, k.name, time.Now()); paused {
			return false
		}
		current, ok := ServerShared.Get(server.ID)
		if !ok || current == nil || current.GetUserID() != owner || !dockerCovers(a, current) {
			return false
		}
		AlertsLock.RLock()
		defer AlertsLock.RUnlock()
		return slices.Contains(Alerts, a) && a.Enabled()
	}
	if w.receipts == nil {
		w.receipts = make(map[uint64]dockerReceipt)
	}
	delivery := dockerDelivery{alert: bad, container: w.notifiedID, receipts: w.receipts, guard: guard, monitor: m, ack: func() {
		if m.watches[k] == w {
			w.partial = true
			w.dirty = true
			m.flush()
		}
	}}
	if !bad {
		// An earlier incident may still be open for just one channel.
		delivery.recovery = func(id string) string {
			previous := dockerWatch{rule: a, notifiedID: id}
			return previous.message(server, k.name, true, now)
		}
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), dockerDeliveryKey{}, delivery), 30*time.Second)

	w.sending, w.cancel = bad, cancel
	go func() {
		defer func() { <-m.slots }()
		ok := guard() && NotificationShared.sendNotification(ctx, a.NotificationGroupID, message, label, target)
		m.mu.Lock()
		defer m.mu.Unlock()
		w.complete(ok, time.Now())
		if m.watches[k] == w {
			m.flush()
		}
	}()
}
