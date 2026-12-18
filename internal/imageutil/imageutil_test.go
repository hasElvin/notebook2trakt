package imageutil

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

// landscape returns a w×h image whose left half is red and right half blue.
func landscape(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{255, 0, 0, 255}
			if x >= w/2 {
				c = color.RGBA{0, 0, 255, 255}
			}
			img.Set(x, y, c)
		}
	}
	return img
}

func encodeJPEG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// withEXIFOrientation inserts a minimal APP1/EXIF segment carrying the given
// orientation tag right after the JPEG SOI marker.
func withEXIFOrientation(jpg []byte, orientation uint16) []byte {
	var tiff bytes.Buffer
	tiff.WriteString("II*\x00")                             // little-endian TIFF header
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(8)) // IFD0 offset
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(1)) // 1 entry
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x0112))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(3)) // SHORT
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))
	_ = binary.Write(&tiff, binary.LittleEndian, orientation)
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0)) // no next IFD

	payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	seg = append(seg, payload...)

	out := append([]byte{}, jpg[:2]...) // SOI
	out = append(out, seg...)
	return append(out, jpg[2:]...)
}

func TestPrepareDownscalesLongEdge(t *testing.T) {
	src := encodeJPEG(t, landscape(3000, 1500))
	p, err := Prepare(bytes.NewReader(src), 2000)
	if err != nil {
		t.Fatal(err)
	}
	if p.Width != 2000 || p.Height != 1000 {
		t.Fatalf("size = %dx%d, want 2000x1000", p.Width, p.Height)
	}
	if _, err := jpeg.Decode(bytes.NewReader(p.JPEG)); err != nil {
		t.Fatalf("output is not JPEG: %v", err)
	}
}

func TestPrepareDoesNotUpscale(t *testing.T) {
	p, err := Prepare(bytes.NewReader(encodeJPEG(t, landscape(400, 300))), 2000)
	if err != nil {
		t.Fatal(err)
	}
	if p.Width != 400 || p.Height != 300 {
		t.Fatalf("size = %dx%d, want unchanged 400x300", p.Width, p.Height)
	}
}

func TestPrepareAppliesEXIFOrientation(t *testing.T) {
	// Orientation 6 = "rotate 90° clockwise to display": the stored landscape
	// image must come out as portrait, with the red half on top.
	src := withEXIFOrientation(encodeJPEG(t, landscape(200, 100)), 6)
	p, err := Prepare(bytes.NewReader(src), 2000)
	if err != nil {
		t.Fatal(err)
	}
	if p.Width != 100 || p.Height != 200 {
		t.Fatalf("size = %dx%d, want 100x200 (rotated)", p.Width, p.Height)
	}
	img, err := jpeg.Decode(bytes.NewReader(p.JPEG))
	if err != nil {
		t.Fatal(err)
	}
	r, _, b, _ := img.At(50, 20).RGBA()
	if r < b {
		t.Errorf("top of rotated image should be red, got r=%d b=%d", r>>8, b>>8)
	}
	// Re-encoded output carries no EXIF (and therefore no GPS data).
	if bytes.Contains(p.JPEG, []byte("Exif\x00\x00")) {
		t.Error("output still contains EXIF metadata")
	}
}

func TestPrepareAcceptsPNG(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, landscape(50, 40)); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(&buf, 0); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareRejectsUnknownFormat(t *testing.T) {
	_, err := Prepare(strings.NewReader("....ftypheic not really an image"), 0)
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
}
