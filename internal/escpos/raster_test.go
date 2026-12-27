package escpos

import (
	"bytes"
	"image"
	"image/color"
	"testing"
)

// checkerboard builds a small test image for round-trip checks.
func checkerboard(w, h int) *image.Gray {
	g := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if (x+y)%2 == 0 {
				g.SetGray(x, y, color.Gray{Y: 0}) // black
			} else {
				g.SetGray(x, y, color.Gray{Y: 255}) // white
			}
		}
	}
	return g
}

func TestEncodeEmitsInitAndCut(t *testing.T) {
	img := checkerboard(64, 8)
	out, err := Encode(img, Options{Width: 64, Threshold: 128, BandHeight: 128})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(out, []byte{0x1b, 0x40}) {
		t.Error("stream should start with ESC @ init")
	}
	if !bytes.Contains(out, []byte{0x1d, 0x76, 0x30, 0x00}) {
		t.Error("stream should contain a GS v 0 raster command")
	}
	// Changed 2026-09-08: the default trailer is a full cut, GS V 0. The
	// owner's T80C ignores BOTH partial-cut forms; see the CutMode doc.
	if !bytes.HasSuffix(out, []byte{0x1d, 0x56, 0x00}) {
		t.Error("stream should end with a full cut GS V 0 by default")
	}
}

func TestWidthRoundsToByteBoundary(t *testing.T) {
	img := checkerboard(100, 4)
	out, err := Encode(img, Options{Width: 100, Threshold: 128}) // 100 -> 104
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(out)
	if err != nil {
		t.Fatal(err)
	}
	if w := got.Bounds().Dx(); w != 104 {
		t.Errorf("width should round up to 104 (byte boundary), got %d", w)
	}
}

func TestBandingCoversFullHeight(t *testing.T) {
	// 300 rows with band=128 -> 3 bands (128+128+44), all reassembled.
	img := checkerboard(64, 300)
	out, err := Encode(img, Options{Width: 64, Threshold: 128, BandHeight: 128})
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(out, []byte{0x1d, 0x76, 0x30, 0x00}); n != 3 {
		t.Errorf("expected 3 GS v 0 bands, got %d", n)
	}
	got, err := Decode(out)
	if err != nil {
		t.Fatal(err)
	}
	if h := got.Bounds().Dy(); h != 300 {
		t.Errorf("decoded height should be 300, got %d", h)
	}
}

func TestRoundTripPreservesPattern(t *testing.T) {
	// Encode a same-width checkerboard (no resize) and decode; the black/white
	// pattern must survive threshold + packing + unpacking exactly.
	img := checkerboard(32, 16)
	out, err := Encode(img, Options{Width: 32, Threshold: 128, BandHeight: 128})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(out)
	if err != nil {
		t.Fatal(err)
	}
	gg, ok := got.(*image.Gray)
	if !ok {
		t.Fatalf("decoded image is %T, want *image.Gray", got)
	}
	for y := 0; y < 16; y++ {
		for x := 0; x < 32; x++ {
			wantBlack := (x+y)%2 == 0
			gotBlack := gg.GrayAt(x, y).Y == 0
			if wantBlack != gotBlack {
				t.Fatalf("pixel (%d,%d): wantBlack=%v gotBlack=%v", x, y, wantBlack, gotBlack)
			}
		}
	}
}

// A stall inside init/align still gets the zero reserve: a printer behind the
// confirmed count may be inside a band.
func TestRecoveryAlwaysCarriesTheZeroReserve(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 64, 20))
	j, err := EncodeJob(img, Options{Width: 64, Threshold: 128, BandHeight: 8})
	if err != nil {
		t.Fatal(err)
	}
	reserve := 8 + 8*8 // header + 8 bytes per row x 8 rows
	for _, sent := range []int{1, 4, 5 + 3} {
		r := j.Recovery(sent)
		tail := append(append(make([]byte, reserve), j.Trailer...), 0x1b, 0x40)
		if !bytes.HasSuffix(r, tail) {
			t.Fatalf("sent=%d: recovery must end with %d zeros, the trailer and ESC @; got % x", sent, reserve, r)
		}
	}
}

// WithoutInit drops exactly the leading ESC @ and nothing else, and leaves the
// original job (and Encode's output) untouched.
func TestWithoutInitDropsOnlyTheLeadingReset(t *testing.T) {
	j, err := EncodeJob(checkerboard(64, 20), Options{Width: 64, Threshold: 128, BandHeight: 8})
	if err != nil {
		t.Fatal(err)
	}
	full := append([]byte(nil), j.Image...)
	n := j.WithoutInit()
	if !bytes.HasPrefix(j.Image, []byte{0x1b, 0x40}) || !bytes.Equal(j.Image, full) {
		t.Fatal("WithoutInit must not change the original job")
	}
	if !bytes.Equal(n.Image, full[2:]) {
		t.Fatalf("WithoutInit image must be the image less its first 2 bytes; got % x...", n.Image[:8])
	}
	if !bytes.Equal(n.Trailer, j.Trailer) || n.Rows != j.Rows {
		t.Fatal("WithoutInit must keep the trailer and the row count")
	}
	if again := n.WithoutInit(); !bytes.Equal(again.Image, n.Image) {
		t.Fatal("WithoutInit on a job without ESC @ must be a no-op")
	}
	// The stream still decodes to the same picture.
	if _, err := Decode(append(append([]byte(nil), n.Image...), n.Trailer...)); err != nil {
		t.Fatalf("a stream without ESC @ must still decode: %v", err)
	}
}

// Recovery on a job sent without ESC @ is computed against the bytes that job
// sends: the same close-off as the full job at the offset 2 bytes further on.
func TestRecoveryOfAJobWithoutInitFollowsItsOwnOffsets(t *testing.T) {
	j, err := EncodeJob(checkerboard(64, 20), Options{Width: 64, Threshold: 128, BandHeight: 8})
	if err != nil {
		t.Fatal(err)
	}
	n := j.WithoutInit()
	for sent := 0; sent <= len(n.Image); sent++ {
		if got, want := n.Recovery(sent), j.Recovery(sent+2); !bytes.Equal(got, want) {
			t.Fatalf("sent=%d: recovery without init differs from the full job's at %d", sent, sent+2)
		}
	}
}
