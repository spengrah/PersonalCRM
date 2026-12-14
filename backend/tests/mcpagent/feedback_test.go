//go:build integration_testdb

package mcpagent

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSendFeedback observes feedback recorded as a call: an agent holding no
// permission sends it, and an agent holding calls:read finds it in the call
// log with its text, its own request id, and what it is about.
func TestSendFeedback(t *testing.T) {
	t.Parallel()
	_, srv := newServer(t)
	sender := srv.Agent(t)
	reader := srv.Agent(t, "calls:read").Client(t)

	cases := []struct {
		name, requestID, about string
		want                   map[string]string
	}{
		{
			name: "about a request id", requestID: "fb-1",
			about: `"about_request_id":"write-7"`,
			want: map[string]string{
				"intent": "report a gap", "request_id": "fb-1",
				"text": "The result left out the method I added.", "about_request_id": "write-7",
			},
		},
		{
			name: "naming a tool", requestID: "fb-2",
			about: `"tool":"search_contacts"`,
			want: map[string]string{
				"intent": "report a gap", "request_id": "fb-2",
				"text": "The result left out the method I added.", "tool": "search_contacts",
			},
		},
	}
	session := sender.Client(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// spec: MCP-028.feedback-is-a-call
			session.OK(t, "send_feedback", `{"intent":"report a gap","request_id":"`+tc.requestID+
				`","text":"The result left out the method I added.",`+tc.about+`}`, &struct{}{})

			page := listCalls(t, reader, `{"intent":"read feedback","agent_id":"`+sender.ID.String()+`","feedback":true}`)
			var found *listedCall
			for i, item := range page.Items {
				if item.RequestID != nil && item.RequestID.Text == tc.requestID {
					found = &page.Items[i]
				}
			}
			require.NotNil(t, found, "feedback %s is in the call log", tc.requestID)
			assert.Equal(t, "send_feedback", found.Tool.Text)
			assert.Equal(t, "ok", found.Outcome)
			assert.Equal(t, sender.ID, found.AgentID)
			require.NotNil(t, found.Arguments)
			var args map[string]string
			require.NoError(t, json.Unmarshal([]byte(found.Arguments.Text), &args))
			assert.Equal(t, tc.want, args)
		})
	}
}
