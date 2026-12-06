package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/singleton"
)

// GHSA-53gj-x4j5-53vc: a server-limited PAT could store a *CoverAll resource
// whose deny-list covered every out-of-whitelist server that existed at write
// time. The runtime has no PAT context, so servers added later were covered
// too. These tests pin that such writes are frozen to the servers the PAT can
// reach at write time.

type cronTaskCaptureStream struct {
	pb.NezhaService_RequestTaskServer
	sent chan *pb.Task
}

func (s *cronTaskCaptureStream) Context() context.Context { return context.Background() }
func (s *cronTaskCaptureStream) Send(task *pb.Task) error {
	select {
	case s.sent <- task:
	default:
	}
	return nil
}

func newLimitedCronPAT(id uint64) *model.APIToken {
	tok := &model.APIToken{ID: id, UserID: 100}
	tok.SetScopes([]string{model.ScopeCronWrite, model.ScopeCronExec})
	tok.SetServerIDs([]uint64{1})
	return tok
}

func postJSONExpectSuccess(t *testing.T, r http.Handler, method, path string, form any) {
	t.Helper()
	body, err := json.Marshal(form)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	success, errMsg := decodeCommonResponseError(t, w.Body.Bytes())
	require.True(t, success, "request must be accepted: %s", errMsg)
}

func attachCaptureStream(t *testing.T, id uint64) *cronTaskCaptureStream {
	t.Helper()
	s, ok := singleton.ServerShared.Get(id)
	require.True(t, ok)
	stream := &cronTaskCaptureStream{sent: make(chan *pb.Task, 1)}
	s.SetTaskStream(stream)
	return stream
}

func enrolOwnerServerAfterWrite(id uint64) *cronTaskCaptureStream {
	later := &model.Server{}
	later.ID = id
	later.SetUserID(100)
	stream := &cronTaskCaptureStream{sent: make(chan *pb.Task, 1)}
	later.SetTaskStream(stream)
	singleton.ServerShared.InsertForTest(later)
	return stream
}

func assertCronFanout(t *testing.T, stored *model.Cron, wantOnWhitelisted bool, outside *cronTaskCaptureStream, inside *cronTaskCaptureStream) {
	t.Helper()
	singleton.CronTrigger(stored)()
	select {
	case task := <-inside.sent:
		assert.Equal(t, stored.Command, task.GetData())
	case <-time.After(time.Second):
		if wantOnWhitelisted {
			t.Fatal("whitelisted server 1 must still receive the task")
		}
	}
	select {
	case task := <-outside.sent:
		t.Fatalf("server 3 enrolled after the write, outside the PAT whitelist, received type=%d data=%q", task.GetType(), task.GetData())
	case <-time.After(300 * time.Millisecond):
	}
}

func TestCreateCron_LimitedPATCoverAllDoesNotReachPostWriteServers(t *testing.T) {
	setupCoverPATFixture(t)
	r := coverPATRouter(t, newLimitedCronPAT(410), commonHandler(createCron))

	postJSONExpectSuccess(t, r, http.MethodPost, "/api/v1/cron", model.CronForm{
		TaskType: model.CronTypeCronTask, Name: "limited", Scheduler: "@every 1m",
		Command: "echo must-stay-on-server-1", Servers: []uint64{2}, Cover: model.CronCoverAll,
	})

	var stored model.Cron
	require.NoError(t, singleton.DB.First(&stored).Error)
	assert.Equal(t, uint8(model.CronCoverIgnoreAll), stored.Cover)
	assert.Equal(t, []uint64{1}, stored.Servers)

	inside := attachCaptureStream(t, 1)
	outside := enrolOwnerServerAfterWrite(3)
	assertCronFanout(t, &stored, true, outside, inside)
}

func TestUpdateCron_LimitedPATCoverAllDoesNotReachPostWriteServers(t *testing.T) {
	setupCoverPATFixture(t)
	existing := model.Cron{
		Common: model.Common{UserID: 100}, TaskType: model.CronTypeCronTask, Name: "existing",
		Scheduler: "@every 1m", Command: "echo old", Cover: model.CronCoverIgnoreAll, Servers: []uint64{1},
	}
	require.NoError(t, singleton.DB.Create(&existing).Error)

	r := coverPATRouter(t, newLimitedCronPAT(411), commonHandler(updateCron))
	r.PATCH("/api/v1/cron/:id", commonHandler(updateCron))
	postJSONExpectSuccess(t, r, http.MethodPatch, fmt.Sprintf("/api/v1/cron/%d", existing.ID), model.CronForm{
		TaskType: model.CronTypeCronTask, Name: "existing", Scheduler: "@every 1m",
		Command: "echo must-stay-on-server-1", Servers: []uint64{2}, Cover: model.CronCoverAll,
	})

	var stored model.Cron
	require.NoError(t, singleton.DB.First(&stored, existing.ID).Error)
	assert.Equal(t, uint8(model.CronCoverIgnoreAll), stored.Cover)
	assert.Equal(t, []uint64{1}, stored.Servers)

	inside := attachCaptureStream(t, 1)
	outside := enrolOwnerServerAfterWrite(3)
	assertCronFanout(t, &stored, true, outside, inside)
}

// Dashboard sessions keep the dynamic CoverAll semantics: only PAT writes
// are pinned.
func TestCreateCron_SessionCoverAllStaysDynamic(t *testing.T) {
	setupCoverPATFixture(t)
	r := coverPATRouter(t, nil, commonHandler(createCron))

	postJSONExpectSuccess(t, r, http.MethodPost, "/api/v1/cron", model.CronForm{
		TaskType: model.CronTypeCronTask, Name: "session", Scheduler: "@every 1m",
		Command: "echo all", Servers: []uint64{2}, Cover: model.CronCoverAll,
	})

	var stored model.Cron
	require.NoError(t, singleton.DB.First(&stored).Error)
	assert.Equal(t, uint8(model.CronCoverAll), stored.Cover)
	assert.Equal(t, []uint64{2}, stored.Servers)
}

func TestCreateService_LimitedPATCoverAllIsPinnedToWriteTimeServers(t *testing.T) {
	setupCoverPATFixture(t)
	r := coverPATRouter(t, newLimitedCronPAT(412), commonHandler(createService))

	postJSONExpectSuccess(t, r, http.MethodPost, "/api/v1/service", model.ServiceForm{
		Name: "limited monitor", Target: "example.invalid:80", Type: model.TaskTypeTCPPing,
		Cover: model.ServiceCoverAll, SkipServers: map[uint64]bool{2: true}, Duration: 30,
	})

	var stored model.Service
	require.NoError(t, singleton.DB.First(&stored).Error)
	assert.Equal(t, uint8(model.ServiceCoverIgnoreAll), stored.Cover)
	assert.Equal(t, map[uint64]bool{1: true}, stored.SkipServers)
	assert.False(t, stored.SkipServers[3], "a server enrolled later must not be covered")
}

func TestValidateRule_LimitedPATCoverAllIsPinnedToWriteTimeServers(t *testing.T) {
	setupAlertRuleFanoutFixture(t)

	tok := &model.APIToken{ID: 413, UserID: 1}
	tok.SetServerIDs([]uint64{1})
	c := newAlertRuleCtxWithPAT(t, &model.User{Common: model.Common{ID: 1}, Role: model.RoleAdmin}, tok, nil)

	rule := &model.Rule{Type: "offline", Cover: model.RuleCoverAll, Duration: 10, Ignore: map[uint64]bool{2: true}}
	ar := &model.AlertRule{Common: model.Common{UserID: 1}, Name: "only-server-1", Rules: []*model.Rule{rule}}
	require.NoError(t, validateRule(c, ar))

	assert.Equal(t, uint64(model.RuleCoverIgnoreAll), ar.Rules[0].Cover)
	assert.Equal(t, map[uint64]bool{1: true}, ar.Rules[0].Ignore)

	later := &model.Server{}
	later.ID = 3
	later.SetUserID(1)
	passed, known := ar.Rules[0].EvaluateRuntime(nil, later, later.RuntimeSnapshot(), nil)
	assert.True(t, passed && known, "a server enrolled later must be skipped by the pinned rule")
}
