package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/i18n"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/singleton"
)

type serverEditStateStream struct {
	pb.NezhaService_ReportSystemStateServer
}

func setupServerEditDeleteFixture(t *testing.T) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	originalDB := singleton.DB
	originalLocalizer := singleton.Localizer
	originalServer := singleton.ServerShared
	originalTransfer := singleton.ServerTransferShared
	originalDDNS := singleton.DDNSShared
	originalUserInfo := singleton.UserInfoMap

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	// One connection, so every goroutine sees the same in-memory database.
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Server{}, &model.ServerGroupServer{}, &model.Transfer{}, &model.ServerTransfer{}))

	singleton.DB = db
	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)
	singleton.UserLock.Lock()
	singleton.UserInfoMap = map[uint64]model.UserInfo{100: {Role: model.RoleMember}}
	singleton.UserLock.Unlock()
	singleton.ServerShared = singleton.NewServerClass()
	singleton.ServerTransferShared = singleton.NewServerTransferClass()
	singleton.DDNSShared = singleton.NewEmptyDDNSClassForTest()

	t.Cleanup(func() {
		singleton.ServerTransferShared.Stop()
		_ = sqlDB.Close()
		singleton.DB = originalDB
		singleton.Localizer = originalLocalizer
		singleton.ServerShared = originalServer
		singleton.ServerTransferShared = originalTransfer
		singleton.DDNSShared = originalDDNS
		singleton.UserLock.Lock()
		singleton.UserInfoMap = originalUserInfo
		singleton.UserLock.Unlock()
	})
}

func callServerEndpointAsMember(method, path string, body any) commonResponseShape {
	r := gin.New()
	r.Use(gin.Recovery(), func(c *gin.Context) {
		setAuthUser(c, 100, model.RoleMember)
		c.Next()
	})
	r.PATCH("/server/:id", commonHandler(updateServer))
	r.POST("/batch-delete/server", commonHandler(batchDeleteServer))

	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	var resp commonResponseShape
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		resp.Error = "HTTP " + strconv.Itoa(w.Code) + ": " + w.Body.String()
	}
	return resp
}

func editServerAsMember(id uint64) commonResponseShape {
	return callServerEndpointAsMember(http.MethodPatch, "/server/"+strconv.FormatUint(id, 10), model.ServerForm{Name: "renamed"})
}

func deleteServerAsMember(id uint64) commonResponseShape {
	return callServerEndpointAsMember(http.MethodPost, "/batch-delete/server", []uint64{id})
}

// onNextServerSave runs fn once, around the UPDATE of the next edit: before
// its transaction begins, or after it has been committed.
func onNextServerSave(t *testing.T, before bool, fn func()) {
	t.Helper()
	fired := false
	once := func(*gorm.DB) {
		if !fired {
			fired = true
			fn()
		}
	}
	update := singleton.DB.Callback().Update()
	if before {
		require.NoError(t, update.Before("*").Register("test:on_next_server_save", once))
	} else {
		require.NoError(t, update.After("*").Register("test:on_next_server_save", once))
	}
}

func requireServerGone(t *testing.T, id uint64) {
	t.Helper()
	_, registered := singleton.ServerShared.Get(id)
	require.False(t, registered, "the edit registered the deleted server again")
	_, mapped := singleton.ServerShared.UUIDToID("uuid-" + strconv.FormatUint(id, 10))
	require.False(t, mapped)
	var rows int64
	require.NoError(t, singleton.DB.Model(&model.Server{}).Where("id = ?", id).Count(&rows).Error)
	require.Zero(t, rows, "the edit inserted the deleted server again")
}

func TestUpdateServerPublishesEdit(t *testing.T) {
	setupServerEditDeleteFixture(t)
	seedServer(t, 1, 100)
	running, _ := singleton.ServerShared.Get(1)

	resp := editServerAsMember(1)
	require.True(t, resp.Success, resp.Error)

	edited, _ := singleton.ServerShared.Get(1)
	require.Equal(t, "renamed", edited.Name)
	require.Equal(t, running.RuntimeHandle(), edited.RuntimeHandle())
	id, mapped := singleton.ServerShared.UUIDToID("uuid-1")
	require.True(t, mapped)
	require.Equal(t, uint64(1), id)
	var row model.Server
	require.NoError(t, singleton.DB.First(&row, 1).Error)
	require.Equal(t, "renamed", row.Name)
}

func TestUpdateServerPublishesLatestCommittedEdit(t *testing.T) {
	for _, test := range []struct {
		name                              string
		firstWritesDDNS, secondWritesDDNS bool
	}{
		{"two renames", false, false},
		{"rename then binding", false, true},
		{"binding then rename", true, false},
		{"two bindings", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			setupServerDDNSReferenceTest(t)
			first := model.ServerForm{Name: "first", DisplayIndex: 5, Note: "initial", HideForGuest: true}
			if test.firstWritesDDNS {
				first.EnableDDNS = true
				first.DDNSProfiles = []uint64{7}
			}
			second := model.ServerForm{Name: "second", EnableDDNS: first.EnableDDNS, DDNSProfiles: first.DDNSProfiles}
			if test.secondWritesDDNS {
				second.EnableDDNS = true
				second.DDNSProfiles = []uint64{8}
				second.OverrideDDNSDomains = map[uint64][]string{8: {"latest.example"}}
			}
			edit := func(form model.ServerForm, writeDDNS bool) {
				if writeDDNS {
					require.NoError(t, updateServerAsMember(t, form))
					return
				}
				_, err := updateServer(serverDDNSRequest(t, nil, form))
				require.NoError(t, err)
			}
			// Both writes commit in order, but the first handler resumes last.
			var secondPublished *model.Server
			onNextServerSave(t, false, func() {
				edit(second, test.secondWritesDDNS)
				secondPublished, _ = singleton.ServerShared.Get(1)
			})
			edit(first, test.firstWritesDDNS)

			var stored model.Server
			require.NoError(t, singleton.DB.First(&stored, 1).Error)
			current, ok := singleton.ServerShared.Get(1)
			require.True(t, ok)
			require.NotNil(t, secondPublished)
			if test.secondWritesDDNS {
				require.True(t, current.SameDDNSBinding(secondPublished), "the newer DDNS worker must stay valid")
			}
			listed, err := listServer(ctxAsMemberWithBody(100, nil))
			require.NoError(t, err)
			var visible *model.Server
			for _, server := range listed {
				if server.ID == stored.ID {
					visible = server
				}
			}
			require.NotNil(t, visible)
			for _, server := range []*model.Server{&stored, current, visible} {
				require.Equal(t, second.Name, server.Name)
				require.Zero(t, server.DisplayIndex)
				require.Empty(t, server.Note)
				require.False(t, server.HideForGuest)
				require.Equal(t, second.EnableDDNS, server.EnableDDNS)
				require.ElementsMatch(t, second.DDNSProfiles, server.DDNSProfiles)
				require.Len(t, server.OverrideDDNSDomains, len(second.OverrideDDNSDomains))
				for id, domains := range second.OverrideDDNSDomains {
					require.Equal(t, domains, server.OverrideDDNSDomains[id])
				}
			}
		})
	}
}

func TestUpdateServerCanRetryAfterReloadFailure(t *testing.T) {
	setupServerEditDeleteFixture(t)
	seedServer(t, 1, 100)
	original, _ := singleton.ServerShared.Get(1)
	failReload := false
	onNextServerSave(t, false, func() { failReload = true })
	require.NoError(t, singleton.DB.Callback().Query().Before("gorm:query").Register("test:fail_server_reload", func(tx *gorm.DB) {
		if failReload && tx.Statement.Table == "servers" {
			failReload = false
			tx.AddError(gorm.ErrInvalidDB)
		}
	}))

	form := model.ServerForm{Name: "renamed"}
	err := updateServerAsMember(t, form)
	require.ErrorAs(t, err, new(*gormError))
	require.EqualError(t, err, gorm.ErrInvalidDB.Error())
	var stored model.Server
	require.NoError(t, singleton.DB.First(&stored, 1).Error)
	require.Equal(t, form.Name, stored.Name)
	current, _ := singleton.ServerShared.Get(1)
	require.Same(t, original, current, "a failed reload must not publish a partial server")

	require.NoError(t, updateServerAsMember(t, form))
	current, _ = singleton.ServerShared.Get(1)
	require.Equal(t, stored.Name, current.Name)
	require.Equal(t, original.RuntimeHandle(), current.RuntimeHandle())
	listed, err := listServer(ctxAsMemberWithBody(100, nil))
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, stored.Name, listed[0].Name)
}

func TestUpdateServerRenameDoesNotWaitForAgentSend(t *testing.T) {
	setupServerEditDeleteFixture(t)
	seedServer(t, 1, 100)
	release, _, err := singleton.BeginServerControl(1, 100, false)
	require.NoError(t, err)
	edited := make(chan commonResponseShape, 1)
	go func() { edited <- editServerAsMember(1) }()
	select {
	case response := <-edited:
		release()
		require.True(t, response.Success, response.Error)
	case <-time.After(2 * time.Second):
		release()
		<-edited
		t.Fatal("an in-flight agent task blocked the rename")
	}
}

func TestUpdateServerDoesNotRestoreServerDeletedBeforeSave(t *testing.T) {
	setupServerEditDeleteFixture(t)
	seedServer(t, 1, 100)
	onNextServerSave(t, true, func() {
		resp := deleteServerAsMember(1)
		require.True(t, resp.Success, resp.Error)
	})

	resp := editServerAsMember(1)
	require.False(t, resp.Success)
	require.Contains(t, resp.Error, "does not exist")
	requireServerGone(t, 1)
}

func TestUpdateServerDoesNotRestoreServerDeletedAfterSave(t *testing.T) {
	setupServerEditDeleteFixture(t)
	seedServer(t, 1, 100)
	onNextServerSave(t, false, func() {
		resp := deleteServerAsMember(1)
		require.True(t, resp.Success, resp.Error)
	})

	resp := editServerAsMember(1)
	require.False(t, resp.Success)
	require.Contains(t, resp.Error, "does not exist")
	requireServerGone(t, 1)
}

// The Agent's state stream holds the server's runtime state while it records
// a report, and an edit that has saved its row waits for it. A deletion that
// arrives meanwhile must not be undone when the edit resumes.
func TestUpdateServerDoesNotRestoreServerDeletedWhileEditWaitsForRuntime(t *testing.T) {
	setupServerEditDeleteFixture(t)
	seedServer(t, 1, 100)
	running, _ := singleton.ServerShared.Get(1)

	reporting := make(chan struct{})
	reported := make(chan struct{})
	lease := running.AttachStateStream(serverEditStateStream{})
	go lease.UpdateStateWithSideEffect(&model.HostState{}, time.Now(), func() error {
		close(reporting)
		<-reported
		return nil
	})
	<-reporting

	saved := make(chan struct{})
	onNextServerSave(t, false, func() { close(saved) })
	edited := make(chan commonResponseShape, 1)
	go func() { edited <- editServerAsMember(1) }()
	<-saved

	deleted := make(chan commonResponseShape, 1)
	go func() { deleted <- deleteServerAsMember(1) }()
	var deletion commonResponseShape
	select {
	case deletion = <-deleted:
	case <-time.After(200 * time.Millisecond):
		// The deletion waits behind the edit; let the edit finish first.
	}
	close(reported)
	<-edited
	if deletion == (commonResponseShape{}) {
		deletion = <-deleted
	}

	require.True(t, deletion.Success, deletion.Error)
	requireServerGone(t, 1)
}

// The owner is not part of the edit form. Between reading the row and saving it
// a transfer can be cancelled or time out and hand the server back; writing the
// whole row then put the stale owner back, and the target user kept the server.
func TestUpdateServerDoesNotWriteBackAStaleOwner(t *testing.T) {
	setupServerEditDeleteFixture(t)
	seedServer(t, 1, 100)
	const ownerSetWhileEditing = uint64(200)
	onNextServerSave(t, true, func() {
		require.NoError(t, singleton.DB.Model(&model.Server{}).Where("id = ?", 1).Update("user_id", ownerSetWhileEditing).Error)
	})

	resp := editServerAsMember(1)
	require.True(t, resp.Success, resp.Error)

	var row model.Server
	require.NoError(t, singleton.DB.First(&row, 1).Error)
	require.Equal(t, "renamed", row.Name)
	require.Equal(t, ownerSetWhileEditing, row.UserID, "the edit wrote the owner it had read before the change")
	edited, _ := singleton.ServerShared.Get(1)
	require.Equal(t, ownerSetWhileEditing, edited.GetUserID(), "the in-memory server kept the stale owner")
}
