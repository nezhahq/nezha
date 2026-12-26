package singleton

import (
	"testing"
	"time"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/i18n"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/patrickmn/go-cache"
)

func TestNotifyCheckFormatsProbeErrorWhenPresent(t *testing.T) {
	oldCache, oldLocalizer, oldNotification := Cache, Localizer, NotificationShared
	Cache = cache.New(time.Minute, time.Minute)
	t.Cleanup(func() {
		Cache, Localizer, NotificationShared = oldCache, oldLocalizer, oldNotification
	})

	notification := &model.Notification{Common: model.Common{ID: 1}, Name: "hook"}
	nc := newNotificationClassWithItems(notification)
	nc.UpdateGroup(&model.NotificationGroup{Common: model.Common{ID: 2}, Name: "service"}, []uint64{notification.ID})
	NotificationShared = nc
	delivered := make(chan string, 1)
	var gotServer *model.Server
	nc.sendForTest = func(_ *model.Notification, message string, server *model.Server) error {
		gotServer = server
		delivered <- message
		return nil
	}

	service := &model.Service{Common: model.Common{ID: 3}, Name: "API", Notify: true, NotificationGroupID: 2}
	report := &ReportData{Reporter: 4}
	servers := map[uint64]*model.Server{4: {Common: model.Common{ID: 4}, Name: "probe"}}

	tests := []struct {
		name       string
		language   string
		upPercent  uint64
		hasStats   bool
		delay      float32
		probeError string
		want       string
	}{
		{
			name:      "recovery",
			language:  "en_US",
			upPercent: 100,
			hasStats:  true,
			delay:     12.5,
			want:      "🟢 [Good] API\nReporter: probe\nAvailability: 100% | Latency: 12.50 ms",
		},
		{
			name:       "probe still reports an error",
			language:   "en_US",
			probeError: "connection timed out",
			want:       "🟢 [Good] API\nReporter: probe\nError: connection timed out",
		},
		{
			name:      "translated recovery",
			language:  "zh_CN",
			upPercent: 100,
			hasStats:  true,
			want:      "🟢 [正常] API\n探测节点：probe\n可用率：100%",
		},
	}
	for index, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotServer = nil
			Localizer = i18n.NewLocalizer(tt.language, domain, "translations", i18n.Translations)
			notifyCheck(report, servers, service, &pb.TaskResult{Id: service.ID, Delay: tt.delay, Data: tt.probeError}, StatusDown, StatusGood, tt.upPercent, tt.hasStats, uint64(index))
			nc.deliveryMu.Lock()
			worker := nc.serviceDelivery[service.ID]
			nc.deliveryMu.Unlock()
			if worker != nil {
				t.Cleanup(func() {
					nc.CancelServiceState(service.ID)
					<-worker.done
				})
			}
			select {
			case got := <-delivered:
				if got != tt.want {
					t.Fatalf("notification = %q, want %q", got, tt.want)
				}
				if gotServer == nil || gotServer.Name != "probe" {
					t.Fatalf("server = %#v, want reporter server %q", gotServer, "probe")
				}
			case <-time.After(time.Second):
				t.Fatal("service notification was not delivered")
			}
		})
	}
}
