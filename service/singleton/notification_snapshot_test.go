package singleton

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
)

func TestServiceRetryKeepsEachEventsMetrics(t *testing.T) {
	withTestLocalizer(t, "en_US")
	Conf = &ConfigClass{Config: &model.Config{}}
	oldCache, oldNotifications := Cache, NotificationShared
	t.Cleanup(func() { Cache, NotificationShared = oldCache, oldNotifications })
	Cache = cache.New(time.Minute, 0)
	n := &model.Notification{Common: model.Common{ID: 1}, Name: "hook"}
	nc := newNotificationClassWithItems(n)
	nc.UpdateGroup(&model.NotificationGroup{Common: model.Common{ID: 2}, Name: "probe"}, []uint64{n.ID})
	NotificationShared = nc
	service := &model.Service{Common: model.Common{ID: 3}, Name: "API", Type: model.TaskTypeHTTPGet, Target: "https://example.org", Notify: true, NotificationGroupID: 2}
	reporter := &model.Server{Common: model.Common{ID: 4}, Name: "probe", Host: &model.Host{}, GeoIP: &model.GeoIP{IP: model.IP{IPv4Addr: "192.0.2.1"}}}
	lease := reporter.AttachStateStream(alertTestStateStream{})
	servers := map[uint64]*model.Server{reporter.ID: reporter}
	send := func(last, next uint8, data string, percent, epoch uint64) {
		result := &pb.TaskResult{Id: service.ID, Type: model.TaskTypeHTTPGet, Successful: next == StatusGood, Data: data}
		notifyCheck(&ReportData{Reporter: reporter.ID, Data: result}, servers, service, result, last, next, percent, true, epoch)
	}
	type attempt struct {
		text, ip string
		cpu      float64
	}
	var attempts []attempt
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	nc.sendForTest = func(_ *model.Notification, text string, s *model.Server) error {
		attempts = append(attempts, attempt{text, s.GeoIP.IP.IPv4Addr, s.RuntimeSnapshot().State.CPU})
		if len(attempts) == 1 {
			close(started)
			<-release
			return errors.New("retry incident")
		}
		return nil
	}
	require.True(t, lease.UpdateState(&model.HostState{CPU: 11}, time.Now()))
	send(StatusGood, StatusDown, "timeout", 0, 1)
	nc.deliveryMu.Lock()
	worker := nc.serviceDelivery[service.ID]
	nc.deliveryMu.Unlock()
	require.NotNil(t, worker)
	t.Cleanup(func() { unblock(); nc.CancelServiceState(service.ID); <-worker.done })
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("incident did not start")
	}
	reporter.SwapGeoIP(model.GeoIP{IP: model.IP{IPv4Addr: "192.0.2.2"}})
	require.True(t, lease.UpdateState(&model.HostState{CPU: 77}, time.Now()))
	send(StatusDown, StatusGood, "Issuer|2030-01-01 00:00:00 +0000 UTC", 100, 2)
	reporter.SwapGeoIP(model.GeoIP{IP: model.IP{IPv4Addr: "192.0.2.3"}})
	require.True(t, lease.UpdateState(&model.HostState{CPU: 92}, time.Now()))
	unblock()
	select {
	case <-worker.done:
	case <-time.After(3 * time.Second):
		t.Fatal("pending recovery was not delivered")
	}
	incident := attempt{"🔴 [Down] API\nReporter: probe\nAvailability: 0%\nError: timeout", "192.****.1", 11}
	recovery := attempt{"🟢 [Good] API\nReporter: probe\nAvailability: 100%", "192.****.2", 77}
	require.Equal(t, []attempt{incident, incident, recovery}, attempts)
	require.Equal(t, "192.0.2.3", reporter.GeoIP.IP.IPv4Addr)
}

func TestServiceNotificationWhileReportingState(t *testing.T) {
	withTestLocalizer(t, "en_US")
	Conf = &ConfigClass{Config: &model.Config{}}
	probe := &model.Server{Host: &model.Host{}, GeoIP: &model.GeoIP{IP: model.IP{IPv6Addr: "::1"}}}
	lease := probe.AttachStateStream(alertTestStateStream{})
	require.True(t, lease.UpdateState(&model.HostState{}, time.Now()))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 100 {
			if !lease.UpdateState(&model.HostState{CPU: float64(i)}, time.Now()) {
				t.Error("state lease expired")
				return
			}
			probe.SwapGeoIP(model.GeoIP{IP: model.IP{IPv6Addr: "::1"}})
		}
	}()
	for range 20 {
		snapshot := serverExtForNotification(probe)[0]
		require.NotNil(t, snapshot.RuntimeSnapshot().State)
	}
	<-done
	masked := serverExtForNotification(probe)[0]
	require.NotContains(t, masked.GeoIP.IP.IPv6Addr, "::1")
	require.Contains(t, masked.GeoIP.IP.IPv6Addr, "****")
	Conf.EnablePlainIPInNotification = true
	require.Equal(t, "::1", serverExtForNotification(probe)[0].GeoIP.IP.IPv6Addr)
}

func TestLatencyNotificationPreservesThresholdCrossing(t *testing.T) {
	withTestLocalizer(t, "en_US")
	for _, c := range []struct {
		delay, threshold float32
		want             string
	}{
		{10.004, 10, "10.004 ms > 10.00 ms"},
		{4.996, 5, "4.996 ms < 5.00 ms"},
		{0.0001, 0, "0.0001 ms > 0.00 ms"},
		{1, 1.000001, "1.00 ms < 1.000001 ms"},
		{9.999, 10.001, "9.999 ms < 10.001 ms"},
	} {
		got := FormatServiceLatencyNotification("site", "probe", c.delay, c.threshold, c.delay > c.threshold)
		require.True(t, strings.HasSuffix(got, c.want), "got %s, want %s", got, c.want)
	}
}

func TestTranslatedNotificationMessages(t *testing.T) {
	for lang, reason := range map[string]string{
		"de_DE": "Server ist offline",
		"es_ES": "servidor está fuera de línea",
		"pt_BR": "servidor está offline",
		"ru_RU": "сервер не в сети",
		"ta_IN": "சேவையகம்",
	} {
		t.Run(lang, func(t *testing.T) {
			withTestLocalizer(t, lang)
			require.Contains(t, FormatTaskOfflineNotification("Backup", "db"), reason)
			require.NotContains(t, FormatTLSExpiringNotification("API", "2030"), "will expire within seven days")
			require.NotContains(t, FormatServiceStateNotification("API", StatusGood, "probe", 100, true, 14, ""), "Availability:")
		})
	}
}
