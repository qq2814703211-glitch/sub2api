//go:build unit

package routes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestNativeUsdtQuoteRouteRequiresAuthAndUsesPanelHeavyLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	redisServer := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	settings := service.NewSettingService(&scopedPaymentRateSettings{}, nil)
	noop := func(c *gin.Context) { c.Next() }
	auth := func(c *gin.Context) {
		if c.GetHeader("Authorization") == "Bearer test-user" {
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 123})
		}
		c.Next()
	}
	router := gin.New()
	RegisterPaymentRoutes(
		router.Group("/api/v1"),
		&handler.PaymentHandler{}, &handler.PaymentWebhookHandler{}, &admin.PaymentHandler{}, &admin.NativeUsdtHandler{},
		middleware.JWTAuthMiddleware(auth), middleware.AdminAuthMiddleware(noop), middleware.AuditLogMiddleware(noop),
		nil, middleware.NewPanelRateLimiter(client, settings), client,
	)
	for _, tc := range []struct {
		auth string
		code int
	}{
		{"", http.StatusUnauthorized},
		{"Bearer test-user", http.StatusBadRequest},
		{"Bearer test-user", http.StatusTooManyRequests},
	} {
		// An invalid amount stops at the handler, before config or upstream I/O.
		req := httptest.NewRequest(http.MethodGet, "/api/v1/payment/native-usdt/quote?amount=NaN", nil)
		req.Header.Set("Authorization", tc.auth)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		require.Equal(t, tc.code, resp.Code, resp.Body.String())
		if tc.code == http.StatusBadRequest {
			require.Contains(t, resp.Body.String(), "INVALID_AMOUNT")
			require.Equal(t, "no-store", resp.Header().Get("Cache-Control"))
		}
		if tc.code == http.StatusTooManyRequests {
			require.NotEmpty(t, resp.Header().Get("Retry-After"))
		}
	}
}
