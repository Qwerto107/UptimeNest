package monitor

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"github.com/Qwerto107/UptimeNest/internal/model"
	"github.com/Qwerto107/UptimeNest/internal/store"
)

type worker struct {
	config model.Monitor
	cancel context.CancelFunc
}

// StateHandler 为可选进程内订阅；通知队列在心跳事务内写入，保证事件持久化。
type StateHandler func(context.Context, model.StateChange)

type Engine struct {
	store     *store.Store
	ctx       context.Context
	mu        sync.Mutex
	workers   map[int64]worker
	semaphore chan struct{}
	wg        sync.WaitGroup
	handlers  []StateHandler
}

func New(ctx context.Context, s *store.Store, concurrency int) *Engine {
	return &Engine{store: s, ctx: ctx, workers: map[int64]worker{}, semaphore: make(chan struct{}, concurrency)}
}

// Subscribe 注册进程内状态处理器；应在启动检测任务前调用。
func (e *Engine) Subscribe(handler StateHandler) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.handlers = append(e.handlers, handler)
}

// Reload 只重启配置有变化的监控；未修改的监控保持原来的检测节奏。
func (e *Engine) Reload(ctx context.Context) error {
	items, err := e.store.Monitors(ctx)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	active := map[int64]bool{}
	var toStart []model.Monitor
	for _, m := range items {
		if !m.Enabled {
			continue
		}
		active[m.ID] = true
		old, found := e.workers[m.ID]
		if found && reflect.DeepEqual(old.config, m) {
			continue
		}
		if found {
			old.cancel()
		}
		toStart = append(toStart, m)
	}
	// 同时启动多个监控时在最长 60 秒窗口内分散首次探测，避免心跳写入集中撞锁。
	for i, m := range toStart {
		var initialDelay time.Duration
		if len(toStart) > 1 {
			maxJitter := min(time.Duration(m.Interval)*time.Second, 60*time.Second)
			initialDelay = time.Duration(i) * maxJitter / time.Duration(len(toStart))
		}
		workerCtx, cancel := context.WithCancel(e.ctx)
		e.workers[m.ID] = worker{config: m, cancel: cancel}
		e.wg.Add(1)
		go func(config model.Monitor, delay time.Duration) {
			defer e.wg.Done()
			e.run(workerCtx, config, delay)
		}(m, initialDelay)
	}
	for id, task := range e.workers {
		if !active[id] {
			task.cancel()
			delete(e.workers, id)
		}
	}
	return nil
}

// StopMonitor 取消已删除监控的探测。存储层拒绝提交该监控尚未写入的结果。
func (e *Engine) StopMonitor(id int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if task, ok := e.workers[id]; ok {
		task.cancel()
		delete(e.workers, id)
	}
}

func (e *Engine) Wait() { e.wg.Wait() }

func (e *Engine) run(ctx context.Context, m model.Monitor, initialDelay time.Duration) {
	if initialDelay > 0 && !waitDuration(ctx, initialDelay) {
		return
	}
cycles:
	for {
		if ctx.Err() != nil {
			return
		}
		var final model.Heartbeat
		for attempt := 0; attempt <= m.Retries; attempt++ {
			select {
			case e.semaphore <- struct{}{}:
			case <-ctx.Done():
				return
			}
			settings, err := e.store.Settings(ctx)
			if err != nil {
				<-e.semaphore
				if ctx.Err() == nil {
					slog.Error("读取监控设置失败", "error", err)
				}
				if !wait(ctx, m.Interval) {
					return
				}
				continue cycles
			}
			probeCtx, cancel := context.WithTimeout(ctx, time.Duration(m.Timeout)*time.Second)
			final = Probe(probeCtx, m, settings.UserAgent)
			cancel()
			<-e.semaphore
			if ctx.Err() != nil {
				return
			}
			if final.Status == "up" || attempt == m.Retries {
				break
			}
			if !wait(ctx, m.RetryInterval) {
				return
			}
		}
		previous, err := e.store.Append(ctx, m, final)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, store.ErrStale) {
				return
			}
			slog.Error("保存心跳失败", "monitor", m.ID, "error", err)
		} else if previous != final.Status {
			e.mu.Lock()
			handlers := append([]StateHandler{}, e.handlers...)
			e.mu.Unlock()
			event := model.StateChange{MonitorID: m.ID, Previous: previous, Current: final.Status, Time: time.UnixMilli(final.Time)}
			for _, handler := range handlers {
				handler(ctx, event)
			}
		}
		if !wait(ctx, m.Interval) {
			return
		}
	}
}

func wait(ctx context.Context, seconds int) bool {
	return waitDuration(ctx, time.Duration(seconds)*time.Second)
}

func waitDuration(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// RunCleanup 启动延迟后及每小时执行保留策略；与管理员手动清理使用同一实现。
func RunCleanup(ctx context.Context, s *store.Store) {
	// 启动后延迟 30 秒再首次清理，避免刚启动就与首屏请求争抢 SQLite 写锁和缓存。
	if !waitDuration(ctx, 30*time.Second) {
		return
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		settings, err := s.Settings(ctx)
		if err == nil {
			_, err = s.Cleanup(ctx, settings.RetentionDays)
		}
		if err != nil && ctx.Err() == nil {
			slog.Error("自动清理历史失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
