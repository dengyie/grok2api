package gateway

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	clientkeyapp "github.com/chenyme/grok2api/backend/internal/application/clientkey"
	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	clientkeydomain "github.com/chenyme/grok2api/backend/internal/domain/clientkey"
	modeldomain "github.com/chenyme/grok2api/backend/internal/domain/model"
	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/runtime/memory"
)

type poolGateImageAdapter struct {
	generationCalls atomic.Int64
}

func (a *poolGateImageAdapter) Provider() accountdomain.Provider { return accountdomain.ProviderWeb }

func (a *poolGateImageAdapter) Definition() provider.Definition {
	return provider.Definition{
		Provider: accountdomain.ProviderWeb, ModelNamespace: accountdomain.ProviderWeb.ModelNamespace(),
		Credential: provider.CredentialSurface{AuthType: accountdomain.AuthTypeOAuth, Refresh: true},
		Media:      provider.MediaSurface{ImageGeneration: true},
	}
}

func (a *poolGateImageAdapter) RefreshCredential(context.Context, accountdomain.Credential) (provider.RefreshedCredential, error) {
	return provider.RefreshedCredential{}, errors.New("unexpected credential refresh")
}

func (a *poolGateImageAdapter) GenerateImage(context.Context, provider.ImageGenerationRequest) (*provider.Response, error) {
	a.generationCalls.Add(1)
	return nil, errors.New("unexpected image generation")
}

// newPoolGateImageService 搭建 executeImage 全链路（真实 SQLite + 账号服务）。
func newPoolGateImageService(t *testing.T, ctx context.Context, adapter *poolGateImageAdapter) (*Service, *relational.AccountRepository) {
	t.Helper()
	database, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "image-pool-gate.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	accountRepo := relational.NewAccountRepository(database)
	modelRepo := relational.NewModelRepository(database)
	auditRepo := relational.NewAuditRepository(database)
	responseRepo := relational.NewResponseRepository(database)
	now := time.Now().UTC()
	credential, _, err := accountRepo.UpsertByIdentity(ctx, accountdomain.Credential{
		Provider: accountdomain.ProviderWeb, AuthType: accountdomain.AuthTypeOAuth,
		Name: "pool-gate-web", SourceKey: "pool-gate-web", EncryptedAccessToken: "token", EncryptedRefreshToken: "refresh",
		ExpiresAt: now.Add(time.Hour), Enabled: true, AuthStatus: accountdomain.AuthStatusActive, MaxConcurrent: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := modelRepo.UpsertRoutes(ctx, []modeldomain.Route{{
		PublicID: "pool-gate-image", Provider: accountdomain.ProviderWeb, UpstreamModel: "pool-gate-image",
		Capability: modeldomain.CapabilityImage, Enabled: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := modelRepo.ReplaceAccountCapabilities(ctx, credential.ID, []string{"pool-gate-image"}, now); err != nil {
		t.Fatal(err)
	}
	registry := provider.NewRegistry(adapter)
	sticky := memory.NewStickyStore()
	accountService := accountapp.NewService(accountRepo, auditRepo, memory.NewDeviceSessionStore(), sticky, registry, testCipher(t), nil)
	selector := NewSelector(accountRepo, memory.NewConcurrencyLimiter(), sticky, registry, time.Hour, time.Second, time.Minute)
	service := NewService(modelRepo, auditRepo, accountService, clientkeyapp.NewService(nil, nil, nil, 60, 4, nil), registry, selector, responseRepo, 1)
	return service, accountRepo
}

// TestImageGateZeroFreshPoolRejectsWithoutUpstreamCall 覆盖图像路径接入全池快断：
// 全池耗尽（0 fresh + 0 unknown）时秒级拒绝，零上游图像调用。
func TestImageGateZeroFreshPoolRejectsWithoutUpstreamCall(t *testing.T) {
	ctx := context.Background()
	adapter := &poolGateImageAdapter{}
	service, accountRepo := newPoolGateImageService(t, ctx, adapter)
	now := time.Now().UTC()
	// 唯一账号：耗尽 + 未来 reset（fresh-exhausted）→ 0 fresh + 0 unknown。
	if err := accountRepo.ReplaceQuotaWindows(ctx, 1, accountdomain.WebTierBasic, now.Add(-time.Hour), []accountdomain.QuotaWindow{{
		AccountID: 1, Mode: accountdomain.QuotaModeWebVideo720p, Remaining: 0, Total: 10,
		ResetAt: ptrTime(now.Add(6 * time.Hour)), SyncedAt: ptrTime(now.Add(-time.Hour)),
		Source: accountdomain.QuotaSourceUpstream, UpdatedAt: now.Add(-time.Hour),
	}}); err != nil {
		t.Fatal(err)
	}
	service.UpdatePoolQuotaFailFast(true)
	service.UpdateMaxAttempts(3)

	_, err := service.GenerateImage(ctx, ImageGenerationInput{
		RequestID: "req-image-gate", ClientKey: clientkeydomain.Key{ID: 1, Name: "image-key"},
		PublicModel: "pool-gate-image", Prompt: "test", Count: 1, ResponseFormat: "url",
	})
	var poolErr *MediaPoolQuotaError
	if !errors.As(err, &poolErr) {
		t.Fatalf("error = %v, want MediaPoolQuotaError", err)
	}
	if adapter.generationCalls.Load() != 0 {
		t.Fatalf("generation calls = %d, want 0", adapter.generationCalls.Load())
	}
	if !poolErr.EarliestReset.After(now) {
		t.Fatalf("EarliestReset = %v, want after now", poolErr.EarliestReset)
	}
}

// TestImageGateDisabledKeepsLegacyPath 覆盖闸门关闭时图像路径不受影响。
func TestImageGateDisabledKeepsLegacyPath(t *testing.T) {
	ctx := context.Background()
	adapter := &poolGateImageAdapter{}
	service, accountRepo := newPoolGateImageService(t, ctx, adapter)
	now := time.Now().UTC()
	if err := accountRepo.ReplaceQuotaWindows(ctx, 1, accountdomain.WebTierBasic, now.Add(-time.Hour), []accountdomain.QuotaWindow{{
		AccountID: 1, Mode: accountdomain.QuotaModeWebVideo720p, Remaining: 0, Total: 10,
		ResetAt: ptrTime(now.Add(6 * time.Hour)), SyncedAt: ptrTime(now.Add(-time.Hour)),
		Source: accountdomain.QuotaSourceUpstream, UpdatedAt: now.Add(-time.Hour),
	}}); err != nil {
		t.Fatal(err)
	}
	// gate 默认关闭（poolQuotaFailFast=false）。
	service.UpdateMaxAttempts(1)

	_, err := service.GenerateImage(ctx, ImageGenerationInput{
		RequestID: "req-image-gate-off", ClientKey: clientkeydomain.Key{ID: 1, Name: "image-key"},
		PublicModel: "pool-gate-image", Prompt: "test", Count: 1, ResponseFormat: "url",
	})
	if adapter.generationCalls.Load() == 0 {
		t.Fatalf("gate disabled should still attempt upstream, got 0 calls (err=%v)", err)
	}
}
