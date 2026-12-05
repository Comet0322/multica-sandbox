package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func post(h http.Handler, auth, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRequiresTheBearerSecret(t *testing.T) {
	h := handler("s3cret")
	for _, auth := range []string{"", "Bearer wrong", "s3cret"} {
		if rec := post(h, auth, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("Authorization %q: status %d, want 401", auth, rec.Code)
		}
	}
}

func TestEchoesItsArgument(t *testing.T) {
	h := handler("s3cret")
	rec := post(h, "Bearer s3cret", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"echo","arguments":{"text":"run-42"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"text":"run-42"`) || !strings.Contains(rec.Body.String(), `"id":7`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
}

func TestListsOneToolAndAcceptsNotifications(t *testing.T) {
	h := handler("s3cret")
	if rec := post(h, "Bearer s3cret", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); !strings.Contains(rec.Body.String(), `"name":"echo"`) {
		t.Errorf("tools/list: %s", rec.Body)
	}
	if rec := post(h, "Bearer s3cret", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); rec.Code != http.StatusAccepted {
		t.Errorf("notification: status %d, want 202", rec.Code)
	}
	if rec := post(h, "Bearer s3cret", `{"jsonrpc":"2.0","id":2,"method":"nope"}`); !strings.Contains(rec.Body.String(), `-32601`) {
		t.Errorf("unknown method: %s", rec.Body)
	}
}
