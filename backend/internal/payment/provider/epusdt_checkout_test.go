//go:build unit

package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/stretchr/testify/require"
)

func TestEPUSDTRejectsNewPaymentsWithoutContactingGateway(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	prov := newTestEPUSDT(t, server)
	resp, err := prov.CreatePayment(context.Background(), payment.CreatePaymentRequest{OrderID: "legacy-order", Amount: "67.00"})
	require.ErrorContains(t, err, "no longer accepts new payments")
	require.Nil(t, resp)
	require.Zero(t, requests.Load())
}

func TestEPUSDTHistoricalConfigurationNeedsNoCheckoutFields(t *testing.T) {
	prov, err := NewEPUSDT("test", map[string]string{
		"pid": "1000", "secretKey": epusdtTestSecret, "apiBase": "https://gateway.example.test",
	})
	require.NoError(t, err)
	require.Equal(t, "USD", prov.MerchantIdentityMetadata()["currency"])
	require.Equal(t, "USDT", prov.MerchantIdentityMetadata()["token"])
}
