package hooks

import (
	"fmt"
	"path/filepath"
	"strings"
)

func mediaOnlyPromptPlaceholder(imageCount, otherCount int) string {
	switch {
	case imageCount > 0 && otherCount == 0:
		if imageCount == 1 {
			return "[图片]"
		}
		return fmt.Sprintf("[图片 ×%d]", imageCount)
	case imageCount+otherCount > 0:
		total := imageCount + otherCount
		if total == 1 {
			return "[附件]"
		}
		return fmt.Sprintf("[附件 ×%d]", total)
	default:
		return ""
	}
}

func isImageMimeOrPath(mime, uri string) bool {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime != "" {
		return strings.HasPrefix(mime, "image/")
	}
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(uri), "data:image/") {
		return true
	}
	if cut := strings.IndexAny(uri, "?#"); cut >= 0 {
		uri = uri[:cut]
	}
	switch strings.ToLower(filepath.Ext(uri)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".heic", ".heif", ".bmp", ".avif", ".tif", ".tiff":
		return true
	default:
		return false
	}
}

func countAntigravityMedia(items []antigravityMedia) (images, others int) {
	for _, m := range items {
		mime, uri := strings.TrimSpace(m.MimeType), strings.TrimSpace(m.URI)
		if mime == "" && uri == "" {
			continue
		}
		if isImageMimeOrPath(mime, uri) {
			images++
		} else {
			others++
		}
	}
	return images, others
}

func countContentMediaBlocks(content any) (images, others int) {
	blocks, ok := content.([]any)
	if !ok {
		return 0, 0
	}
	for _, block := range blocks {
		b, ok := block.(object)
		if !ok {
			continue
		}
		switch strings.ToLower(stringField(b, "type")) {
		case "image", "input_image", "local_image", "image_url":
			images++
		case "input_file", "file", "document", "audio", "input_audio", "video":
			mime := stringField(b, "mime_type", "mimeType", "media_type")
			uri := stringField(b, "uri", "url", "path", "file_url")
			if isImageMimeOrPath(mime, uri) {
				images++
			} else {
				others++
			}
		}
	}
	return images, others
}

func countMediaList(raw any, defaultImage bool) (images, others int) {
	switch list := raw.(type) {
	case []string:
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if defaultImage || isImageMimeOrPath("", item) {
				images++
			} else {
				others++
			}
		}
	case []any:
		for _, item := range list {
			switch v := item.(type) {
			case string:
				v = strings.TrimSpace(v)
				if v == "" {
					continue
				}
				if defaultImage || isImageMimeOrPath("", v) {
					images++
				} else {
					others++
				}
			case object:
				if len(v) == 0 {
					continue
				}
				mime := stringField(v, "mime_type", "mimeType", "media_type")
				uri := stringField(v, "uri", "url", "image_url", "path", "data")
				typ := strings.ToLower(stringField(v, "type"))
				if mime == "" && uri == "" && typ == "" {
					continue
				}
				if defaultImage || typ == "image" || typ == "input_image" || typ == "local_image" || typ == "image_url" || isImageMimeOrPath(mime, uri) {
					images++
				} else {
					others++
				}
			}
		}
	}
	return images, others
}

func transcriptMediaPlaceholder(content any) string {
	images, others := countContentMediaBlocks(content)
	return mediaOnlyPromptPlaceholder(images, others)
}

func payloadMediaPlaceholder(payload object) string {
	if payload == nil {
		return ""
	}
	if images, others := countContentMediaBlocks(payload["content"]); images+others > 0 {
		return mediaOnlyPromptPlaceholder(images, others)
	}
	var images, others int
	for _, spec := range []struct {
		key          string
		defaultImage bool
	}{
		{key: "images", defaultImage: true},
		{key: "local_images", defaultImage: true},
		{key: "media", defaultImage: false},
	} {
		img, oth := countMediaList(payload[spec.key], spec.defaultImage)
		images += img
		others += oth
	}
	return mediaOnlyPromptPlaceholder(images, others)
}

func antigravityMediaPlaceholder(media []antigravityMedia, in object) string {
	if images, others := countAntigravityMedia(media); images+others > 0 {
		return mediaOnlyPromptPlaceholder(images, others)
	}
	return payloadMediaPlaceholder(in)
}
