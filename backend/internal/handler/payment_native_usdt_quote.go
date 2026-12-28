package handler

import (
	"math"
	"net/url"
	"strconv"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
)

// GetNativeUsdtQuote handles GET /api/v1/payment/native-usdt/quote.
func (h *PaymentHandler) GetNativeUsdtQuote(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if _, ok := requireAuth(c); !ok {
		return
	}
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || len(query["amount"]) > 1 {
		response.ErrorFrom(c, infraerrors.BadRequest("INVALID_AMOUNT", "invalid quote amount"))
		return
	}
	var amount *float64
	if raw := strings.TrimSpace(query.Get("amount")); raw != "" {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || !(value > 0 && value <= math.MaxFloat64) || strings.ContainsAny(raw, "xX_") {
			response.ErrorFrom(c, infraerrors.BadRequest("INVALID_AMOUNT", "amount must be a positive decimal number"))
			return
		}
		amount = &value
	}
	quote, err := h.configService.GetNativeUsdtCheckoutQuote(c.Request.Context(), amount)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, quote)
}
