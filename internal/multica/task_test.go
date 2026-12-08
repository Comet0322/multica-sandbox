package multica_test

import (
	"encoding/json"
	"testing"

	"sandbox-manager/internal/multica"
)

func TestWithPodPluginTicket(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"connections get the pod's token",
			`{"id":"t1","remote_mcp_daemon_token":"mdt_x","remote_mcp_connections":[{"a":1}]}`,
			`{"id":"t1","remote_mcp_connections":[{"a":1}],"remote_mcp_daemon_token":"pod_tok"}`},
		{"hook tools alone, with no token yet, get it",
			`{"id":"t1","plugin_hook_tools":[{"a":1}]}`,
			`{"id":"t1","plugin_hook_tools":[{"a":1}],"remote_mcp_daemon_token":"pod_tok"}`},
		{"empty and null lists leave no token",
			`{"id":"t1","remote_mcp_daemon_token":"mdt_x","remote_mcp_connections":[],"plugin_hook_tools":null}`,
			`{"id":"t1","plugin_hook_tools":null,"remote_mcp_connections":[]}`},
		{"no plugin fields and no token is untouched",
			`{ "id": "t1",  "note": "a < b & c" }`,
			`{ "id": "t1",  "note": "a < b & c" }`},
		{"other fields keep their values, only whitespace compacted",
			`{"id":"t1","note":"a < b & c","agent":{ "x" : [1, 2] },"remote_mcp_daemon_token":"mdt_x"}`,
			`{"agent":{"x":[1,2]},"id":"t1","note":"a < b & c"}`},
		{"hook tools in another shape still get the token",
			`{"id":"t1","plugin_hook_tools":{"k":1}}`,
			`{"id":"t1","plugin_hook_tools":{"k":1},"remote_mcp_daemon_token":"pod_tok"}`},
		{"an empty object and spaced empty array leave no token",
			`{"id":"t1","remote_mcp_daemon_token":"mdt_x","remote_mcp_connections":[ ],"plugin_hook_tools":{}}`,
			`{"id":"t1","plugin_hook_tools":{},"remote_mcp_connections":[]}`},
		{"not an object is untouched", `["mdt_x"`, `["mdt_x"`},
		{"not an object, valid JSON, is untouched", `null`, `null`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := string(multica.WithPodPluginTicket(json.RawMessage(c.in), "pod_tok"))
			if got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}
