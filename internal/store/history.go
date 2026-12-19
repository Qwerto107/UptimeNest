package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/Qwerto107/UptimeNest/internal/model"
)

// rollupBucketMs 为 5 分钟统计桶宽度，用于加速 24 小时在线率与平均延迟聚合。
const rollupBucketMs int64 = 5 * 60 * 1000

func rollupBucketStart(ts int64) int64 {
	rem := ts % rollupBucketMs
	if rem < 0 {
		rem += rollupBucketMs
	}
	return ts - rem
}

func firstFullRollupBucket(cutoff int64) int64 {
	start := rollupBucketStart(cutoff)
	if start == cutoff {
		return start
	}
	return start + rollupBucketMs
}

// Append 验证配置快照后写入结果，阻止已停用、删除或编辑的旧检测写回数据。
func (s *Store) Append(ctx context.Context, snapshot model.Monitor, h model.Heartbeat) (string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	q := "SELECT data FROM monitors WHERE id=? AND deleting=0"
	if s.dialect == "postgres" {
		q += " FOR UPDATE"
	}
	var data string
	if err = tx.QueryRowContext(ctx, s.Q(q), snapshot.ID).Scan(&data); errors.Is(err, sql.ErrNoRows) {
		return "", ErrStale
	}
	if err != nil {
		return "", err
	}
	var current model.Monitor
	if err = s.openJSON(secretDomain("monitors", snapshot.ID), data, &current); err != nil {
		return "", err
	}
	current.ID = snapshot.ID
	if !current.Enabled || !reflect.DeepEqual(current, snapshot) {
		return "", ErrStale
	}
	previous := "unknown"
	err = tx.QueryRowContext(ctx, s.Q("SELECT status FROM heartbeats WHERE monitor_id=? ORDER BY time DESC,id DESC LIMIT 1"), h.MonitorID).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, s.Q("INSERT INTO heartbeats(monitor_id,time,status,latency,data) VALUES(?,?,?,?,?)"), h.MonitorID, h.Time, h.Status, h.Latency, encode(h)); err != nil {
		return "", err
	}
	// 同事务增量维护 5 分钟统计桶，避免状态页频繁全量扫描 24 小时明细。
	upCount := int64(0)
	latencySum := float64(0)
	latencyCount := int64(0)
	if h.Status == "up" {
		upCount = 1
		latencySum = h.Latency
		latencyCount = 1
	}
	rollupUpsert := `INSERT INTO heartbeat_rollups(monitor_id,bucket_start,total_count,up_count,latency_sum,latency_count)
		VALUES(?,?,1,?,?,?)
		ON CONFLICT(monitor_id,bucket_start) DO UPDATE SET
			total_count=heartbeat_rollups.total_count+1,
			up_count=heartbeat_rollups.up_count+excluded.up_count,
			latency_sum=heartbeat_rollups.latency_sum+excluded.latency_sum,
			latency_count=heartbeat_rollups.latency_count+excluded.latency_count`
	if _, err = tx.ExecContext(ctx, s.Q(rollupUpsert), h.MonitorID, rollupBucketStart(h.Time), upCount, latencySum, latencyCount); err != nil {
		return "", err
	}
	// 状态改变或故障时保留日志，正常且未变的心跳不重复生成日志。
	if previous != h.Status || h.Status == "down" {
		if _, err = tx.ExecContext(ctx, s.Q("INSERT INTO monitor_logs(monitor_id,time,status,message) VALUES(?,?,?,?)"), h.MonitorID, h.Time, h.Status, h.Message); err != nil {
			return "", err
		}
	}
	// 仅在启用告警规则时计算并提交告警状态，减少普通心跳在写锁内的序列化开销。
	if current.Alerts != nil && (current.Alerts.Service.Enabled || current.Alerts.Certificate.Enabled) {
		if err = s.evaluateAlerts(ctx, tx, current, h); err != nil {
			return "", err
		}
	}
	err = tx.Commit()
	if previous != h.Status {
		s.publicVersion.Add(1)
	}
	if err != nil {
		return "", err
	}
	return previous, nil
}

// Summary 按页面所需条数返回最近心跳，近 24 小时统计独立计算。
func (s *Store) Summary(ctx context.Context, m model.Monitor, heartbeatLimit int) (model.Summary, error) {
	items, err := s.Summaries(ctx, []model.Monitor{m}, heartbeatLimit)
	if err != nil {
		return model.Summary{}, err
	}
	return items[m.ID], nil
}

type summaryStats struct {
	total        int64
	up           int64
	latencySum   float64
	latencyCount int64
}

// Summaries 批量统计近 24 小时数据并读取近期心跳；24 小时聚合优先使用 5 分钟汇总桶。
func (s *Store) Summaries(ctx context.Context, monitors []model.Monitor, heartbeatLimit int) (map[int64]model.Summary, error) {
	result := make(map[int64]model.Summary, len(monitors))
	if len(monitors) == 0 {
		return result, nil
	}
	cutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
	fullStart := firstFullRollupBucket(cutoff)
	// 适度分批以覆盖常规 20 项监控于单批内完成，同时避免百项级部署长时间占用单连接。
	const batchSize = 24
	for start := 0; start < len(monitors); start += batchSize {
		batch := monitors[start:min(start+batchSize, len(monitors))]
		recent, err := s.recentHeartbeats(ctx, batch, heartbeatLimit)
		if err != nil {
			return nil, err
		}
		rollups, err := s.rollupStats(ctx, batch, fullStart)
		if err != nil {
			return nil, err
		}
		var edge map[int64]summaryStats
		if cutoff < fullStart {
			edge, err = s.rawRangeStats(ctx, batch, cutoff, fullStart)
			if err != nil {
				return nil, err
			}
		}
		// 兜底处理未经过 Append 直接写入 heartbeats 的历史或测试数据，确保统计不丢失。
		fallbackMonitors := make([]model.Monitor, 0)
		for _, m := range batch {
			items := recent[m.ID]
			if len(items) > 0 && items[0].Time >= fullStart && rollups[m.ID].total == 0 {
				fallbackMonitors = append(fallbackMonitors, m)
			}
		}
		var fallback map[int64]summaryStats
		if len(fallbackMonitors) > 0 {
			fallback, err = s.rawSinceStats(ctx, fallbackMonitors, cutoff)
			if err != nil {
				return nil, err
			}
		}
		for _, m := range batch {
			items := recent[m.ID]
			v := model.Summary{Status: "unknown", Heartbeats: make([]model.Heartbeat, len(items))}
			if len(items) > 0 {
				latest := items[0]
				v.Latest = &latest
				v.Status = latest.Status
			}
			// 展示按时间从左向右排列，分页接口则保持最新优先。
			for i, beat := range items {
				v.Heartbeats[len(items)-1-i] = beat
			}
			if !m.Enabled {
				v.Status = "paused"
			}
			var stat summaryStats
			if fb, ok := fallback[m.ID]; ok {
				stat = fb
			} else {
				r := rollups[m.ID]
				e := edge[m.ID]
				stat = summaryStats{
					total:        r.total + e.total,
					up:           r.up + e.up,
					latencySum:   r.latencySum + e.latencySum,
					latencyCount: r.latencyCount + e.latencyCount,
				}
			}
			if stat.total > 0 {
				ratio := float64(stat.up) * 100 / float64(stat.total)
				v.Uptime = &ratio
			}
			if stat.latencyCount > 0 && !m.Invert {
				avg := stat.latencySum / float64(stat.latencyCount)
				v.Average = &avg
			}
			result[m.ID] = v
		}
	}
	return result, nil
}

// rollupStats 从 5 分钟汇总表聚合完整落入 24 小时窗口的统计数据。
func (s *Store) rollupStats(ctx context.Context, batch []model.Monitor, fullStart int64) (map[int64]summaryStats, error) {
	stats := make(map[int64]summaryStats, len(batch))
	args := make([]any, 0, len(batch)+1)
	for _, m := range batch {
		args = append(args, m.ID)
	}
	args = append(args, fullStart)
	var query string
	if s.dialect == "postgres" {
		values := strings.TrimSuffix(strings.Repeat("(CAST(? AS BIGINT)),", len(batch)), ",")
		query = "SELECT selected.id, stats.* FROM (VALUES " + values + ") AS selected(id) CROSS JOIN LATERAL (SELECT COALESCE(SUM(total_count),0), COALESCE(SUM(up_count),0), COALESCE(SUM(latency_sum),0), COALESCE(SUM(latency_count),0) FROM heartbeat_rollups WHERE monitor_id=selected.id AND bucket_start>=?) AS stats"
	} else {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		query = "SELECT monitor_id, COALESCE(SUM(total_count),0), COALESCE(SUM(up_count),0), COALESCE(SUM(latency_sum),0), COALESCE(SUM(latency_count),0) FROM heartbeat_rollups WHERE monitor_id IN (" + placeholders + ") AND bucket_start>=? GROUP BY monitor_id"
	}
	return s.scanSummaryStats(ctx, query, args, stats)
}

// rawRangeStats 仅扫描 24 小时起点所在的不完整 5 分钟边界片段，保证统计毫秒级精确。
func (s *Store) rawRangeStats(ctx context.Context, batch []model.Monitor, start, end int64) (map[int64]summaryStats, error) {
	stats := make(map[int64]summaryStats, len(batch))
	args := make([]any, 0, len(batch)+2)
	for _, m := range batch {
		args = append(args, m.ID)
	}
	args = append(args, start, end)
	aggregate := "COUNT(*), COALESCE(SUM(CASE WHEN status='up' THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN status='up' THEN latency ELSE 0 END),0), COALESCE(SUM(CASE WHEN status='up' THEN 1 ELSE 0 END),0)"
	var query string
	if s.dialect == "postgres" {
		values := strings.TrimSuffix(strings.Repeat("(CAST(? AS BIGINT)),", len(batch)), ",")
		query = "SELECT selected.id, stats.* FROM (VALUES " + values + ") AS selected(id) CROSS JOIN LATERAL (SELECT " + aggregate + " FROM heartbeats WHERE monitor_id=selected.id AND time>=? AND time<?) AS stats"
	} else {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		query = "SELECT monitor_id, " + aggregate + " FROM heartbeats WHERE monitor_id IN (" + placeholders + ") AND time>=? AND time<? GROUP BY monitor_id"
	}
	return s.scanSummaryStats(ctx, query, args, stats)
}

// rawSinceStats 在缺少汇总桶数据时回退扫描覆盖索引，保障历史数据统计正确。
func (s *Store) rawSinceStats(ctx context.Context, batch []model.Monitor, cutoff int64) (map[int64]summaryStats, error) {
	stats := make(map[int64]summaryStats, len(batch))
	args := make([]any, 0, len(batch)+1)
	for _, m := range batch {
		args = append(args, m.ID)
	}
	args = append(args, cutoff)
	aggregate := "COUNT(*), COALESCE(SUM(CASE WHEN status='up' THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN status='up' THEN latency ELSE 0 END),0), COALESCE(SUM(CASE WHEN status='up' THEN 1 ELSE 0 END),0)"
	var query string
	if s.dialect == "postgres" {
		values := strings.TrimSuffix(strings.Repeat("(CAST(? AS BIGINT)),", len(batch)), ",")
		query = "SELECT selected.id, stats.* FROM (VALUES " + values + ") AS selected(id) CROSS JOIN LATERAL (SELECT " + aggregate + " FROM heartbeats WHERE monitor_id=selected.id AND time>=?) AS stats"
	} else {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		query = "SELECT monitor_id, " + aggregate + " FROM heartbeats WHERE monitor_id IN (" + placeholders + ") AND time>=? GROUP BY monitor_id"
	}
	return s.scanSummaryStats(ctx, query, args, stats)
}

func (s *Store) scanSummaryStats(ctx context.Context, query string, args []any, stats map[int64]summaryStats) (map[int64]summaryStats, error) {
	rows, err := s.readDB.QueryContext(ctx, s.Q(query), args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var v summaryStats
		if err = rows.Scan(&id, &v.total, &v.up, &v.latencySum, &v.latencyCount); err != nil {
			rows.Close()
			return nil, err
		}
		stats[id] = v
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	return stats, nil
}

// recentHeartbeats 先通过覆盖索引读取标量心跳，再按主键批量补取最新记录和故障记录的详情 JSON。
func (s *Store) recentHeartbeats(ctx context.Context, monitors []model.Monitor, limit int) (map[int64][]model.Heartbeat, error) {
	result := make(map[int64][]model.Heartbeat, len(monitors))
	if len(monitors) == 0 || limit <= 0 {
		return result, nil
	}
	var query string
	var args []any
	if s.dialect == "postgres" {
		values := strings.TrimSuffix(strings.Repeat("(CAST(? AS BIGINT)),", len(monitors)), ",")
		args = make([]any, 0, len(monitors)+1)
		for _, m := range monitors {
			args = append(args, m.ID)
		}
		args = append(args, limit)
		query = "SELECT h.id,h.monitor_id,h.time,h.status,h.latency FROM (VALUES " + values + ") AS selected(id) CROSS JOIN LATERAL (SELECT id,monitor_id,time,status,latency FROM heartbeats WHERE monitor_id=selected.id ORDER BY time DESC,id DESC LIMIT ?) AS h"
	} else {
		parts := make([]string, 0, len(monitors))
		args = make([]any, 0, len(monitors)*2)
		for _, m := range monitors {
			// 各分支已按 (time DESC, id DESC) 有序，不再添加外层 ORDER BY，避免临时 B-Tree 排序。
			parts = append(parts, "SELECT * FROM (SELECT id,monitor_id,time,status,latency FROM heartbeats WHERE monitor_id=? ORDER BY time DESC,id DESC LIMIT ?)")
			args = append(args, m.ID, limit)
		}
		query = "SELECT id,monitor_id,time,status,latency FROM (" + strings.Join(parts, " UNION ALL ") + ")"
	}
	rows, err := s.readDB.QueryContext(ctx, s.Q(query), args...)
	if err != nil {
		return nil, err
	}
	type rowPos struct {
		monitorID int64
		index     int
	}
	initialCap := min(limit, 256)
	needIDs := make([]int64, 0, len(monitors))
	needPos := make(map[int64]rowPos, len(monitors))
	for rows.Next() {
		var h model.Heartbeat
		if err = rows.Scan(&h.ID, &h.MonitorID, &h.Time, &h.Status, &h.Latency); err != nil {
			rows.Close()
			return nil, err
		}
		list := result[h.MonitorID]
		if list == nil {
			list = make([]model.Heartbeat, 0, initialCap)
		}
		idx := len(list)
		list = append(list, h)
		result[h.MonitorID] = list
		// 仅最新记录（首行）和故障记录需要读取主表 data 字段。
		if idx == 0 || h.Status == "down" {
			needIDs = append(needIDs, h.ID)
			needPos[h.ID] = rowPos{monitorID: h.MonitorID, index: idx}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	// 按主键分批补取详情，避免对所有正常心跳回表扫描。
	for start := 0; start < len(needIDs); start += sqlBatchSize {
		batch := needIDs[start:min(start+sqlBatchSize, len(needIDs))]
		dataArgs := make([]any, len(batch))
		for i, id := range batch {
			dataArgs[i] = id
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		dataRows, err := s.readDB.QueryContext(ctx, s.Q("SELECT id,data FROM heartbeats WHERE id IN ("+placeholders+")"), dataArgs...)
		if err != nil {
			return nil, err
		}
		for dataRows.Next() {
			var id int64
			var data string
			if err = dataRows.Scan(&id, &data); err != nil {
				dataRows.Close()
				return nil, err
			}
			if data == "" {
				continue
			}
			pos, ok := needPos[id]
			if !ok {
				continue
			}
			base := result[pos.monitorID][pos.index]
			full := base
			if err = json.Unmarshal([]byte(data), &full); err != nil {
				dataRows.Close()
				return nil, err
			}
			full.ID, full.MonitorID, full.Time, full.Status, full.Latency = base.ID, base.MonitorID, base.Time, base.Status, base.Latency
			result[pos.monitorID][pos.index] = full
		}
		err = dataRows.Err()
		dataRows.Close()
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

type HistoryCursor struct {
	ID   int64
	Time *int64
}

func (s *Store) resolveHistoryCursor(ctx context.Context, table string, id int64, cursor HistoryCursor) (HistoryCursor, error) {
	if cursor.ID <= 0 || cursor.Time != nil {
		return cursor, nil
	}
	var at int64
	err := s.readDB.QueryRowContext(ctx, s.Q("SELECT time FROM "+table+" WHERE monitor_id=? AND id=?"), id, cursor.ID).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return cursor, fmt.Errorf("%w：分页位置已失效，请刷新后重试", ErrInvalid)
	}
	cursor.Time = &at
	return cursor, err
}

func (s *Store) Heartbeats(ctx context.Context, id, before int64, limit int) ([]model.Heartbeat, error) {
	return s.HeartbeatsPage(ctx, id, HistoryCursor{ID: before}, limit)
}

func (s *Store) HeartbeatsPage(ctx context.Context, id int64, cursor HistoryCursor, limit int) ([]model.Heartbeat, error) {
	cursor, err := s.resolveHistoryCursor(ctx, "heartbeats", id, cursor)
	if err != nil {
		return nil, err
	}
	q := "SELECT id,data FROM heartbeats WHERE monitor_id=?"
	args := []any{id}
	if cursor.ID > 0 {
		q += " AND (time,id)<(?,?)"
		args = append(args, *cursor.Time, cursor.ID)
	}
	q += " ORDER BY time DESC,id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.readDB.QueryContext(ctx, s.Q(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []model.Heartbeat{}
	for rows.Next() {
		var h model.Heartbeat
		var hid int64
		var data string
		if err = rows.Scan(&hid, &data); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(data), &h); err != nil {
			return nil, err
		}
		h.ID = hid
		items = append(items, h)
	}
	return items, rows.Err()
}

func (s *Store) Logs(ctx context.Context, id, before int64, limit int) ([]model.Log, error) {
	return s.LogsPage(ctx, id, HistoryCursor{ID: before}, limit)
}

func (s *Store) LogsPage(ctx context.Context, id int64, cursor HistoryCursor, limit int) ([]model.Log, error) {
	cursor, err := s.resolveHistoryCursor(ctx, "monitor_logs", id, cursor)
	if err != nil {
		return nil, err
	}
	q := "SELECT id,monitor_id,time,status,message FROM monitor_logs WHERE monitor_id=?"
	args := []any{id}
	if cursor.ID > 0 {
		q += " AND (time,id)<(?,?)"
		args = append(args, *cursor.Time, cursor.ID)
	}
	q += " ORDER BY time DESC,id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.readDB.QueryContext(ctx, s.Q(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []model.Log{}
	for rows.Next() {
		var l model.Log
		if err = rows.Scan(&l.ID, &l.MonitorID, &l.Time, &l.Status, &l.Message); err != nil {
			return nil, err
		}
		items = append(items, l)
	}
	return items, rows.Err()
}

// ClearHistory 的表名仅由内部白名单确定，监控配置始终保留。
// 分批删除并在批次间短暂让出写锁，避免大表清理长时间阻塞心跳写入或管理操作。
func (s *Store) ClearHistory(ctx context.Context, id int64, kind string) (int64, error) {
	table := "heartbeats"
	if kind == "logs" {
		table = "monitor_logs"
	}
	if _, err := s.Monitor(ctx, id); err != nil {
		return 0, err
	}
	defer s.publicVersion.Add(1)
	var total int64
	for {
		n, err := s.purgeMonitorHistoryBatch(ctx, table, id)
		if err != nil {
			return total, err
		}
		total += n
		if n < 500 {
			if table == "heartbeats" {
				// 同步清空该监控的 5 分钟汇总桶，避免残留已清空的统计值。
				if _, err := s.DB.ExecContext(ctx, s.Q("DELETE FROM heartbeat_rollups WHERE monitor_id=?"), id); err != nil {
					return total, err
				}
			}
			return total, nil
		}
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}
