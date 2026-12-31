package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (h *GatewayHandler) pinnedOpenAIModels(c *gin.Context, group *service.Group) {
	if c.Request.Context().Err() != nil {
		return
	}
	if h.openAIGatewayService == nil {
		writeOpenAIModelsError(c, http.StatusInternalServerError, "api_error", "OpenAI model discovery is not configured")
		return
	}
	etag := c.GetHeader("If-None-Match")
	key, _ := middleware.GetAPIKeyFromContext(c)
	if c.Param("model") != "" || (key != nil && len(key.ModelAliases) > 0) {
		etag = "" // The upstream ETag covers only the unmodified collection.
	}
	response, account, err := h.openAIGatewayService.FetchPinnedOpenAIModelsList(
		c.Request.Context(), group, h.maxAccountSwitches, etag,
	)
	if c.Request.Context().Err() != nil {
		return
	}
	if err != nil {
		if errors.Is(err, service.ErrNoPinnedCodexModelsAccounts) {
			writeOpenAIModelsError(c, http.StatusServiceUnavailable, "upstream_error", "No available OpenAI model discovery accounts")
			return
		}
		writeOpenAIModelsError(c, infraerrors.Code(err), "upstream_error", infraerrors.Message(err))
		return
	}
	setOpsSelectedAccount(c, account.ID, account.Platform)
	writeOpenAIModelsResponse(c, response)
}

func writeOpenAIModelsError(c *gin.Context, status int, errorType, message string) {
	c.JSON(status, gin.H{"error": gin.H{"type": errorType, "message": message}})
}

func writeOpenAIModelsResponse(c *gin.Context, manifest *service.OpenAIModelsResponse) {
	if key, _ := middleware.GetAPIKeyFromContext(c); key != nil && len(key.ModelAliases) > 0 && !manifest.NotModified {
		writeModelsWithKeyAliases(c, manifest.Body, key)
		return
	}
	if c.Param("model") != "" {
		writeRetrievedModel(c, manifest.Body)
		return
	}
	if manifest.ETag != "" {
		c.Header("ETag", manifest.ETag)
	}
	if manifest.NotModified {
		c.Status(http.StatusNotModified)
		c.Writer.WriteHeaderNow()
		return
	}
	c.Data(http.StatusOK, "application/json", manifest.Body)
}

// Both discovery endpoints consume the same final catalogue, after group/platform
// selection and allowlist filtering. Preserve every field on the selected entry.
func writeModelsListResponse(c *gin.Context, models any) {
	models = applyImageProtocolDecorator(c, models)
	response := gin.H{"object": "list", "data": models}
	key, _ := middleware.GetAPIKeyFromContext(c)
	hasAliases := key != nil && len(key.ModelAliases) > 0
	if c.Param("model") == "" && !hasAliases {
		c.JSON(http.StatusOK, response)
		return
	}
	body, err := json.Marshal(response)
	if err != nil {
		writeOpenAIModelsError(c, http.StatusInternalServerError, "api_error", "Failed to encode model catalogue")
		return
	}
	if hasAliases {
		writeModelsWithKeyAliases(c, body, key)
		return
	}
	writeRetrievedModel(c, body)
}

// Publish aliases only for targets present in the final, filtered catalogue.
func writeModelsWithKeyAliases(c *gin.Context, body []byte, key *service.APIKey) {
	c.Header("Cache-Control", "private, no-store")
	data := gjson.GetBytes(body, "data")
	if !data.IsArray() {
		writeOpenAIModelsError(c, http.StatusBadGateway, "upstream_error", "Invalid model catalogue")
		return
	}
	entries := data.Array()
	byID := make(map[string]gjson.Result, len(entries))
	models := make([]json.RawMessage, 0, len(entries)+len(key.ModelAliases))
	for _, entry := range entries {
		id := entry.Get("id").String()
		byID[id] = entry
		if _, shadowed := key.ModelAliasTarget(id); !shadowed {
			models = append(models, json.RawMessage(entry.Raw))
		}
	}
	for _, alias := range key.ModelAliases {
		entry, ok := byID[alias.OriginalModel]
		if !ok || (key.Group.ModelAllowlistEnabled() && !key.Group.ModelAllowlist.Allows(alias.OriginalModel)) {
			continue
		}
		model, err := sjson.Set(entry.Raw, "id", alias.Alias)
		if err != nil {
			writeOpenAIModelsError(c, http.StatusBadGateway, "upstream_error", "Invalid model catalogue entry")
			return
		}
		models = append(models, json.RawMessage(model))
	}
	if c.Param("model") == "" {
		result, err := sjson.SetBytes(body, "data", models)
		if err != nil {
			writeOpenAIModelsError(c, http.StatusInternalServerError, "api_error", "Failed to encode model catalogue")
			return
		}
		c.Data(http.StatusOK, "application/json", result)
		return
	}
	writeModelByID(c, models)
}

func writeRetrievedModel(c *gin.Context, body []byte) {
	var catalog struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &catalog); err != nil {
		writeOpenAIModelsError(c, http.StatusBadGateway, "upstream_error", "Invalid model catalogue")
		return
	}
	writeModelByID(c, catalog.Data)
}

func writeModelByID(c *gin.Context, models []json.RawMessage) {
	modelID := c.Param("model")
	for _, raw := range models {
		var model map[string]json.RawMessage
		if err := json.Unmarshal(raw, &model); err != nil {
			writeOpenAIModelsError(c, http.StatusBadGateway, "upstream_error", "Invalid model catalogue entry")
			return
		}
		var id string
		if err := json.Unmarshal(model["id"], &id); err != nil {
			writeOpenAIModelsError(c, http.StatusBadGateway, "upstream_error", "Invalid model catalogue ID")
			return
		}
		if id == modelID {
			c.Data(http.StatusOK, "application/json", raw)
			return
		}
	}
	c.JSON(http.StatusNotFound, gin.H{"error": gin.H{
		"type": "invalid_request_error", "code": "model_not_found", "param": "model",
		"message": fmt.Sprintf("Model %q does not exist or is not available for this group", modelID),
	}})
}
