package delivery

import (
	"context"
	"errors"
	"log/slog"
	"net/mail"
	"strings"
)

type CampaignRouter struct {
	Router *Router
}

func (p CampaignRouter) Send(ctx context.Context, message Message) (*Result, error) {
	fromDomain := senderDomain(message.From)
	return p.Router.Send(ctx, CampaignDelivery, message.WorkspaceID, fromDomain, message)
}

func (p CampaignRouter) CancelCampaign(ctx context.Context, campaignID string) error {
	provider, ok := p.Router.Providers[ProviderStalwart]
	if !ok {
		return errors.New("campaign delivery provider is not configured")
	}
	canceller, ok := provider.(CampaignQueueCanceller)
	if !ok {
		return errors.New("campaign delivery provider does not support queue cancellation")
	}
	return canceller.CancelCampaign(ctx, campaignID)
}

// NewCampaignRouter builds a campaign-only path. The selected transport cannot
// fall back through the platform transactional delivery path.
func NewCampaignRouter(campaignProvider Provider, logger *slog.Logger) Provider {
	router := &Router{
		Resolver: RoutingResolver{},
		Providers: map[string]Provider{
			ProviderStalwart: campaignProvider,
		},
		Logger: logger,
	}
	return CampaignRouter{Router: router}
}

func senderDomain(from string) string {
	address, err := mail.ParseAddress(from)
	if err != nil {
		return ""
	}
	at := strings.LastIndexByte(address.Address, '@')
	if at < 0 {
		return ""
	}
	return strings.ToLower(address.Address[at+1:])
}
