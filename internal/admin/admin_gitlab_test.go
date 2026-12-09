package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/izzamoe/auto-deploy/internal/store"
)

type fakeGitLabClient struct {
	mu            sync.Mutex
	token, base   string
	tokenSets     int
	baseURLSetted int
}

func (f *fakeGitLabClient) SetToken(tok string) {
	f.mu.Lock()
	f.token = tok
	f.tokenSets++
	f.mu.Unlock()
}

func (f *fakeGitLabClient) SetBaseURL(b string) {
	f.mu.Lock()
	f.base = b
	f.baseURLSetted++
	f.mu.Unlock()
}

func (f *fakeGitLabClient) get() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token, f.base
}

func newTestGitLabHandler(t *testing.T, envToken, envBase string) (*GitLabConfigHandler, *store.GitLabConfigStore, *fakeGitLabClient, *server.Hertz, *testAuth) {
	t.Helper()
	cfgStore, err := store.NewGitLabConfigStore(newTestDB(t))
	if err != nil {
		t.Fatal(err)
	}
	client := &fakeGitLabClient{}
	handler := NewGitLabConfigHandler(cfgStore, client, envToken, envBase)
	jwt := testJWTHandler(t)
	h := server.New(server.WithHostPorts("127.0.0.1:0"))
	RegisterGitLabRoutesHertz(h, handler, jwt.middleware())
	return handler, cfgStore, client, h, jwt
}

func decodeGitLabConfig(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("not JSON: %s", raw)
	}
	return m
}

func TestGitLabConfig_EnvFallbackAndReload(t *testing.T) {
	t.Parallel()
	handler, _, client, h, jwt := newTestGitLabHandler(t, "glpat-env", "https://gitlab.env.example/")
	if err := handler.Reload(); err != nil {
		t.Fatal(err)
	}
	if tok, base := client.get(); tok != "glpat-env" || base != "https://gitlab.env.example" {
		t.Errorf("Reload applied token %q base %q", tok, base)
	}
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodGet, "/admin/api/v1/settings/gitlab", ""))
	if rr.Response.StatusCode() != http.StatusOK {
		t.Fatalf("GET: %d %s", rr.Response.StatusCode(), rr.Response.Body())
	}
	got := decodeGitLabConfig(t, rr.Response.Body())
	if got["baseUrl"] != "https://gitlab.env.example" || got["tokenSet"] != true || got["tokenSource"] != "environment" {
		t.Errorf("GET = %v", got)
	}
	if strings.Contains(string(rr.Response.Body()), "glpat-env") {
		t.Error("the token must never be returned")
	}
}

func TestGitLabConfig_DefaultsWithNothingConfigured(t *testing.T) {
	t.Parallel()
	_, _, _, h, jwt := newTestGitLabHandler(t, "", "")
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodGet, "/admin/api/v1/settings/gitlab", ""))
	got := decodeGitLabConfig(t, rr.Response.Body())
	if got["baseUrl"] != "https://gitlab.com" || got["tokenSet"] != false || got["tokenSource"] != "none" {
		t.Errorf("GET = %v", got)
	}
}

func TestGitLabConfig_SaveKeepClearAndValidate(t *testing.T) {
	t.Parallel()
	_, cfgStore, client, h, jwt := newTestGitLabHandler(t, "", "")

	save := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodPut, "/admin/api/v1/settings/gitlab",
		`{"baseUrl":"https://gitlab.example.com/","token":"glpat-stored-1234"}`))
	if save.Response.StatusCode() != http.StatusOK {
		t.Fatalf("save: %d %s", save.Response.StatusCode(), save.Response.Body())
	}
	got := decodeGitLabConfig(t, save.Response.Body())
	if got["status"] != "updated" || got["baseUrl"] != "https://gitlab.example.com" || got["tokenSet"] != true || got["tokenSource"] != "database" {
		t.Errorf("save response = %v", got)
	}
	if strings.Contains(string(save.Response.Body()), "glpat-stored-1234") {
		t.Error("the token must never be echoed")
	}
	if tok, base := client.get(); tok != "glpat-stored-1234" || base != "https://gitlab.example.com" {
		t.Errorf("live client got token %q base %q", tok, base)
	}

	// Blank token and blank base URL keep the stored values.
	serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodPut, "/admin/api/v1/settings/gitlab", `{"token":"","baseUrl":""}`))
	if stored, _ := cfgStore.Get(); stored.Token != "glpat-stored-1234" || stored.BaseURL != "https://gitlab.example.com" {
		t.Errorf("blank fields changed the stored config: %+v", stored)
	}

	// clearToken removes it.
	serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodPut, "/admin/api/v1/settings/gitlab", `{"clearToken":true}`))
	if stored, _ := cfgStore.Get(); stored.Token != "" {
		t.Errorf("clearToken kept %q", stored.Token)
	}
	if tok, _ := client.get(); tok != "" {
		t.Errorf("live client still has token %q", tok)
	}

	// An invalid base URL is a 400 and changes nothing.
	for _, bad := range []string{"gitlab.com", "ftp://gitlab.com", "https://user:pw@gitlab.com", "https://gitlab.com/?x=1", "javascript:alert(1)"} {
		body, _ := json.Marshal(map[string]string{"baseUrl": bad})
		rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodPut, "/admin/api/v1/settings/gitlab", string(body)))
		if rr.Response.StatusCode() != http.StatusBadRequest {
			t.Errorf("baseUrl %q: status %d, want 400", bad, rr.Response.StatusCode())
		}
	}
	if stored, _ := cfgStore.Get(); stored.BaseURL != "https://gitlab.example.com" {
		t.Errorf("a refused save changed the base URL: %q", stored.BaseURL)
	}
}
