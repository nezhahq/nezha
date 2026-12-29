package singleton

import (
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/nezhahq/nezha/model"
)

func TestInitConfigFromPathRotatesJWTSecretKey(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "nezha-config-*.yaml")
	if err != nil {
		t.Fatalf("create temp config: %v", err)
	}
	if _, err := file.WriteString("jwt_secret_key: leaked-secret\nagent_secret_key: agent-secret\njwt_secret_key_last_rotated_version: v2.0.12\n"); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close temp config: %v", err)
	}

	originalConf := Conf
	originalVersion := Version
	originalTemplates := FrontendTemplates
	Version = "v2.0.13"
	FrontendTemplates = nil
	t.Cleanup(func() {
		Conf = originalConf
		Version = originalVersion
		FrontendTemplates = originalTemplates
	})

	if err := InitConfigFromPath(file.Name()); err != nil {
		t.Fatalf("init config: %v", err)
	}
	if Conf.JWTSecretKey == "leaked-secret" {
		t.Fatal("jwt_secret_key was not rotated")
	}
	if Conf.JWTSecretKeyLastRotatedVersion != model.JWTSecretKeyRotationBaselineVersion {
		t.Fatalf("jwt secret key marker = %q, want %q", Conf.JWTSecretKeyLastRotatedVersion, model.JWTSecretKeyRotationBaselineVersion)
	}

	saved, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	if strings.Contains(string(saved), "leaked-secret") {
		t.Fatalf("saved config still contains leaked jwt_secret_key: %s", saved)
	}
	if !strings.Contains(string(saved), "jwt_secret_key_last_rotated_version: v2.0.13") {
		t.Fatalf("saved config did not persist jwt secret key marker: %s", saved)
	}
}

func TestRemoveIgnoredIPNotificationServers(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "nezha-config-*.yaml")
	if err != nil {
		t.Fatalf("create temp config: %v", err)
	}
	if _, err := file.WriteString("ignored_ip_notification: \"1, 2, 3\"\n"); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close temp config: %v", err)
	}

	originalConf := Conf
	originalTemplates := FrontendTemplates
	FrontendTemplates = nil
	t.Cleanup(func() {
		Conf = originalConf
		FrontendTemplates = originalTemplates
	})

	if err := InitConfigFromPath(file.Name()); err != nil {
		t.Fatalf("init config: %v", err)
	}
	if !Conf.IgnoredIPNotificationServerIDs[1] || !Conf.IgnoredIPNotificationServerIDs[2] || !Conf.IgnoredIPNotificationServerIDs[3] {
		t.Fatalf("initial map = %#v, want IDs 1, 2, 3", Conf.IgnoredIPNotificationServerIDs)
	}

	if err := Conf.RemoveIgnoredIPNotificationServers([]uint64{2}); err != nil {
		t.Fatalf("remove server 2: %v", err)
	}
	if Conf.IgnoredIPNotification != "1,3" {
		t.Fatalf("ignored_ip_notification = %q, want %q", Conf.IgnoredIPNotification, "1,3")
	}
	if Conf.IgnoredIPNotificationServerIDs[2] || !Conf.IgnoredIPNotificationServerIDs[1] || !Conf.IgnoredIPNotificationServerIDs[3] {
		t.Fatalf("map after removing 2 = %#v", Conf.IgnoredIPNotificationServerIDs)
	}

	if err := Conf.RemoveIgnoredIPNotificationServers([]uint64{1, 3}); err != nil {
		t.Fatalf("remove remaining servers: %v", err)
	}
	if Conf.IgnoredIPNotification != "" {
		t.Fatalf("ignored_ip_notification = %q, want empty", Conf.IgnoredIPNotification)
	}
	if len(Conf.IgnoredIPNotificationServerIDs) != 0 {
		t.Fatalf("map after clearing = %#v, want empty", Conf.IgnoredIPNotificationServerIDs)
	}

	saved, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	if strings.Contains(string(saved), "ignored_ip_notification: \"1") || strings.Contains(string(saved), "1,3") {
		t.Fatalf("saved config still contains removed server IDs: %s", saved)
	}
}

func TestConfigSnapshotDuringServerRemoval(t *testing.T) {
	c := &ConfigClass{Config: &model.Config{}}
	c.EnableIPChangeNotification = true
	c.Cover = model.ConfigCoverIgnoreAll
	c.IPChangeNotificationGroupID = 7
	c.IgnoredIPNotification = "1,2"
	c.updateIgnoredIPNotificationID()
	before := c.SettingsSnapshot()
	var readers sync.WaitGroup
	readers.Go(func() {
		for range 100 {
			group, plain, notify := c.IPChangeNotification(2)
			if group != 7 || plain || !notify {
				t.Error("remaining server lost its notification group")
			}
			settings := c.SettingsSnapshot()
			if !settings.IgnoredIPNotificationServerIDs[2] ||
				settings.IgnoredIPNotificationServerIDs[1] != (settings.IgnoredIPNotification == "1,2") {
				t.Error("inconsistent IP change notification settings")
				return
			}
		}
	})
	if err := c.RemoveIgnoredIPNotificationServers([]uint64{1}); err != nil {
		t.Error(err)
	}
	readers.Wait()
	if _, _, notify := c.IPChangeNotification(1); notify {
		t.Error("removed server is still included")
	}
	c.Cover = model.ConfigCoverAll
	if _, _, notify := c.IPChangeNotification(2); notify {
		t.Error("excluded server should not receive notifications")
	}
	if _, _, notify := c.IPChangeNotification(3); !notify {
		t.Error("unlisted server should receive notifications")
	}
	c.EnableIPChangeNotification = false
	if _, _, notify := c.IPChangeNotification(3); notify {
		t.Error("disabled notifications must not be sent")
	}
	if !before.IgnoredIPNotificationServerIDs[1] || c.SettingsSnapshot().IgnoredIPNotificationServerIDs[1] {
		t.Fatal("removal must preserve the old snapshot and update the new one")
	}
}
