package controller

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// 撤销发生在 register 之前时，迟到的连接必须被立即取消，而不是存活下来。
func TestRegisterAfterRevokeCancelsImmediately(t *testing.T) {
	r := newConnectionRegistry()
	r.revokeToken(42)

	var cancelled atomic.Bool
	dereg := r.register(streamCredential{tokenID: 42}, streamOwner{}, func() { cancelled.Store(true) })

	require.True(t, cancelled.Load(), "late registration on a revoked token must cancel at once")
	require.Equal(t, 0, r.countForToken(42), "revoked token must not retain connections")
	dereg() // must be a safe no-op
}

// 并发 revoke/register 下不得有连接逃过撤销。
func TestRevokeRegisterNoSurvivor(t *testing.T) {
	for iter := 0; iter < 200; iter++ {
		r := newConnectionRegistry()
		var cancelled atomic.Bool
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			r.register(streamCredential{tokenID: 7}, streamOwner{}, func() { cancelled.Store(true) })
		}()
		go func() {
			defer wg.Done()
			r.revokeToken(7)
		}()
		wg.Wait()

		// 无论谁先跑：要么 register 先（被 revoke 取消），要么 revoke 先
		// （register 在 tombstone 上立即取消）。两种顺序都不能留下活连接。
		require.True(t, cancelled.Load(), "iter %d: connection survived revocation", iter)
		require.Equal(t, 0, r.countForToken(7), "iter %d: registry must be empty after revoke", iter)
	}
}

func TestConcurrentLogoutAndProfileChangeCloseStreamOnce(t *testing.T) {
	for range 100 {
		registry := newConnectionRegistry()
		login := streamCredential{sessionID: "before"}
		owner := streamOwner{userID: 17}
		var closed, freshClosed atomic.Int32
		var wg sync.WaitGroup
		var remove func()
		wg.Go(func() { remove = registry.register(login, owner, func() { closed.Add(1) }) })
		wg.Go(func() { registry.revokeCredential(login) })
		wg.Go(func() { registry.revokeUsers([]uint64{owner.userID}, 0) })
		wg.Go(func() {
			registry.register(streamCredential{sessionID: "after"}, streamOwner{userID: owner.userID, version: 1}, func() { freshClosed.Add(1) })
		})
		wg.Wait()
		remove()
		remove()
		require.EqualValues(t, 1, closed.Load())
		require.Zero(t, freshClosed.Load())
		registry.revokeUsers([]uint64{owner.userID}, 1)
		require.EqualValues(t, 1, freshClosed.Load())
		require.Empty(t, registry.active)
	}
}
