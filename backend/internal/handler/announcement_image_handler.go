package handler

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
)

const (
	announcementImageRoute   = "/announcements/images"
	announcementImageFolder  = "announcement-images"
	announcementImageMaxSize = 5 << 20
	announcementImageMaxBody = announcementImageMaxSize + (64 << 10)
)

var (
	announcementImageName    = regexp.MustCompile(`^[a-f0-9]{64}\.(jpg|png|webp|gif)$`)
	errAnnouncementImageForm = errors.New("expected one image in the multipart file field")
	errAnnouncementImageSize = errors.New("image must be 5 MiB or smaller")
)

type announcementImageHandler struct {
	dataDir   string
	urlPrefix string
}

// RegisterAnnouncementImageRoutes shares one image store between the public
// asset routes and the upload route on the authenticated admin group.
func RegisterAnnouncementImageRoutes(v1, admin *gin.RouterGroup, dataDir string) {
	if configured := strings.TrimSpace(os.Getenv("DATA_DIR")); configured != "" {
		dataDir = configured
	}
	if dataDir == "" {
		dataDir = "./data"
	}
	h := &announcementImageHandler{dataDir: dataDir, urlPrefix: v1.BasePath() + announcementImageRoute + "/"}
	admin.POST(announcementImageRoute, h.upload)
	v1.GET(announcementImageRoute+"/:name", h.serve)
	v1.HEAD(announcementImageRoute+"/:name", h.serve)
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
	name := fmt.Sprintf("%x%s", sha256.Sum256(data), format.ext)
	if err := h.store(name, data); err != nil {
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

func (h *announcementImageHandler) openStore(create bool) (*os.Root, error) {
	if create {
		if err := os.MkdirAll(h.dataDir, 0o750); err != nil {
			return nil, err
		}
	}
	base, err := os.OpenRoot(h.dataDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = base.Close() }()
	if create {
		if err := base.Mkdir(announcementImageFolder, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	dirInfo, err := base.Lstat(announcementImageFolder)
	if err != nil {
		return nil, err
	}
	if !dirInfo.IsDir() {
		return nil, errors.New("invalid announcement image directory")
	}
	return base.OpenRoot(announcementImageFolder)
}

func (h *announcementImageHandler) store(name string, data []byte) error {
	root, err := h.openStore(true)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	tempName := ".upload-" + rand.Text()
	temp, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err := root.Remove(tempName); err != nil {
			slog.Warn("could not remove temporary announcement image", "error", err)
		}
	}()
	_, writeErr := temp.Write(data)
	if writeErr == nil {
		writeErr = temp.Sync()
	}
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return err
	}
	// Publish the complete file without replacing an existing immutable URL.
	if err := root.Link(tempName, name); errors.Is(err, os.ErrExist) {
		existing, err := openStoredAnnouncementImage(root, name)
		if err != nil {
			return err
		}
		defer func() { _ = existing.Close() }()
		stored, err := io.ReadAll(io.LimitReader(existing, int64(len(data))+1))
		if err != nil {
			return err
		}
		if !bytes.Equal(stored, data) {
			return errors.New("invalid existing announcement image")
		}
	} else if err != nil {
		return err
	}
	return nil
}

func openStoredAnnouncementImage(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("announcement image is not a regular file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	openedInfo, err := file.Stat()
	if err != nil || !os.SameFile(info, openedInfo) {
		_ = file.Close()
		return nil, errors.New("announcement image changed while opening")
	}
	return file, nil
}

func (h *announcementImageHandler) serve(c *gin.Context) {
	name := c.Param("name")
	match := announcementImageName.FindStringSubmatch(name)
	if match == nil {
		announcementImageNotFound(c)
		return
	}
	root, err := h.openStore(false)
	if err != nil {
		announcementImageNotFound(c)
		return
	}
	defer func() { _ = root.Close() }()
	file, err := openStoredAnnouncementImage(root, name)
	if err != nil {
		announcementImageNotFound(c)
		return
	}
	defer func() { _ = file.Close() }()

	for _, format := range announcementImageFormats {
		if format.ext == "."+match[1] {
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
