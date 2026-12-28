// Package facebook implements the Messenger Platform provider.
// https://developers.facebook.com/docs/messenger-platform
package facebook

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/webitel/webitel-go-kit/pkg/cache"

	imcontact "github.com/webitel/im-providers-service/infra/client/grpc/im-contact"
	imgateway "github.com/webitel/im-providers-service/infra/client/grpc/im-gateway"
	sharedmodel "github.com/webitel/im-providers-service/internal/core/model"
	sharedsvc "github.com/webitel/im-providers-service/internal/core/service"
	sharedstore "github.com/webitel/im-providers-service/internal/core/store"
	fbmodel "github.com/webitel/im-providers-service/internal/facebook/model"
	fbstore "github.com/webitel/im-providers-service/internal/facebook/store"
	"github.com/webitel/im-providers-service/internal/provider"
)

type facebookProvider struct {
	api           graphAPI
	logger        *slog.Logger
	messenger     sharedsvc.Messenger
	gateCache     sharedstore.GateCache
	userCache     sharedstore.ExternalUserCache
	repo          fbstore.FacebookStore
	metaAppRepo   fbstore.MetaAppStore
	gatewayer     *imgateway.Client
	media         sharedsvc.MediaManager
	contactClient *imcontact.Client
	rdb           *redis.Client
	// psidCache maps internal contact UUID → Facebook PSID to avoid an
	// im-contact round-trip on every outbound message.
	psidCache cache.Cache[string, string]
	// httpClient is used exclusively for media downloads; kept separate from
	// api.http so the two timeouts can be tuned independently.
	httpClient *http.Client
	// status reports delivery/read/failed receipts back to im-thread-service.
	status statusReporter
}

// statusReporter is the delivery-status surface the webhook pipeline needs;
// satisfied by core/service.StatusReporter. Narrowed to an interface so
// receipt routing is testable without the thread client.
type statusReporter interface {
	DeliveredByProviderIDs(ctx context.Context, gateID string, providerMessageIDs []string, at time.Time)
	DeliveredUpTo(ctx context.Context, gateID, providerUserID string, watermark time.Time)
	ReadUpTo(ctx context.Context, gateID, providerUserID string, watermark time.Time)
}

func New(
	m sharedsvc.Messenger,
	l *slog.Logger,
	gc sharedstore.GateCache,
	uc sharedstore.ExternalUserCache,
	repo fbstore.FacebookStore,
	metaAppRepo fbstore.MetaAppStore,
	gatewayer *imgateway.Client,
	media sharedsvc.MediaManager,
	contactClient *imcontact.Client,
	rdb *redis.Client,
	api *apiClient,
	status *sharedsvc.StatusReporter,
) (provider.Provider, error) {
	psidCache, err := cache.New[string, string]().
		L1(cache.RistrettoConfig{MaxCost: 1000, NumCounters: 10000}).
		Build()
	if err != nil {
		return nil, fmt.Errorf("facebook provider: init psid cache: %w", err)
	}
	return &facebookProvider{
		api:           newResilientGraphAPI(api, l),
		logger:        l.With("provider", "facebook"),
		messenger:     m,
		gateCache:     gc,
		userCache:     uc,
		repo:          repo,
		metaAppRepo:   metaAppRepo,
		gatewayer:     gatewayer,
		media:         media,
		contactClient: contactClient,
		rdb:           rdb,
		psidCache:     psidCache,
		httpClient:    &http.Client{Timeout: 30 * time.Second},
		status:        status,
	}, nil
}

var (
	_ provider.InteractiveSender  = (*facebookProvider)(nil)
	_ provider.CapabilityReporter = (*facebookProvider)(nil)
	_ provider.TypingSender       = (*facebookProvider)(nil)
)

func (p *facebookProvider) Type() string { return "facebook" }

// Capabilities: Messenger emits message_deliveries and message_reads
// webhooks; failures surface as synchronous Send API errors.
func (p *facebookProvider) Capabilities() sharedmodel.ProviderCapabilities {
	return sharedmodel.ProviderCapabilities{
		SupportsDelivered: true,
		SupportsRead:      true,
		SupportsFailed:    true,
		SupportsTyping:    true,
		SupportsReply:     true,
	}
}

func (p *facebookProvider) Verify(ctx context.Context, query url.Values) (string, error) {
	req := parseVerify(query)
	if req.Mode != "subscribe" {
		return "", fmt.Errorf("unexpected hub.mode: %s", req.Mode)
	}

	uri := p.webhookURI(ctx)
	app, err := p.metaAppRepo.SelectByURI(ctx, uri)
	if err != nil {
		return "", fmt.Errorf("verify: app lookup failed: %w", err)
	}

	if app.VerifyToken != "" && req.VerifyToken != app.VerifyToken {
		return "", fmt.Errorf("verify_token mismatch")
	}

	return req.Challenge, nil
}

// resolveGate returns the FacebookGate for the given page. Disabled gates are
// short-circuited from the LRU cache to avoid an unnecessary DB round-trip on
// every webhook delivery.
func (p *facebookProvider) resolveGate(ctx context.Context, uri, pageID string) (*fbmodel.FacebookGate, error) {
	k := gateKey(uri, pageID)
	if cached, ok := p.gateCache.Get(k); ok && !cached.Enabled {
		return &fbmodel.FacebookGate{Enabled: false}, nil
	}

	g, err := p.repo.SelectByPageAndURI(ctx, pageID, uri)
	if err != nil {
		return nil, err
	}
	p.gateCache.Set(k, sharedstore.GateState{
		GateID:  g.ID,
		Enabled: g.Enabled,
		Issuer:  g.Peer.Iss,
		Sub:     g.Peer.Sub,
		Domain:  g.DomainID,
	})
	return g, nil
}

func (p *facebookProvider) fetchGate(ctx context.Context, gateID string) (*fbmodel.FacebookGate, error) {
	return p.repo.Select(ctx, gateID)
}

// webhookURI extracts and normalises the webhook path segment from context.
func (p *facebookProvider) webhookURI(ctx context.Context) string {
	uri, _ := ctx.Value(provider.WebhookURIKey).(string)
	if !strings.HasPrefix(uri, "/") {
		return "/" + uri
	}
	return uri
}

func gateKey(uri, pageID string) string { return uri + ":" + pageID }

// peerPair carries the sender and recipient for a single routed message.
// Bundling them prevents accidental argument swap at call sites.
type peerPair struct {
	from sharedmodel.Peer
	to   sharedmodel.Peer
}
