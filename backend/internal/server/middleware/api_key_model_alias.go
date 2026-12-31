package middleware

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/requestmodel"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// APIKeyModelAliases resolves private aliases on the HTTP text inference routes.
// Install it after key authentication and before selecting or authorizing a group.
func APIKeyModelAliases() gin.HandlerFunc {
	return func(c *gin.Context) {
		key, ok := GetAPIKeyFromContext(c)
		if !ok || key == nil || len(key.ModelAliases) == 0 || c.Request.Method != http.MethodPost {
			c.Next()
			return
		}
		switch c.FullPath() {
		case "/v1/chat/completions", "/chat/completions",
			"/v1/responses", "/responses", "/backend-api/codex/responses",
			"/v1/responses/*subpath", "/responses/*subpath", "/backend-api/codex/responses/*subpath",
			"/v1/messages", "/v1/messages/count_tokens", "/messages/count_tokens":
		default:
			c.Next()
			return
		}
		body, err := httputil.ReadRequestBodyWithPrealloc(c.Request)
		if err != nil {
			if !RejectRequestBodyReadError(c, "middleware.api_key_model_alias", err) {
				AbortWithRequestBodyReadFailure(c, "middleware.api_key_model_alias", err)
			}
			return
		}
		requestmodel.ResetRequestBody(c.Request, body)
		doc := requestmodel.TrimUTF8BOM(body)
		model := gjson.GetBytes(doc, "model")
		if model.Type != gjson.String {
			c.Next()
			return
		}
		target, found := key.ModelAliasTarget(model.String())
		if !found {
			c.Next()
			return
		}
		if !gjson.ValidBytes(doc) {
			writeGatewayInvalidRequest(c, http.StatusBadRequest, "Invalid JSON request body")
			c.Abort()
			return
		}
		// Check the original body before the edit so the alias rewrite cannot hide
		// an ambiguous model field from route selection or authorization.
		if field, conflict := requestmodel.ConflictingField(c.GetHeader("Content-Type"), doc); conflict {
			rejectConflictingField(c, field)
			return
		}
		mapped, err := sjson.SetBytes(doc, "model", target)
		if err != nil {
			writeGatewayInvalidRequest(c, http.StatusBadRequest, "Could not resolve model alias")
			c.Abort()
			return
		}
		requestmodel.ResetRequestBody(c.Request, mapped)
		c.Next()
	}
}
