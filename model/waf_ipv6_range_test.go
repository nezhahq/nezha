package model

import (
	"bytes"
	"fmt"
	"log"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/pkg/utils"
)

// insertWAFFailure stores one failure record as BlockIP would have written it ageSeconds ago.
func insertWAFFailure(t *testing.T, db *gorm.DB, ip string, id int64, reason uint8, ageSeconds, count uint64) {
	t.Helper()
	insertWAFFailureAt(t, db, ip, id, reason, uint64(time.Now().Unix())-ageSeconds, count)
}

// insertWAFFailureAt stores one failure record with the given block timestamp.
// Tests that compare exact times must use it: a slow runner (Windows CI took
// over five seconds for these inserts) moves the clock between the inserts
// and the expected values when each insert reads the clock itself.
func insertWAFFailureAt(t *testing.T, db *gorm.DB, ip string, id int64, reason uint8, timestamp, count uint64) {
	t.Helper()
	binary, err := utils.IPStringToBinary(ip)
	require.NoError(t, err)
	require.NoError(t, db.Create(&WAF{
		IP: binary, BlockIdentifier: id, BlockReason: reason,
		BlockTimestamp: timestamp, Count: count,
	}).Error)
}

func requireWAFBlockedBy(t *testing.T, db *gorm.DB, ip, blockedRange string) {
	t.Helper()
	require.Error(t, CheckIP(db, ip), ip)
	status, err := GetWAFBlockStatus(db, ip)
	require.NoError(t, err)
	require.Equal(t, blockedRange, status.Range.String(), ip)
	require.Greater(t, status.Until, uint64(time.Now().Unix()), ip)
}

func requireWAFNotBlocked(t *testing.T, db *gorm.DB, ip string) {
	t.Helper()
	require.NoError(t, CheckIP(db, ip), ip)
	status, err := GetWAFBlockStatus(db, ip)
	require.NoError(t, err)
	require.False(t, status.Blocked(), ip)
}

// An attacker holds a whole /64. With per-address counting every fresh
// address started at one failure and a three second block.
func TestWAFCountsIPv6FailuresPerSlash64(t *testing.T) {
	db := newWAFTestDB(t)
	for i := range 5 {
		require.NoError(t, BlockIP(db, fmt.Sprintf("2001:db8:1:1::%x", i+1), WAFBlockReasonTypeLoginFail, BlockIDUnknownUser))
	}

	// 5 failures: 5^4 s for every address of the /64, including unused ones.
	requireWAFBlockedBy(t, db, "2001:db8:1:1:ffff:ffff:ffff:ffff", "2001:db8:1:1::/64")
	// One /64 alone does not block its neighbours.
	requireWAFNotBlocked(t, db, "2001:db8:1:2::1")
}

func TestWAFKeepsIPv4FailuresPerAddress(t *testing.T) {
	db := newWAFTestDB(t)
	for range 5 {
		require.NoError(t, BlockIP(db, "192.0.2.1", WAFBlockReasonTypeLoginFail, BlockIDUnknownUser))
	}
	requireWAFBlockedBy(t, db, "192.0.2.1", "192.0.2.1/32")
	requireWAFNotBlocked(t, db, "192.0.2.2")
	// An IPv4-mapped IPv6 address is the IPv4 address, not part of ::/48.
	requireWAFBlockedBy(t, db, "::ffff:192.0.2.1", "192.0.2.1/32")
	requireWAFNotBlocked(t, db, "::1")
}

// Failures spread over many /64s of one /48 block the whole /48, even after
// each /64's own short block is over.
func TestWAFBlocksIPv6Slash48AfterFailuresFromSeveralSlash64s(t *testing.T) {
	db := newWAFTestDB(t)
	for i := range wafNetworkBlockFailures {
		insertWAFFailure(t, db, fmt.Sprintf("2001:db8:1:%x::1", i), BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, 100, 1)
	}

	requireWAFBlockedBy(t, db, "2001:db8:1:ff::1", "2001:db8:1::/48")
	requireWAFNotBlocked(t, db, "2001:db8:2::1") // next /48 of the same /32
}

func TestWAFDoesNotBlockIPv6Slash48ForOneBusySlash64(t *testing.T) {
	db := newWAFTestDB(t)
	insertWAFFailure(t, db, "2001:db8:1:1::1", BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, 0, wafNetworkBlockFailures*2)

	requireWAFBlockedBy(t, db, "2001:db8:1:1::2", "2001:db8:1:1::/64")
	requireWAFNotBlocked(t, db, "2001:db8:1:2::1")
}

// Spreading failures over many /48s, fewer than a /48 block needs in each,
// blocks the /32.
func TestWAFBlocksIPv6Slash32AfterFailuresFromSeveralSlash48s(t *testing.T) {
	db := newWAFTestDB(t)
	// Each /48 stays one failure below its own block.
	const perNetwork = wafNetworkBlockFailures - 1
	const networks = wafProviderBlockFailures / perNetwork
	for i := range networks {
		for j := range perNetwork {
			insertWAFFailure(t, db, fmt.Sprintf("2001:db8:%x:%x::1", i, j), BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, 100, 1)
		}
	}
	require.Less(t, networks*perNetwork, wafProviderBlockFailures)
	requireWAFNotBlocked(t, db, "2001:db8:fe::1")

	insertWAFFailure(t, db, "2001:db8:ff::1", BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, 100, wafProviderBlockFailures-networks*perNetwork)
	requireWAFBlockedBy(t, db, "2001:db8:fe::1", "2001:db8::/32")
	requireWAFNotBlocked(t, db, "2001:db9::1") // the next /32
}

func TestWAFRangeBlocksIgnoreOldAndManualRecords(t *testing.T) {
	db := newWAFTestDB(t)
	for i := range wafNetworkBlockFailures {
		// Outside the window: they no longer count towards a range block.
		insertWAFFailure(t, db, fmt.Sprintf("2001:db8:1:%x::1", i), BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, wafRangeBlockWindowSeconds+1, 1)
	}
	requireWAFNotBlocked(t, db, "2001:db8:1:ff::1")

	// Manual blocks stay on their own /64.
	require.NoError(t, BlockIP(db, "2001:db8:2:1::1", WAFBlockReasonTypeManual, BlockIDManual))
	require.NoError(t, BlockIP(db, "2001:db8:2:2::1", WAFBlockReasonTypeManual, BlockIDManual))
	requireWAFBlockedBy(t, db, "2001:db8:2:1::abcd", "2001:db8:2:1::/64")
	requireWAFNotBlocked(t, db, "2001:db8:2:3::1")
}

// Agent and token failures count per /64 like login failures. They are not
// guesses, though: they come from stale agents and scripts, often several in
// one provider range, so they must not block the healthy agents of a /48 or /32.
func TestWAFCountsIPv6AgentAndTokenFailuresPerSlash64WithoutRangeBlocks(t *testing.T) {
	db := newWAFTestDB(t)
	for i := range 5 {
		require.NoError(t, BlockIP(db, fmt.Sprintf("2001:db8:1:1::%x", i+1), WAFBlockReasonTypeAgentAuthFail, BlockIDgRPC))
	}
	requireWAFBlockedBy(t, db, "2001:db8:1:1::ff", "2001:db8:1:1::/64")

	for range 5 {
		require.NoError(t, BlockIP(db, "2001:db8:3:1::1", WAFBlockReasonTypeBruteForceToken, BlockIDToken))
	}
	requireWAFBlockedBy(t, db, "2001:db8:3:1::ff", "2001:db8:3:1::/64")

	// Far more failures than a range block needs, in one /48 and across the
	// /48s of a /32: no range block.
	for i := range wafProviderBlockFailures {
		insertWAFFailure(t, db, fmt.Sprintf("2001:db8:2:%x::1", i), BlockIDgRPC, WAFBlockReasonTypeAgentAuthFail, 100, 1)
		insertWAFFailure(t, db, fmt.Sprintf("2001:db8:2:%x::2", i), BlockIDToken, WAFBlockReasonTypeBruteForceToken, 100, 1)
		insertWAFFailure(t, db, fmt.Sprintf("2001:db8:%x:1::1", 0x100+i), BlockIDgRPC, WAFBlockReasonTypeAgentAuthFail, 100, 1)
		insertWAFFailure(t, db, fmt.Sprintf("2001:db8:%x:1::2", 0x100+i), BlockIDToken, WAFBlockReasonTypeBruteForceToken, 100, 1)
	}
	requireWAFNotBlocked(t, db, "2001:db8:2:ff::1")
	requireWAFNotBlocked(t, db, "2001:db8:ffff::1")
}

func TestWAFUnblockAfterAgentSuccessClearsTheSlash64(t *testing.T) {
	db := newWAFTestDB(t)
	require.NoError(t, BlockIP(db, "2001:db8:1:1::1", WAFBlockReasonTypeAgentAuthFail, BlockIDgRPC))
	require.NoError(t, BlockIP(db, "2001:db8:1:1::2", WAFBlockReasonTypeAgentAuthFail, BlockIDgRPC))
	require.NoError(t, BlockIP(db, "2001:db8:1:2::1", WAFBlockReasonTypeAgentAuthFail, BlockIDgRPC))

	require.NoError(t, UnblockIP(db, "2001:db8:1:1::3", BlockIDgRPC))

	require.Zero(t, countWAFRecords(t, db, "2001:db8:1:1::1"))
	require.Zero(t, countWAFRecords(t, db, "2001:db8:1:1::2"))
	require.Equal(t, int64(1), countWAFRecords(t, db, "2001:db8:1:2::1"), "other /64")
}

func TestWAFUnblockIPv6ClearsTheSlash64OfOneIdentifier(t *testing.T) {
	db := newWAFTestDB(t)
	require.NoError(t, BlockIP(db, "2001:db8:1:1::1", WAFBlockReasonTypeLoginFail, 1))
	require.NoError(t, BlockIP(db, "2001:db8:1:1::2", WAFBlockReasonTypeLoginFail, 1))
	require.NoError(t, BlockIP(db, "2001:db8:1:1::3", WAFBlockReasonTypeBruteForceToken, BlockIDToken))
	require.NoError(t, BlockIP(db, "2001:db8:1:2::1", WAFBlockReasonTypeLoginFail, 1))

	require.NoError(t, UnblockIP(db, "2001:db8:1:1::99", 1))

	require.Zero(t, countWAFRecords(t, db, "2001:db8:1:1::1"))
	require.Zero(t, countWAFRecords(t, db, "2001:db8:1:1::2"))
	require.Equal(t, int64(1), countWAFRecords(t, db, "2001:db8:1:1::3"), "other identifier")
	require.Equal(t, int64(1), countWAFRecords(t, db, "2001:db8:1:2::1"), "other /64")
}

func TestWAFBatchUnblockAcceptsAddressesAndPrefixes(t *testing.T) {
	db := newWAFTestDB(t)
	for _, ip := range []string{"2001:db8:1:1::1", "2001:db8:1:1::2", "2001:db8:1:2::1", "2001:db8:2:1::1", "2001:db8:2:2::1", "2001:db8:3::1", "192.0.2.1", "192.0.2.2", "198.51.100.1", "198.51.100.2"} {
		require.NoError(t, BlockIP(db, ip, WAFBlockReasonTypeLoginFail, BlockIDUnknownUser))
	}

	require.NoError(t, BatchUnblockIP(db, []string{
		"2001:db8:1:1::5", // an IPv6 address unblocks its /64
		"2001:db8:2::/48", // a range shown as a range block
		"192.0.2.1",       // IPv4 stays per address
		"198.51.100.0/24", // an IPv4 prefix
		"not an address",  // skipped
		"::ffff:0:0/96",   // ambiguous IPv4-mapped prefix: skipped
	}))

	for ip, kept := range map[string]int64{
		"2001:db8:1:1::1": 0, "2001:db8:1:1::2": 0, "2001:db8:1:2::1": 1,
		"2001:db8:2:1::1": 0, "2001:db8:2:2::1": 0, "2001:db8:3::1": 1,
		"192.0.2.1": 0, "192.0.2.2": 1, "198.51.100.1": 0, "198.51.100.2": 0,
	} {
		require.Equal(t, kept, countWAFRecords(t, db, ip), ip)
	}
}

func TestWAFPruneKeepsIPv6RecordsThatStillCountTowardsARangeBlock(t *testing.T) {
	db := newWAFTestDB(t)
	for i := range wafNetworkBlockFailures {
		insertWAFFailure(t, db, fmt.Sprintf("2001:db8:1:%x::1", i), BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, 100, 1)
	}
	insertWAFFailure(t, db, "2001:db8:2::1", BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, wafRangeBlockWindowSeconds+1, 1)
	insertWAFFailure(t, db, "2001:db8:3::1", BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, wafRangeBlockWindowSeconds+1, 1)
	// Recent in the same /64 as the old one: the /64 is kept as a whole.
	insertWAFFailure(t, db, "2001:db8:3::2", BlockIDToken, WAFBlockReasonTypeBruteForceToken, 100, 1)

	require.NoError(t, PruneExpiredBlocks(db))

	require.Zero(t, countWAFRecords(t, db, "2001:db8:2::1"))
	require.Equal(t, int64(1), countWAFRecords(t, db, "2001:db8:3::1"))
	require.Equal(t, int64(1), countWAFRecords(t, db, "2001:db8:1:0::1"))
	requireWAFBlockedBy(t, db, "2001:db8:1:ff::1", "2001:db8:1::/48")
}

func TestWAFListGroupsIPv6RecordsPerSlash64(t *testing.T) {
	db := newWAFTestDB(t)
	now := uint64(time.Now().Unix())
	insertWAFFailureAt(t, db, "2001:db8:1:1::1", BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, now-300, 2)
	insertWAFFailureAt(t, db, "2001:db8:1:1::2", BlockIDUnknownUser, WAFBlockReasonTypeBruteForceOauth2, now-200, 3)
	insertWAFFailureAt(t, db, "2001:db8:1:1::3", BlockIDToken, WAFBlockReasonTypeBruteForceToken, now-50, 1)
	insertWAFFailureAt(t, db, "192.0.2.1", BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, now-100, 1)
	insertWAFFailureAt(t, db, "192.0.2.2", BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, now-400, ^uint64(0)>>1)
	insertWAFFailureAt(t, db, "192.0.2.2", BlockIDToken, WAFBlockReasonTypeBruteForceToken, now-400, 1)

	groups, total, err := ListWAFBlockRecordGroups(db, 3, 0)
	require.NoError(t, err)
	require.Equal(t, int64(5), total)
	require.Equal(t, []WAFBlockRecordGroup{
		{Range: netip.MustParsePrefix("2001:db8:1:1::/64"), BlockIdentifier: BlockIDToken, BlockReason: WAFBlockReasonTypeBruteForceToken, BlockTimestamp: now - 50, Count: 1},
		{Range: netip.MustParsePrefix("192.0.2.1/32"), BlockIdentifier: BlockIDUnknownUser, BlockReason: WAFBlockReasonTypeLoginFail, BlockTimestamp: now - 100, Count: 1},
		// Summed per /64 and identifier; the reason is the newest record's.
		{Range: netip.MustParsePrefix("2001:db8:1:1::/64"), BlockIdentifier: BlockIDUnknownUser, BlockReason: WAFBlockReasonTypeBruteForceOauth2, BlockTimestamp: now - 200, Count: 5},
	}, groups)

	groups, total, err = ListWAFBlockRecordGroups(db, 3, 3)
	require.NoError(t, err)
	require.Equal(t, int64(5), total)
	require.Len(t, groups, 2)
	for _, group := range groups {
		require.Equal(t, netip.MustParsePrefix("192.0.2.2/32"), group.Range)
	}
}

// One line per recorded failure, with the client address and the resulting
// block, for log-based tools such as fail2ban.
func TestBlockIPLogsTheFailureAndTheResultingBlock(t *testing.T) {
	db := newWAFTestDB(t)
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })

	require.NoError(t, BlockIP(db, "2001:db8:1:1::1", WAFBlockReasonTypeLoginFail, 7))

	line := strings.TrimSpace(out.String())
	require.Contains(t, line, "NEZHA>> WAF failure recorded ip=2001:db8:1:1::1 reason=login_failure identifier=7 blocked_range=2001:db8:1:1::/64 blocked_until=")
	require.Equal(t, 1, strings.Count(out.String(), "WAF failure recorded"))
	until := line[strings.LastIndex(line, "blocked_until=")+len("blocked_until="):]
	_, err := time.Parse(time.RFC3339, until)
	require.NoError(t, err, until)

	out.Reset()
	require.NoError(t, BlockIP(db, "192.0.2.1", WAFBlockReasonTypeAgentAuthFail, BlockIDgRPC))
	require.Contains(t, out.String(), "ip=192.0.2.1 reason=agent_auth_failure identifier=-127 blocked_range=192.0.2.1 blocked_until=")

	out.Reset()
	require.NoError(t, BlockIP(db, "2001:db8:5::1", WAFBlockReasonTypeAgentAuthFail, BlockIDgRPC))
	require.Contains(t, out.String(), "ip=2001:db8:5::1 reason=agent_auth_failure identifier=-127 blocked_range=2001:db8:5::/64 blocked_until=")
}

func TestSameWAFBlockRange(t *testing.T) {
	require.True(t, SameWAFBlockRange("2001:db8::1", "2001:db8::ffff"))
	require.False(t, SameWAFBlockRange("2001:db8::1", "2001:db8:0:1::1"))
	require.True(t, SameWAFBlockRange("192.0.2.1", "::ffff:192.0.2.1"))
	require.False(t, SameWAFBlockRange("192.0.2.1", "192.0.2.2"))
	require.False(t, SameWAFBlockRange("192.0.2.1", "invalid"))
}

// The WAF lookups run before every request and after every successful
// authentication. A change to the schema or the query that SQLite cannot
// answer from the primary key index would still pass every functional test
// while scanning the whole table on each request.
func TestWAFLookupsUseThePrimaryKeyIndex(t *testing.T) {
	db := newWAFTestDB(t)
	// Rows, so the planner has a table to scan if it does not use the index.
	for i := range 50 {
		require.NoError(t, BlockIP(db, fmt.Sprintf("2001:db8:%x::1", i), WAFBlockReasonTypeLoginFail, BlockIDUnknownUser))
		require.NoError(t, BlockIP(db, fmt.Sprintf("192.0.2.%d", i), WAFBlockReasonTypeLoginFail, BlockIDUnknownUser))
	}
	require.NoError(t, db.Exec("ANALYZE").Error)

	plan := func(query *gorm.DB) string {
		t.Helper()
		var records []WAF
		stmt := query.Session(&gorm.Session{DryRun: true}).Find(&records).Statement
		var details []struct{ Detail string }
		require.NoError(t, db.Raw("EXPLAIN QUERY PLAN "+stmt.SQL.String(), stmt.Vars...).Scan(&details).Error)
		require.Len(t, details, 1, stmt.SQL.String())
		return details[0].Detail
	}
	for _, ip := range []string{"2001:db8:1::1", "192.0.2.1"} {
		addr := netip.MustParseAddr(ip)
		require.Regexp(t, `^SEARCH nz_waf USING INDEX sqlite_autoindex_nz_waf_1 \(ip`, plan(wafBlockRecordsQuery(db, addr)), ip)
		require.Regexp(t, `^SEARCH nz_waf USING INDEX sqlite_autoindex_nz_waf_1 \(ip`, plan(wafUnblockLookupQuery(db, addr, BlockIDUnknownUser)), ip)
	}
}

// A range block lasts only while its window holds enough failures, so the end
// it reports must be when that stops, not the failure count to the fourth
// power: 48 failures would otherwise report a /32 block of two months.
func TestWAFRangeBlockReportsWhenItsFailuresLeaveTheWindow(t *testing.T) {
	status := func(t *testing.T, db *gorm.DB, ip string) WAFBlockStatus {
		t.Helper()
		s, err := GetWAFBlockStatus(db, ip)
		require.NoError(t, err)
		require.True(t, s.Blocked(), ip)
		return s
	}

	t.Run("the window ends first", func(t *testing.T) {
		db := newWAFTestDB(t)
		failedAt := uint64(time.Now().Unix()) - 100
		for i := range wafProviderBlockFailures {
			insertWAFFailureAt(t, db, fmt.Sprintf("2001:db8:%x:%x::1", i/10, i%10), BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, failedAt, 1)
		}
		s := status(t, db, "2001:db8:ff::1")
		require.Equal(t, "2001:db8::/32", s.Range.String())
		require.Equal(t, failedAt+wafRangeBlockWindowSeconds, s.Until)
	})

	t.Run("the block ends first", func(t *testing.T) {
		db := newWAFTestDB(t)
		failedAt := uint64(time.Now().Unix()) - 100
		for i := range wafNetworkBlockFailures {
			insertWAFFailureAt(t, db, fmt.Sprintf("2001:db8:1:%x::1", i), BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, failedAt, 1)
		}
		s := status(t, db, "2001:db8:1:ff::1")
		require.Equal(t, "2001:db8:1::/48", s.Range.String())
		// 12^4 s is shorter than the window.
		require.Equal(t, failedAt+wafNetworkBlockFailures*wafNetworkBlockFailures*wafNetworkBlockFailures*wafNetworkBlockFailures, s.Until)
	})

	t.Run("old failures leave the window first", func(t *testing.T) {
		db := newWAFTestDB(t)
		const twentyHours = 20 * 60 * 60
		now := uint64(time.Now().Unix())
		for i := range wafNetworkBlockFailures {
			failedAt := now - 100
			if i < wafNetworkBlockFailures/2 {
				failedAt = now - twentyHours
			}
			insertWAFFailureAt(t, db, fmt.Sprintf("2001:db8:1:%x::1", i), BlockIDUnknownUser, WAFBlockReasonTypeLoginFail, failedAt, 1)
		}
		// Once the older half leaves the window the /48 has too few failures.
		s := status(t, db, "2001:db8:1:ff::1")
		require.Equal(t, "2001:db8:1::/48", s.Range.String())
		require.Equal(t, now-twentyHours+wafRangeBlockWindowSeconds, s.Until)
	})
}
