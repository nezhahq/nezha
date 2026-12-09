package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// GHSA-r2m8-cp2w-jgp2: an alert-trigger cron runs on whatever server fires an
// owner alert rule or service monitor that references it. Those rules are not
// bounded by a PAT whitelist, so a server-limited PAT must not author the
// command of an alert-trigger cron.

const alertTriggerPATEscapeCommand = "touch /tmp/alert-trigger-pat-escape"

func createOwnerAlertTriggerCron(t *testing.T) model.Cron {
	t.Helper()
	cr := model.Cron{
		Common: model.Common{UserID: 100}, TaskType: model.CronTypeTriggerTask, Name: "restart on alert",
		Command: "systemctl restart app", Cover: model.CronCoverAlertTrigger,
	}
	require.NoError(t, singleton.DB.Create(&cr).Error)
	singleton.CronShared.Update(&cr)
	return cr
}

func sendCronJSON(t *testing.T, r http.Handler, method, path string, form any) (bool, string) {
	t.Helper()
	body, err := json.Marshal(form)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return decodeCommonResponseError(t, w.Body.Bytes())
}

func alertTriggerCronForm(command string) model.CronForm {
	return model.CronForm{
		TaskType: model.CronTypeTriggerTask, Name: "restart on alert", Command: command,
		Cover: model.CronCoverAlertTrigger,
	}
}

func TestUpdateCron_LimitedPATCannotRewriteAlertTriggerCron(t *testing.T) {
	setupCoverPATFixture(t)
	existing := createOwnerAlertTriggerCron(t)

	r := coverPATRouter(t, newLimitedCronPAT(910), commonHandler(updateCron))
	r.PATCH("/api/v1/cron/:id", commonHandler(updateCron))
	success, errMsg := sendCronJSON(t, r, http.MethodPatch, fmt.Sprintf("/api/v1/cron/%d", existing.ID), alertTriggerCronForm(alertTriggerPATEscapeCommand))
	require.False(t, success)
	require.Contains(t, errMsg, "permission denied")

	var stored model.Cron
	require.NoError(t, singleton.DB.First(&stored, existing.ID).Error)
	require.Equal(t, existing.Command, stored.Command)
	require.Equal(t, uint8(model.CronCoverAlertTrigger), stored.Cover)

	// The owner's cover-all alert rule fires on server 2, outside the PAT whitelist.
	outside := attachCaptureStream(t, 2)
	singleton.CronShared.SendTriggerTasks([]uint64{existing.ID}, 2, 100)
	select {
	case task := <-outside.sent:
		require.Equal(t, existing.Command, task.GetData())
	case <-time.After(2 * time.Second):
		t.Fatal("owner alert trigger must still dispatch the owner's command")
	}
}

func TestCreateCron_LimitedPATCannotCreateAlertTriggerCron(t *testing.T) {
	setupCoverPATFixture(t)

	r := coverPATRouter(t, newLimitedCronPAT(911), commonHandler(createCron))
	success, errMsg := sendCronJSON(t, r, http.MethodPost, "/api/v1/cron", alertTriggerCronForm(alertTriggerPATEscapeCommand))
	require.False(t, success)
	require.Contains(t, errMsg, "permission denied")

	var count int64
	require.NoError(t, singleton.DB.Model(&model.Cron{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestUpdateCron_UnlimitedPATCanRewriteAlertTriggerCron(t *testing.T) {
	setupCoverPATFixture(t)
	existing := createOwnerAlertTriggerCron(t)

	tok := &model.APIToken{ID: 912, UserID: 100}
	tok.SetScopes([]string{model.ScopeCronWrite, model.ScopeCronExec})
	r := coverPATRouter(t, tok, commonHandler(updateCron))
	r.PATCH("/api/v1/cron/:id", commonHandler(updateCron))
	postJSONExpectSuccess(t, r, http.MethodPatch, fmt.Sprintf("/api/v1/cron/%d", existing.ID), alertTriggerCronForm("systemctl restart app2"))

	var stored model.Cron
	require.NoError(t, singleton.DB.First(&stored, existing.ID).Error)
	require.Equal(t, "systemctl restart app2", stored.Command)
	require.Equal(t, uint8(model.CronCoverAlertTrigger), stored.Cover)
}
