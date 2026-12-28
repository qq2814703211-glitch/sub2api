package handler

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type requestPriceCheckFunc func(context.Context, *service.APIKey, service.PriceCheckInput) (*service.PriceCheck, error)

func (f requestPriceCheckFunc) CheckRequestPrice(ctx context.Context, key *service.APIKey, input service.PriceCheckInput) (*service.PriceCheck, error) {
	return f(ctx, key, input)
}

func TestBillingModelCandidatesStopAtUnquotedTariff(t *testing.T) {
	const sku, alternate = "deepseek-v4.1-flash-1214", "gpt-5.4"
	for _, firstErr := range []error{
		&service.TariffPriceIssue{Model: sku, Reason: "unquoted native price"},
		&service.PriceCheckError{Model: sku, Reason: "unidentified model"},
	} {
		var checked []string
		checker := requestPriceCheckFunc(func(_ context.Context, _ *service.APIKey, input service.PriceCheckInput) (*service.PriceCheck, error) {
			checked = append(checked, input.Model)
			if input.Model == sku {
				return nil, firstErr
			}
			return &service.PriceCheck{Model: input.Model}, nil
		})
		model, err := checkBillingModelCandidates(t.Context(), checker, nil, []string{sku, alternate}, service.PriceCheckInput{})
		if _, tariff := firstErr.(*service.TariffPriceIssue); tariff {
			require.ErrorIs(t, err, firstErr)
			require.Empty(t, model)
			require.Equal(t, []string{sku}, checked)
		} else {
			require.NoError(t, err)
			require.Equal(t, alternate, model)
			require.Equal(t, []string{sku, alternate}, checked)
		}
	}
}
