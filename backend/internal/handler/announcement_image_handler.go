package handler

import (
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/announcementimage"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
)

const (
	announcementImageMaxSize = 5 << 20
	announcementImageMaxBody = announcementImageMaxSize + (64 << 10)
)

var (
	errAnnouncementImageForm = errors.New("expected one image in the multipart file field")
	errAnnouncementImageSize = errors.New("image must be 5 MiB or smaller")
)

type announcementImageHandler struct {
	store     announcementimage.Store
	urlPrefix string
}

// RegisterAnnouncementImageRoutes shares one image store between the public
// asset routes and the upload route on the authenticated admin group.
func RegisterAnnouncementImageRoutes(v1, admin *gin.RouterGroup, dataDir string) {
	h := &announcementImageHandler{
		store:     announcementimage.NewStore(dataDir),
		urlPrefix: v1.BasePath() + announcementimage.Route + "/",
	}
	admin.POST(announcementimage.Route, h.upload)
	v1.GET(announcementimage.Route+"/:name", h.serve)
	v1.HEAD(announcementimage.Route+"/:name", h.serve)
}

func (h *announcementImageHandler) upload(c *gin.Context) {
	data, err := readAnnouncementImageUpload(c.Writer, c.Request)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.Is(err, errAnnouncementImageSize) || errors.As(err, &maxBytesErr) {
			response.Error(c, http.StatusRequestEntityTooLarge, errAnnouncementImageSize.Error())
			return
		}
		response.BadRequest(c, errAnnouncementImageForm.Error())
		return
	}
	format, err := validateAnnouncementImage(data)
	if err != nil {
		if errors.Is(err, errAnnouncementImageFormat) {
			response.Error(c, http.StatusUnsupportedMediaType, err.Error())
			return
		}
		response.BadRequest(c, err.Error())
		return
	}
	name, err := h.store.Save(format.ext, data)
	if err != nil {
		slog.Error("store announcement image", "error", err)
		response.InternalError(c, "Could not store image")
		return
	}
	response.Success(c, gin.H{"url": h.urlPrefix + name})
}

func readAnnouncementImageUpload(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.ContentLength > announcementImageMaxBody {
		return nil, errAnnouncementImageSize
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || r.Body == nil {
		return nil, errAnnouncementImageForm
	}
	r.Body = http.MaxBytesReader(w, r.Body, announcementImageMaxBody)
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, err
	}
	part, err := reader.NextRawPart()
	if err != nil {
		return nil, err
	}
	if part.FormName() != "file" || part.FileName() == "" {
		return nil, errAnnouncementImageForm
	}
	data, err := io.ReadAll(io.LimitReader(part, announcementImageMaxSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > announcementImageMaxSize {
		return nil, errAnnouncementImageSize
	}
	if _, err := reader.NextRawPart(); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, errAnnouncementImageForm
	}
	// Ensure an epilogue cannot bypass the request size limit with chunked HTTP.
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		return nil, err
	}
	return data, nil
}

func (h *announcementImageHandler) serve(c *gin.Context) {
	name := c.Param("name")
	file, err := h.store.Open(name)
	if err != nil {
		announcementImageNotFound(c)
		return
	}
	defer func() { _ = file.Close() }()

	ext := path.Ext(name)
	for _, format := range announcementImageFormats {
		if format.ext == ext {
			c.Header("Content-Type", format.mediaType)
			break
		}
	}
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "public, max-age=31536000, immutable")
	c.Header("ETag", `"`+name[:sha256.Size*2]+`"`)
	http.ServeContent(c.Writer, c.Request, name, time.Time{}, file)
}

func announcementImageNotFound(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Status(http.StatusNotFound)
}
