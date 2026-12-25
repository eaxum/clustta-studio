package utils

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg"
	"image/png"

	"github.com/nfnt/resize"
)

const (
	MaxStudioLogoUploadBytes = 5 << 20
	StudioLogoSize           = 256
)

// NormalizeStudioLogo validates a PNG/JPEG upload, center-crops it to a square,
// and encodes a resized 256x256 PNG.
func NormalizeStudioLogo(fileBytes []byte) ([]byte, error) {
	if len(fileBytes) == 0 {
		return nil, fmt.Errorf("empty image file")
	}
	if len(fileBytes) > MaxStudioLogoUploadBytes {
		return nil, fmt.Errorf("image exceeds maximum size of %d bytes", MaxStudioLogoUploadBytes)
	}

	img, format, err := image.Decode(bytes.NewReader(fileBytes))
	if err != nil {
		return nil, fmt.Errorf("invalid image data: %w", err)
	}
	if format != "png" && format != "jpeg" {
		return nil, fmt.Errorf("unsupported image format: %s (allowed: png, jpeg)", format)
	}

	bounds := img.Bounds()
	width := bounds.Dx()
	height := bounds.Dy()
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("invalid image dimensions")
	}

	side := min(width, height)
	offsetX := bounds.Min.X + (width-side)/2
	offsetY := bounds.Min.Y + (height-side)/2
	cropRect := image.Rect(0, 0, side, side)
	cropped := image.NewRGBA(cropRect)
	draw.Draw(cropped, cropRect, img, image.Point{X: offsetX, Y: offsetY}, draw.Src)

	resized := resize.Resize(StudioLogoSize, StudioLogoSize, cropped, resize.Lanczos3)

	var buf bytes.Buffer
	if err := png.Encode(&buf, resized); err != nil {
		return nil, fmt.Errorf("failed to encode studio logo: %w", err)
	}
	return buf.Bytes(), nil
}
