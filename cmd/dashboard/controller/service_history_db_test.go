package controller

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/i18n"
	"github.com/nezhahq/nezha/pkg/tsdb"
	"github.com/nezhahq/nezha/service/singleton"
)

func setupServiceHistoryDBFixture(t *testing.T, servers ...*model.Server) {
	t.Helper()

	originalDB := singleton.DB
	originalTSDB := singleton.TSDBShared
	originalLoc := singleton.Loc
	originalLocalizer := singleton.Localizer
	originalServer := singleton.ServerShared
	originalSentinel := singleton.ServiceSentinelShared
	originalCron := singleton.CronShared
	originalUserInfo := singleton.UserInfoMap

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "sqlite.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Cron{}, &model.Service{}, &model.Server{}, &model.User{}, &model.ServiceHistory{}))

	singleton.DB = db
	singleton.TSDBShared = nil
	singleton.Loc = time.UTC
	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)
	sc := singleton.NewEmptyServerClassForTest()
	for _, s := range servers {
		sc.InsertForTest(s)
	}
	singleton.ServerShared = sc
	singleton.CronShared = singleton.NewCronClass()
	sentinel, err := singleton.NewServiceSentinel(make(chan *model.Service, 4))
	require.NoError(t, err)
	singleton.ServiceSentinelShared = sentinel

	singleton.UserLock.Lock()
	singleton.UserInfoMap = map[uint64]model.UserInfo{
		100: {Role: model.RoleMember},
		200: {Role: model.RoleMember},
	}
	singleton.UserLock.Unlock()

	t.Cleanup(func() {
		sentinel.Close()
		singleton.CronShared.Close()
		_ = sqlDB.Close()
		singleton.ServiceSentinelShared = originalSentinel
		singleton.CronShared = originalCron
		singleton.DB = originalDB
		singleton.TSDBShared = originalTSDB
		singleton.Loc = originalLoc
		singleton.Localizer = originalLocalizer
		singleton.ServerShared = originalServer
		singleton.UserLock.Lock()
		singleton.UserInfoMap = originalUserInfo
		singleton.UserLock.Unlock()
	})
}

func addTestService(t *testing.T, svc *model.Service) *model.Service {
	t.Helper()
	require.NoError(t, singleton.DB.Create(svc).Error)
	require.NoError(t, singleton.ServiceSentinelShared.Update(svc))
	singleton.ServiceSentinelShared.UpdateServiceList()
	return svc
}

func newHistoryGinContext(id uint64, period string, user *model.User) *gin.Context {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	url := "/api/v1/test"
	if period != "" {
		url += "?period=" + period
	}
	c.Request = httptest.NewRequest(http.MethodGet, url, nil)
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatUint(id, 10)}}
	if user != nil {
		c.Set(model.CtxKeyAuthorizedUser, user)
	}
	return c
}

func TestQueryServiceHistoryFromDBDownsamplingAndSummary(t *testing.T) {
	s1 := &model.Server{Common: model.Common{ID: 1, UserID: 100}, Name: "srv-1"}
	s2 := &model.Server{Common: model.Common{ID: 2, UserID: 100}, Name: "srv-2"}
	sHidden := &model.Server{Common: model.Common{ID: 3, UserID: 200}, Name: "srv-other", HideForGuest: true}
	setupServiceHistoryDBFixture(t, s1, s2, sHidden)

	svc := addTestService(t, &model.Service{
		Common: model.Common{UserID: 100},
		Name:   "tcp-ping",
		Type:   model.TaskTypeTCPPing,
		Target: "example.com:443",
		Cover:  model.ServiceCoverAll,
	})

	// Pick aligned UTC buckets well inside the 7d window (30m buckets) and 30d window (2h buckets).
	// Anchor at now - 24h truncated to 2h so both 7d and 30d include the rows cleanly.
	anchor := time.Now().UTC().Add(-24 * time.Hour).Truncate(2 * time.Hour)
	shanghai := time.FixedZone("UTC+8", 8*3600)

	// Server 1:
	// - Bucket A [anchor, anchor+30m): 2 rows -> delays 10, 20 (avg 15), up 3+1=4, down 1+0=1 -> status 1 (4 > 1)
	// - Bucket B [anchor+30m, anchor+60m): 2 rows -> delays 30, 50 (avg 40), up 1+1=2, down 1+1=2 -> tie (2 == 2) -> status 0
	// - Bucket C [anchor+2h, anchor+2h30m): 2 legacy rows -> delays 100, 140 (avg 120), up 0, down 0 -> legacy status 1
	// - Bucket D [anchor+4h, anchor+4h30m): 1 row -> delay 5, up 0, down 2 -> status 0
	// Also test timezone offset (+08:00) and nanoseconds on Bucket A row 2.
	rows := []model.ServiceHistory{
		{CreatedAt: anchor.Add(5*time.Minute + 123456789*time.Nanosecond), ServiceID: svc.ID, ServerID: 1, AvgDelay: 10, Up: 3, Down: 1},
		{CreatedAt: anchor.Add(29*time.Minute + 59*time.Second + 987654321*time.Nanosecond).In(shanghai), ServiceID: svc.ID, ServerID: 1, AvgDelay: 20, Up: 1, Down: 0},
		{CreatedAt: anchor.Add(30 * time.Minute), ServiceID: svc.ID, ServerID: 1, AvgDelay: 30, Up: 1, Down: 1},
		{CreatedAt: anchor.Add(45 * time.Minute), ServiceID: svc.ID, ServerID: 1, AvgDelay: 50, Up: 1, Down: 1},
		{CreatedAt: anchor.Add(2*time.Hour + 1*time.Minute), ServiceID: svc.ID, ServerID: 1, AvgDelay: 100, Up: 0, Down: 0},
		{CreatedAt: anchor.Add(2*time.Hour + 20*time.Minute), ServiceID: svc.ID, ServerID: 1, AvgDelay: 140, Up: 0, Down: 0},
		{CreatedAt: anchor.Add(4*time.Hour + 10*time.Minute), ServiceID: svc.ID, ServerID: 1, AvgDelay: 5, Up: 0, Down: 2},
		// Summary row (server_id = 0) must be excluded.
		{CreatedAt: anchor.Add(10 * time.Minute), ServiceID: svc.ID, ServerID: 0, AvgDelay: 999, Up: 99, Down: 99},
		// Server 2: 1 row inside 7d and 1 row older than 7d (only visible in 30d).
		{CreatedAt: anchor.Add(10 * time.Minute), ServiceID: svc.ID, ServerID: 2, AvgDelay: 42, Up: 2, Down: 0},
		{CreatedAt: anchor.Add(-10 * 24 * time.Hour), ServiceID: svc.ID, ServerID: 2, AvgDelay: 80, Up: 1, Down: 1},
		// Hidden server owned by user 200: must be filtered out for user 100.
		{CreatedAt: anchor.Add(10 * time.Minute), ServiceID: svc.ID, ServerID: 3, AvgDelay: 11, Up: 1, Down: 0},
	}
	require.NoError(t, singleton.DB.Create(&rows).Error)

	member := &model.User{Common: model.Common{ID: 100}, Role: model.RoleMember}

	// 7d query (30m buckets)
	resp7d, err := getServiceHistory(newHistoryGinContext(svc.ID, "7d", member))
	require.NoError(t, err)
	require.Len(t, resp7d.Servers, 2, "hidden server 3 and server_id=0 must be excluded")
	require.Equal(t, uint64(1), resp7d.Servers[0].ServerID)
	require.Equal(t, uint64(2), resp7d.Servers[1].ServerID)

	st1 := resp7d.Servers[0].Stats
	// Row-weighted avg delay across 7 rows: (10+20+30+50+100+140+5)/7 = 355/7
	assert.InDelta(t, 355.0/7.0, st1.AvgDelay, 1e-9)
	assert.Equal(t, uint64(6), st1.TotalUp)
	assert.Equal(t, uint64(5), st1.TotalDown)
	assert.InDelta(t, float32(6)/float32(11)*100, st1.UpPercent, 1e-4)

	require.Len(t, st1.DataPoints, 4)
	assert.Equal(t, []model.DataPoint{
		{Timestamp: anchor.Unix() * 1000, Delay: 15, Status: 1},
		{Timestamp: anchor.Add(30*time.Minute).Unix() * 1000, Delay: 40, Status: 0},
		{Timestamp: anchor.Add(2*time.Hour).Unix() * 1000, Delay: 120, Status: 1},
		{Timestamp: anchor.Add(4*time.Hour).Unix() * 1000, Delay: 5, Status: 0},
	}, st1.DataPoints)

	// 30d query (2h buckets): Bucket A and Bucket B merge into [anchor, anchor+2h).
	resp30d, err := getServiceHistory(newHistoryGinContext(svc.ID, "30d", member))
	require.NoError(t, err)
	require.Len(t, resp30d.Servers, 2)

	st1_30d := resp30d.Servers[0].Stats
	assert.InDelta(t, 355.0/7.0, st1_30d.AvgDelay, 1e-9)
	assert.Equal(t, uint64(6), st1_30d.TotalUp)
	assert.Equal(t, uint64(5), st1_30d.TotalDown)
	require.Len(t, st1_30d.DataPoints, 3)
	// Merged [anchor, anchor+2h): (10+20+30+50)/4 = 27.5, up=6, down=3 -> status 1
	assert.Equal(t, []model.DataPoint{
		{Timestamp: anchor.Unix() * 1000, Delay: 27.5, Status: 1},
		{Timestamp: anchor.Add(2*time.Hour).Unix() * 1000, Delay: 120, Status: 1},
		{Timestamp: anchor.Add(4*time.Hour).Unix() * 1000, Delay: 5, Status: 0},
	}, st1_30d.DataPoints)

	// Server 2 sees both the recent row and the 10-day-old row in 30d.
	st2_30d := resp30d.Servers[1].Stats
	assert.InDelta(t, 61.0, st2_30d.AvgDelay, 1e-9)
	assert.Equal(t, uint64(3), st2_30d.TotalUp)
	assert.Equal(t, uint64(1), st2_30d.TotalDown)
	require.Len(t, st2_30d.DataPoints, 2)
	assert.Less(t, st2_30d.DataPoints[0].Timestamp, st2_30d.DataPoints[1].Timestamp)

	// Server chart endpoint (/server/{id}/service) uses the same 7d/30d buckets
	// and respects ServiceCover / SkipServers rules.
	skippedSvc := addTestService(t, &model.Service{
		Common:      model.Common{UserID: 100},
		Name:        "skipped-svc",
		Type:        model.TaskTypeTCPPing,
		Target:      "example.com:8443",
		Cover:       model.ServiceCoverAll,
		SkipServers: map[uint64]bool{1: true},
	})
	require.NoError(t, singleton.DB.Create(&model.ServiceHistory{
		CreatedAt: anchor.Add(15 * time.Minute), ServiceID: skippedSvc.ID, ServerID: 1, AvgDelay: 99, Up: 1, Down: 0,
	}).Error)

	serverInfos30d, err := listServerServices(newHistoryGinContext(1, "30d", member))
	require.NoError(t, err)
	require.Len(t, serverInfos30d, 1)
	assert.Equal(t, svc.ID, serverInfos30d[0].ServiceID)
	assert.Equal(t, []int64{
		anchor.Unix() * 1000,
		anchor.Add(2*time.Hour).Unix() * 1000,
		anchor.Add(4*time.Hour).Unix() * 1000,
	}, serverInfos30d[0].CreatedAt)
	assert.Equal(t, []float64{27.5, 120, 5}, serverInfos30d[0].AvgDelay)
}

func TestQueryServiceHistoryFromDBNonFiniteAndInvalidCreatedAt(t *testing.T) {
	s1 := &model.Server{Common: model.Common{ID: 1, UserID: 100}, Name: "srv-1"}
	s2 := &model.Server{Common: model.Common{ID: 2, UserID: 100}, Name: "srv-2"}
	setupServiceHistoryDBFixture(t, s1, s2)

	svc := addTestService(t, &model.Service{
		Common: model.Common{UserID: 100},
		Name:   "edge-svc",
		Type:   model.TaskTypeTCPPing,
		Target: "example.com:80",
		Cover:  model.ServiceCoverAll,
	})

	anchor := time.Now().UTC().Add(-2 * time.Hour).Truncate(30 * time.Minute)
	// Insert non-finite values (+Inf, -Inf, NaN->NULL) plus a valid 40ms row in one bucket.
	require.NoError(t, singleton.DB.Create(&[]model.ServiceHistory{
		{CreatedAt: anchor.Add(1 * time.Minute), ServiceID: svc.ID, ServerID: 1, AvgDelay: math.Inf(1), Up: 1, Down: 0},
		{CreatedAt: anchor.Add(2 * time.Minute), ServiceID: svc.ID, ServerID: 1, AvgDelay: math.Inf(-1), Up: 1, Down: 0},
		{CreatedAt: anchor.Add(3 * time.Minute), ServiceID: svc.ID, ServerID: 1, AvgDelay: math.NaN(), Up: 0, Down: 1},
		{CreatedAt: anchor.Add(4 * time.Minute), ServiceID: svc.ID, ServerID: 1, AvgDelay: 40, Up: 1, Down: 0},
	}).Error)

	// Insert rows with unparseable created_at that still sort >= since lexicographically.
	// Server 1 has both valid and invalid rows; Server 2 has only an invalid row.
	require.NoError(t, singleton.DB.Exec(
		`INSERT INTO service_histories (created_at, updated_at, service_id, server_id, avg_delay, up, down, data) VALUES (?, ?, ?, ?, ?, ?, ?, '')`,
		"not-a-timestamp", "not-a-timestamp", svc.ID, 1, 60.0, 2, 1,
	).Error)
	require.NoError(t, singleton.DB.Exec(
		`INSERT INTO service_histories (created_at, updated_at, service_id, server_id, avg_delay, up, down, data) VALUES (?, ?, ?, ?, ?, ?, ?, '')`,
		"not-a-timestamp", "not-a-timestamp", svc.ID, 2, 25.0, 1, 1,
	).Error)

	member := &model.User{Common: model.Common{ID: 100}, Role: model.RoleMember}
	resp, err := getServiceHistory(newHistoryGinContext(svc.ID, "7d", member))
	require.NoError(t, err)
	require.Len(t, resp.Servers, 2)

	// Server 1: 1 valid point (delay = (0+0+0+40)/4 = 10, up=3, down=1 -> status 1),
	// summary includes the invalid row: avg_delay = (0+0+0+40+60)/5 = 20, up=5, down=2.
	st1 := resp.Servers[0].Stats
	require.Len(t, st1.DataPoints, 1)
	assert.Equal(t, anchor.Unix()*1000, st1.DataPoints[0].Timestamp)
	assert.InDelta(t, 10.0, st1.DataPoints[0].Delay, 1e-9)
	assert.Equal(t, uint8(1), st1.DataPoints[0].Status)
	assert.InDelta(t, 20.0, st1.AvgDelay, 1e-9)
	assert.Equal(t, uint64(5), st1.TotalUp)
	assert.Equal(t, uint64(2), st1.TotalDown)

	// Server 2: no valid points, but summary still reflects the row without failing.
	st2 := resp.Servers[1].Stats
	assert.Empty(t, st2.DataPoints)
	assert.InDelta(t, 25.0, st2.AvgDelay, 1e-9)
	assert.Equal(t, uint64(1), st2.TotalUp)
	assert.Equal(t, uint64(1), st2.TotalDown)

	// Response must marshal cleanly to JSON (no NaN/Inf leak).
	_, err = json.Marshal(resp)
	require.NoError(t, err)

	// /server/{id}/service: server 1 returns the 1 valid point; server 2 omits the service (0 valid points).
	infos1, err := listServerServices(newHistoryGinContext(1, "7d", member))
	require.NoError(t, err)
	require.Len(t, infos1, 1)
	assert.Equal(t, []int64{anchor.Unix() * 1000}, infos1[0].CreatedAt)
	assert.Equal(t, []float64{10.0}, infos1[0].AvgDelay)

	infos2, err := listServerServices(newHistoryGinContext(2, "7d", member))
	require.NoError(t, err)
	assert.Empty(t, infos2)
}

func TestQueryServiceHistoryFromDBGuestRestrictions(t *testing.T) {
	s1 := &model.Server{Common: model.Common{ID: 1, UserID: 100}, Name: "public-srv"}
	sHidden := &model.Server{Common: model.Common{ID: 2, UserID: 100}, Name: "hidden-srv", HideForGuest: true}
	setupServiceHistoryDBFixture(t, s1, sHidden)

	svc := addTestService(t, &model.Service{
		Common: model.Common{UserID: 100},
		Name:   "public-svc",
		Type:   model.TaskTypeTCPPing,
		Target: "example.com:80",
		Cover:  model.ServiceCoverAll,
	})

	now := time.Now().UTC().Add(-10 * time.Minute)
	require.NoError(t, singleton.DB.Create(&[]model.ServiceHistory{
		{CreatedAt: now, ServiceID: svc.ID, ServerID: 1, AvgDelay: 12, Up: 2, Down: 0},
		{CreatedAt: now, ServiceID: svc.ID, ServerID: 2, AvgDelay: 15, Up: 2, Down: 0},
	}).Error)

	// Guest can read 1d and only sees public-srv.
	resp1d, err := getServiceHistory(newHistoryGinContext(svc.ID, "1d", nil))
	require.NoError(t, err)
	require.Len(t, resp1d.Servers, 1)
	assert.Equal(t, uint64(1), resp1d.Servers[0].ServerID)

	// Guest is rejected for 7d and 30d on both endpoints.
	for _, period := range []string{"7d", "30d"} {
		_, err := getServiceHistory(newHistoryGinContext(svc.ID, period, nil))
		require.Error(t, err, "guest getServiceHistory period=%s", period)
		_, err = listServerServices(newHistoryGinContext(1, period, nil))
		require.Error(t, err, "guest listServerServices period=%s", period)
	}
}

func TestSQLiteDownsampleMatchesTSDBChartShape(t *testing.T) {
	s1 := &model.Server{Common: model.Common{ID: 1, UserID: 100}, Name: "srv-1"}
	setupServiceHistoryDBFixture(t, s1)

	svc := addTestService(t, &model.Service{
		Common: model.Common{UserID: 100},
		Name:   "parity-svc",
		Type:   model.TaskTypeTCPPing,
		Target: "example.com:443",
		Cover:  model.ServiceCoverAll,
	})

	tsdbInst, err := tsdb.Open(&tsdb.Config{
		DataPath:           filepath.Join(t.TempDir(), "tsdb"),
		RetentionDays:      35,
		MinFreeDiskSpaceGB: 0,
		DedupInterval:      time.Second,
	})
	require.NoError(t, err)
	defer tsdbInst.Close()

	// Write identical synthetic points into both SQLite and TSDB:
	// - Historical points spanning 12 days (well away from 1d/7d/30d window cutoffs)
	// - Dense recent points (15s apart within the last 2h) so 1d (30s buckets) merges multiple rows.
	now := time.Now().UTC()
	base := now.Add(-12 * 24 * time.Hour).Truncate(2 * time.Hour)
	var timestamps []time.Time
	for i := range 240 {
		ts := base.Add(time.Duration(i)*45*time.Minute + 10*time.Minute)
		if ts.After(now.Add(-25 * time.Hour)) {
			break
		}
		// Keep a 5-minute buffer around the 7d boundary to avoid wall-clock races.
		if math.Abs(now.Add(-7*24*time.Hour).Sub(ts).Seconds()) < 300 {
			continue
		}
		timestamps = append(timestamps, ts)
	}
	recentBase := now.Add(-2 * time.Hour).Truncate(time.Minute)
	for i := range 16 {
		timestamps = append(timestamps, recentBase.Add(time.Duration(i)*15*time.Second+3*time.Second))
	}

	var dbRows []model.ServiceHistory
	for i, ts := range timestamps {
		delay := 20.0 + float64(i%17)*3.5
		ok := i%5 != 0
		var up, down uint64
		if ok {
			up = 1
		} else {
			down = 1
		}
		dbRows = append(dbRows, model.ServiceHistory{
			CreatedAt: ts,
			ServiceID: svc.ID,
			ServerID:  1,
			AvgDelay:  delay,
			Up:        up,
			Down:      down,
		})
		require.NoError(t, tsdbInst.WriteServiceMetrics(&tsdb.ServiceMetrics{
			ServiceID:  svc.ID,
			ServerID:   1,
			Timestamp:  ts,
			Delay:      delay,
			Successful: ok,
		}))
	}
	require.NoError(t, singleton.DB.Create(&dbRows).Error)
	tsdbInst.Flush()

	member := &model.User{Common: model.Common{ID: 100}, Role: model.RoleMember}
	for _, period := range []string{"1d", "7d", "30d"} {
		singleton.TSDBShared = nil
		sqlHist, err := getServiceHistory(newHistoryGinContext(svc.ID, period, member))
		require.NoError(t, err)
		sqlSrv, err := listServerServices(newHistoryGinContext(1, period, member))
		require.NoError(t, err)

		singleton.TSDBShared = tsdbInst
		tsdbHist, err := getServiceHistory(newHistoryGinContext(svc.ID, period, member))
		require.NoError(t, err)
		tsdbSrv, err := listServerServices(newHistoryGinContext(1, period, member))
		require.NoError(t, err)

		require.Len(t, sqlHist.Servers, 1)
		require.Len(t, tsdbHist.Servers, 1)
		a, b := sqlHist.Servers[0].Stats, tsdbHist.Servers[0].Stats
		assert.Equal(t, b.TotalUp, a.TotalUp, "period=%s TotalUp", period)
		assert.Equal(t, b.TotalDown, a.TotalDown, "period=%s TotalDown", period)
		assert.InDelta(t, b.AvgDelay, a.AvgDelay, 1e-6, "period=%s AvgDelay", period)
		assert.InDelta(t, b.UpPercent, a.UpPercent, 1e-4, "period=%s UpPercent", period)
		require.Len(t, a.DataPoints, len(b.DataPoints), "period=%s DataPoints len", period)
		for i := range b.DataPoints {
			assert.Equal(t, b.DataPoints[i].Timestamp, a.DataPoints[i].Timestamp, "period=%s pt %d ts", period, i)
			assert.InDelta(t, b.DataPoints[i].Delay, a.DataPoints[i].Delay, 1e-6, "period=%s pt %d delay", period, i)
			assert.Equal(t, b.DataPoints[i].Status, a.DataPoints[i].Status, "period=%s pt %d status", period, i)
		}

		require.Len(t, sqlSrv, 1)
		require.Len(t, tsdbSrv, 1)
		assert.Equal(t, tsdbSrv[0].CreatedAt, sqlSrv[0].CreatedAt, "period=%s server CreatedAt", period)
		require.Len(t, sqlSrv[0].AvgDelay, len(tsdbSrv[0].AvgDelay))
		for i := range tsdbSrv[0].AvgDelay {
			assert.InDelta(t, tsdbSrv[0].AvgDelay[i], sqlSrv[0].AvgDelay[i], 1e-6, "period=%s server delay %d", period, i)
		}
	}
	singleton.TSDBShared = nil
}

func TestServerServiceHistoryIncludesOnlyPingMonitors(t *testing.T) {
	setupServiceHistoryDBFixture(t, &model.Server{Common: model.Common{ID: 1, UserID: 100}, Name: "srv-1"})

	tsdbInst, err := tsdb.Open(&tsdb.Config{
		DataPath:      filepath.Join(t.TempDir(), "tsdb"),
		RetentionDays: 35,
		DedupInterval: time.Second,
	})
	require.NoError(t, err)
	defer tsdbInst.Close()

	now := time.Now().UTC().Add(-time.Hour)
	var pingIDs []uint64
	var httpID uint64
	for _, monitor := range []struct {
		name   string
		typ    uint8
		target string
	}{
		{"http-get", model.TaskTypeHTTPGet, "https://example.com"},
		{"icmp-ping", model.TaskTypeICMPPing, "example.com"},
		{"tcp-ping", model.TaskTypeTCPPing, "example.com:443"},
	} {
		svc := addTestService(t, &model.Service{
			Common: model.Common{UserID: 100},
			Name:   monitor.name,
			Type:   monitor.typ,
			Target: monitor.target,
			Cover:  model.ServiceCoverAll,
		})
		// Both backends hold a per-server sample for every type, so each
		// subtest fails if the type filter is removed.
		require.NoError(t, tsdbInst.WriteServiceMetrics(&tsdb.ServiceMetrics{
			ServiceID: svc.ID, ServerID: 1, Timestamp: now, Delay: 10, Successful: true,
		}))
		require.NoError(t, singleton.DB.Create(&model.ServiceHistory{
			ServiceID: svc.ID, ServerID: 1, CreatedAt: now, AvgDelay: 10, Up: 1,
		}).Error)
		if monitor.typ == model.TaskTypeHTTPGet {
			httpID = svc.ID
		} else {
			pingIDs = append(pingIDs, svc.ID)
		}
	}
	tsdbInst.Flush()

	member := &model.User{Common: model.Common{ID: 100}, Role: model.RoleMember}
	for _, backend := range []struct {
		name string
		db   *tsdb.TSDB
	}{{"SQLite", nil}, {"TSDB", tsdbInst}} {
		t.Run(backend.name, func(t *testing.T) {
			singleton.TSDBShared = backend.db
			history, err := listServerServices(newHistoryGinContext(1, "1d", member))
			require.NoError(t, err)
			var ids []uint64
			for _, service := range history {
				ids = append(ids, service.ServiceID)
			}
			require.ElementsMatch(t, pingIDs, ids)
		})
	}

	singleton.TSDBShared = tsdbInst
	httpHistory, err := getServiceHistory(newHistoryGinContext(httpID, "1d", member))
	require.NoError(t, err)
	require.Len(t, httpHistory.Servers, 1)
	require.NotEmpty(t, httpHistory.Servers[0].Stats.DataPoints)
}

func TestDownsampleQueriesUseServiceHistoryIndexes(t *testing.T) {
	setupServiceHistoryDBFixture(t)
	now := time.Now().UTC().Add(-7 * 24 * time.Hour)

	cases := []struct {
		name  string
		sql   string
		args  []any
		index string
	}{
		{
			name:  "service history buckets",
			sql:   queryServiceHistoryBucketsSQL,
			args:  []any{1800, 1800, 1, now},
			index: "idx_service_histories_service_id_created_at",
		},
		{
			name:  "server services buckets",
			sql:   queryServerServicesBucketsSQL,
			args:  []any{1800, 1800, 1, now},
			index: "idx_service_histories_server_id_created_at",
		},
	}

	for _, tc := range cases {
		rows, err := singleton.DB.Raw("EXPLAIN QUERY PLAN "+tc.sql, tc.args...).Rows()
		require.NoError(t, err)
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			plan = append(plan, detail)
		}
		require.NoError(t, rows.Close())
		joined := strings.Join(plan, " | ")
		assert.Contains(t, joined, "SEARCH service_histories USING INDEX "+tc.index+" (", tc.name)
		assert.NotContains(t, joined, "SCAN service_histories", tc.name)
	}
}

// The service history charts are public: their SQLite queries end with the
// request, and a database error is logged and answered as the generic
// "database error" instead of SQLite's text.
func TestServiceHistoryChartsBoundQueriesAndHideDatabaseErrors(t *testing.T) {
	s1 := &model.Server{Common: model.Common{ID: 1, UserID: 100}, Name: "public-srv"}
	setupServiceHistoryDBFixture(t, s1)
	svc := addTestService(t, &model.Service{
		Common: model.Common{UserID: 100},
		Name:   "public-svc",
		Type:   model.TaskTypeTCPPing,
		Target: "example.com:80",
		Cover:  model.ServiceCoverAll,
	})
	require.NoError(t, singleton.DB.Create(&model.ServiceHistory{
		CreatedAt: time.Now().UTC().Add(-10 * time.Minute), ServiceID: svc.ID, ServerID: 1, AvgDelay: 12, Up: 2,
	}).Error)

	// A request that has gone away cancels the query.
	cancelled := func(c *gin.Context) *gin.Context {
		ctx, cancel := context.WithCancel(c.Request.Context())
		cancel()
		c.Request = c.Request.WithContext(ctx)
		return c
	}
	_, err := getServiceHistory(cancelled(newHistoryGinContext(svc.ID, "1d", nil)))
	require.ErrorIs(t, unwrapGormError(t, err), context.Canceled)
	_, err = listServerServices(cancelled(newHistoryGinContext(1, "1d", nil)))
	require.ErrorIs(t, unwrapGormError(t, err), context.Canceled)

	// SQLite's error text stays in the log.
	require.NoError(t, singleton.DB.Exec("DROP TABLE service_histories").Error)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/v1/service/:id/history", commonHandler(getServiceHistory))
	r.GET("/api/v1/server/:id/service", commonHandler(listServerServices))
	for _, path := range []string{
		"/api/v1/service/" + strconv.FormatUint(svc.ID, 10) + "/history",
		"/api/v1/server/1/service",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		var resp struct {
			Success bool   `json:"success"`
			Error   string `json:"error"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), path)
		assert.False(t, resp.Success, path)
		assert.Equal(t, "database error", resp.Error, path)
		assert.NotContains(t, w.Body.String(), "service_histories", path)
	}
}

// unwrapGormError returns the database error a *gormError carries.
func unwrapGormError(t *testing.T, err error) error {
	t.Helper()
	var ge *gormError
	require.ErrorAs(t, err, &ge)
	require.Len(t, ge.a, 1)
	inner, ok := ge.a[0].(error)
	require.True(t, ok)
	return inner
}
