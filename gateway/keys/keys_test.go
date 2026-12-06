package keys_test

import (
	"crypto/rand"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"sandbox-gateway/internal/pgtest"
	"sandbox-gateway/keys"
)

var table = keys.Table{Name: "llm_key", EmailColumn: "email", KeyColumn: "key"}

// adminTable is the administrator's table, made the way deploy/company's
// SQL makes it, with the given rows (email, key).
func adminTable(t *testing.T, conn *pgx.Conn, rows ...[2]any) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), `CREATE TABLE llm_key (email text NOT NULL, key text)`); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if _, err := conn.Exec(t.Context(), `INSERT INTO llm_key VALUES ($1, $2)`, r[0], r[1]); err != nil {
			t.Fatal(err)
		}
	}
}

func open(t *testing.T, url string, tab keys.Table) *keys.Source {
	t.Helper()
	s, err := keys.Open(t.Context(), url, tab)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestKeyOfAMember(t *testing.T) {
	url, conn := pgtest.Schema(t)
	adminTable(t, conn, [2]any{" Ana@Example.com", "sk-litellm-ana\n"}, [2]any{"bo@example.com", nil}, [2]any{"cy@example.com", ""})
	s := open(t, url, table)
	for email, want := range map[string]string{
		"ana@example.com":    "sk-litellm-ana",
		"ANA@example.COM ":   "sk-litellm-ana",
		"bo@example.com":     "",
		"cy@example.com":     "",
		"nobody@example.com": "",
	} {
		if got, err := s.Key(t.Context(), email); err != nil || got != want {
			t.Errorf("Key(%q) = %q, %v, want %q", email, got, err, want)
		}
	}
}

// An administrator's change is read on the next call: the gateway keeps no
// copy.
func TestAKeyChangedByTheAdministratorIsReadAtOnce(t *testing.T) {
	url, conn := pgtest.Schema(t)
	adminTable(t, conn, [2]any{"ana@example.com", "sk-old"})
	s := open(t, url, table)
	if got, _ := s.Key(t.Context(), "ana@example.com"); got != "sk-old" {
		t.Fatalf("Key = %q", got)
	}
	if _, err := conn.Exec(t.Context(), `UPDATE llm_key SET key = 'sk-new'`); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Key(t.Context(), "ana@example.com"); got != "sk-new" {
		t.Errorf("Key after the update = %q, want sk-new", got)
	}
	if _, err := conn.Exec(t.Context(), `DELETE FROM llm_key`); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Key(t.Context(), "ana@example.com"); err != nil || got != "" {
		t.Errorf("Key after the delete = %q, %v", got, err)
	}
}

func TestTwoRowsForOneMemberIsAnError(t *testing.T) {
	url, conn := pgtest.Schema(t)
	adminTable(t, conn, [2]any{"ana@example.com", "sk-1"}, [2]any{"Ana@example.com", "sk-2"})
	got, err := open(t, url, table).Key(t.Context(), "ana@example.com")
	if err == nil || got != "" || strings.Contains(err.Error(), "sk-") {
		t.Errorf("Key = %q, %v, want an error naming no key", got, err)
	}
}

// The table, its schema and its columns are the administrator's names.
func TestTheAdministratorsNames(t *testing.T) {
	url, conn := pgtest.Schema(t)
	schema := "admin_keys_" + strings.ToLower(rand.Text()[:12])
	for _, q := range []string{
		`CREATE SCHEMA ` + schema,
		`CREATE TABLE ` + schema + `."Member Keys" ("Member Email" text, litellm_key text)`,
		`INSERT INTO ` + schema + `."Member Keys" VALUES ('ana@example.com', 'sk-ana')`,
	} {
		if _, err := conn.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { conn.Exec(t.Context(), `DROP SCHEMA `+schema+` CASCADE`) })
	s := open(t, url, keys.Table{Name: schema + ".Member Keys", EmailColumn: "Member Email", KeyColumn: "litellm_key"})
	if got, err := s.Key(t.Context(), "ana@example.com"); err != nil || got != "sk-ana" {
		t.Errorf("Key = %q, %v", got, err)
	}
}

func TestOpenRefusesATableItCannotRead(t *testing.T) {
	url, conn := pgtest.Schema(t)
	adminTable(t, conn)
	for name, tab := range map[string]keys.Table{
		"no such table":   {Name: "llm_keys", EmailColumn: "email", KeyColumn: "key"},
		"no such column":  {Name: "llm_key", EmailColumn: "email", KeyColumn: "virtual_key"},
		"three parts":     {Name: "a.b.llm_key", EmailColumn: "email", KeyColumn: "key"},
		"an empty column": {Name: "llm_key", EmailColumn: "", KeyColumn: "key"},
	} {
		t.Run(name, func(t *testing.T) {
			if s, err := keys.Open(t.Context(), url, tab); err == nil {
				s.Close()
				t.Errorf("Open(%+v) succeeded", tab)
			}
		})
	}
}
