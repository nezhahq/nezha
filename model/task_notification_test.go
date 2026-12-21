package model

import (
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTaskNotificationFields(t *testing.T) {
	for _, success := range []string{"false", "true", ""} {
		t.Run("status="+success, func(t *testing.T) {
			t.Parallel()
			var task *TaskNotification
			name, result := "", ""
			if success != "" {
				name = "backup \"night\" & #TASK.RESULT#"
				result = "one\n\\two \"&next=1 #TASK.NAME# #NEZHA#"
				task = &TaskNotification{Name: name, Result: result, Success: success == "true"}
			}
			n := &Notification{URL: "https://example.com/?name=#TASK.NAME#&result=#TASK.RESULT#&success=#TASK.SUCCESS#", RequestMethod: NotificationRequestMethodPOST, RequestType: NotificationRequestTypeJSON, RequestBody: "{\"name\":\"#TASK.NAME#\",\"output\":\"#TASK.RESULT#\",\"ok\":\"#TASK.SUCCESS#\",\"legacy\":\"#NEZHA#\"}"}
			bundle := NotificationServerBundle{Task: task, Notification: n, Loc: time.UTC}
			parsed, err := url.Parse(bundle.reqURL("original"))
			require.NoError(t, err)
			require.Equal(t, url.Values{"name": {name}, "result": {result}, "success": {success}}, parsed.Query())
			raw, err := bundle.reqBody("original")
			require.NoError(t, err)
			var body map[string]string
			require.NoError(t, json.Unmarshal([]byte(raw), &body))
			require.Equal(t, map[string]string{"name": name, "output": result, "ok": success, "legacy": "original"}, body)
			n.RequestType = NotificationRequestTypeForm
			raw, err = bundle.reqBody("original")
			require.NoError(t, err)
			form, err := url.ParseQuery(raw)
			require.NoError(t, err)
			require.Equal(t, url.Values{"name": {name}, "output": {result}, "ok": {success}, "legacy": {"original"}}, form)
		})
	}
}
