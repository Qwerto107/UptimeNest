package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

var hashedAsset = regexp.MustCompile(`^assets/.+-[A-Za-z0-9_-]{8,}\.[A-Za-z0-9]+$`)

// isFontAsset 判断是否为可长缓存的 woff2 字体文件。
func isFontAsset(name string) bool {
	return strings.HasPrefix(name, "fonts/") && strings.HasSuffix(name, ".woff2")
}

func responseETag(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func contentETag(reader io.Reader) (string, error) {
	hash := sha256.New()
	if _, err := io.Copy(hash, reader); err != nil {
		return "", err
	}
	return `"` + hex.EncodeToString(hash.Sum(nil)) + `"`, nil
}

func etagMatches(headerValue, etag string) bool {
	if headerValue == "" {
		return false
	}
	for _, candidate := range strings.Split(headerValue, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

// writeCachedBytes 输出带 ETag 与预压缩字节的缓存响应；可压缩类型统一返回 Vary 头。
func writeCachedBytes(w http.ResponseWriter, r *http.Request, contentType, cacheControl string, body, gzBody []byte, etag string) {
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControl)
	if shouldCompressContentType(contentType) {
		addVaryAcceptEncoding(w.Header())
	}
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", contentType)
	if len(gzBody) > 0 && r.Method != http.MethodHead && r.Header.Get("Range") == "" && acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(gzBody)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(gzBody)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func writePublicResponse(w http.ResponseWriter, r *http.Request, body []byte) {
	writePublicResponseWithETag(w, r, body, responseETag(body))
}

func writePublicResponseWithETag(w http.ResponseWriter, r *http.Request, body []byte, etag string) {
	writePublicBytesWithETag(w, r, body, nil, etag)
}

func writePublicBytesWithETag(w http.ResponseWriter, r *http.Request, body, gzBody []byte, etag string) {
	writeCachedBytes(w, r, "application/json; charset=utf-8", "no-cache", body, gzBody, etag)
}

func writePublicJSON(w http.ResponseWriter, r *http.Request, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		fail(w, err)
		return
	}
	writePublicResponse(w, r, append(body, '\n'))
}

func publicHeartbeatBucket(count int) int {
	for _, bucket := range []int{30, 60, 90, 160, 180, 360, 720, 1000} {
		if count <= bucket {
			return bucket
		}
	}
	return 1000
}
