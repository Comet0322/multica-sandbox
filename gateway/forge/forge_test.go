package forge_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"sandbox-gateway/forge"
	"sandbox-gateway/policy"
)

const ticket = "glpat-the-gateways-own"

// gitlab answers the user search and the project members API as GitLab 19.5
// does for a token without admin rights: a search matches a public email
// (or a name or username), never a private email, and no email is shown but
// a public one.
func gitlab(t *testing.T) *url.URL {
	users := []string{
		`{"id":1,"username":"ana","state":"active","public_email":"ana@example.com"}`,
		`{"id":2,"username":"bo","state":"active","public_email":""}`,
		`{"id":3,"username":"cy","state":"blocked","public_email":"cy@example.com"}`,
		`{"id":4,"username":"ana-other","state":"active","public_email":""}`,
	}
	members := map[string]string{ // project path, user ID: the member
		"group/app-a 1": `{"id":1,"access_level":30,"state":"active"}`,
		"group/app-a 2": `{"id":2,"access_level":20,"state":"active"}`,
		"group/app-a 3": `{"id":3,"access_level":30,"state":"blocked"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != ticket {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/api/v4/users" && q.Has("search"):
			var hits []string
			for _, u := range users {
				// A search hits a public email, or a username containing the text.
				if strings.Contains(u, `"public_email":"`+q.Get("search")+`"`) ||
					!strings.Contains(q.Get("search"), "@") && strings.Contains(u, q.Get("search")) {
					hits = append(hits, u)
				}
			}
			io.WriteString(w, "["+strings.Join(hits, ",")+"]")
		case r.URL.Path == "/api/v4/users" && q.Has("username"):
			for _, u := range users {
				if strings.Contains(u, `"username":"`+q.Get("username")+`"`) {
					io.WriteString(w, "["+u+"]")
					return
				}
			}
			io.WriteString(w, "[]")
		case strings.HasPrefix(r.URL.EscapedPath(), "/api/v4/projects/"):
			rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/v4/projects/")
			enc, id, _ := strings.Cut(rest, "/members/all/")
			path, _ := url.PathUnescape(enc)
			if m, ok := members[path+" "+id]; ok {
				io.WriteString(w, m)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"404 Not found"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u
}

func TestTarget(t *testing.T) {
	base := gitlab(t)
	byEmail := forge.New(forge.Config{Base: base, Ticket: ticket, CIConfigProjects: []string{"Group/CI-Config"}})
	byName := forge.New(forge.Config{Base: base, Ticket: ticket, Users: forge.UserMatch{Domain: "example.com"}})
	const emailRule, nameRule = "the GitLab user's public email", "GitLab username = the local part of an @example.com email"
	for name, tc := range map[string]struct {
		g           *forge.GitLab
		email, path string
		want        policy.Target
	}{
		"public email, Developer":         {byEmail, "ana@example.com", "group/app-a", policy.Target{User: "ana", UserRule: emailRule, Access: policy.Developer}},
		"public email, not a member":      {byEmail, "ana@example.com", "group/app-b", policy.Target{User: "ana", UserRule: emailRule}},
		"private email: no user":          {byEmail, "bo@example.com", "group/app-a", policy.Target{UserRule: emailRule}},
		"blocked user: no user":           {byEmail, "cy@example.com", "group/app-a", policy.Target{UserRule: emailRule}},
		"the CI config project":           {byEmail, "ana@example.com", "group/ci-config", policy.Target{User: "ana", UserRule: emailRule, CIConfig: true}},
		"username, Reporter":              {byName, "bo@example.com", "group/app-a", policy.Target{User: "bo", UserRule: nameRule, Access: policy.Reporter}},
		"username, other domain: no user": {byName, "bo@elsewhere.example", "group/app-a", policy.Target{UserRule: nameRule}},
		"username, no such user":          {byName, "dee@example.com", "group/app-a", policy.Target{UserRule: nameRule}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := tc.g.Target(t.Context(), tc.email, tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("Target = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseUserMatch(t *testing.T) {
	for in, want := range map[string]forge.UserMatch{"": {}, "email": {}, "username@Example.com": {Domain: "example.com"}} {
		if got, err := forge.ParseUserMatch(in); err != nil || got != want {
			t.Errorf("ParseUserMatch(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{"username@", "username", "username@a@b", "public"} {
		if _, err := forge.ParseUserMatch(in); err == nil {
			t.Errorf("ParseUserMatch(%q) took it", in)
		}
	}
}
