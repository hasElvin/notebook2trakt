// Package imageutil prepares page photos for the vision model: it applies
// the EXIF orientation (phones store photos sideways plus a rotation flag),
// shrinks large photos and re-encodes them as JPEG. Re-encoding also drops
// all EXIF metadata, including GPS location, before the photo leaves the
// machine.
package imageutil

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // register PNG decoder
	"io"

	"github.com/disintegration/imaging"
)

// DefaultMaxEdge is the longest side sent to Gemini. Plenty for handwriting.
const DefaultMaxEdge = 2000

// maxInputBytes guards against huge uploads (phone photos are ~2–8 MB).
const maxInputBytes = 40 << 20

// ErrUnsupported is returned for formats we can't decode (e.g. HEIC).
var ErrUnsupported = errors.New("unsupported image format: use JPEG or PNG (iPhone: the browser camera already gives JPEG)")

// Prepared is a photo ready to send.
type Prepared struct {
	JPEG          []byte
	Width, Height int
}

// Prepare decodes a JPEG/PNG, fixes orientation, fits it within
// maxEdge×maxEdge (never upscales) and encodes it as JPEG.
func Prepare(r io.Reader, maxEdge int) (*Prepared, error) {
	if maxEdge <= 0 {
		maxEdge = DefaultMaxEdge
	}
	data, err := io.ReadAll(io.LimitReader(r, maxInputBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read image: %w", err)
	}
	if len(data) > maxInputBytes {
		return nil, fmt.Errorf("image is larger than %d MB", maxInputBytes>>20)
	}
	img, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
	if err != nil {
		if errors.Is(err, image.ErrFormat) {
			return nil, ErrUnsupported
		}
		return nil, fmt.Errorf("decode image: %w", err)
	}
	b := img.Bounds()
	if b.Dx() > maxEdge || b.Dy() > maxEdge {
		img = imaging.Fit(img, maxEdge, maxEdge, imaging.Lanczos)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		return nil, fmt.Errorf("encode jpeg: %w", err)
	}
	nb := img.Bounds()
	return &Prepared{JPEG: buf.Bytes(), Width: nb.Dx(), Height: nb.Dy()}, nil
}
