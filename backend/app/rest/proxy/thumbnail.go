package proxy

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"

	"github.com/umputun/remark42/backend/app/store/image"
)

// the query parameters declaring the thumbnail size of a proxied image, in pixels
const (
	widthParam  = "width"
	heightParam = "height"
)

// maxThumbnailSide bounds a declared thumbnail dimension, whatever the service is configured
// with, so a signed url can't ask the proxy to decode and rasterize a multi-thousand-pixel image.
const maxThumbnailSide = 4096

// declaredThumbSize reads the width and height a proxied url declares. Zero on both means the
// original image is served. Only positive integers up to maxThumbnailSide, and never larger than
// the image service's resize limits, are accepted; a malformed value is an error.
func (p Image) declaredThumbSize(q url.Values) (width, height int, err error) {
	width, err = parseDimension(q.Get(widthParam))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid %s: %w", widthParam, err)
	}
	height, err = parseDimension(q.Get(heightParam))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid %s: %w", heightParam, err)
	}
	if (width == 0) != (height == 0) {
		return 0, 0, errors.New("width and height must be declared together")
	}
	maxW, maxH := p.maxThumbSize()
	if width > maxW || height > maxH {
		return 0, 0, fmt.Errorf("thumbnail size exceeds the %dx%d limit", maxW, maxH)
	}
	return width, height, nil
}

// parseDimension parses one declared dimension: an empty value is zero, anything else must be a
// positive integer no larger than maxThumbnailSide
func parseDimension(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 || v > maxThumbnailSide {
		return 0, fmt.Errorf("dimension %q is not a positive integer up to %d", raw, maxThumbnailSide)
	}
	return v, nil
}

// maxThumbSize returns the configured resize limits, falling back to maxThumbnailSide when the
// image service sets none
func (p Image) maxThumbSize() (maxW, maxH int) {
	maxW, maxH = maxThumbnailSide, maxThumbnailSide
	if p.ImageService != nil {
		if p.ImageService.MaxWidth > 0 {
			maxW = min(p.ImageService.MaxWidth, maxThumbnailSide)
		}
		if p.ImageService.MaxHeight > 0 {
			maxH = min(p.ImageService.MaxHeight, maxThumbnailSide)
		}
	}
	return maxW, maxH
}

// makeThumbnail validates the downloaded bytes through the same bounded pipeline an upload goes
// through and, when a size is declared, scales them to fit within it preserving the aspect ratio.
// With zero dimensions only validation runs and the original bytes are returned, so a
// decompression bomb or a malformed body is rejected before any pixels are served
func (p Image) makeThumbnail(data []byte, width, height int) ([]byte, error) {
	maxSize := 0
	if p.ImageService != nil {
		maxSize = p.ImageService.MaxSize
	}
	return image.PrepareExternalImage(data, maxSize, width, height)
}

// thumbCacheID returns the store id of a thumbnail: the original cached id with its declared size
// appended, so every size of one external image is cached and reused separately and nothing
// overwrites the full-size image stored under the original id
func thumbCacheID(id string, width, height int) string {
	if width == 0 && height == 0 {
		return id
	}
	return fmt.Sprintf("%s-%dx%d", id, width, height)
}
