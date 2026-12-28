//go:build unit

package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/enttest"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestAnnouncementContentFormatHTTP(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file::memory:?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	client := enttest.NewClient(t, enttest.WithOptions(dbent.Driver(entsql.OpenDB(dialect.SQLite, db))))
	t.Cleanup(func() { _ = client.Close() })
	legacy, err := client.Announcement.Create().SetTitle("Legacy").SetContent("**old**").SetStatus("active").Save(ctx)
	require.NoError(t, err)

	svc := service.NewAnnouncementService(repository.NewAnnouncementRepository(client), formatTestReads{}, formatTestUsers{}, formatTestSubscriptions{})
	adminHandler := admin.NewAnnouncementHandler(svc)
	userHandler := NewAnnouncementHandler(svc)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 7})
	})
	const adminURL = "/api/v1/admin/announcements"
	router.POST(adminURL, adminHandler.Create)
	router.GET(adminURL, adminHandler.List)
	router.GET(adminURL+"/:id", adminHandler.GetByID)
	router.PUT(adminURL+"/:id", adminHandler.Update)
	router.GET("/api/v1/announcements", userHandler.List)

	request := func(method, path, payload string, status int, reason ...string) json.RawMessage {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, rec.Body.String())
		var envelope struct {
			Data   json.RawMessage `json:"data"`
			Reason string          `json:"reason"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
		if len(reason) > 0 {
			require.Equal(t, reason[0], envelope.Reason)
		}
		return envelope.Data
	}
	type announcement struct {
		ID            int64  `json:"id"`
		Title         string `json:"title"`
		Content       string `json:"content"`
		ContentFormat string `json:"content_format"`
		UpdatedAt     string `json:"updated_at"`
	}
	item := func(data json.RawMessage) announcement {
		t.Helper()
		var a announcement
		require.NoError(t, json.Unmarshal(data, &a))
		return a
	}

	createdDefault := item(request(http.MethodPost, adminURL, `{"title":"New Markdown","content":"# Heading"}`, http.StatusOK))
	require.Equal(t, "markdown", createdDefault.ContentFormat)
	defaultURL := adminURL + "/" + strconv.FormatInt(createdDefault.ID, 10)
	roundTrip := item(request(http.MethodPut, defaultURL, `{"title":"Updated Markdown","expected_updated_at":`+strconv.Quote(createdDefault.UpdatedAt)+`}`, http.StatusOK))
	require.Equal(t, "Updated Markdown", roundTrip.Title)
	require.Equal(t, "markdown", roundTrip.ContentFormat)
	createdHTML := item(request(http.MethodPost, adminURL, `{"title":"HTML","content":"<p>hello</p>","content_format":"html","status":"active"}`, http.StatusOK))
	require.Equal(t, "html", createdHTML.ContentFormat)
	require.Equal(t, "<p>hello</p>", createdHTML.Content)

	htmlURL := adminURL + "/" + strconv.FormatInt(createdHTML.ID, 10)
	updatedHTML := item(request(http.MethodPut, htmlURL, `{"title":"New title"}`, http.StatusOK))
	require.Equal(t, "html", updatedHTML.ContentFormat)
	require.Equal(t, "<p>hello</p>", updatedHTML.Content)
	require.Equal(t, "New title", updatedHTML.Title)
	require.Equal(t, updatedHTML, item(request(http.MethodGet, htmlURL, "", http.StatusOK)))

	var adminList struct {
		Items []announcement `json:"items"`
	}
	require.NoError(t, json.Unmarshal(request(http.MethodGet, adminURL, "", http.StatusOK), &adminList))
	require.Contains(t, adminList.Items, updatedHTML)

	var userList []announcement
	require.NoError(t, json.Unmarshal(request(http.MethodGet, "/api/v1/announcements", "", http.StatusOK), &userList))
	require.ElementsMatch(t, []announcement{updatedHTML, {ID: legacy.ID, Title: "Legacy", Content: "**old**", ContentFormat: "markdown", UpdatedAt: legacy.UpdatedAt.Format(time.RFC3339Nano)}}, userList)

	for _, invalid := range []string{`"plaintext"`, `""`, `"HTML"`, `null`, `1`} {
		request(http.MethodPost, adminURL, `{"title":"invalid","content":"test","content_format":`+invalid+`}`, http.StatusBadRequest)
		request(http.MethodPut, htmlURL, `{"content_format":`+invalid+`}`, http.StatusBadRequest)
	}
	require.Equal(t, updatedHTML, item(request(http.MethodGet, htmlURL, "", http.StatusOK)))
	for _, invalid := range []string{`"yesterday"`, `""`, `null`, `1`} {
		request(http.MethodPut, htmlURL, `{"expected_updated_at":`+invalid+`,"content_format":"markdown"}`, http.StatusBadRequest, "ANNOUNCEMENT_VERSION_INVALID")
	}

	updatedMarkdown := item(request(http.MethodPut, htmlURL, `{"content":"**changed**","content_format":"markdown","expected_updated_at":`+strconv.Quote(updatedHTML.UpdatedAt)+`}`, http.StatusOK))
	require.Equal(t, "markdown", updatedMarkdown.ContentFormat)
	require.Equal(t, "**changed**", updatedMarkdown.Content)
	require.NotEqual(t, updatedHTML.UpdatedAt, updatedMarkdown.UpdatedAt)
	request(http.MethodPut, htmlURL, `{"content":"<p>stale</p>","expected_updated_at":`+strconv.Quote(updatedHTML.UpdatedAt)+`}`, http.StatusConflict, "ANNOUNCEMENT_CONFLICT")
	require.Equal(t, updatedMarkdown, item(request(http.MethodGet, htmlURL, "", http.StatusOK)))

	// Force a second writer after the service read and before the SQL update.
	client.Announcement.Use(func(next dbent.Mutator) dbent.Mutator {
		return dbent.MutateFunc(func(ctx context.Context, m dbent.Mutation) (dbent.Value, error) {
			_, err := db.ExecContext(ctx, `UPDATE announcements SET updated_at = ?, content = ?, content_format = ? WHERE id = ?`,
				time.Now().Add(time.Second).UTC().Truncate(time.Microsecond), "<p>concurrent</p>", "html", createdHTML.ID)
			require.NoError(t, err)
			return next.Mutate(ctx, m)
		})
	})
	request(http.MethodPut, htmlURL, `{"content":"**stale**","expected_updated_at":`+strconv.Quote(updatedMarkdown.UpdatedAt)+`}`, http.StatusConflict, "ANNOUNCEMENT_CONFLICT")
	concurrent := item(request(http.MethodGet, htmlURL, "", http.StatusOK))
	require.Equal(t, "html", concurrent.ContentFormat)
	require.Equal(t, "<p>concurrent</p>", concurrent.Content)
}

type formatTestUsers struct{ service.UserRepository }

func (formatTestUsers) GetByID(context.Context, int64) (*service.User, error) {
	return &service.User{ID: 7}, nil
}

type formatTestSubscriptions struct {
	service.UserSubscriptionRepository
}

func (formatTestSubscriptions) ListActiveByUserID(context.Context, int64) ([]service.UserSubscription, error) {
	return nil, nil
}

type formatTestReads struct {
	service.AnnouncementReadRepository
}

func (formatTestReads) GetReadMapByUser(context.Context, int64, []int64) (map[int64]time.Time, error) {
	return nil, nil
}
