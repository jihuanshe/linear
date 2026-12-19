package ui

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

const (
	maxImageBytes = 16 << 20
	maxTotalBytes = 64 << 20
)

func trustedImageURL(u *url.URL) bool {
	return u.Scheme == "https" && u.User == nil &&
		(u.Host == "uploads.linear.app" || u.Host == "public.linear.app")
}

// Follow redirects explicitly. The standard client may copy sensitive headers
// to subdomains and put signed URLs in Referer. Never upgrade an anonymous hop.
func (im *InlineImages) load(raw string) ([]byte, image.Config) {
	u, err := url.Parse(raw)
	if err != nil || !trustedImageURL(u) || im.remaining <= 0 || im.ctx.Err() != nil {
		return nil, image.Config{}
	}
	var auth string
	if u.Host == "uploads.linear.app" {
		auth, err = im.authorize(im.ctx)
		if err != nil {
			return nil, image.Config{}
		}
	}
	path := ""
	if auth == "" || im.cachePrivate {
		path = imageCachePath(auth, raw)
	}
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && privateImageFile(info) && info.Size() <= int64(min(maxImageBytes, im.remaining)) {
		if f, err := os.Open(path); err == nil {
			data, size := im.readPNG(f)
			_ = f.Close()
			if data != nil {
				return data, size
			}
		}
	}
	client := http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for hop := 0; hop <= 4 && im.remaining > 0; hop++ {
		req, err := http.NewRequestWithContext(im.ctx, http.MethodGet, u.String(), nil)
		if err != nil || !trustedImageURL(req.URL) {
			break
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res, err := client.Do(req)
		if err != nil {
			break
		}
		if res.StatusCode == http.StatusOK {
			defer res.Body.Close()
			if res.ContentLength > int64(min(maxImageBytes, im.remaining)) {
				break
			}
			data, size := im.readPNG(res.Body)
			if data != nil && path != "" {
				cacheImage(path, data)
			}
			return data, size
		}
		_ = res.Body.Close()
		switch res.StatusCode {
		case 301, 302, 303, 307, 308:
			next, err := res.Location()
			if err != nil || !trustedImageURL(next) {
				return nil, image.Config{}
			}
			if next.Host != u.Host {
				auth = ""
			}
			u = next
		default:
			return nil, image.Config{}
		}
	}
	return nil, image.Config{}
}

// Charge even rejected data. Check dimensions before allocating pixel buffers.
func (im *InlineImages) readPNG(r io.Reader) ([]byte, image.Config) {
	limit := min(maxImageBytes, im.remaining)
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	im.remaining -= len(data)
	if err != nil || len(data) > limit {
		return nil, image.Config{}
	}
	size, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || !validPNGSize(size.Width, size.Height) {
		return nil, image.Config{}
	}
	buf := bytes.NewReader(data)
	if _, err := png.Decode(buf); err != nil || buf.Len() != 0 {
		return nil, image.Config{}
	}
	return data, size
}

func validPNGSize(width, height int) bool {
	return width > 0 && height > 0 && width <= 16384 && height <= 16384 && width*height <= 40_000_000
}

func imageCachePath(auth, raw string) string {
	base, err := os.UserCacheDir()
	if err != nil || !filepath.IsAbs(base) {
		return ""
	}
	dir := filepath.Join(base, "jihuanshe-linear-images")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return ""
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !privateImageFile(info) {
		return ""
	}
	return filepath.Join(dir, fmt.Sprintf("%x.png", sha256.Sum256([]byte(auth+"\x00"+raw))))
}

func cacheImage(path string, data []byte) {
	f, err := os.CreateTemp(filepath.Dir(path), ".png-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if f.Close() == nil && err == nil {
		_ = os.Rename(f.Name(), path)
	}
}
