package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// T094 (FR-053, FR-057): startupTimeoutSec and soakSec round-trip through create / get /
// update with the data-model ranges; an update that does not mention them keeps them.

type appPolicyResp struct {
	App struct {
		ID                 string `json:"id"`
		StartupTimeoutSec  int    `json:"startupTimeoutSec"`
		SoakSec            int    `json:"soakSec"`
		StagingAppID       string `json:"stagingAppId"`
		RequireStagingPass bool   `json:"requireStagingPass"`
	} `json:"app"`
}

func TestAppPolicy_DefaultsAndRoundTrip(t *testing.T) {
	t.Parallel()
	h, _, _, jwt := newTestAdminAPIHertz(t)
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/apps", appJSONWith(nil)))
	var created appPolicyResp
	_ = json.Unmarshal(rr.Response.Body(), &created)
	if rr.Response.StatusCode() != http.StatusCreated || created.App.StartupTimeoutSec != 30 || created.App.SoakSec != 0 {
		t.Fatalf("defaults = %d/%d (%d %s), want 30/0", created.App.StartupTimeoutSec, created.App.SoakSec, rr.Response.StatusCode(), rr.Response.Body())
	}

	upd := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "PUT", "/admin/api/v1/apps/"+created.App.ID, appJSONWith(map[string]any{
		"startupTimeoutSec": 60, "soakSec": 120,
	})))
	var set appPolicyResp
	_ = json.Unmarshal(upd.Response.Body(), &set)
	if upd.Response.StatusCode() != http.StatusOK || set.App.StartupTimeoutSec != 60 || set.App.SoakSec != 120 {
		t.Fatalf("update = %d %s", upd.Response.StatusCode(), upd.Response.Body())
	}

	// An unrelated update keeps both.
	upd = serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "PUT", "/admin/api/v1/apps/"+created.App.ID, appJSONWith(map[string]any{"name": "renamed"})))
	var kept appPolicyResp
	_ = json.Unmarshal(upd.Response.Body(), &kept)
	if kept.App.StartupTimeoutSec != 60 || kept.App.SoakSec != 120 {
		t.Errorf("an unrelated update changed the policy: %+v", kept.App)
	}

	get := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "GET", "/admin/api/v1/apps/"+created.App.ID, ""))
	for _, want := range []string{`"startupTimeoutSec":60`, `"soakSec":120`} {
		if !strings.Contains(string(get.Response.Body()), want) {
			t.Errorf("GET must expose %s: %s", want, get.Response.Body())
		}
	}
	// settings updated by the older four fields do not reset the policy either
	upd = serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "PUT", "/admin/api/v1/apps/"+created.App.ID, appJSONWith(map[string]any{"hardening": true, "requireDigest": false})))
	_ = json.Unmarshal(upd.Response.Body(), &kept)
	if kept.App.StartupTimeoutSec != 60 || kept.App.SoakSec != 120 {
		t.Errorf("a settings update reset the policy: %+v", kept.App)
	}
}

func TestAppPolicy_CreateWithValues(t *testing.T) {
	t.Parallel()
	h, _, _, jwt := newTestAdminAPIHertz(t)
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/apps", appJSONWith(map[string]any{
		"startupTimeoutSec": 90, "soakSec": 30,
	})))
	var created appPolicyResp
	_ = json.Unmarshal(rr.Response.Body(), &created)
	if rr.Response.StatusCode() != http.StatusCreated || created.App.StartupTimeoutSec != 90 || created.App.SoakSec != 30 {
		t.Fatalf("create = %d %s", rr.Response.StatusCode(), rr.Response.Body())
	}
}

func TestAppPolicy_OutOfRangeIs400WithField(t *testing.T) {
	t.Parallel()
	h, appStore, _, jwt := newTestAdminAPIHertz(t)
	cases := []struct {
		field string
		value int
	}{
		{"startupTimeoutSec", 4}, {"startupTimeoutSec", 301}, {"startupTimeoutSec", 0}, {"startupTimeoutSec", -1},
		{"soakSec", -1}, {"soakSec", 601},
	}
	for _, c := range cases {
		rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/apps", appJSONWith(map[string]any{c.field: c.value})))
		body := string(rr.Response.Body())
		if rr.Response.StatusCode() != http.StatusBadRequest || !strings.Contains(body, `"field":"`+c.field+`"`) {
			t.Errorf("%s=%d on create: %d %s, want 400 with the field", c.field, c.value, rr.Response.StatusCode(), body)
		}
	}
	if apps, _ := appStore.List(); len(apps) != 0 {
		t.Errorf("%d apps created by invalid requests", len(apps))
	}
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/apps", appJSONWith(nil)))
	var created appPolicyResp
	_ = json.Unmarshal(rr.Response.Body(), &created)
	for _, c := range cases {
		upd := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "PUT", "/admin/api/v1/apps/"+created.App.ID, appJSONWith(map[string]any{c.field: c.value})))
		body := string(upd.Response.Body())
		if upd.Response.StatusCode() != http.StatusBadRequest || !strings.Contains(body, `"field":"`+c.field+`"`) {
			t.Errorf("%s=%d on update: %d %s, want 400 with the field", c.field, c.value, upd.Response.StatusCode(), body)
		}
	}
	get := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "GET", "/admin/api/v1/apps/"+created.App.ID, ""))
	if !strings.Contains(string(get.Response.Body()), `"startupTimeoutSec":30`) {
		t.Errorf("a refused update changed the policy: %s", get.Response.Body())
	}
}
