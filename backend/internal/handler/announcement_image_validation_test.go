package handler

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAnnouncementImageValidation(t *testing.T) {
	var pngImage, jpegImage, gifImage, animatedGIF, widePNG, largeGIF bytes.Buffer
	pixel := image.NewRGBA(image.Rect(0, 0, 2, 2))
	frame := image.NewPaletted(pixel.Bounds(), color.Palette{color.Black, color.White})
	require.NoError(t, png.Encode(&pngImage, pixel))
	require.NoError(t, jpeg.Encode(&jpegImage, pixel, nil))
	require.NoError(t, gif.Encode(&gifImage, frame, nil))
	require.NoError(t, gif.EncodeAll(&animatedGIF, &gif.GIF{Image: []*image.Paletted{frame, frame}, Delay: []int{5, 5}}))
	webpImage, err := base64.StdEncoding.DecodeString("UklGRh4AAABXRUJQVlA4TBEAAAAvAUAAAAdQiiL3of+BiOh/AAA=") // 2 × 2 lossless WebP.
	require.NoError(t, err)
	animatedWebP, err := base64.StdEncoding.DecodeString("UklGRowAAABXRUJQVlA4WAoAAAACAAAAAQAAAQAAQU5JTQYAAAD/////AABBTk1GKgAAAAAAAAAAAAEAAAEAAGQAAAJWUDhMEQAAAC8BQAAAB1CKIveh/4GI6H8AAEFOTUYuAAAAAAAAAAAAAQAAAQAAZAAAAFZQOEwVAAAALwFAAAAH0AKFAAKgoKl5/2NERP8DAA==")
	require.NoError(t, err)
	// Insert an animation control chunk between IHDR and IDAT.
	animationChunk := []byte{0, 0, 0, 8, 'a', 'c', 'T', 'L', 0, 0, 0, 2, 0, 0, 0, 0}
	animationChunk = binary.BigEndian.AppendUint32(animationChunk, crc32.ChecksumIEEE(animationChunk[4:]))
	animatedPNG := bytes.Join([][]byte{pngImage.Bytes()[:33], animationChunk, pngImage.Bytes()[33:]}, nil)
	require.NoError(t, png.Encode(&widePNG, image.NewGray(image.Rect(0, 0, announcementImageMaxSide+1, 1))))
	require.NoError(t, gif.EncodeAll(&largeGIF, &gif.GIF{
		Image: []*image.Paletted{frame, frame, frame}, Delay: []int{1, 1, 1},
		Config: image.Config{Width: announcementImageMaxSide, Height: announcementImageMaxSide},
	}))
	tests := []struct {
		name    string
		data    []byte
		wantExt string
		wantErr error
	}{
		{name: "PNG", data: pngImage.Bytes(), wantExt: ".png"},
		{name: "JPEG", data: jpegImage.Bytes(), wantExt: ".jpg"},
		{name: "WebP", data: webpImage, wantExt: ".webp"},
		{name: "GIF", data: gifImage.Bytes(), wantExt: ".gif"},
		{name: "animated GIF", data: animatedGIF.Bytes(), wantExt: ".gif"},
		{name: "animated WebP", data: animatedWebP, wantErr: errAnnouncementImageAnimation},
		{name: "animated PNG", data: animatedPNG, wantErr: errAnnouncementImageAnimation},
		{name: "SVG", data: []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), wantErr: errAnnouncementImageFormat},
		{name: "PNG signature only", data: pngImage.Bytes()[:8], wantErr: errAnnouncementImageInvalid},
		{name: "PNG trailing data", data: bytes.Join([][]byte{pngImage.Bytes(), []byte("trailing data")}, nil), wantErr: errAnnouncementImageInvalid},
		{name: "JPEG missing end marker", data: jpegImage.Bytes()[:jpegImage.Len()-2], wantErr: errAnnouncementImageInvalid},
		{name: "WebP truncated", data: webpImage[:len(webpImage)-4], wantErr: errAnnouncementImageInvalid},
		{name: "GIF missing trailer", data: gifImage.Bytes()[:gifImage.Len()-1], wantErr: errAnnouncementImageInvalid},
		{name: "oversized dimensions", data: widePNG.Bytes(), wantErr: errAnnouncementImageDimensions},
		{name: "oversized animated GIF", data: largeGIF.Bytes(), wantErr: errAnnouncementGIFLimit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			format, err := validateAnnouncementImage(tt.data)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantExt, format.ext)
		})
	}
}
