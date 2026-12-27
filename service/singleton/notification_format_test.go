package singleton

import (
	"testing"
	"time"

	"github.com/patrickmn/go-cache"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/i18n"
)

func withTestLocalizer(t *testing.T, lang string) {
	t.Helper()
	oldLocalizer := Localizer
	oldConf := Conf
	t.Cleanup(func() {
		Localizer = oldLocalizer
		Conf = oldConf
	})
	if Conf == nil {
		Conf = &ConfigClass{Config: &model.Config{}}
	}
	Localizer = i18n.NewLocalizer(lang, domain, "translations", i18n.Translations)
}

func TestFormatAlertNotification(t *testing.T) {
	withTestLocalizer(t, "en_US")
	Conf = &ConfigClass{Config: &model.Config{EnablePlainIPInNotification: false}}

	t.Run("incident without IP omits empty parentheses", func(t *testing.T) {
		server := &model.Server{Name: "node-1", GeoIP: &model.GeoIP{}}
		got := FormatAlertNotification(false, server, "Status")
		want := "🔴 [Incident] Status\nServer: node-1"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("incident with nil GeoIP does not panic", func(t *testing.T) {
		server := &model.Server{Name: "node-2"}
		got := FormatAlertNotification(false, server, "Offline")
		want := "🔴 [Incident] Offline\nServer: node-2"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("resolved with IP includes desensitized IP", func(t *testing.T) {
		server := &model.Server{
			Name:  "node-3",
			GeoIP: &model.GeoIP{IP: model.IP{IPv4Addr: "203.0.113.10"}},
		}
		got := FormatAlertNotification(true, server, "Status")
		want := "🟢 [Resolved] Status\nServer: node-3\nIP: 203.****.10"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("zh_CN alert", func(t *testing.T) {
		Localizer = i18n.NewLocalizer("zh_CN", domain, "translations", i18n.Translations)
		server := &model.Server{Name: "node-1", GeoIP: &model.GeoIP{}}
		got := FormatAlertNotification(false, server, "Status")
		want := "🔴 [告警] Status\n服务器：node-1"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestFormatServiceStateNotification(t *testing.T) {
	tests := []struct {
		name      string
		lang      string
		stateCode uint8
		reporter  string
		upPercent uint64
		hasStats  bool
		delay     float32
		probeErr  string
		want      string
	}{
		{
			name:      "low availability with stats and latency zh_CN",
			lang:      "zh_CN",
			stateCode: StatusLowAvailability,
			reporter:  "probe-1",
			upPercent: 85,
			hasStats:  true,
			delay:     128.456,
			want:      "🟡 [低可用] Example Service\n探测节点：probe-1\n可用率：85% | 延迟：128.46 ms",
		},
		{
			name:      "down without latency",
			lang:      "en_US",
			stateCode: StatusDown,
			reporter:  "probe-1",
			upPercent: 0,
			hasStats:  true,
			probeErr:  "dial timeout",
			want:      "🔴 [Down] Example Service\nReporter: probe-1\nAvailability: 0%\nError: dial timeout",
		},
		{
			name:      "no data with delay only",
			lang:      "en_US",
			stateCode: StatusNoData,
			reporter:  "probe-1",
			delay:     10.2,
			want:      "⚪ [No Data] Example Service\nReporter: probe-1\nLatency: 10.20 ms",
		},
		{
			name:      "good zh_TW",
			lang:      "zh_TW",
			stateCode: StatusGood,
			reporter:  "probe-2",
			upPercent: 100,
			hasStats:  true,
			delay:     24.1,
			want:      "🟢 [正常] Example Service\n探測節點：probe-2\n可用率：100% | 延遲：24.10 ms",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withTestLocalizer(t, tt.lang)
			got := FormatServiceStateNotification("Example Service", tt.stateCode, tt.reporter, tt.upPercent, tt.hasStats, tt.delay, tt.probeErr)
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFormatServiceLatencyNotification(t *testing.T) {
	withTestLocalizer(t, "en_US")
	gotHigh := FormatServiceLatencyNotification("API", "probe-1", 123.456, 100, true)
	wantHigh := "🟡 [Latency] API\nReporter: probe-1\nLatency: 123.46 ms > 100.00 ms"
	if gotHigh != wantHigh {
		t.Fatalf("high latency = %q, want %q", gotHigh, wantHigh)
	}

	gotLow := FormatServiceLatencyNotification("API", "probe-1", 5.5, 10, false)
	wantLow := "🟡 [Latency] API\nReporter: probe-1\nLatency: 5.50 ms < 10.00 ms"
	if gotLow != wantLow {
		t.Fatalf("low latency = %q, want %q", gotLow, wantLow)
	}

	Localizer = i18n.NewLocalizer("zh_CN", domain, "translations", i18n.Translations)
	gotZH := FormatServiceLatencyNotification("API", "probe-1", 123.456, 100, true)
	wantZH := "🟡 [延迟告警] API\n探测节点：probe-1\n延迟：123.46 ms > 100.00 ms"
	if gotZH != wantZH {
		t.Fatalf("zh_CN latency = %q, want %q", gotZH, wantZH)
	}
}

func TestFormatTLSNotifications(t *testing.T) {
	withTestLocalizer(t, "en_US")

	gotErr := FormatTLSFetchErrorNotification("HTTPS Site", "probe-hk", "SSL证书错误：x509 expired")
	wantErr := "🔴 [TLS] HTTPS Site\nFailed to fetch certificate info\nReporter: probe-hk\nError: SSL证书错误：x509 expired"
	if gotErr != wantErr {
		t.Fatalf("tls fetch error = %q, want %q", gotErr, wantErr)
	}

	gotExp := FormatTLSExpiringNotification("HTTPS Site", "2026-12-30 12:00:00")
	wantExp := "🟡 [TLS] HTTPS Site\nThe TLS certificate will expire within seven days\nExpires at: 2026-12-30 12:00:00"
	if gotExp != wantExp {
		t.Fatalf("tls expiring = %q, want %q", gotExp, wantExp)
	}

	gotChg := FormatTLSChangedNotification("HTTPS Site", "Let's Encrypt", "2026-12-30 12:00:00", "ZeroSSL", "2027-03-30 12:00:00")
	wantChg := "🔵 [TLS] HTTPS Site\nTLS certificate changed\nOld: Let's Encrypt (2026-12-30 12:00:00)\nNew: ZeroSSL (2027-03-30 12:00:00)"
	if gotChg != wantChg {
		t.Fatalf("tls changed = %q, want %q", gotChg, wantChg)
	}

	Localizer = i18n.NewLocalizer("zh_CN", domain, "translations", i18n.Translations)
	gotChgZH := FormatTLSChangedNotification("HTTPS Site", "Let's Encrypt", "2026-12-30 12:00:00", "ZeroSSL", "2027-03-30 12:00:00")
	wantChgZH := "🔵 [TLS] HTTPS Site\nTLS 证书已变更\n旧证书：Let's Encrypt（2026-12-30 12:00:00）\n新证书：ZeroSSL（2027-03-30 12:00:00）"
	if gotChgZH != wantChgZH {
		t.Fatalf("zh_CN tls changed = %q, want %q", gotChgZH, wantChgZH)
	}
}

func TestFormatIPAndTaskNotifications(t *testing.T) {
	withTestLocalizer(t, "en_US")

	gotIP := FormatIPChangedNotification("edge-1", "198.****.1", "203.****.2")
	wantIP := "🔵 [IP Changed] edge-1\nOld IP: 198.****.1\nNew IP: 203.****.2"
	if gotIP != wantIP {
		t.Fatalf("ip changed = %q, want %q", gotIP, wantIP)
	}

	gotTaskEmpty := FormatTaskResultNotification(true, "Backup", "db-1", "   \n  ")
	wantTaskEmpty := "🟢 [Scheduled Task Executed Successfully] Backup\nServer: db-1"
	if gotTaskEmpty != wantTaskEmpty {
		t.Fatalf("task empty = %q, want %q", gotTaskEmpty, wantTaskEmpty)
	}

	gotTaskFail := FormatTaskResultNotification(false, "Backup", "db-1", "exit status 1")
	wantTaskFail := "🔴 [Scheduled Task Executed Failed] Backup\nServer: db-1\nexit status 1"
	if gotTaskFail != wantTaskFail {
		t.Fatalf("task fail = %q, want %q", gotTaskFail, wantTaskFail)
	}

	gotOffline := FormatTaskOfflineNotification("Backup", "db-1")
	wantOffline := "🔴 [Task Failed] Backup\nServer: db-1\nReason: server is offline and cannot execute the task"
	if gotOffline != wantOffline {
		t.Fatalf("task offline = %q, want %q", gotOffline, wantOffline)
	}

	Localizer = i18n.NewLocalizer("zh_CN", domain, "translations", i18n.Translations)
	gotOfflineZH := FormatTaskOfflineNotification("Backup", "db-1")
	wantOfflineZH := "🔴 [任务失败] Backup\n服务器：db-1\n原因：服务器离线，无法执行任务"
	if gotOfflineZH != wantOfflineZH {
		t.Fatalf("zh_CN task offline = %q, want %q", gotOfflineZH, wantOfflineZH)
	}
}

func TestSendServiceStateForwardsServer(t *testing.T) {
	oldCache := Cache
	Cache = cache.New(time.Minute, time.Minute)
	t.Cleanup(func() { Cache = oldCache })

	notification := &model.Notification{Common: model.Common{ID: 1}, Name: "hook"}
	nc := newNotificationClassWithItems(notification)
	nc.UpdateGroup(&model.NotificationGroup{Common: model.Common{ID: 2}, Name: "service"}, []uint64{notification.ID})

	gotServerCh := make(chan *model.Server, 1)
	nc.sendForTest = func(_ *model.Notification, _ string, server *model.Server) error {
		gotServerCh <- server
		return nil
	}

	reporter := &model.Server{
		Common: model.Common{ID: 9},
		Name:   "probe-9",
		GeoIP:  &model.GeoIP{IP: model.IP{IPv4Addr: "203.0.113.9"}},
	}
	nc.SendServiceState(10, 2, "msg", "label-1", reporter)
	t.Cleanup(func() {
		nc.deliveryMu.Lock()
		worker := nc.serviceDelivery[10]
		nc.deliveryMu.Unlock()
		if worker != nil {
			nc.CancelServiceState(10)
			<-worker.done
		}
	})

	select {
	case got := <-gotServerCh:
		if got == nil || got.Name != "probe-9" || got.GeoIP == nil || got.GeoIP.IP.IPv4Addr != "203.0.113.9" {
			t.Fatalf("forwarded server = %#v, want probe-9 with IP 203.0.113.9", got)
		}
	case <-time.After(time.Second):
		t.Fatal("service notification was not delivered")
	}
}
