package controller

import (
	"maps"
	"sync"
	"time"

	jwt "github.com/appleboy/gin-jwt/v2"
	"github.com/gin-gonic/gin"

	"github.com/nezhahq/nezha/model"
)

// Remember revocations across the gap between authentication and registration.
const revokeTombstoneTTL = 10 * time.Minute

type streamCredential struct {
	tokenID   uint64
	sessionID string
}

type streamOwner struct {
	userID  uint64
	version uint64
	ip      string
}

type activeStream struct {
	streamOwner
	cancel func()
}

type userRevocation struct {
	throughVersion uint64
	at             time.Time
}

type connectionRegistry struct {
	mu           sync.Mutex
	active       map[streamCredential]map[*activeStream]struct{}
	revoked      map[streamCredential]time.Time
	revokedUsers map[uint64]userRevocation
}

func newConnectionRegistry() *connectionRegistry {
	return &connectionRegistry{
		active:       make(map[streamCredential]map[*activeStream]struct{}),
		revoked:      make(map[streamCredential]time.Time),
		revokedUsers: make(map[uint64]userRevocation),
	}
}

var streamConnections = newConnectionRegistry()

func (r *connectionRegistry) pruneLocked(now time.Time) {
	maps.DeleteFunc(r.revoked, func(_ streamCredential, at time.Time) bool {
		return now.Sub(at) > revokeTombstoneTTL
	})
	maps.DeleteFunc(r.revokedUsers, func(_ uint64, revocation userRevocation) bool {
		return now.Sub(revocation.at) > revokeTombstoneTTL
	})
}

func (r *connectionRegistry) register(key streamCredential, owner streamOwner, cancel func()) func() {
	r.mu.Lock()
	r.pruneLocked(time.Now())
	_, revoked := r.revoked[key]
	user, changed := r.revokedUsers[owner.userID]
	if revoked || (changed && owner.version <= user.throughVersion) {
		r.mu.Unlock()
		cancel()
		return func() {}
	}
	stream := &activeStream{owner, cancel}
	if r.active[key] == nil {
		r.active[key] = make(map[*activeStream]struct{})
	}
	r.active[key][stream] = struct{}{}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.active[key], stream)
		if len(r.active[key]) == 0 {
			delete(r.active, key)
		}
	}
}

func (r *connectionRegistry) revokeToken(tokenID uint64) {
	r.revokeCredential(streamCredential{tokenID: tokenID})
}

func (r *connectionRegistry) revokeCredential(key streamCredential) {
	r.mu.Lock()
	now := time.Now()
	r.pruneLocked(now)
	r.revoked[key] = now
	streams := r.active[key]
	delete(r.active, key)
	r.mu.Unlock()

	for stream := range streams {
		stream.cancel()
	}
}

// Invalidate only credentials issued before the profile change. A new login
// may have succeeded between the database commit and this call.
func (r *connectionRegistry) revokeUsers(ids []uint64, throughVersion uint64) {
	r.mu.Lock()
	now := time.Now()
	r.pruneLocked(now)
	for _, id := range ids {
		r.revokedUsers[id] = userRevocation{max(throughVersion, r.revokedUsers[id].throughVersion), now}
	}
	cancels := r.detachLocked(func(owner streamOwner) bool {
		user, changed := r.revokedUsers[owner.userID]
		return changed && owner.version <= user.throughVersion
	})
	r.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (r *connectionRegistry) closeBlockedIP(ip string) {
	r.mu.Lock()
	cancels := r.detachLocked(func(owner streamOwner) bool {
		return model.SameWAFBlockRange(owner.ip, ip)
	})
	r.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// Detach under the registry lock, then close outside it. A connection's
// shutdown can itself call the deregistration hook.
func (r *connectionRegistry) detachLocked(matches func(streamOwner) bool) []func() {
	var cancels []func()
	for key, streams := range r.active {
		for stream := range streams {
			if matches(stream.streamOwner) {
				delete(streams, stream)
				cancels = append(cancels, stream.cancel)
			}
		}
		if len(streams) == 0 {
			delete(r.active, key)
		}
	}
	return cancels
}

func (r *connectionRegistry) countForToken(tokenID uint64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.active[streamCredential{tokenID: tokenID}])
}

func streamClientIP(c *gin.Context) string {
	ip := c.GetString(model.CtxKeyRealIPStr)
	if ip == "" && c.Request != nil {
		ip = c.RemoteIP()
	}
	return ip
}

func registerStreamConnection(c *gin.Context, cancel func()) func() {
	ip := streamClientIP(c)
	if token := APITokenFromContext(c); token != nil {
		return streamConnections.register(streamCredential{tokenID: token.ID}, streamOwner{userID: token.UserID, version: token.UserVersion, ip: ip}, cancel)
	}
	value, _ := c.Get(model.CtxKeyAuthorizedUser)
	user, _ := value.(*model.User)
	if user == nil {
		return func() {} // Anonymous status stream.
	}
	keyID, _ := jwt.ExtractClaims(c)[jwtClaimKeyID].(string)
	if keyID == "" {
		return func() {}
	}
	return streamConnections.register(streamCredential{sessionID: keyID}, streamOwner{userID: user.ID, version: user.TokenVersion, ip: ip}, cancel)
}
