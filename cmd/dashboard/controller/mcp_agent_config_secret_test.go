package controller

import (
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/singleton"
)

func TestMCPReadOnlyTokenCannotReadAgentConfigSecret(t *testing.T) {
	cleanup, uid := setupMCPTest(t)
	t.Cleanup(cleanup)

	srv, ok := singleton.ServerShared.Get(7)
	require.True(t, ok)
	data := []byte("client_secret: leaked-agent-secret\nuuid: 11111111-1111-4111-8111-111111111111\n")
	body, err := json.Marshal(model.FsReadResult{Content: string(data), Encoding: "utf8", Size: int64(len(data))})
	require.NoError(t, err)
	var dispatched atomic.Int32
	stream := &e2eStream{dispatch: func(task *pb.Task) *pb.TaskResult {
		dispatched.Add(1)
		res := &pb.TaskResult{Id: task.GetId(), Type: task.GetType(), Successful: true}
		var req model.FsReadRequest
		// dispatch runs in a worker goroutine. FailNow is only safe in the test goroutine.
		if err := json.Unmarshal([]byte(task.GetData()), &req); err != nil {
			t.Errorf("decode test task: %v", err)
			res.Successful = false
			return res
		}
		res.Data = string(body)
		return res
	}}
	srv.SetTaskStream(stream)
	t.Cleanup(func() { srv.ClearTaskStreamIfCurrent(stream) })

	token, _ := mkToken(t, uid, []string{model.ScopeServerRead}, nil)
	const agentConfigPath = "/opt/nezha/agent/config.yml"

	// The transfer table is process-wide and can contain entries from other tests.
	existing := make(map[any]struct{})
	transferEntries.Range(func(key, _ any) bool {
		existing[key] = struct{}{}
		return true
	})
	for _, scopes := range []struct{ granted, missing string }{
		{model.ScopeServerRead, model.ScopeServerWrite},
		{model.ScopeServerWrite, model.ScopeServerRead},
	} {
		token.SetScopes([]string{scopes.granted})
		require.NoError(t, singleton.DB.Model(token).Update("scopes_csv", token.ScopesCSV).Error)
		for _, tool := range []string{"fs.read", "fs.download_url"} {
			t.Run(scopes.granted+"/"+tool, func(t *testing.T) {
				c, w := mcpCallCtx(t, token, uid, jsonRPCRequest{
					JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call",
					Params: jsonObj(t, toolCallParams{
						Name:      tool,
						Arguments: jsonRaw(map[string]any{"server_id": 7, "path": agentConfigPath}),
					}),
				})
				mcpEndpoint(c)
				_, result := decodeRPC(w)
				require.NotNil(t, result)
				require.True(t, result.IsError)
				require.NotEmpty(t, result.Content)
				require.Contains(t, result.Content[0].Text, "missing required scope: "+scopes.missing)
				require.Zero(t, dispatched.Load())
				transferEntries.Range(func(key, value any) bool {
					if _, keep := existing[key]; !keep {
						entry := value.(transferEntry)
						if entry.UserID == uid && entry.TokenID == token.ID && entry.Path == agentConfigPath {
							t.Error("unauthorized transfer URL was minted")
							transferEntries.CompareAndDelete(key, entry)
						}
					}
					return true
				})
			})
		}
	}
}

func TestDownloadRechecksBothScopesAtRedemption(t *testing.T) {
	cleanup, uid := setupMCPTest(t)
	t.Cleanup(cleanup)
	token, _ := mkToken(t, uid, []string{model.ScopeServerRead, model.ScopeServerWrite}, nil)
	entry := &transferEntry{UserID: uid, TokenID: token.ID, ServerID: 7, Direction: transferDirDownload}
	require.NoError(t, revalidateTransferEntry(entry))
	for _, remaining := range []string{model.ScopeServerRead, model.ScopeServerWrite, ""} {
		require.NoError(t, singleton.DB.Model(token).Update("scopes_csv", remaining).Error)
		require.EqualError(t, revalidateTransferEntry(entry), "originating api token no longer has required scope")
	}
}
