package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
)

// NC-35 / FR-068: the GitHub/Telegram mask must reveal neither the length nor the last
// characters of the stored secret. The mask is a fixed marker followed by the public
// fingerprint (sha256, first 12 hex), and a form that sends back the old mask (asterisks
// + last 4 characters) or the new one keeps the stored secret.

const maskMarker = "••••••••"

func wantMask(v string) string {
	sum := sha256.Sum256([]byte(v))
	return maskMarker + "sha256:" + hex.EncodeToString(sum[:])[:12]
}

// legacyMaskOf is the mask format of v1.18.0 (asterisks for all but the last 4 characters).
func legacyMaskOf(v string) string {
	if len(v) <= 4 {
		return strings.Repeat("*", len(v))
	}
	return strings.Repeat("*", len(v)-4) + v[len(v)-4:]
}

func assertNoTailOrLength(t *testing.T, what, mask, secret string) {
	t.Helper()
	if mask != wantMask(secret) {
		t.Errorf("%s mask = %q, want %q (fixed marker + fingerprint)", what, mask, wantMask(secret))
	}
	if strings.Contains(mask, secret[len(secret)-4:]) {
		t.Errorf("NC-35: %s mask %q reveals the last 4 characters of the secret", what, mask)
	}
	if strings.Contains(mask, "*") {
		t.Errorf("NC-35: %s mask %q still carries one asterisk per hidden character (leaks the length)", what, mask)
	}
}

func TestMask_FixedMarkerPlusFingerprint(t *testing.T) {
	t.Parallel()
	if got := maskSecret(""); got != "" {
		t.Errorf("maskSecret(\"\") = %q, want empty (nothing stored)", got)
	}
	short, long := "abcdefgh", "abcdefgh-a-much-longer-synthetic-secret-value-0123456789"
	ms, ml := maskSecret(short), maskSecret(long)
	if len(ms) != len(ml) {
		t.Errorf("NC-35: mask length depends on the secret length: %d vs %d (%q, %q)", len(ms), len(ml), ms, ml)
	}
	for _, v := range []string{short, long, "123456:ABC-DEF-TOKEN"} {
		assertNoTailOrLength(t, "maskSecret", maskSecret(v), v)
		if maskBotToken(v) != maskSecret(v) {
			t.Errorf("maskBotToken(%q) = %q, want the same mask as maskSecret", v, maskBotToken(v))
		}
	}
	if maskSecret("ab") == maskSecret("abc") {
		t.Error("two different secrets produce the same mask (the fingerprint must differ)")
	}
}

func TestMask_TelegramGetHidesTailAndLength(t *testing.T) {
	t.Parallel()
	handler, _, _ := newTestTelegramConfigHandler(t)
	h, jwt := newTestTelegramServer(t, handler)
	if rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodPost, tgPath, tgSave)); rr.Response.StatusCode() != http.StatusOK {
		t.Fatalf("save: %d %s", rr.Response.StatusCode(), rr.Response.Body())
	}
	got := tgConfigOf(t, h, jwt)
	assertNoTailOrLength(t, "telegram appHash", got.AppHash, "0123456789abcdef0123456789abcdef")
	assertNoTailOrLength(t, "telegram botToken", got.BotToken, "123456:ABC-DEF-TOKEN")
}

func TestMask_GitHubGetHidesTailAndLength(t *testing.T) {
	t.Parallel()
	const stored, env = "ghp_syntheticstoredtoken1234", "ghp_syntheticenvironmenttokenWXYZ"
	_, _, h, jwt := newTestGitHubHandler(t, env)
	get := func() githubConfigResponse {
		rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodGet, "/admin/api/v1/github", ""))
		return decodeAdminAPIResponseHertz[struct {
			Config githubConfigResponse `json:"config"`
		}](t, rr).Config
	}
	assertNoTailOrLength(t, "github env token", get().Token, env)
	if rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodPost, "/admin/api/v1/github", `{"token":"`+stored+`"}`)); rr.Response.StatusCode() != http.StatusOK {
		t.Fatalf("save: %d %s", rr.Response.StatusCode(), rr.Response.Body())
	}
	assertNoTailOrLength(t, "github stored token", get().Token, stored)
}

// The UI may still hold a mask fetched before the upgrade: both the old and the new mask
// sent back mean "keep the stored secret".
func TestMask_OldOrNewMaskSentBackKeepsTheSecret(t *testing.T) {
	t.Parallel()
	const appHash, bot = "0123456789abcdef0123456789abcdef", "123456:ABC-DEF-TOKEN"
	for name, m := range map[string]func(string) string{"legacy": legacyMaskOf, "new": wantMask} {
		handler, cfgStore, _ := newTestTelegramConfigHandler(t)
		h, jwt := newTestTelegramServer(t, handler)
		_ = serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodPost, tgPath, tgSave))
		body := `{"appId":12345,"appHash":"` + m(appHash) + `","botToken":"` + m(bot) + `","chatUsername":"@kept","enabled":true}`
		if rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, http.MethodPost, tgPath, body)); rr.Response.StatusCode() != http.StatusOK {
			t.Fatalf("telegram %s: %d %s", name, rr.Response.StatusCode(), rr.Response.Body())
		}
		if s, _ := cfgStore.Get(); s.AppHash != appHash || s.BotToken != bot || s.ChatUsername != "@kept" {
			t.Errorf("telegram: sending the %s mask back replaced the stored secrets: %+v", name, s)
		}

		const stored, env = "ghp_syntheticstoredtoken1234", "ghp_syntheticenvironmenttokenWXYZ"
		_, ghStore, gh, gjwt := newTestGitHubHandler(t, env)
		_ = serveAdminAPIHertz(t, gh, adminAPIRequestHertz(gjwt, http.MethodPost, "/admin/api/v1/github", `{"token":"`+stored+`"}`))
		for _, sent := range []string{m(stored), m(env)} {
			if rr := serveAdminAPIHertz(t, gh, adminAPIRequestHertz(gjwt, http.MethodPost, "/admin/api/v1/github", `{"token":"`+sent+`"}`)); rr.Response.StatusCode() != http.StatusOK {
				t.Fatalf("github %s: %d %s", name, rr.Response.StatusCode(), rr.Response.Body())
			}
			if s, _ := ghStore.Get(); s.Token != stored {
				t.Errorf("github: sending the %s mask %q back replaced the stored token: %q", name, sent, s.Token)
			}
		}
	}
}
