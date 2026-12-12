package model

import (
	"cmp"
	"errors"
	"log"
	"math"
	"math/big"
	"net/netip"
	"slices"
	"time"

	"github.com/nezhahq/nezha/pkg/utils"
	"gorm.io/gorm"
)

const (
	_ uint8 = iota
	WAFBlockReasonTypeLoginFail
	WAFBlockReasonTypeBruteForceToken
	WAFBlockReasonTypeAgentAuthFail
	WAFBlockReasonTypeManual
	WAFBlockReasonTypeBruteForceOauth2
)

const (
	BlockIDgRPC = -127 + iota
	BlockIDToken
	BlockIDUnknownUser
	BlockIDManual
)

// IPv6 blocking.
//
// One IPv6 user usually holds a whole /64, and a site or a provider holds a
// /48 or a /32. Counting failures per address let an attacker take a fresh
// address for every attempt and never be blocked for more than a few
// seconds. So every IPv6 failure, and every manual block, counts for its
// whole /64.
//
// When password login failures in the recent window come from several /64s
// of one /48 (or several /48s of one /32), the whole range is blocked. The
// ranges are the IPv6 ranges Cloudflare IP Access Rules accept (/64, /48,
// /32), so a log-based tool can repeat a block at the edge as it is. Agent
// secrets, API tokens and OAuth2 codes cannot be guessed; their failures
// come from stale agents and scripts, often several in one provider range,
// so they do not count towards range blocks: that would cut off the healthy
// agents next to them.
//
// Records are still stored per address, so administrators see real
// addresses and existing records need no migration.
const (
	wafIPv6AddressBlockBits  = 64
	wafIPv6NetworkBlockBits  = 48
	wafIPv6ProviderBlockBits = 32

	// Failures older than this do not count towards a range block, so a
	// range block ends at most this long after the last failure in it.
	wafRangeBlockWindowSeconds = 24 * 60 * 60
	// A range is blocked once the window holds this many failures from at
	// least two of its subranges. One busy /64 alone is already blocked by
	// its own count and must not take its neighbours with it.
	wafNetworkBlockFailures  = 12
	wafProviderBlockFailures = 48
)

// ipv4MappedPrefix holds the 16-byte form of every IPv4 address: IPStringToBinary
// stores IPv4 addresses as IPv4-mapped IPv6 addresses.
var ipv4MappedPrefix = [12]byte{10: 0xff, 11: 0xff}

var errBlockedByWAF = errors.New("you were blocked by nezha WAF")

type WAFApiMock struct {
	// IP is an IPv4 address or, since IPv6 failures count per /64, an IPv6 /64 prefix.
	IP              string `json:"ip,omitempty"`
	BlockIdentifier int64  `json:"block_identifier,omitempty"`
	BlockReason     uint8  `json:"block_reason,omitempty"`
	BlockTimestamp  uint64 `json:"block_timestamp,omitempty"`
	Count           uint64 `json:"count,omitempty"`
	// BlockedRange is the widest range currently blocked that covers IP,
	// such as an IPv6 /48 or /32. Empty when IP is not blocked now.
	BlockedRange string `json:"blocked_range,omitempty"`
	// BlockedUntil is the Unix time the current block ends, 0 when not blocked.
	BlockedUntil uint64 `json:"blocked_until,omitempty"`
}

type WAF struct {
	IP              []byte `gorm:"type:binary(16);primaryKey" json:"ip,omitempty"`
	BlockIdentifier int64  `gorm:"primaryKey" json:"block_identifier,omitempty"`
	BlockReason     uint8  `json:"block_reason,omitempty"`
	BlockTimestamp  uint64 `gorm:"index" json:"block_timestamp,omitempty"`
	Count           uint64 `json:"count,omitempty"`
}

func (w *WAF) TableName() string {
	return "nz_waf"
}

// WAFBlockStatus is the block that currently applies to an address.
type WAFBlockStatus struct {
	// Range is the widest blocked range covering the address.
	Range netip.Prefix
	// Until is the Unix time the block ends; 0 when the address is not blocked.
	Until uint64
}

func (s WAFBlockStatus) Blocked() bool {
	return s.Until > 0
}

// WAFRangeString formats a block range, showing a single address without a prefix length.
func WAFRangeString(p netip.Prefix) string {
	if p.IsSingleIP() {
		return p.Addr().String()
	}
	return p.String()
}

func parseWAFAddr(ip string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return netip.Addr{}, err
	}
	return addr.Unmap().WithZone(""), nil
}

// wafBlockRange is the range whose failures are counted together: the
// address itself for IPv4, the /64 for IPv6.
func wafBlockRange(addr netip.Addr) netip.Prefix {
	if addr.Is4() {
		return netip.PrefixFrom(addr, 32)
	}
	return netip.PrefixFrom(addr, wafIPv6AddressBlockBits).Masked()
}

// wafCountsTowardsRangeBlocks reports whether failures of an identifier count
// towards /48 and /32 blocks: only password login failures can be guesses.
func wafCountsTowardsRangeBlocks(id int64) bool {
	return id != BlockIDgRPC && id != BlockIDToken && id != BlockIDManual
}

// SameWAFBlockRange reports whether a block of one address also blocks the other.
func SameWAFBlockRange(a, b string) bool {
	addrA, errA := parseWAFAddr(a)
	addrB, errB := parseWAFAddr(b)
	if errA != nil || errB != nil {
		return false
	}
	return wafBlockRange(addrA) == wafBlockRange(addrB)
}

// binaryRange returns the first and last stored (16-byte) key of a prefix.
func binaryRange(p netip.Prefix) (first, last []byte) {
	p = p.Masked()
	lo := p.Addr().As16()
	hi := lo
	bits := p.Bits()
	if p.Addr().Is4() {
		bits += 96
	}
	for i := range hi {
		switch {
		case bits >= (i+1)*8:
		case bits <= i*8:
			hi[i] = 0xff
		default:
			hi[i] |= 0xff >> (bits - i*8)
		}
	}
	return lo[:], hi[:]
}

func isIPv4Record(ip []byte) bool {
	return len(ip) == 16 && [12]byte(ip[:12]) == ipv4MappedPrefix
}

func recordAddr(ip []byte) (netip.Addr, bool) {
	if len(ip) != 16 {
		return netip.Addr{}, false
	}
	return netip.AddrFrom16([16]byte(ip)).Unmap(), true
}

func saturatingAdd(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

type wafFailureTally struct {
	count     uint64
	lastBlock uint64
}

func (t *wafFailureTally) add(record *WAF) {
	t.count = saturatingAdd(t.count, record.Count)
	t.lastBlock = max(t.lastBlock, record.BlockTimestamp)
}

func (t *wafFailureTally) blockEnd() uint64 {
	if t.count == 0 {
		return 0
	}
	return powAdd(t.count, 4, t.lastBlock)
}

// wafRangeFailure is a record counting towards a range block, with the
// subrange (a /64 of a /48, a /48 of a /32) it came from.
type wafRangeFailure struct {
	record   *WAF
	subrange netip.Prefix
}

// wafRangeBlockEnd returns when the range block made of failures ends; a
// time not after now means there is no block. The block lasts while the
// failures still in the window reach threshold from at least two subranges,
// and, like every block, at most count^4 seconds after the last of them.
//
// Reporting count^4 alone was wrong: 48 failures showed a range block ending
// two months later, while it really ends once they leave the window.
func wafRangeBlockEnd(failures []wafRangeFailure, threshold, now uint64) uint64 {
	// Failures leave the window oldest first. A range holds few records: its
	// addresses are refused before they can fail again once it is blocked.
	slices.SortFunc(failures, func(a, b wafRangeFailure) int {
		return cmp.Compare(a.record.BlockTimestamp, b.record.BlockTimestamp)
	})
	start := now
	for first := 0; first < len(failures); {
		// failures[first:] stay in the window from start until failures[first] leaves it.
		var tally wafFailureTally
		subranges := make(map[netip.Prefix]struct{})
		for _, failure := range failures[first:] {
			tally.add(failure.record)
			subranges[failure.subrange] = struct{}{}
		}
		if tally.count < threshold || len(subranges) < 2 {
			return start
		}
		leaves := failures[first].record.BlockTimestamp + wafRangeBlockWindowSeconds
		if end := tally.blockEnd(); end < leaves {
			return max(end, start)
		}
		start = leaves
		for oldest := failures[first].record.BlockTimestamp; first < len(failures) && failures[first].record.BlockTimestamp == oldest; first++ {
		}
	}
	return start
}

// evaluateWAFBlock decides the block for addr from the records that can affect
// it: those of the address for IPv4, those of its /32 for IPv6.
func evaluateWAFBlock(addr netip.Addr, records []WAF, now uint64) WAFBlockStatus {
	own := wafBlockRange(addr)
	network := netip.PrefixFrom(addr, wafIPv6NetworkBlockBits).Masked()
	var ownTally wafFailureTally
	var networkFailures, providerFailures []wafRangeFailure
	for i := range records {
		record := &records[i]
		recordAddress, ok := recordAddr(record.IP)
		if !ok || recordAddress.Is4() != addr.Is4() {
			continue
		}
		if own.Contains(recordAddress) {
			ownTally.add(record)
		}
		// Old failures stop counting towards range blocks.
		if addr.Is4() || !wafCountsTowardsRangeBlocks(record.BlockIdentifier) || record.BlockTimestamp+wafRangeBlockWindowSeconds <= now {
			continue
		}
		if network.Contains(recordAddress) {
			networkFailures = append(networkFailures, wafRangeFailure{record, wafBlockRange(recordAddress)})
		}
		providerFailures = append(providerFailures, wafRangeFailure{record, netip.PrefixFrom(recordAddress, wafIPv6NetworkBlockBits).Masked()})
	}

	var status WAFBlockStatus
	apply := func(r netip.Prefix, end uint64) {
		if end <= now {
			return
		}
		// Report the widest range, and the latest end among the blocks.
		if !status.Range.IsValid() || r.Bits() < status.Range.Bits() {
			status.Range = r
		}
		status.Until = max(status.Until, end)
	}
	apply(own, ownTally.blockEnd())
	if !addr.Is4() {
		apply(network, wafRangeBlockEnd(networkFailures, wafNetworkBlockFailures, now))
		apply(netip.PrefixFrom(addr, wafIPv6ProviderBlockBits).Masked(), wafRangeBlockEnd(providerFailures, wafProviderBlockFailures, now))
	}
	return status
}

// GetWAFBlockStatus returns the block that currently applies to ip.
func GetWAFBlockStatus(db *gorm.DB, ip string) (WAFBlockStatus, error) {
	addr, err := parseWAFAddr(ip)
	if err != nil {
		return WAFBlockStatus{}, err
	}
	var records []WAF
	if err := wafBlockRecordsQuery(db, addr).Find(&records).Error; err != nil {
		return WAFBlockStatus{}, err
	}
	return evaluateWAFBlock(addr, records, uint64(time.Now().Unix())), nil
}

// wafBlockRecordsQuery selects the records evaluateWAFBlock needs for addr.
// It runs before every request, so it must stay an indexed lookup on ip.
func wafBlockRecordsQuery(db *gorm.DB, addr netip.Addr) *gorm.DB {
	query := db.Model(&WAF{}).Select("ip", "block_identifier", "block_reason", "block_timestamp", "count")
	if addr.Is4() {
		key := addr.As16()
		return query.Where("ip = ?", key[:])
	}
	// One indexed range read covers the /64 and both range blocks.
	first, last := binaryRange(netip.PrefixFrom(addr, wafIPv6ProviderBlockBits))
	return query.Where("ip BETWEEN ? AND ?", first, last)
}

func CheckIP(db *gorm.DB, ip string) error {
	if ip == "" {
		return nil
	}
	status, err := GetWAFBlockStatus(db, ip)
	if err != nil {
		return err
	}
	if status.Blocked() {
		return errBlockedByWAF
	}
	return nil
}

// UnblockIP removes the failures of one kind after a success from ip. For
// IPv6 this covers the /64 the failures were counted for.
func UnblockIP(db *gorm.DB, ip string, uid int64) error {
	if ip == "" {
		return nil
	}
	addr, err := parseWAFAddr(ip)
	if err != nil {
		return err
	}
	// This runs on every successful authentication and there is almost never
	// a record to remove. SQLite takes its write lock for a DELETE before it
	// knows whether a row matches, so look first: like CheckIP this is a read
	// and does not queue behind other writers.
	var blockTimestamp uint64
	result := wafUnblockLookupQuery(db, addr, uid).Find(&blockTimestamp)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected < 1 {
		return nil
	}
	first, last := binaryRange(wafBlockRange(addr))
	return db.Unscoped().Delete(&WAF{}, "ip BETWEEN ? AND ? and block_identifier = ?", first, last, uid).Error
}

// wafUnblockLookupQuery finds whether UnblockIP has anything to remove. It
// runs after every successful authentication, so it must stay an indexed lookup on ip.
func wafUnblockLookupQuery(db *gorm.DB, addr netip.Addr, uid int64) *gorm.DB {
	first, last := binaryRange(wafBlockRange(addr))
	return db.Model(&WAF{}).Select("block_timestamp").Where("ip BETWEEN ? AND ? and block_identifier = ?", first, last, uid).Limit(1)
}

// BatchUnblockIP removes every record of the given addresses or prefixes. An
// IPv6 address stands for its /64, the range its failures are counted for.
// Invalid entries are skipped.
func BatchUnblockIP(db *gorm.DB, list []string) error {
	ranges := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		if p, err := netip.ParsePrefix(s); err == nil {
			if p.Addr().Is4In6() {
				continue // Ambiguous prefix length; IPv4 prefixes are written in IPv4 form.
			}
			ranges = append(ranges, p.Masked())
			continue
		}
		addr, err := parseWAFAddr(s)
		if err != nil {
			continue
		}
		ranges = append(ranges, wafBlockRange(addr))
	}
	if len(ranges) < 1 {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for _, r := range ranges {
			first, last := binaryRange(r)
			if err := tx.Unscoped().Delete(&WAF{}, "ip BETWEEN ? AND ?", first, last).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

var wafBlockReasonNames = map[uint8]string{
	WAFBlockReasonTypeLoginFail:        "login_failure",
	WAFBlockReasonTypeBruteForceToken:  "token_brute_force",
	WAFBlockReasonTypeAgentAuthFail:    "agent_auth_failure",
	WAFBlockReasonTypeManual:           "manual",
	WAFBlockReasonTypeBruteForceOauth2: "oauth2_brute_force",
}

func BlockIP(db *gorm.DB, ip string, reason uint8, uid int64) error {
	if ip == "" {
		return nil
	}
	ipBinary, err := utils.IPStringToBinary(ip)
	if err != nil {
		return err
	}
	w := WAF{
		IP:              ipBinary,
		BlockIdentifier: uid,
	}
	now := uint64(time.Now().Unix())

	var count any
	if reason == WAFBlockReasonTypeManual {
		count = 99999
	} else {
		count = gorm.Expr("count + 1")
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where(&w).Attrs(WAF{
			BlockReason:    reason,
			BlockTimestamp: now,
		}).FirstOrCreate(&w).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE nz_waf SET count = ?, block_reason = ?, block_timestamp = ? WHERE ip = ? and block_identifier = ?", count, reason, now, ipBinary, uid).Error
	}); err != nil {
		return err
	}
	logWAFFailure(db, ip, reason, uid)
	return nil
}

// logWAFFailure writes one line per recorded failure with the client address
// and the block it led to, so log-based tools such as fail2ban can act on it
// without guessing from HTTP responses. Keep the key=value format stable.
func logWAFFailure(db *gorm.DB, ip string, reason uint8, uid int64) {
	blockedRange, blockedUntil := "none", "none"
	if status, err := GetWAFBlockStatus(db, ip); err == nil && status.Blocked() {
		blockedRange = WAFRangeString(status.Range)
		blockedUntil = time.Unix(int64(min(status.Until, math.MaxInt64)), 0).UTC().Format(time.RFC3339)
	}
	reasonName, ok := wafBlockReasonNames[reason]
	if !ok {
		reasonName = "unknown"
	}
	log.Printf("NEZHA>> WAF failure recorded ip=%s reason=%s identifier=%d blocked_range=%s blocked_until=%s", ip, reasonName, uid, blockedRange, blockedUntil)
}

// The SQL form of isIPv4Record.
const sqlIsIPv4Record = "substr(ip, 1, 12) = X'00000000000000000000FFFF'"

// PruneExpiredBlocks deletes the records that no longer affect any block.
// BlockIP keeps one record per address and identifier, and only a later
// success from the same range or an administrator removes it, so without
// this the records of addresses that never come back stay forever. The
// conditions mirror evaluateWAFBlock: all records of a block range count
// together, manual blocks (count 99999) never end, and IPv6 records are kept
// while they still count towards a range block.
func PruneExpiredBlocks(db *gorm.DB) error {
	now := time.Now().Unix()
	// TOTAL is SUM in floating point: like powAdd, a huge count saturates instead of overflowing.
	const expired = "MAX(block_timestamp) + MAX(3, TOTAL(count) * TOTAL(count) * TOTAL(count) * TOTAL(count)) <= ?"
	if err := deleteInBatches(db, `DELETE FROM nz_waf WHERE ip IN (
			SELECT ip FROM nz_waf WHERE `+sqlIsIPv4Record+` GROUP BY ip
			HAVING `+expired+`
			LIMIT ?)`, now); err != nil {
		return err
	}
	return deleteInBatches(db, `DELETE FROM nz_waf WHERE NOT `+sqlIsIPv4Record+` AND substr(ip, 1, 8) IN (
			SELECT substr(ip, 1, 8) FROM nz_waf WHERE NOT `+sqlIsIPv4Record+` GROUP BY substr(ip, 1, 8)
			HAVING `+expired+` AND MAX(block_timestamp) + ? <= ?
			LIMIT ?)`, now, wafRangeBlockWindowSeconds, now)
}

func deleteInBatches(db *gorm.DB, statement string, args ...any) error {
	// Delete in batches so that a large table does not hold the sqlite write lock for long.
	const batchSize = 10000
	args = append(args, batchSize)
	for {
		result := db.Exec(statement, args...)
		if result.Error != nil {
			return result.Error
		}
		// Every selected range has at least one record, so a short batch was the last one.
		if result.RowsAffected < batchSize {
			return nil
		}
	}
}

// WAFBlockRecordGroup is one row of the blocked address list: the records of
// one block range (an IPv4 address or an IPv6 /64) and one identifier.
type WAFBlockRecordGroup struct {
	Range           netip.Prefix
	BlockIdentifier int64
	BlockReason     uint8
	BlockTimestamp  uint64
	Count           uint64
}

// ListWAFBlockRecordGroups lists the records grouped by block range and
// identifier, newest first, and the total number of groups.
func ListWAFBlockRecordGroups(db *gorm.DB, limit, offset int) ([]WAFBlockRecordGroup, int64, error) {
	// Mirrors wafBlockRange.
	const groupKey = "CASE WHEN " + sqlIsIPv4Record + " THEN ip ELSE substr(ip, 1, 8) END"
	var total int64
	if err := db.Raw("SELECT COUNT(*) FROM (SELECT 1 FROM nz_waf GROUP BY " + groupKey + ", block_identifier)").Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []struct {
		RangeKey        []byte
		BlockIdentifier int64
		BlockReason     uint8
		BlockTimestamp  uint64
		Count           float64
	}
	// With a single MAX aggregate, SQLite takes block_reason from the newest record.
	if err := db.Raw(`SELECT `+groupKey+` AS range_key, block_identifier, block_reason,
			MAX(block_timestamp) AS block_timestamp, TOTAL(count) AS count
		FROM nz_waf GROUP BY range_key, block_identifier
		ORDER BY block_timestamp DESC, range_key, block_identifier
		LIMIT ? OFFSET ?`, limit, offset).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	groups := make([]WAFBlockRecordGroup, 0, len(rows))
	for _, row := range rows {
		var key [16]byte
		copy(key[:], row.RangeKey)
		group := WAFBlockRecordGroup{
			Range:           wafBlockRange(netip.AddrFrom16(key).Unmap()),
			BlockIdentifier: row.BlockIdentifier,
			BlockReason:     row.BlockReason,
			BlockTimestamp:  row.BlockTimestamp,
			Count:           math.MaxUint64,
		}
		if row.Count < math.MaxUint64 {
			group.Count = uint64(row.Count)
		}
		groups = append(groups, group)
	}
	return groups, total, nil
}

func powAdd(x, y, z uint64) uint64 {
	base := big.NewInt(0).SetUint64(x)
	exp := big.NewInt(0).SetUint64(y)
	result := big.NewInt(1)
	result.Exp(base, exp, nil)
	result.Add(result, big.NewInt(0).SetUint64(z))
	if !result.IsUint64() {
		return ^uint64(0) // return max uint64 value on overflow
	}
	ret := result.Uint64()
	return utils.IfOr(ret < z+3, z+3, ret)
}
