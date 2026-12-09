package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/store"
	"github.com/izzamoe/auto-deploy/internal/telegram"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

// notifierSetter is the minimal surface TelegramConfigHandler needs from a
// Coordinator to (re)attach the live Telegram notifier, kept as a small
// local interface (rather than a direct *coordinator.Coordinator
// dependency) so it stays easy to fake in tests.
type notifierSetter interface {
	SetNotifier(n telegram.Notifier)
}

// telegramManagerLifecycle is the Start/Stop surface of *telegram.Manager,
// extracted so tests can substitute a fake instead of driving a real
// MTProto connection (which requires live credentials and network access).
type telegramManagerLifecycle interface {
	telegram.Notifier
	Start(ctx context.Context)
	Stop()
}

// TelegramConfigHandler serves the admin API for reading/writing Telegram
// deploy-notification settings and owns the lifecycle of the (optional)
// live telegram.Manager built from that config.
type TelegramConfigHandler struct {
	store       *store.TelegramConfigStore
	notifier    notifierSetter
	sessionPath string
	baseCtx     context.Context
	newManager  func(telegram.Config) telegramManagerLifecycle

	mu      sync.Mutex
	manager telegramManagerLifecycle
	eventPublisher
}

// NewTelegramConfigHandler creates a handler bound to cfgStore. baseCtx is
// the long-lived context passed to any telegram.Manager.Start call (it
// should live as long as the server process, e.g. the context cancelled on
// SIGINT/SIGTERM). sessionPath is the file path used for gotd/td's file
// session storage.
func NewTelegramConfigHandler(baseCtx context.Context, cfgStore *store.TelegramConfigStore, sessionPath string, notifier notifierSetter) *TelegramConfigHandler {
	return &TelegramConfigHandler{
		store:       cfgStore,
		notifier:    notifier,
		sessionPath: sessionPath,
		baseCtx:     baseCtx,
		newManager: func(cfg telegram.Config) telegramManagerLifecycle {
			return telegram.NewManager(cfg)
		},
	}
}

// Reload loads the current config from the store and (re)starts or stops the
// Telegram manager accordingly. Call once at startup, in addition to the
// automatic reload performed after every successful save.
func (h *TelegramConfigHandler) Reload() error {
	cfg, err := h.store.Get()
	if err != nil {
		return err
	}
	h.apply(*cfg)
	return nil
}

// apply stops any currently-running manager, then starts a fresh one for
// cfg if it is enabled and complete, or falls back to a NopNotifier
// otherwise.
func (h *TelegramConfigHandler) apply(cfg store.TelegramConfig) {
	h.mu.Lock()
	defer h.mu.Unlock()

	old := h.manager
	h.manager = nil

	if !telegramConfigComplete(cfg) {
		h.notifier.SetNotifier(telegram.NopNotifier{})
		if old != nil {
			old.Stop() // drains what was queued
		}
		return
	}

	// FR-052: route new messages to the new manager FIRST (they queue there until it
	// starts), then stop the old one, which delivers what it still holds. The new manager
	// starts only afterwards: both would otherwise share one connection and session.
	m := h.newManager(telegram.Config{
		AppID:        cfg.AppID,
		AppHash:      cfg.AppHash,
		BotToken:     cfg.BotToken,
		ChatUsername: cfg.ChatUsername,
		SessionPath:  sessionPathFor(h.sessionPath, cfg),
	})
	h.notifier.SetNotifier(m)
	if old != nil {
		old.Stop()
	}
	m.Start(h.baseCtx)
	h.manager = m
}

// sessionPathFor derives the gotd session file from the credential set: a session
// authenticated for one bot/app must never be reused by another (FR-052). Only a hash
// prefix reaches the file name.
func sessionPathFor(base string, cfg store.TelegramConfig) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", cfg.AppID, cfg.AppHash, cfg.BotToken)))
	ext := filepath.Ext(base)
	return strings.TrimSuffix(base, ext) + "-" + hex.EncodeToString(sum[:6]) + ext
}

func telegramConfigComplete(cfg store.TelegramConfig) bool {
	return cfg.Enabled && cfg.AppID != 0 && cfg.AppHash != "" && cfg.BotToken != "" && cfg.ChatUsername != ""
}

// maskBotToken masks a bot token so it is never re-exposed to the SPA after being
// saved (the same write-mostly-secret spirit as webhook secrets elsewhere in this
// codebase, but surfaced as a masked value here instead of omitted entirely, per the
// product requirement for this field).
func maskBotToken(token string) string { return maskSecret(token) }

// secretMaskMarker is the fixed part of a mask: it says "a value is stored" without
// revealing how long it is.
const secretMaskMarker = "••••••••"

// maskSecret masks a stored secret (B27) as a fixed marker followed by its public
// fingerprint (sha256, first 12 hex), so neither the length nor any character of the
// value leaks (NC-35, FR-068); the fingerprint still tells two values apart.
func maskSecret(token string) string {
	if token == "" {
		return ""
	}
	return secretMaskMarker + envFingerprint(token)
}

// legacyMaskSecret is the mask format of v1.18.0 (asterisks for all but the last 4
// characters). It is never produced any more; it is only recognised when a form loaded
// before the upgrade sends it back.
func legacyMaskSecret(token string) string {
	if token == "" {
		return ""
	}
	const visible = 4
	if len(token) <= visible {
		return strings.Repeat("*", len(token))
	}
	return strings.Repeat("*", len(token)-visible) + token[len(token)-visible:]
}

// isMaskOf reports whether a submitted value is the mask (current or v1.18.0 format) of
// the stored secret, i.e. the form sent the placeholder back and the secret is kept.
func isMaskOf(submitted, stored string) bool {
	return stored != "" && (submitted == maskSecret(stored) || submitted == legacyMaskSecret(stored))
}

type telegramConfigResponse struct {
	AppID        int    `json:"appId"`
	AppHash      string `json:"appHash"`
	BotToken     string `json:"botToken"`
	ChatUsername string `json:"chatUsername"`
	Enabled      bool   `json:"enabled"`
}

func telegramConfigResponseFrom(cfg store.TelegramConfig) telegramConfigResponse {
	return telegramConfigResponse{
		AppID:        cfg.AppID,
		AppHash:      maskSecret(cfg.AppHash),
		BotToken:     maskBotToken(cfg.BotToken),
		ChatUsername: cfg.ChatUsername,
		Enabled:      cfg.Enabled,
	}
}

type telegramConfigRequest struct {
	AppID        int    `json:"appId"`
	AppHash      string `json:"appHash"`
	BotToken     string `json:"botToken"`
	ChatUsername string `json:"chatUsername"`
	Enabled      *bool  `json:"enabled"`
	// ClearAppHash / ClearBotToken remove the stored secret (FR-029); without them a
	// blank or masked value keeps it.
	ClearAppHash  bool `json:"clearAppHash"`
	ClearBotToken bool `json:"clearBotToken"`
}

// GetTelegramConfigHertz returns the current Telegram config, with the bot
// token masked.
func (h *TelegramConfigHandler) GetTelegramConfigHertz(ctx context.Context, c *app.RequestContext) {
	cfg, err := h.store.Get()
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load telegram config")
		return
	}
	c.JSON(consts.StatusOK, map[string]any{"config": telegramConfigResponseFrom(*cfg)})
}

// SaveTelegramConfigHertz updates the Telegram config. If botToken is
// submitted blank or unchanged (still equal to the masked placeholder
// previously returned by GET), the existing stored token is kept — the
// same "leave blank to keep current secret" idiom used for webhook secrets
// elsewhere in this codebase. On save, the live Telegram manager is
// stopped and, if the new config is enabled and complete, restarted so
// the change takes effect immediately.
func (h *TelegramConfigHandler) SaveTelegramConfigHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}

	var body telegramConfigRequest
	if !decodeAdminAPIJSONHertz(c, &body) {
		return
	}

	current, err := h.store.Get()
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load telegram config")
		return
	}

	botToken := body.BotToken
	if botToken == "" || isMaskOf(botToken, current.BotToken) {
		botToken = current.BotToken
	}
	if body.ClearBotToken {
		botToken = ""
	}
	appHash := strings.TrimSpace(body.AppHash)
	if appHash == "" || isMaskOf(appHash, current.AppHash) {
		appHash = current.AppHash
	}
	if body.ClearAppHash {
		appHash = ""
	}

	enabled := current.Enabled
	if body.Enabled != nil {
		enabled = *body.Enabled
	}

	newCfg := store.TelegramConfig{
		AppID:        body.AppID,
		AppHash:      appHash,
		BotToken:     botToken,
		ChatUsername: strings.TrimSpace(body.ChatUsername),
		Enabled:      enabled,
	}

	if errs := validateTelegramConfig(newCfg); len(errs) > 0 {
		writeAdminAPIValidationErrorHertz(c, errs)
		return
	}

	if err := h.store.Save(newCfg); err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to save telegram config")
		return
	}

	h.apply(newCfg)
	// Other tabs refetch the section; bot token and appHash are never sent (FR-005).
	h.publish(c, events.SettingsChanged(events.SectionTelegram))

	c.JSON(consts.StatusOK, map[string]any{"status": "updated", "config": telegramConfigResponseFrom(newCfg)})
}

// validateTelegramConfig requires appId/appHash/botToken/chatUsername only
// when the config is being enabled — a disabled (or not-yet-configured)
// config may be saved with blank fields.
func validateTelegramConfig(cfg store.TelegramConfig) []string {
	if !cfg.Enabled {
		return nil
	}
	var errs []string
	if cfg.AppID == 0 {
		errs = append(errs, "App ID is required")
	}
	if cfg.AppHash == "" {
		errs = append(errs, "App Hash is required")
	}
	if cfg.BotToken == "" {
		errs = append(errs, "Bot Token is required")
	}
	if cfg.ChatUsername == "" {
		errs = append(errs, "Chat Username is required")
	}
	return errs
}

// RegisterTelegramRoutesHertz registers the Telegram config admin API
// routes. Must be registered before RegisterAdminAPIRoutesHertz, whose
// /admin/api/*path catch-all would otherwise shadow these specific routes.
func RegisterTelegramRoutesHertz(h *server.Hertz, handler *TelegramConfigHandler, auth app.HandlerFunc) {
	api := h.Group("/admin/api/v1", auth)
	api.GET("/telegram", handler.GetTelegramConfigHertz)
	api.POST("/telegram", handler.SaveTelegramConfigHertz)
}
