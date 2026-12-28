package handler

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"

	"golang.org/x/image/riff"
	"golang.org/x/image/webp"
)

const (
	announcementImageMaxSide       = 4096
	announcementGIFMaxFrames       = 256
	announcementGIFMaxCanvasPixels = 32 << 20
)

var (
	errAnnouncementImageFormat     = errors.New("only PNG, JPEG, WebP, and GIF images are supported")
	errAnnouncementImageInvalid    = errors.New("invalid or incomplete image")
	errAnnouncementImageDimensions = errors.New("image dimensions must be between 1 and 4096 pixels per side")
	errAnnouncementGIFLimit        = errors.New("GIF exceeds the animation size limit")
	errAnnouncementImageAnimation  = errors.New("animated PNG and WebP are unsupported; use GIF for animation")
)

type announcementImageFormat struct {
	mediaType string
	ext       string
	config    func(io.Reader) (image.Config, error)
	validate  func([]byte, image.Config) error
}

var announcementImageFormats = [...]announcementImageFormat{
	{"image/jpeg", ".jpg", jpeg.DecodeConfig, validateAnnouncementJPEG},
	{"image/png", ".png", png.DecodeConfig, validateAnnouncementPNG},
	{"image/webp", ".webp", webp.DecodeConfig, validateAnnouncementWebP},
	{"image/gif", ".gif", gif.DecodeConfig, validateAnnouncementGIF},
}

func validateAnnouncementImage(data []byte) (announcementImageFormat, error) {
	mediaType := http.DetectContentType(data)
	for _, format := range announcementImageFormats {
		if format.mediaType != mediaType {
			continue
		}
		cfg, err := format.config(bytes.NewReader(data))
		if err != nil {
			return format, errAnnouncementImageInvalid
		}
		if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > announcementImageMaxSide || cfg.Height > announcementImageMaxSide {
			return format, errAnnouncementImageDimensions
		}
		return format, format.validate(data, cfg)
	}
	return announcementImageFormat{}, errAnnouncementImageFormat
}

func validateAnnouncementJPEG(data []byte, cfg image.Config) error {
	decoded, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil || !bytes.HasSuffix(data, []byte{0xff, 0xd9}) || !matchesAnnouncementImageSize(decoded, cfg) {
		return errAnnouncementImageInvalid
	}
	return nil
}

func validateAnnouncementPNG(data []byte, cfg image.Config) error {
	// The standard decoder validates IDAT, but skips APNG's animation chunks.
	// Check the chunk headers so an unvalidated animation cannot reach clients.
	for chunks := data[8:]; len(chunks) >= 12; {
		size := uint64(binary.BigEndian.Uint32(chunks)) + 12
		if size > uint64(len(chunks)) {
			return errAnnouncementImageInvalid
		}
		switch string(chunks[4:8]) {
		case "acTL", "fcTL", "fdAT":
			return errAnnouncementImageAnimation
		}
		chunks = chunks[size:]
	}
	reader := bytes.NewReader(data)
	decoded, err := png.Decode(reader)
	if err != nil || reader.Len() != 0 || !matchesAnnouncementImageSize(decoded, cfg) {
		return errAnnouncementImageInvalid
	}
	return nil
}

func validateAnnouncementWebP(data []byte, cfg image.Config) error {
	if uint64(binary.LittleEndian.Uint32(data[4:8]))+8 != uint64(len(data)) {
		return errAnnouncementImageInvalid
	}
	_, chunks, err := riff.NewReader(bytes.NewReader(data))
	if err != nil {
		return errAnnouncementImageInvalid
	}
	seenImage := false
	for {
		id, _, chunk, err := chunks.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errAnnouncementImageInvalid
		}
		switch string(id[:]) {
		case "ANIM", "ANMF":
			return errAnnouncementImageAnimation
		case "VP8X":
			var flags [1]byte
			if _, err := io.ReadFull(chunk, flags[:]); err != nil || seenImage {
				return errAnnouncementImageInvalid
			}
			if flags[0]&(1<<1) != 0 {
				return errAnnouncementImageAnimation
			}
		case "VP8 ", "VP8L":
			if seenImage {
				return errAnnouncementImageInvalid
			}
			seenImage = true
		}
	}
	decoded, err := webp.Decode(bytes.NewReader(data))
	if err != nil || !matchesAnnouncementImageSize(decoded, cfg) {
		return errAnnouncementImageInvalid
	}
	return nil
}

func matchesAnnouncementImageSize(img image.Image, cfg image.Config) bool {
	return img.Bounds().Dx() == cfg.Width && img.Bounds().Dy() == cfg.Height
}

func validateAnnouncementGIF(data []byte, cfg image.Config) error {
	// Count frames before DecodeAll allocates frame buffers. Budget against
	// the logical canvas since a browser composites frames at that size.
	maxFrames := min(announcementGIFMaxFrames, announcementGIFMaxCanvasPixels/(cfg.Width*cfg.Height))
	if err := checkAnnouncementGIFBlocks(data, maxFrames); err != nil {
		return err
	}
	if _, err := gif.DecodeAll(bytes.NewReader(data)); err != nil {
		return errAnnouncementImageInvalid
	}
	return nil
}

func checkAnnouncementGIFBlocks(data []byte, maxFrames int) error {
	blocks := data[13:] // The screen descriptor and global color table passed DecodeConfig.
	blocks = blocks[announcementGIFColorTableSize(data[10]):]
	frames := 0
	for len(blocks) > 0 {
		switch blocks[0] {
		case 0x3b: // Trailer.
			if len(blocks) == 1 && frames > 0 {
				return nil
			}
			return errAnnouncementImageInvalid
		case 0x21: // Extension introducer and label, then data sub-blocks.
			if len(blocks) < 2 {
				return errAnnouncementImageInvalid
			}
			blocks = blocks[2:]
		case 0x2c: // Image descriptor, optional local table, and LZW code size.
			if len(blocks) < 10 {
				return errAnnouncementImageInvalid
			}
			frames++
			if frames > maxFrames {
				return errAnnouncementGIFLimit
			}
			offset := 11 + announcementGIFColorTableSize(blocks[9])
			if len(blocks) < offset {
				return errAnnouncementImageInvalid
			}
			blocks = blocks[offset:]
		default:
			return errAnnouncementImageInvalid
		}
		blocks = skipAnnouncementGIFSubBlocks(blocks)
	}
	return errAnnouncementImageInvalid
}

func announcementGIFColorTableSize(flags byte) int {
	if flags&0x80 == 0 {
		return 0
	}
	return 3 * (2 << (flags & 7))
}

func skipAnnouncementGIFSubBlocks(data []byte) []byte {
	for len(data) > 0 {
		size := int(data[0])
		if size == 0 {
			return data[1:]
		}
		if size >= len(data) {
			break
		}
		data = data[size+1:]
	}
	return nil
}
