package ui

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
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

func TestPrivateImageCacheSkipsEphemeralToken(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var requests atomic.Int32
	pngBytes := new(bytes.Buffer)
	if err := png.Encode(pngBytes, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = imageDownloadTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "uploads.linear.app" || r.Header.Get("Authorization") != "Bearer ephemeral" {
			t.Fatalf("unexpected image request: %s auth=%q", r.URL, r.Header.Get("Authorization"))
		}
		requests.Add(1)
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        make(http.Header),
			ContentLength: int64(pngBytes.Len()),
			Body:          io.NopCloser(bytes.NewReader(pngBytes.Bytes())),
		}, nil
	})

	im := InlineImages{
		ctx:          t.Context(),
		remaining:    maxTotalBytes,
		cachePrivate: false,
		authorize: func(context.Context) (string, error) {
			return "Bearer ephemeral", nil
		},
	}
	for range 2 {
		if data, _ := im.load("https://uploads.linear.app/private"); len(data) == 0 {
			t.Fatal("private image did not load")
		}
	}
	if requests.Load() != 2 {
		t.Fatalf("private image unexpectedly reused a disk cache: requests=%d", requests.Load())
	}
	cacheDir := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "jihuanshe-linear-images")
	if _, err := os.ReadDir(cacheDir); !os.IsNotExist(err) {
		t.Fatalf("ephemeral-token image cache exists: err=%v", err)
	}
}

type imageDownloadTransport func(*http.Request) (*http.Response, error)

func (f imageDownloadTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
