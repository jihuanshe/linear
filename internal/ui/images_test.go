package ui

import (
	"bytes"
	"image"
	"image/png"
	"testing"
)

// Do not allocate a decompression bomb just to check the pre-decode boundary.
func TestInlineImageDimensions(t *testing.T) {
	for _, tc := range []struct {
		width, height int
		want          bool
	}{
		{16384, 1, true}, {1, 16384, true}, {8000, 5000, true},
		{16385, 1, false}, {1, 16385, false}, {8000, 5001, false},
	} {
		if validPNGSize(tc.width, tc.height) != tc.want {
			t.Errorf("unexpected result for %dx%d", tc.width, tc.height)
		}
	}
}

// The same reader guards cached files and responses without Content-Length.
// Invalid streams must not bypass the shared budget or read to exhaustion.
func TestInlineImageByteBudget(t *testing.T) {
	im := InlineImages{remaining: maxTotalBytes}
	stream := bytes.NewReader(make([]byte, (16<<20)+100))
	if data, _ := im.readPNG(stream); data != nil || stream.Len() != 99 || im.remaining != (48<<20)-1 {
		t.Fatalf("oversized stream: unread=%d remaining=%d", stream.Len(), im.remaining)
	}
	var sample bytes.Buffer
	if err := png.Encode(&sample, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	im.remaining = 2*sample.Len() - 1
	if data, _ := im.readPNG(bytes.NewReader(sample.Bytes())); !bytes.Equal(data, sample.Bytes()) {
		t.Fatal("valid image was rejected")
	}
	if data, _ := im.readPNG(bytes.NewReader(sample.Bytes())); data != nil {
		t.Fatal("accepted a valid image beyond the command budget")
	}
}
