//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// gc320OwnerAPIKeyRepoStub and gc320OwnerGroupRepoStub implement only the
// lookups BatchImageModelPricingResolver.ownerGroup uses; every other method
// stays on the embedded nil interface.
type gc320OwnerAPIKeyRepoStub struct {
	APIKeyRepository
	keys map[int64]*APIKey
}

func (s gc320OwnerAPIKeyRepoStub) GetByID(_ context.Context, id int64) (*APIKey, error) {
	if key, ok := s.keys[id]; ok {
		return key, nil
	}
	return nil, ErrAPIKeyNotFound
}

type gc320OwnerGroupRepoStub struct {
	GroupRepository
	groups map[int64]*Group
}

func (s gc320OwnerGroupRepoStub) GetByIDLite(_ context.Context, id int64) (*Group, error) {
	if group, ok := s.groups[id]; ok {
		return group, nil
	}
	return nil, ErrGroupNotFound
}

// TestGC320BatchImageUnitPriceResolvesOwnerGroupFromJobAPIKey locks the second
// half of F05 blocking item 5: the real settlement entry
// BatchImageUnitPrice(ctx, job) must pass the submit owner's Group/GroupID, so
// a group-card-only model (no catalog unit row) settles from that card exactly
// like a single request.
func TestGC320BatchImageUnitPriceResolvesOwnerGroupFromJobAPIKey(t *testing.T) {
	ctx := context.Background()
	defaultPrice := 0.07
	groupID := int64(41)
	keyID := int64(20)
	card := gc320TierCard(groupID, "gc320-group-only-image", nil, &defaultPrice)
	billing := NewBillingService(&config.Config{}, nil)
	resolver := &BatchImageModelPricingResolver{
		Resolver:   NewModelPricingResolver(nil, billing),
		APIKeyRepo: gc320OwnerAPIKeyRepoStub{keys: map[int64]*APIKey{keyID: {ID: keyID, GroupID: &groupID}}},
		GroupRepo:  gc320OwnerGroupRepoStub{groups: map[int64]*Group{groupID: card}},
	}

	unit, err := resolver.BatchImageUnitPrice(ctx, &BatchImageJob{Provider: "gemini", Model: "gc320-group-only-image", APIKeyID: &keyID})
	require.NoError(t, err, "group card owns the price for the job owner's key")
	require.InDelta(t, 0.07, unit, 1e-9)

	// Passing the group on the job (ListModels path) reads the same card.
	unit, err = resolver.BatchImageUnitPrice(ctx, &BatchImageJob{Provider: "gemini", Model: "gc320-group-only-image", GroupID: &groupID, Group: card})
	require.NoError(t, err)
	require.InDelta(t, 0.07, unit, 1e-9)

	// Without any owner group the same group-card-only model stays unpriced.
	bare := &BatchImageModelPricingResolver{Resolver: NewModelPricingResolver(nil, billing)}
	_, err = bare.BatchImageUnitPrice(ctx, &BatchImageJob{Provider: "gemini", Model: "gc320-group-only-image", APIKeyID: &keyID})
	require.ErrorIs(t, err, ErrBatchImageSettlementPricingMissing)
}

// TestGC320BatchImageUnitPriceMatchesSingleRequestTierSemantics locks that
// batch pricing (always 1K) reads the same tier ladder as single-request
// admission: named-tier hit, absent-tier rejection (no silent default), and
// explicit 0 free must agree between batchUnitPrice and CheckRequestPrice.
func TestGC320BatchImageUnitPriceMatchesSingleRequestTierParity(t *testing.T) {
	ctx := context.Background()
	groupID := int64(41)
	priced := 0.07
	otherTier := 0.16
	zero := 0.0
	model := "gc320-batch-parity-image"

	for _, tc := range []struct {
		name        string
		intervals   []PricingInterval
		defaultUnit *float64
		wantUnit    float64
		wantMissing bool
	}{
		{
			name:      "named_1K_tier_priced",
			intervals: []PricingInterval{{TierLabel: "1K", PerRequestPrice: &priced}},
			wantUnit:  0.07,
		},
		{
			name:        "only_4K_tier_plus_default_rejects_1K",
			intervals:   []PricingInterval{{TierLabel: "4K", PerRequestPrice: &otherTier}},
			defaultUnit: &priced,
			wantMissing: true,
		},
		{
			name:        "only_4K_explicit_zero_no_default_still_rejects_1K",
			intervals:   []PricingInterval{{TierLabel: "4K", PerRequestPrice: &zero}},
			wantMissing: true,
		},
		{
			name:      "named_1K_explicit_zero_is_free",
			intervals: []PricingInterval{{TierLabel: "1K", PerRequestPrice: &zero}},
			wantUnit:  0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := gc320TierCard(groupID, model, tc.intervals, tc.defaultUnit)
			billing := NewBillingService(&config.Config{}, nil)
			resolver := NewModelPricingResolver(nil, billing)
			batchResolver := &BatchImageModelPricingResolver{Resolver: resolver}

			unit, _, batchErr := batchResolver.batchUnitPrice(ctx, PricingInput{Model: model, GroupID: &groupID, Group: card})
			chk, singleErr := CheckRequestPrice(ctx, resolver, billing, PriceCheckInput{
				Model: model, GroupID: &groupID, Group: card, SizeTier: defaultBatchImageImageSize, MediaMeter: MediaMeterImage,
			})

			if tc.wantMissing {
				require.ErrorIs(t, batchErr, ErrBatchImageSettlementPricingMissing, "batch must reject the missing tier instead of falling back")
				require.Error(t, singleErr, "single request admission must reject the same missing tier")
				var priceErr *PriceCheckError
				require.ErrorAs(t, singleErr, &priceErr)
				return
			}
			require.NoError(t, batchErr)
			require.InDelta(t, tc.wantUnit, unit, 1e-9)
			require.NoError(t, singleErr)
			require.NotNil(t, chk.UnitPrice)
			require.InDelta(t, tc.wantUnit, *chk.UnitPrice, 1e-9, "batch and single request must agree on the unit price")
		})
	}
}
