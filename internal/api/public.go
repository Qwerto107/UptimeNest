package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/Qwerto107/UptimeNest/internal/model"
	"github.com/Qwerto107/UptimeNest/internal/store"
)

// bootstrapData 读取并缓存访客引导配置，同时供接口响应与首页内联注入复用。
func (a *Server) bootstrapData(ctx context.Context) (cachedBootstrap, error) {
	version := a.store.PublicVersion()
	a.bootstrapMu.RLock()
	if a.bootstrapCache.ready && a.bootstrapCache.version == version {
		cached := a.bootstrapCache
		a.bootstrapMu.RUnlock()
		return cached, nil
	}
	a.bootstrapMu.RUnlock()

	// 未命中时串行重建，避免版本变更瞬间多个并发请求重复查询配置和面板列表。
	a.bootstrapLoadMu.Lock()
	defer a.bootstrapLoadMu.Unlock()

	version = a.store.PublicVersion()
	a.bootstrapMu.RLock()
	if a.bootstrapCache.ready && a.bootstrapCache.version == version {
		cached := a.bootstrapCache
		a.bootstrapMu.RUnlock()
		return cached, nil
	}
	a.bootstrapMu.RUnlock()

	v, err := a.store.Settings(ctx)
	if err != nil {
		return cachedBootstrap{}, err
	}
	panels, err := a.store.Panels(ctx)
	if err != nil {
		return cachedBootstrap{}, err
	}
	type item struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	items := []item{}
	defaultSlug := ""
	for _, p := range panels {
		items = append(items, item{Name: p.Name, Slug: p.Slug})
		if p.IsDefault {
			defaultSlug = p.Slug
		}
	}
	payload, err := json.Marshal(map[string]any{
		"siteName":              v.SiteName,
		"timezone":              v.Timezone,
		"language":              v.Language,
		"entryPage":             v.EntryPage,
		"statusPageView":        v.StatusPageView,
		"showGitHub":            v.ShowGitHub,
		"defaultPanel":          defaultSlug,
		"panels":                items,
		"tlsLatencyWarningMs":   v.TLSLatencyWarningMS,
		"certExpiryWarningDays": v.CertExpiryWarningDays,
	})
	if err != nil {
		return cachedBootstrap{}, err
	}
	body := make([]byte, len(payload)+1)
	copy(body, payload)
	body[len(payload)] = '\n'
	cached := cachedBootstrap{
		ready:       true,
		version:     version,
		defaultSlug: defaultSlug,
		payload:     payload,
		body:        body,
		gzBody:      gzipCompress(body),
		etag:        responseETag(body),
	}
	// 仅在版本未变化时写入缓存，避免将旧快照覆盖到新版本上。
	if a.store.PublicVersion() == version {
		a.bootstrapMu.Lock()
		a.bootstrapCache = cached
		a.bootstrapMu.Unlock()
	}
	return cached, nil
}

// safeInlineJSON 转义可能破坏内联 script JSON 数据块的分隔字符；Go json.Marshal 已转义 <、>、&。
func safeInlineJSON(payload []byte) []byte {
	safe := bytes.ReplaceAll(payload, []byte("\u2028"), []byte(`\u2028`))
	safe = bytes.ReplaceAll(safe, []byte("\u2029"), []byte(`\u2029`))
	return safe
}

// bootstrap 只返回访客路由与展示所需配置，不暴露 UA、账户或数据库信息。
func (a *Server) bootstrap(w http.ResponseWriter, r *http.Request) {
	cached, err := a.bootstrapData(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writePublicBytesWithETag(w, r, cached.body, cached.gzBody, cached.etag)
}

// publicHeartbeatPoint 保留曲线所需的轻量数据，仅为可识别的故障补充脱敏分类。
type publicHeartbeatPoint struct {
	Time       int64   `json:"time"`
	Status     string  `json:"status"`
	Latency    float64 `json:"latency"`
	Failure    string  `json:"failure,omitempty"`
	StatusCode int     `json:"statusCode,omitempty"`
}

// publicFailure 只识别明确的标准诊断并返回白名单值，不公开原始错误中的地址或凭据。
func publicFailure(beat model.Heartbeat) (string, int) {
	if beat.Status != "down" {
		return "", 0
	}
	message := beat.Message
	if value, ok := strings.CutPrefix(message, "HTTP 状态不在有效状态码中："); ok {
		code, err := strconv.Atoi(strings.TrimSpace(value))
		if err == nil && code >= 100 && code <= 599 {
			return "response", code
		}
	}
	for _, suffix := range []string{
		"context deadline exceeded", "i/o timeout", "net/http: TLS handshake timeout",
		"(Client.Timeout exceeded while awaiting headers)",
		"timeout: no recent network activity", "timeout: handshake did not complete in time",
	} {
		if strings.HasSuffix(message, suffix) {
			return "timeout", 0
		}
	}
	for _, suffix := range []string{
		"connection refused", "No connection could be made because the target machine actively refused it.",
		"由于目标计算机积极拒绝，无法连接。",
	} {
		if strings.HasSuffix(message, suffix) {
			return "refused", 0
		}
	}
	switch message {
	case "反转模式：服务可访问", "DNS 返回结果与期望值不一致", "DNS 未返回匹配记录",
		"gRPC 健康状态：NOT_SERVING", "gRPC 健康状态：UNKNOWN", "gRPC 健康状态：SERVICE_UNKNOWN":
		return "response", 0
	}
	return "", 0
}

type publicSummary struct {
	Status     string                 `json:"status"`
	Uptime     *float64               `json:"uptime"`
	Average    *float64               `json:"average"`
	Latest     *model.Heartbeat       `json:"latest"`
	Heartbeats []publicHeartbeatPoint `json:"heartbeats"`
}

type publicMonitor struct {
	ID                    int64         `json:"id"`
	Name                  string        `json:"name"`
	Type                  string        `json:"type"`
	Address               string        `json:"address,omitempty"`
	Protocol              string        `json:"protocol"`
	Description           string        `json:"description"`
	Tags                  []string      `json:"tags"`
	CertExpiryWarningDays *int          `json:"certExpiryWarningDays,omitempty"`
	Summary               publicSummary `json:"summary"`
}

// WarmDefaultPanel 在后台预热引导配置与默认面板，减少首次访问等待。
func (a *Server) WarmDefaultPanel(ctx context.Context) {
	boot, err := a.bootstrapData(ctx)
	if err != nil || boot.defaultSlug == "" {
		return
	}
	const defaultWarmBucket = 160
	key := panelCacheKey{slug: boot.defaultSlug, count: defaultWarmBucket, version: boot.version}
	panel, err := a.publicCache.warm(ctx, key, func(loadCtx context.Context, bucket int) (*cachedPanel, error) {
		value, err := a.publicPanelData(loadCtx, boot.defaultSlug, bucket)
		if err != nil {
			return nil, err
		}
		return newCachedPanel(bucket, value), nil
	})
	if err != nil || panel == nil {
		return
	}
	_, _, _, _ = panel.response(defaultWarmBucket)
}

// publicPanel 使用白名单结构，仅公开允许展示的主机地址，不返回完整目标及内部错误消息。
func (a *Server) publicPanel(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if !slugPattern.MatchString(slug) {
		writeError(w, 404, "状态面板不存在")
		return
	}
	count := heartbeatCount(r, 90)
	key := panelCacheKey{slug: slug, count: publicHeartbeatBucket(count), version: a.store.PublicVersion()}
	panel, err := a.publicCache.get(r.Context(), key, func(ctx context.Context, bucket int) (*cachedPanel, error) {
		value, err := a.publicPanelData(ctx, slug, bucket)
		if err != nil {
			return nil, err
		}
		return newCachedPanel(bucket, value), nil
	})
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, 404, "状态面板不存在")
		return
	}
	if errors.Is(err, errPanelBusy) {
		writeError(w, 503, "服务繁忙，请稍后重试")
		return
	}
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, err)
		}
		return
	}
	body, gzBody, etag, err := panel.response(count)
	if err != nil {
		fail(w, err)
		return
	}
	writePublicBytesWithETag(w, r, body, gzBody, etag)
}

type publicPanelInfo struct {
	Name        string `json:"name"`
	PageTitle   string `json:"pageTitle"`
	Slug        string `json:"slug"`
	Description string `json:"description"`
}

type publicPanelResponse struct {
	Panel    publicPanelInfo    `json:"panel"`
	Monitors []publicMonitor    `json:"monitors"`
	Groups   []model.PanelGroup `json:"groups"`
	Timezone string             `json:"timezone"`
}

type serializedResponse struct {
	body   []byte
	gzBody []byte
	etag   string
}

type cachedPanel struct {
	bucket   int
	value    *publicPanelResponse
	estBytes int
	mu       sync.RWMutex
	variants map[int]serializedResponse
}

func newCachedPanel(bucket int, value *publicPanelResponse) *cachedPanel {
	// 按监控数与条数估算占用内存，避免在无人请求该分桶时提前序列化。
	estBytes := 1024 + len(value.Monitors)*(512+bucket*64)
	return &cachedPanel{
		bucket:   bucket,
		value:    value,
		estBytes: estBytes,
		variants: map[int]serializedResponse{},
	}
}

func (p *cachedPanel) response(count int) ([]byte, []byte, string, error) {
	p.mu.RLock()
	if cached, ok := p.variants[count]; ok {
		p.mu.RUnlock()
		return cached.body, cached.gzBody, cached.etag, nil
	}
	p.mu.RUnlock()

	// 按需裁剪心跳切片，不修改共享缓存结构；同一条数结果复用序列化、ETag 与预压缩字节。
	target := p.value
	if count < p.bucket {
		copied := *p.value
		copied.Monitors = append([]publicMonitor(nil), p.value.Monitors...)
		for i := range copied.Monitors {
			points := copied.Monitors[i].Summary.Heartbeats
			if len(points) > count {
				copied.Monitors[i].Summary.Heartbeats = points[len(points)-count:]
			}
		}
		target = &copied
	}
	data, err := json.Marshal(target)
	if err != nil {
		return nil, nil, "", err
	}
	body := append(data, '\n')
	variant := serializedResponse{
		body:   body,
		gzBody: gzipCompress(body),
		etag:   responseETag(body),
	}
	p.mu.Lock()
	if existing, ok := p.variants[count]; ok {
		p.mu.Unlock()
		return existing.body, existing.gzBody, existing.etag, nil
	}
	// 限制单个缓存项最多保存 8 个条数变体，防止任意 heartbeatCount 参数撑爆内存。
	if len(p.variants) < 8 {
		p.variants[count] = variant
	}
	p.mu.Unlock()
	return variant.body, variant.gzBody, variant.etag, nil
}

func (a *Server) publicPanelData(ctx context.Context, slug string, count int) (*publicPanelResponse, error) {
	panel, err := a.store.PanelBySlug(ctx, slug)
	if err != nil {
		return nil, err
	}
	items, err := a.store.MonitorsByIDs(ctx, panel.MonitorIDs)
	if err != nil {
		return nil, err
	}
	index := map[int64]model.Monitor{}
	for _, m := range items {
		index[m.ID] = m
	}
	views := []publicMonitor{}
	summaries, err := a.store.Summaries(ctx, items, count)
	if err != nil {
		return nil, err
	}
	for _, id := range panel.MonitorIDs {
		m, exists := index[id]
		if !exists {
			continue
		}
		summary := summaries[id]
		points := make([]publicHeartbeatPoint, 0, len(summary.Heartbeats))
		for _, beat := range summary.Heartbeats {
			failure, code := publicFailure(beat)
			points = append(points, publicHeartbeatPoint{Time: beat.Time, Status: beat.Status, Latency: beat.Latency, Failure: failure, StatusCode: code})
		}
		if summary.Latest != nil {
			summary.Latest.Message = ""
			summary.Latest.MonitorID = 0
		}
		address, protocol := publicEndpoint(m)
		views = append(views, publicMonitor{
			ID: m.ID, Name: m.Name, Type: m.Type, Address: address, Protocol: protocol, Description: m.Description, Tags: m.Tags,
			CertExpiryWarningDays: m.CertExpiryWarningDays,
			Summary:               publicSummary{Status: summary.Status, Uptime: summary.Uptime, Average: summary.Average, Latest: summary.Latest, Heartbeats: points},
		})
	}
	settings, err := a.store.Settings(ctx)
	if err != nil {
		return nil, err
	}
	return &publicPanelResponse{Panel: publicPanelInfo{Name: panel.Name, PageTitle: panel.PageTitle, Slug: panel.Slug, Description: panel.Description}, Monitors: views, Groups: panel.Groups, Timezone: settings.Timezone}, nil
}

// publicEndpoint 只公开主机和端口，隐藏项不返回地址；URL 路径、查询参数等始终保留在后台。
func publicEndpoint(m model.Monitor) (address, protocol string) {
	protocol = strings.ToUpper(m.Type)
	switch m.Type {
	case "http", "websocket":
		u, err := url.Parse(m.Target)
		if err == nil && (u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "ws" || u.Scheme == "wss") {
			address = u.Host
			protocol = strings.ToUpper(u.Scheme)
		}
	case "tcp", "grpc":
		address = net.JoinHostPort(m.Target, strconv.Itoa(m.Port))
		if m.Type == "grpc" {
			protocol = "gRPC"
		}
	default:
		address = m.Target
	}
	if m.HideAddress {
		address = ""
	}
	return address, protocol
}
