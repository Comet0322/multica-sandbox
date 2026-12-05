package keys_test

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"sandbox-gateway/internal/pgtest"
	"sandbox-gateway/keys"
)

var seal = bytes.Repeat([]byte{7}, 32)

func open(t *testing.T, url string, key []byte) *keys.Store {
	t.Helper()
	s, err := keys.Open(t.Context(), url, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestSetKeyDelete(t *testing.T) {
	url, conn := pgtest.Schema(t)
	s := open(t, url, seal)
	ctx := t.Context()
	if err := s.Set(ctx, "Ana@Example.com ", "sk-litellm-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "ana@example.com", "sk-litellm-2"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Key(ctx, "ANA@example.com"); err != nil || got != "sk-litellm-2" {
		t.Errorf("Key = %q, %v, want the last key set", got, err)
	}

	var raw []byte
	if err := conn.QueryRow(ctx, `SELECT sealed FROM llm_key`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("sk-litellm")) {
		t.Error("the database holds the key in the clear")
	}

	if ok, err := s.Delete(ctx, "ana@example.com"); err != nil || !ok {
		t.Fatalf("Delete = %v, %v", ok, err)
	}
	if ok, err := s.Delete(ctx, "ana@example.com"); err != nil || ok {
		t.Fatalf("second Delete = %v, %v", ok, err)
	}
	if got, err := s.Key(ctx, "ana@example.com"); err != nil || got != "" {
		t.Errorf("Key after Delete = %q, %v", got, err)
	}
}

// A sealed key is bound to its email: moved to another member's row, it
// does not open.
func TestAKeyMovedToAnotherEmailDoesNotOpen(t *testing.T) {
	url, conn := pgtest.Schema(t)
	s := open(t, url, seal)
	ctx := t.Context()
	if err := s.Set(ctx, "ana@example.com", "sk-litellm-ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO llm_key (email, sealed) SELECT 'bo@example.com', sealed FROM llm_key`); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Key(ctx, "bo@example.com"); err == nil || got != "" {
		t.Errorf("Key of the moved row = %q, %v, want an error", got, err)
	}
}

func TestAKeySealedWithAnotherKeyDoesNotOpen(t *testing.T) {
	url, _ := pgtest.Schema(t)
	if err := open(t, url, seal).Set(t.Context(), "ana@example.com", "sk-litellm-1"); err != nil {
		t.Fatal(err)
	}
	_, err := open(t, url, bytes.Repeat([]byte{8}, 32)).Key(t.Context(), "ana@example.com")
	if err == nil || strings.Contains(err.Error(), "sk-litellm") {
		t.Errorf("Key with another seal key = %v", err)
	}
}

func TestOpenMigratesOnceWhenGatewaysStartTogether(t *testing.T) {
	url, conn := pgtest.Schema(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { open(t, url, seal) })
	}
	wg.Wait()
	var n int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM schema_version`).Scan(&n); err != nil || n != 1 {
		t.Errorf("schema_version holds %d rows (%v), want 1", n, err)
	}
}

func TestOpenRefusesASealKeyThatIsNot32Bytes(t *testing.T) {
	if _, err := keys.Open(t.Context(), "postgres://u@127.0.0.1:1/db", make([]byte, 16)); err == nil {
		t.Error("Open took a 16-byte seal key")
	}
}
