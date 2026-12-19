// Package api 提供访客与管理员隔离的 HTTP 接口。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qwerto107/UptimeNest/internal/config"
	"github.com/Qwerto107/UptimeNest/internal/monitor"
	"github.com/Qwerto107/UptimeNest/internal/store"
	"github.com/Qwerto107/UptimeNest/internal/webui"
)

type cachedBootstrap struct {
	ready       bool
	version     uint64
	defaultSlug string
	payload     []byte
	body        []byte
	gzBody      []byte
	etag        string
}

type cachedIndexHTML struct {
	ready    bool
	embedded bool
	size     int64
	modTime  time.Time
	baseETag string
	version  uint64
	body     []byte
	gzBody   []byte
	etag     string
}

type cachedStaticAsset struct {
	embedded     bool
	size         int64
	modTime      time.Time
	body         []byte
	gzBody       []byte
	etag         string
	contentType  string
	cacheControl string
}

type cachedDiskETag struct {
	size    int64
	modTime time.Time
	etag    string
}

type cachedTrustedProxies struct {
	ready    bool
	version  uint64
	prefixes []netip.Prefix
}

type Server struct {
	store           *store.Store
	engine          *monitor.Engine
	config          config.Config
	embeddedFiles   fs.FS
	setupMu         sync.Mutex
	authRequests    *ipLimits
	authFailures    *ipLimits
	publicRequests  *ipLimits
	bcryptSlots     chan struct{}
	publicCache     *panelCache
	bootstrapMu     sync.RWMutex
	bootstrapLoadMu sync.Mutex
	bootstrapCache  cachedBootstrap
	indexMu         sync.RWMutex
	indexCache      cachedIndexHTML
	staticMu        sync.RWMutex
	staticAssets    map[string]cachedStaticAsset
	diskETagMu      sync.RWMutex
	diskETags       map[string]cachedDiskETag
	proxyMu         sync.RWMutex
	proxyCache      cachedTrustedProxies
	staticETags     sync.Map
}

func New(s *store.Store, engine *monitor.Engine, cfg config.Config) http.Handler {
	_, handler := NewServer(s, engine, cfg)
	return handler
}

// NewServer 返回服务端实例及 HTTP 处理器，便于主程序按生命周期预热缓存。
func NewServer(s *store.Store, engine *monitor.Engine, cfg config.Config) (*Server, http.Handler) {
	// 启动时只初始化一次内嵌子文件系统，避免每个静态请求重复调用 fs.Sub。
	a := &Server{
		store:          s,
		engine:         engine,
		config:         cfg,
		embeddedFiles:  webui.Files(),
		authRequests:   newIPLimits(),
		authFailures:   newIPLimits(),
		publicRequests: newIPLimits(),
		bcryptSlots:    make(chan struct{}, 2),
		publicCache:    newPanelCache(),
		staticAssets:   map[string]cachedStaticAsset{},
		diskETags:      map[string]cachedDiskETag{},
	}
	mux := http.NewServeMux()
	mux.Handle("GET /api/public/bootstrap", a.public(a.bootstrap))
	mux.Handle("GET /api/public/panels/{slug}", a.public(a.publicPanel))
	mux.HandleFunc("GET /api/admin/session", a.session)
	mux.HandleFunc("POST /api/admin/setup", a.setup)
	mux.HandleFunc("POST /api/admin/session", a.login)
	mux.Handle("DELETE /api/admin/session", a.auth(a.logout))
	mux.Handle("PUT /api/admin/password", a.auth(a.password))
	mux.Handle("GET /api/admin/monitors", a.auth(a.monitors))
	mux.Handle("GET /api/admin/monitors/{id}", a.auth(a.monitor))
	mux.Handle("GET /api/admin/monitors/{id}/config", a.auth(a.monitorConfig))
	mux.Handle("POST /api/admin/monitors", a.auth(a.saveMonitor))
	mux.Handle("PUT /api/admin/monitors/{id}", a.auth(a.saveMonitor))
	mux.Handle("DELETE /api/admin/monitors/{id}", a.auth(a.deleteMonitor))
	mux.Handle("PUT /api/admin/monitors/{id}/enabled", a.auth(a.setEnabled))
	mux.Handle("GET /api/admin/monitors/{id}/heartbeats", a.auth(a.heartbeats))
	mux.Handle("GET /api/admin/monitors/{id}/latency", a.auth(a.latencyHistory))
	mux.Handle("DELETE /api/admin/monitors/{id}/heartbeats", a.auth(a.clearHeartbeats))
	mux.Handle("GET /api/admin/monitors/{id}/logs", a.auth(a.logs))
	mux.Handle("DELETE /api/admin/monitors/{id}/logs", a.auth(a.clearLogs))
	mux.Handle("GET /api/admin/groups", a.auth(a.groups))
	mux.Handle("POST /api/admin/groups", a.auth(a.saveGroup))
	mux.Handle("PUT /api/admin/groups/{id}", a.auth(a.saveGroup))
	mux.Handle("DELETE /api/admin/groups/{id}", a.auth(a.deleteGroup))
	mux.Handle("GET /api/admin/panels", a.auth(a.panels))
	mux.Handle("POST /api/admin/panels", a.auth(a.savePanel))
	mux.Handle("PUT /api/admin/panels/{id}", a.auth(a.savePanel))
	mux.Handle("DELETE /api/admin/panels/{id}", a.auth(a.deletePanel))
	mux.Handle("GET /api/admin/settings", a.auth(a.settings))
	mux.Handle("PUT /api/admin/settings", a.auth(a.saveSettings))
	mux.Handle("POST /api/admin/cleanup", a.auth(a.cleanup))
	mux.Handle("GET /api/admin/notification-channels", a.auth(a.notificationChannels))
	mux.Handle("POST /api/admin/notification-channels", a.auth(a.saveNotificationChannel))
	mux.Handle("POST /api/admin/notification-channels/test", a.auth(a.testNotificationDraft))
	mux.Handle("PUT /api/admin/notification-channels/{id}", a.auth(a.saveNotificationChannel))
	mux.Handle("DELETE /api/admin/notification-channels/{id}", a.auth(a.deleteNotificationChannel))
	mux.Handle("POST /api/admin/notification-channels/{id}/test", a.auth(a.testNotificationChannel))
	mux.Handle("GET /api/admin/notifications/templates", a.auth(a.notificationTemplates))
	mux.Handle("POST /api/admin/notifications/preview", a.auth(a.notificationPreview))
	mux.Handle("GET /api/admin/notifications/records", a.auth(a.notificationRecords))
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		// 健康检查使用读池，避免在 SQLite 写入高峰期排队导致误判不可用。
		if err := s.ReadDB().PingContext(ctx); err != nil {
			writeError(w, 503, "数据库暂不可用")
			return
		}
		writeJSON(w, 200, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, 404, "接口不存在或请求方式不正确")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeError(w, http.StatusMethodNotAllowed, "请求方式不正确")
			return
		}
		a.static(w, r)
	})
	return a, a.middleware(gzipMiddleware(mux))
}

// middleware 禁止跨源写入，限制请求体并统一安全响应头。
func (a *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; font-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site != "" && site != "same-origin" && site != "none" {
				writeError(w, 403, "不允许跨站提交")
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || u.Host != r.Host || (u.Scheme != "http" && u.Scheme != "https") {
					writeError(w, 403, "不允许跨站提交")
					return
				}
			} else if referer := r.Header.Get("Referer"); referer != "" {
				u, err := url.Parse(referer)
				if err != nil || u.Host != r.Host || (u.Scheme != "http" && u.Scheme != "https") {
					writeError(w, 403, "不允许跨站提交")
					return
				}
			}
			if r.ContentLength != 0 && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				writeError(w, 415, "请求必须使用 JSON")
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		defer func() {
			if err := recover(); err != nil {
				slog.Error("处理请求异常", "error", fmt.Sprint(err))
				writeError(w, 500, "服务暂时不可用")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (a *Server) static(w http.ResponseWriter, r *http.Request) {
	files := a.embeddedFiles
	embedded := a.config.WebDir == "" && files != nil
	if a.config.WebDir != "" {
		files = os.DirFS(a.config.WebDir)
	} else if files == nil {
		// 未启用内嵌构建时，继续支持原有的源码运行方式。
		files = os.DirFS("web/dist")
	}
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	info, err := fs.Stat(files, name)
	if err != nil || info.IsDir() {
		if strings.HasPrefix(r.URL.Path, "/assets/") || path.Ext(r.URL.Path) != "" {
			http.NotFound(w, r)
			return
		}
		// 页面路由统一回退到首页，不对访客开放目录列表。
		name = "index.html"
		info, err = fs.Stat(files, name)
		if err != nil {
			http.Error(w, "前端尚未构建，请先在 web 目录执行 npm run build", 503)
			return
		}
	}
	if name == "index.html" && r.Header.Get("Range") == "" {
		if a.serveIndexHTML(w, r, files, name, info, embedded) {
			return
		}
	}
	cacheControl := staticCacheControl(name)
	if r.Header.Get("Range") == "" && info.Size() <= 4<<20 {
		if a.serveCachedStatic(w, r, files, name, info, embedded, cacheControl) {
			return
		}
	}
	file, err := files.Open(name)
	if err != nil {
		http.Error(w, "静态资源暂不可用", 503)
		return
	}
	defer file.Close()
	content, ok := file.(io.ReadSeeker)
	if !ok {
		http.Error(w, "静态资源暂不可用", 503)
		return
	}
	var etag string
	if hashedAsset.MatchString(name) {
		etag = responseETag([]byte(name))
	} else {
		etag, err = a.staticContentETag(name, info, content, embedded)
		if err != nil {
			http.Error(w, "静态资源暂不可用", 503)
			return
		}
	}
	// 保留流式传输，避免缓存头改动导致大文件或 Range 请求整份读入内存。
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", etag)
	http.ServeContent(w, r, path.Base(name), info.ModTime(), content)
}

func staticCacheControl(name string) string {
	if hashedAsset.MatchString(name) {
		return "public, max-age=31536000, immutable"
	}
	if isFontAsset(name) {
		return "public, max-age=2592000"
	}
	return "no-cache"
}

// serveIndexHTML 为 SPA 首页内联引导配置 JSON，消除首屏对 /api/public/bootstrap 的串行往返。
func (a *Server) serveIndexHTML(w http.ResponseWriter, r *http.Request, files fs.FS, name string, info fs.FileInfo, embedded bool) bool {
	boot, err := a.bootstrapData(r.Context())
	if err != nil {
		return false
	}
	a.indexMu.RLock()
	if a.indexCache.ready && a.indexCache.version == boot.version && a.indexCache.embedded == embedded &&
		(embedded || (a.indexCache.size == info.Size() && a.indexCache.modTime.Equal(info.ModTime()))) {
		cached := a.indexCache
		a.indexMu.RUnlock()
		writeCachedBytes(w, r, "text/html; charset=utf-8", "no-cache", cached.body, cached.gzBody, cached.etag)
		return true
	}
	a.indexMu.RUnlock()

	raw, err := fs.ReadFile(files, name)
	if err != nil {
		return false
	}
	baseETag := responseETag(raw)
	rendered := injectBootstrapHTML(raw, boot.payload)
	etag := responseETag(rendered)
	gzBody := gzipCompress(rendered)
	cached := cachedIndexHTML{
		ready:    true,
		embedded: embedded,
		size:     info.Size(),
		modTime:  info.ModTime(),
		baseETag: baseETag,
		version:  boot.version,
		body:     rendered,
		gzBody:   gzBody,
		etag:     etag,
	}
	if a.store.PublicVersion() == boot.version {
		a.indexMu.Lock()
		a.indexCache = cached
		a.indexMu.Unlock()
	}
	writeCachedBytes(w, r, "text/html; charset=utf-8", "no-cache", cached.body, cached.gzBody, cached.etag)
	return true
}

func injectBootstrapHTML(htmlBytes, payload []byte) []byte {
	tag := make([]byte, 0, len(payload)+72)
	tag = append(tag, `<script id="uptimenest-bootstrap" type="application/json">`...)
	tag = append(tag, safeInlineJSON(payload)...)
	tag = append(tag, `</script>`...)
	idx := bytes.Index(htmlBytes, []byte("</head>"))
	if idx < 0 {
		idx = bytes.Index(bytes.ToLower(htmlBytes), []byte("</head>"))
	}
	if idx < 0 {
		return htmlBytes
	}
	out := make([]byte, 0, len(htmlBytes)+len(tag))
	out = append(out, htmlBytes[:idx]...)
	out = append(out, tag...)
	out = append(out, htmlBytes[idx:]...)
	return out
}

// serveCachedStatic 缓存中小型静态资源及其预压缩字节，避免每次请求重读磁盘和动态压缩。
func (a *Server) serveCachedStatic(w http.ResponseWriter, r *http.Request, files fs.FS, name string, info fs.FileInfo, embedded bool, cacheControl string) bool {
	a.staticMu.RLock()
	cached, ok := a.staticAssets[name]
	a.staticMu.RUnlock()
	if ok && cached.embedded == embedded && (embedded || (cached.size == info.Size() && cached.modTime.Equal(info.ModTime()))) {
		writeCachedBytes(w, r, cached.contentType, cached.cacheControl, cached.body, cached.gzBody, cached.etag)
		return true
	}

	body, err := fs.ReadFile(files, name)
	if err != nil {
		return false
	}
	contentType := mime.TypeByExtension(path.Ext(name))
	if contentType == "" {
		contentType = http.DetectContentType(body)
	}
	var etag string
	if hashedAsset.MatchString(name) {
		etag = responseETag([]byte(name))
	} else {
		etag = responseETag(body)
	}
	var gzBody []byte
	if shouldCompressContentType(contentType) {
		gzBody = gzipCompress(body)
	}
	asset := cachedStaticAsset{
		embedded:     embedded,
		size:         info.Size(),
		modTime:      info.ModTime(),
		body:         body,
		gzBody:       gzBody,
		etag:         etag,
		contentType:  contentType,
		cacheControl: cacheControl,
	}
	a.staticMu.Lock()
	if len(a.staticAssets) >= 128 {
		clear(a.staticAssets)
	}
	a.staticAssets[name] = asset
	a.staticMu.Unlock()
	writeCachedBytes(w, r, asset.contentType, asset.cacheControl, asset.body, asset.gzBody, asset.etag)
	return true
}

func (a *Server) staticContentETag(name string, info fs.FileInfo, content io.ReadSeeker, embedded bool) (string, error) {
	if embedded {
		if cached, ok := a.staticETags.Load(name); ok {
			return cached.(string), nil
		}
		etag, err := contentETag(content)
		if err == nil {
			_, err = content.Seek(0, io.SeekStart)
		}
		if err != nil {
			return "", err
		}
		a.staticETags.Store(name, etag)
		return etag, nil
	}
	// 磁盘文件按大小与修改时间复用 ETag，避免每次请求整文件做 SHA-256。
	a.diskETagMu.RLock()
	cached, ok := a.diskETags[name]
	a.diskETagMu.RUnlock()
	if ok && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
		return cached.etag, nil
	}
	etag, err := contentETag(content)
	if err == nil {
		_, err = content.Seek(0, io.SeekStart)
	}
	if err != nil {
		return "", err
	}
	a.diskETagMu.Lock()
	if len(a.diskETags) >= 128 {
		clear(a.diskETags)
	}
	a.diskETags[name] = cachedDiskETag{size: info.Size(), modTime: info.ModTime(), etag: etag}
	a.diskETagMu.Unlock()
	return etag, nil
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		writeError(w, 400, "请求数据格式不正确")
		return false
	}
	if err := d.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, 400, "请求只能包含一个 JSON 对象")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, 404, "记录不存在，请刷新页面")
	case errors.Is(err, store.ErrConflict):
		writeError(w, 409, "名称或访问路径已存在")
	case errors.Is(err, store.ErrStale):
		writeError(w, 409, "监控配置已更新，请重新打开编辑窗口")
	case errors.Is(err, store.ErrInvalid):
		writeError(w, 400, err.Error())
	default:
		slog.Error("接口操作失败", "error", err)
		writeError(w, 500, "操作未完成，请稍后重试")
	}
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, 400, "无效的记录编号")
		return 0, false
	}
	return id, true
}

// heartbeatCount 允许页面按可用宽度补取心跳，并限制单次返回规模。
func heartbeatCount(r *http.Request, fallback int) int {
	count, err := strconv.Atoi(r.URL.Query().Get("heartbeatCount"))
	if err != nil || count < 1 {
		return fallback
	}
	if count > 1000 {
		return 1000
	}
	return count
}

func page(w http.ResponseWriter, r *http.Request) (store.HistoryCursor, int, bool) {
	cursor := store.HistoryCursor{}
	if value := r.URL.Query().Get("before"); value != "" {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, 400, "分页位置无效，请刷新后重试")
			return cursor, 0, false
		}
		cursor.ID = id
	}
	if value := r.URL.Query().Get("beforeTime"); value != "" {
		at, err := strconv.ParseInt(value, 10, 64)
		if err != nil || cursor.ID == 0 {
			writeError(w, 400, "分页时间无效，请刷新后重试")
			return cursor, 0, false
		}
		cursor.Time = &at
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	return cursor, limit, true
}
