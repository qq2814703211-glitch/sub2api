//go:build embed || unit

package web

import (
	"net/http"
	"path"
	"strings"
)

// Vite emits content-hashed filenames under assets/, so the backend can apply
// immutable caching without relying on a reverse proxy to classify paths.
const staticAssetsCacheControl = "public, max-age=31536000, immutable"

// missingAssetCacheControl prevents browsers and CDNs from caching a 404 for a
// missing file under assets/ during a blue-green or process-level version switch.
const missingAssetCacheControl = "no-store"

// isEmbeddedAssetPath reports whether a cleaned URL path is under assets/.
func isEmbeddedAssetPath(cleanPath string) bool {
	return strings.HasPrefix(strings.TrimPrefix(cleanPath, "/"), "assets/")
}

// isFingerprintedEmbeddedAssetPath reports whether a cleaned URL path refers to
// a Vite asset whose filename contains the default eight-character build hash.
func isFingerprintedEmbeddedAssetPath(cleanPath string) bool {
	cleanPath = strings.TrimPrefix(cleanPath, "/")
	if strings.HasPrefix(cleanPath, "creative-studio/") {
		cleanPath = strings.TrimPrefix(cleanPath, "creative-studio/")
		if strings.HasPrefix(cleanPath, "assets/ext/") {
			return isDocumentExtensionAssetPath(cleanPath)
		}
	}
	if !strings.HasPrefix(cleanPath, "assets/") {
		return false
	}

	filename := path.Base(cleanPath)
	extension := path.Ext(filename)
	stem := strings.TrimSuffix(filename, extension)
	const fingerprintLength = 8
	delimiterIndex := len(stem) - fingerprintLength - 1
	if extension == "" || delimiterIndex < 1 || stem[delimiterIndex] != '-' {
		return false
	}

	// Vite hashes use URL-safe characters and are stable for immutable caching.
	fingerprint := stem[delimiterIndex+1:]
	for _, char := range fingerprint {
		if (char >= 'a' && char <= 'z') ||
			(char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') ||
			char == '_' || char == '-' {
			continue
		}
		return false
	}
	return true
}

// applyStaticAssetCacheHeaders sets Cache-Control for long-cacheable static paths.
// index.html / SPA routes must keep no-cache and are not handled here.
func applyStaticAssetCacheHeaders(header http.Header, cleanPath string) {
	if header == nil || !isFingerprintedEmbeddedAssetPath(cleanPath) {
		return
	}
	header.Set("Cache-Control", staticAssetsCacheControl)
}

// isDocumentExtensionAssetPath matches the bundled document extensions emitted by
// frontend/toonflow/plugins/documentExtensionAssets.ts as
// assets/ext/<name>-<12 lowercase hex chars of sha256(source)>.ext.js.
func isDocumentExtensionAssetPath(cleanPath string) bool {
	const prefix = "assets/ext/"
	if !strings.HasPrefix(cleanPath, prefix) {
		return false
	}
	rest := strings.TrimPrefix(cleanPath, prefix)
	if rest == "" || strings.Contains(rest, "/") || !strings.HasSuffix(rest, ".ext.js") {
		return false
	}
	stem := strings.TrimSuffix(rest, ".ext.js")
	delimiterIndex := strings.LastIndex(stem, "-")
	if delimiterIndex <= 0 {
		return false
	}
	fingerprint := stem[delimiterIndex+1:]
	if len(fingerprint) != 12 {
		return false
	}
	for _, char := range fingerprint {
		if (char >= 'a' && char <= 'f') || (char >= '0' && char <= '9') {
			continue
		}
		return false
	}
	return true
}
