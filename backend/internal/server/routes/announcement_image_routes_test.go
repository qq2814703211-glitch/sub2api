package routes

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const announcementImageUploadPath = "/api/v1/admin/announcements/images"
const announcementImageReadPath = "/api/v1/announcements/images/"

func announcementImageRouter(dataDir string) *gin.Engine {
	router := gin.New()
	router.Use(middleware.CORS(config.CORSConfig{}), middleware.SecurityHeaders(config.CSPConfig{Enabled: true}, nil), middleware.ServerTiming(true))
	v1 := router.Group("/api/v1")
	adminAuth := middleware.AdminAuthMiddleware(func(c *gin.Context) {
		switch c.GetHeader("Authorization") {
		case "Bearer admin":
			c.Next()
		case "":
			c.AbortWithStatus(http.StatusUnauthorized)
		default:
			c.AbortWithStatus(http.StatusForbidden)
		}
	})
	audit := middleware.AuditLogMiddleware(func(c *gin.Context) {
		c.Header("X-Test-Admin-Audit", "1")
		c.Next()
	})
	admin := RegisterAdminRoutes(v1, &handler.Handlers{Admin: &handler.AdminHandlers{}}, adminAuth, audit, nil, nil, nil)
	handler.RegisterAnnouncementImageRoutes(v1, admin, dataDir)
	return router
}

func announcementImageMultipart(t *testing.T, data []byte, fields ...string) ([]byte, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, field := range fields {
		part, err := writer.CreateFormFile(field, "ignored.svg")
		require.NoError(t, err)
		_, err = part.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return body.Bytes(), writer.FormDataContentType()
}

func TestAnnouncementImageRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dataDir, fallback := t.TempDir(), t.TempDir()
	t.Setenv("DATA_DIR", dataDir)
	router := announcementImageRouter(fallback)
	var pngImage bytes.Buffer
	require.NoError(t, png.Encode(&pngImage, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	data := pngImage.Bytes()
	body, mediaType := announcementImageMultipart(t, data, "file")
	post := func(auth string, body []byte, mediaType string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, announcementImageUploadPath, bytes.NewReader(body))
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", mediaType)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	require.Equal(t, http.StatusUnauthorized, post("", body, mediaType).Code)
	require.Equal(t, http.StatusForbidden, post("Bearer non-admin", body, mediaType).Code)
	badBody, badType := announcementImageMultipart(t, data, "file", "file")
	require.Equal(t, http.StatusBadRequest, post("Bearer admin", badBody, badType).Code)
	badBody, badType = announcementImageMultipart(t, []byte("<svg/>"), "file")
	require.Equal(t, http.StatusUnsupportedMediaType, post("Bearer admin", badBody, badType).Code)
	badBody, badType = announcementImageMultipart(t, make([]byte, (5<<20)+1), "file")
	require.Equal(t, http.StatusRequestEntityTooLarge, post("Bearer admin", badBody, badType).Code)
	require.NoDirExists(t, filepath.Join(dataDir, "announcement-images"))

	// Concurrent uploads of the same bytes publish one immutable file.
	const uploadCount = 8
	results := make([]*httptest.ResponseRecorder, uploadCount)
	var uploads sync.WaitGroup
	for i := range results {
		uploads.Go(func() { results[i] = post("Bearer admin", body, mediaType) })
	}
	uploads.Wait()
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	name := digest + ".png"
	url := announcementImageReadPath + name
	for _, result := range results {
		require.Equal(t, http.StatusOK, result.Code, result.Body.String())
		require.Equal(t, "1", result.Header().Get("X-Test-Admin-Audit"))
		var payload struct {
			Code int
			Data struct{ URL string }
		}
		require.NoError(t, json.Unmarshal(result.Body.Bytes(), &payload))
		require.Zero(t, payload.Code)
		require.Equal(t, url, payload.Data.URL)
	}
	imageDir := filepath.Join(dataDir, "announcement-images")
	files, err := os.ReadDir(imageDir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, name, files[0].Name())
	require.NoDirExists(t, filepath.Join(fallback, "announcement-images"))

	// A new router has the same URL and content, independent of upload state and auth.
	publicRouter := announcementImageRouter(fallback)
	access := func(method, path, etag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("If-None-Match", etag)
		w := httptest.NewRecorder()
		publicRouter.ServeHTTP(w, req)
		return w
	}
	etag := strconv.Quote(digest)
	const cacheControl = "public, max-age=31536000, immutable"
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		w := access(method, url, "")
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, "image/png", w.Header().Get("Content-Type"))
		require.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
		require.Equal(t, fmt.Sprint(len(data)), w.Header().Get("Content-Length"))
		require.Equal(t, cacheControl, w.Header().Get("Cache-Control"))
		require.Equal(t, etag, w.Header().Get("ETag"))
		require.Empty(t, w.Header().Get("X-Test-Admin-Audit"))
		if method == http.MethodGet {
			require.Equal(t, data, w.Body.Bytes())
		} else {
			require.Empty(t, w.Body.Bytes())
		}
		w = access(method, url, `"stale", W/`+etag)
		require.Equal(t, http.StatusNotModified, w.Code)
		require.Equal(t, cacheControl, w.Header().Get("Cache-Control"))
		require.Equal(t, etag, w.Header().Get("ETag"))
		require.Empty(t, w.Body.Bytes())
	}

	symlinkName := strings.Repeat("c", 64) + ".png"
	require.NoError(t, os.Symlink(filepath.Join(imageDir, name), filepath.Join(imageDir, symlinkName)))
	for _, path := range []string{url + ".svg", announcementImageReadPath + "..%2F" + name,
		announcementImageReadPath + "%2e%2e%5c" + name,
		announcementImageReadPath + digest + "xpng", announcementImageReadPath + symlinkName,
		announcementImageReadPath + strings.Repeat("b", 64) + ".png"} {
		w := access(http.MethodGet, path, "*")
		require.Equal(t, http.StatusNotFound, w.Code, path)
		require.NotContains(t, w.Header().Get("Cache-Control"), "immutable")
	}
}

func TestAnnouncementImageRejectsChunkedOversizeForm(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("DATA_DIR", "")
	router := announcementImageRouter(t.TempDir())
	body, mediaType := announcementImageMultipart(t, []byte("<svg/>"), "file")
	body = append(body, make([]byte, (5<<20)+(64<<10))...)
	req := httptest.NewRequest(http.MethodPost, announcementImageUploadPath, bytes.NewReader(body))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer admin")
	req.Header.Set("Content-Type", mediaType)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
}
