package api

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	panelSoftTTL = 10 * time.Second
	panelHardTTL = 60 * time.Second
)

var errPanelBusy = errors.New("状态面板请求繁忙")

type panelCacheKey struct {
	slug    string
	count   int
	version uint64
}

type panelCacheEntry struct {
	panel     *cachedPanel
	refreshAt time.Time
	expiresAt time.Time
}

type panelFlight struct {
	done  chan struct{}
	panel *cachedPanel
	err   error
}

type panelCache struct {
	mu      sync.Mutex
	entries map[panelCacheKey]panelCacheEntry
	flights map[panelCacheKey]*panelFlight
	bytes   int
	slots   chan struct{}
}

func newPanelCache() *panelCache {
	return &panelCache{entries: map[panelCacheKey]panelCacheEntry{}, flights: map[panelCacheKey]*panelFlight{}, slots: make(chan struct{}, 4)}
}

func (c *panelCache) get(ctx context.Context, key panelCacheKey, load func(context.Context, int) (*cachedPanel, error)) (*cachedPanel, error) {
	now := time.Now()
	c.mu.Lock()
	for k, entry := range c.entries {
		if k.version != key.version || now.After(entry.expiresAt) {
			c.bytes -= entry.panel.estBytes
			delete(c.entries, k)
		}
	}
	// 优先命中精确分桶；若同面板同版本已缓存更大分桶，直接复用并按需切片，避免重复查库。
	matchedKey, entry, found := c.findReusableLocked(key)
	if found {
		if now.After(entry.refreshAt) {
			// 超过软刷新窗口但仍在宽限期内时立即返回旧快照，并异步单飞刷新。
			if _, running := c.flights[matchedKey]; !running && len(c.flights) < 32 {
				flight := &panelFlight{done: make(chan struct{})}
				c.flights[matchedKey] = flight
				go c.build(context.Background(), matchedKey, flight, load, false)
			}
		}
		c.mu.Unlock()
		return entry.panel, nil
	}
	flight, ok := c.flights[key]
	if !ok {
		// 唯一请求和后台计算均有上限；相同请求共享结果，取消等待不取消其他访客。
		if len(c.flights) >= 32 {
			c.mu.Unlock()
			return nil, errPanelBusy
		}
		flight = &panelFlight{done: make(chan struct{})}
		c.flights[key] = flight
		go c.build(ctx, key, flight, load, false)
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-flight.done:
		return flight.panel, flight.err
	}
}

// warm 供服务启动时异步预热默认面板，随服务上下文退出而不阻塞启动流程。
func (c *panelCache) warm(ctx context.Context, key panelCacheKey, load func(context.Context, int) (*cachedPanel, error)) (*cachedPanel, error) {
	c.mu.Lock()
	if _, entry, found := c.findReusableLocked(key); found {
		c.mu.Unlock()
		return entry.panel, nil
	}
	flight, ok := c.flights[key]
	if !ok {
		if len(c.flights) >= 32 {
			c.mu.Unlock()
			return nil, errPanelBusy
		}
		flight = &panelFlight{done: make(chan struct{})}
		c.flights[key] = flight
		go c.build(ctx, key, flight, load, true)
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-flight.done:
		return flight.panel, flight.err
	}
}

func (c *panelCache) findReusableLocked(key panelCacheKey) (panelCacheKey, panelCacheEntry, bool) {
	if entry, ok := c.entries[key]; ok {
		return key, entry, true
	}
	var bestKey panelCacheKey
	var bestEntry panelCacheEntry
	found := false
	for k, entry := range c.entries {
		if k.slug != key.slug || k.version != key.version || k.count < key.count {
			continue
		}
		if !found || k.count < bestKey.count {
			bestKey, bestEntry, found = k, entry, true
		}
	}
	return bestKey, bestEntry, found
}

func (c *panelCache) build(parent context.Context, key panelCacheKey, flight *panelFlight, load func(context.Context, int) (*cachedPanel, error), honorCancel bool) {
	var panel *cachedPanel
	var err error
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("生成状态面板异常：%v", cause)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		// 仅缓存脱敏数据，按估算大小限制为 32 项、合计 16MiB、单项 4MiB。
		if err == nil && panel != nil && panel.estBytes <= 4<<20 {
			if existing, exists := c.entries[key]; exists {
				c.bytes -= existing.panel.estBytes
				delete(c.entries, key)
			}
			for len(c.entries) >= 32 || c.bytes+panel.estBytes > 16<<20 {
				var oldest panelCacheKey
				var expiry time.Time
				for k, entry := range c.entries {
					if expiry.IsZero() || entry.expiresAt.Before(expiry) {
						oldest, expiry = k, entry.expiresAt
					}
				}
				if expiry.IsZero() {
					break
				}
				c.bytes -= c.entries[oldest].panel.estBytes
				delete(c.entries, oldest)
			}
			now := time.Now()
			c.entries[key] = panelCacheEntry{
				panel:     panel,
				refreshAt: now.Add(panelSoftTTL),
				expiresAt: now.Add(panelHardTTL),
			}
			c.bytes += panel.estBytes
		}
		flight.panel, flight.err = panel, err
		delete(c.flights, key)
		close(flight.done)
	}()
	baseCtx := parent
	if !honorCancel {
		baseCtx = context.WithoutCancel(parent)
	}
	ctx, cancel := context.WithTimeout(baseCtx, 20*time.Second)
	defer cancel()
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
		panel, err = load(ctx, key.count)
	case <-ctx.Done():
		err = ctx.Err()
	}
}
