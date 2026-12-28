// Package announcementimage manages the local image store shared by announcements and header buttons.
package announcementimage

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
)

const (
	Route     = "/announcements/images"
	URLPrefix = "/api/v1" + Route + "/"
	folder    = "announcement-images"
)

var namePattern = regexp.MustCompile(`^[a-f0-9]{64}\.(jpg|png|webp|gif)$`)

// NameFromURL accepts only an exact site-relative URL in the image store.
func NameFromURL(raw string) (string, bool) {
	name, ok := strings.CutPrefix(raw, URLPrefix)
	return name, ok && namePattern.MatchString(name)
}

type Store struct {
	dataDir string
}

func NewStore(dataDir string) Store {
	if configured := strings.TrimSpace(os.Getenv("DATA_DIR")); configured != "" {
		dataDir = configured
	}
	if dataDir == "" {
		dataDir = "./data"
	}
	return Store{dataDir: dataDir}
}

// Open returns a regular stored image. The caller must close the file.
func (s Store) Open(name string) (*os.File, error) {
	if !namePattern.MatchString(name) {
		return nil, errors.New("invalid announcement image name")
	}
	root, err := s.openRoot(false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return openFile(root, name)
}

func (s Store) openRoot(create bool) (*os.Root, error) {
	if create {
		if err := os.MkdirAll(s.dataDir, 0o750); err != nil {
			return nil, err
		}
	}
	base, err := os.OpenRoot(s.dataDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = base.Close() }()
	if create {
		if err := base.Mkdir(folder, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	dirInfo, err := base.Lstat(folder)
	if err != nil {
		return nil, err
	}
	if !dirInfo.IsDir() {
		return nil, errors.New("invalid announcement image directory")
	}
	return base.OpenRoot(folder)
}

// Save publishes a validated image and returns its content-addressed name.
func (s Store) Save(ext string, data []byte) (string, error) {
	name := fmt.Sprintf("%x%s", sha256.Sum256(data), ext)
	if !namePattern.MatchString(name) {
		return "", errors.New("invalid announcement image extension")
	}
	root, err := s.openRoot(true)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()

	tempName := ".upload-" + rand.Text()
	temp, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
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
		return "", err
	}
	// Publish the complete file without replacing an existing immutable URL.
	if err := root.Link(tempName, name); errors.Is(err, os.ErrExist) {
		existing, err := openFile(root, name)
		if err != nil {
			return "", err
		}
		defer func() { _ = existing.Close() }()
		stored, err := io.ReadAll(io.LimitReader(existing, int64(len(data))+1))
		if err != nil {
			return "", err
		}
		if !bytes.Equal(stored, data) {
			return "", errors.New("invalid existing announcement image")
		}
	} else if err != nil {
		return "", err
	}
	return name, nil
}

func openFile(root *os.Root, name string) (*os.File, error) {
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
