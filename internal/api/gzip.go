package api

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

const gzipMinSize = 1024

var gzipWriterPool = sync.Pool{
	New: func() any {
		// 使用 BestSpeed 显著降低动态压缩 CPU 耗时，JSON 与静态资源压缩率依然接近默认级别。
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

// acceptsGzip 判断请求是否接受 gzip 编码。
func acceptsGzip(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

// addVaryAcceptEncoding 确保 Vary 中包含 Accept-Encoding 且不重复追加。
func addVaryAcceptEncoding(header http.Header) {
	for _, value := range header.Values("Vary") {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "Accept-Encoding") {
				return
			}
		}
	}
	header.Add("Vary", "Accept-Encoding")
}

// gzipCompress 预压缩达到阈值的字节切片，用于缓存复用，避免重复压缩。
func gzipCompress(data []byte) []byte {
	if len(data) < gzipMinSize {
		return nil
	}
	var buf bytes.Buffer
	buf.Grow(len(data) / 3)
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(&buf)
	_, err := gz.Write(data)
	closeErr := gz.Close()
	gz.Reset(io.Discard)
	gzipWriterPool.Put(gz)
	if err != nil || closeErr != nil {
		return nil
	}
	return buf.Bytes()
}

func shouldCompressContentType(contentType string) bool {
	if contentType == "" {
		return true
	}
	media, _, _ := strings.Cut(contentType, ";")
	media = strings.ToLower(strings.TrimSpace(media))
	if strings.HasPrefix(media, "text/") {
		return true
	}
	switch media {
	case "application/json", "application/javascript", "application/x-javascript",
		"application/xml", "image/svg+xml", "application/manifest+json":
		return true
	default:
		return false
	}
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	buf         []byte
	status      int
	wroteHeader bool
	decided     bool
	compress    bool
}

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.status = status
	w.wroteHeader = true
	// 无响应体或已编码的响应直接透传，不缓冲；可压缩类型和 304 统一补充 Vary 头。
	contentType := w.Header().Get("Content-Type")
	if status == http.StatusNotModified || shouldCompressContentType(contentType) {
		addVaryAcceptEncoding(w.Header())
	}
	if status < 200 || status == http.StatusNoContent || status == http.StatusNotModified ||
		w.Header().Get("Content-Encoding") != "" || !shouldCompressContentType(contentType) {
		w.decided = true
		w.compress = false
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.decided {
		if w.compress {
			return w.gz.Write(p)
		}
		return w.ResponseWriter.Write(p)
	}
	// 达到压缩阈值时直接流式写入本次切片，避免把大响应体整份拷贝到临时缓冲区。
	if len(w.buf)+len(p) >= gzipMinSize {
		if err := w.startGzip(); err != nil {
			return 0, err
		}
		if w.compress {
			return w.gz.Write(p)
		}
		return w.ResponseWriter.Write(p)
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}

func (w *gzipResponseWriter) startGzip() error {
	w.decided = true
	if w.Header().Get("Content-Encoding") != "" || !shouldCompressContentType(w.Header().Get("Content-Type")) {
		w.compress = false
		w.ResponseWriter.WriteHeader(w.status)
		if len(w.buf) > 0 {
			_, err := w.ResponseWriter.Write(w.buf)
			w.buf = nil
			return err
		}
		return nil
	}
	w.compress = true
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Encoding", "gzip")
	addVaryAcceptEncoding(w.Header())
	w.ResponseWriter.WriteHeader(w.status)
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(w.ResponseWriter)
	w.gz = gz
	if len(w.buf) > 0 {
		_, err := w.gz.Write(w.buf)
		w.buf = nil
		return err
	}
	return nil
}

func (w *gzipResponseWriter) Close() {
	if w.compress && w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		gzipWriterPool.Put(w.gz)
		w.gz = nil
		return
	}
	if !w.decided && w.wroteHeader {
		w.decided = true
		if shouldCompressContentType(w.Header().Get("Content-Type")) {
			addVaryAcceptEncoding(w.Header())
		}
		w.ResponseWriter.WriteHeader(w.status)
		if len(w.buf) > 0 {
			_, _ = w.ResponseWriter.Write(w.buf)
			w.buf = nil
		}
	}
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || r.Header.Get("Range") != "" || !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{ResponseWriter: w}
		defer gw.Close()
		next.ServeHTTP(gw, r)
	})
}
