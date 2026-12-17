//go:build unit

package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func newCreditTestRouter() (*gin.Engine, *stubAdminService) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	svc := newStubAdminService()
	handler := NewUserHandler(svc, nil, nil, nil, nil, nil, nil)
	router.PUT("/api/v1/admin/users/:id", handler.Update)
	router.POST("/api/v1/admin/users/:id/credit/settle", handler.SettleCredit)
	return router, svc
}

func TestUpdateUserRejectsNegativeCreditLimit(t *testing.T) {
	router, _ := newCreditTestRouter()
	body, err := json.Marshal(map[string]any{"credit_limit": -1})
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/users/1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "credit_limit must be a finite number")
}

func TestUpdateUserPersistsCreditFields(t *testing.T) {
	router, _ := newCreditTestRouter()
	body, err := json.Marshal(map[string]any{"credit_enabled": true, "credit_limit": 0})
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/users/1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"credit_enabled":true`)
	require.Contains(t, rec.Body.String(), `"credit_limit":0`)
}

func TestSettleCreditInvalidUserID(t *testing.T) {
	router, _ := newCreditTestRouter()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/not-a-number/credit/settle", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}
