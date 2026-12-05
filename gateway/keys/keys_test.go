package keys_test

import (
	"bytes"
	"reflect"
	"strings"
	"sync"
	"testing"

	"sandbox-gateway/internal/pgtest"
	"sandbox-gateway/keys"
	"sandbox-gateway/policy"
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

func TestSetKeysDelete(t *testing.T) {
	url, conn := pgtest.Schema(t)
	s := open(t, url, seal)
	ctx := t.Context()
	if err := s.Set(ctx, "Ana@Example.com ", policy.Anthropic, "sk-ant-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "ana@example.com", policy.OpenAI, "sk-oa-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "ana@example.com", policy.Anthropic, "sk-ant-2"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Keys(ctx, "ANA@example.com")
	if err != nil {
		t.Fatal(err)
	}
	want := map[policy.Provider]string{policy.Anthropic: "sk-ant-2", policy.OpenAI: "sk-oa-1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Keys = %v, want %v", got, want)
	}

	var raw []byte
	if err := conn.QueryRow(ctx, `SELECT sealed FROM llm_key WHERE provider = 'anthropic'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("sk-ant")) {
		t.Error("the database holds the key in the clear")
	}

	if ok, err := s.Delete(ctx, "ana@example.com", policy.OpenAI); err != nil || !ok {
		t.Fatalf("Delete = %v, %v", ok, err)
	}
	if ok, err := s.Delete(ctx, "ana@example.com", policy.OpenAI); err != nil || ok {
		t.Fatalf("second Delete = %v, %v", ok, err)
	}
	got, _ = s.Keys(ctx, "ana@example.com")
	if !reflect.DeepEqual(got, map[policy.Provider]string{policy.Anthropic: "sk-ant-2"}) {
		t.Errorf("Keys after Delete = %v", got)
	}
	got, err = s.Keys(ctx, "bo@example.com")
	if err != nil || len(got) != 0 {
		t.Errorf("Keys of a member with none = %v, %v", got, err)
	}
}

func TestAKeySealedWithAnotherKeyDoesNotOpen(t *testing.T) {
	url, _ := pgtest.Schema(t)
	if err := open(t, url, seal).Set(t.Context(), "ana@example.com", policy.Anthropic, "sk-ant-1"); err != nil {
		t.Fatal(err)
	}
	_, err := open(t, url, bytes.Repeat([]byte{8}, 32)).Keys(t.Context(), "ana@example.com")
	if err == nil || strings.Contains(err.Error(), "sk-ant") {
		t.Errorf("Keys with another seal key = %v", err)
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
