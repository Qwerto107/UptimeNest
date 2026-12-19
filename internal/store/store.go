// Package store 封装 SQLite 与 PostgreSQL 的持久化差异。
package store

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Qwerto107/UptimeNest/internal/model"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("记录不存在")
var ErrStale = errors.New("监控配置已经更新")
var ErrConflict = errors.New("名称或访问路径已存在")
var ErrInvalid = errors.New("配置无效")

// sqlBatchSize 为批量查询预留参数余量，兼容两种数据库的参数数量限制。
const sqlBatchSize = 500

type Store struct {
	DB            *sql.DB
	readDB        *sql.DB
	dialect       string
	publicVersion atomic.Uint64
	settingsMu    sync.Mutex
	settings      atomic.Pointer[model.Settings]
	secrets       cipher.AEAD
	purgeWake     chan struct{}
}

func (s *Store) PublicVersion() uint64 { return s.publicVersion.Load() }

// commitChange 使配置变更提交后立即淘汰本进程的公开响应缓存。
func (s *Store) commitChange(tx *sql.Tx) error {
	err := tx.Commit()
	// 取消或连接中断时提交结果可能未知，仍使缓存失效以免保留旧配置。
	s.publicVersion.Add(1)
	return err
}

// Open 初始化表结构；SQLite 文件库使用单写连接和独立读池。
func Open(ctx context.Context, dialect, dsn string, keyFiles ...string) (*Store, error) {
	keyFile := defaultKeyFile(dialect, dsn)
	if len(keyFiles) > 0 {
		keyFile = keyFiles[0]
	}
	if keyFile == "" && (dialect != "sqlite" || !sqliteMemory(dsn)) {
		return nil, errors.New("持久化数据库必须配置加密密钥文件")
	}
	driver := "pgx"
	if dialect == "sqlite" {
		driver = "sqlite"
		name, _, _ := strings.Cut(dsn, "?")
		if !strings.HasPrefix(name, "file:") && name != ":memory:" {
			if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
				return nil, err
			}
		}
		var err error
		dsn, err = sqliteDSN(dsn, false)
		if err != nil {
			return nil, err
		}
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	if dialect == "sqlite" {
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(12)
		db.SetMaxIdleConns(6)
		db.SetConnMaxLifetime(30 * time.Minute)
	}
	s := &Store{DB: db, readDB: db, dialect: dialect, purgeWake: make(chan struct{}, 1)}
	// 连接探测保持 30 秒超时，确保远端数据库不可达时快速失败；结构迁移沿用主上下文避免大库超时回滚。
	pingCtx, pingCancel := context.WithTimeout(ctx, 30*time.Second)
	err = db.PingContext(pingCtx)
	pingCancel()
	if err == nil {
		err = s.migrate(ctx)
	}
	if err == nil {
		err = s.initEncryption(ctx, keyFile)
	}
	if err == nil {
		err = s.migrateMonitorDeletion(ctx)
	}
	if err == nil {
		err = s.migratePerformance(ctx)
	}
	if err == nil && dialect == "sqlite" {
		// 启动完成迁移后刷新 SQLite 统计信息，改善查询计划选择。
		_, _ = s.DB.ExecContext(ctx, "PRAGMA optimize")
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	// 内存库保留原连接，避免独立连接读到不同数据库或共享缓存锁冲突。
	if dialect == "sqlite" && !sqliteMemory(dsn) {
		var readerDSN string
		readerDSN, err = sqliteDSN(dsn, true)
		if err == nil {
			s.readDB, err = sql.Open(driver, readerDSN)
		}
		if err == nil {
			// 适当放宽读连接上限，避免管理端大范围延迟查询占满公开读池。
			s.readDB.SetMaxOpenConns(8)
			s.readDB.SetMaxIdleConns(4)
			readPingCtx, readPingCancel := context.WithTimeout(ctx, 30*time.Second)
			err = s.readDB.PingContext(readPingCtx)
			readPingCancel()
		}
		if err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

// ReadDB 只供无事务的只读查询使用；写入及事务始终使用 DB。
func (s *Store) ReadDB() *sql.DB { return s.readDB }

func (s *Store) Close() error {
	var err error
	if s.readDB != nil && s.readDB != s.DB {
		err = s.readDB.Close()
	}
	return errors.Join(err, s.DB.Close())
}

// Q 只转换内部固定 SQL 的占位符，用户输入始终通过参数传递。
func (s *Store) Q(query string) string {
	if s.dialect != "postgres" {
		return query
	}
	var b strings.Builder
	n := 0
	for _, c := range query {
		if c == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 事务级锁让多个 PostgreSQL 实例启动时不会同时迁移。
	if s.dialect == "postgres" {
		if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(78542169)"); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS schema_version (version INTEGER PRIMARY KEY)"); err != nil {
		return err
	}
	var version int
	if err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_version").Scan(&version); err != nil {
		return err
	}
	if version > 8 {
		return errors.New("数据库版本高于当前程序支持的版本")
	}
	if version == 0 {
		id := "INTEGER PRIMARY KEY AUTOINCREMENT"
		if s.dialect == "postgres" {
			id = "BIGSERIAL PRIMARY KEY"
		}
		queries := []string{
			"CREATE TABLE monitors (id " + id + ", data TEXT NOT NULL)",
			"CREATE TABLE monitor_groups (id " + id + ", name TEXT NOT NULL UNIQUE)",
			"CREATE TABLE panels (id " + id + ", slug TEXT NOT NULL UNIQUE, is_default INTEGER NOT NULL DEFAULT 0, data TEXT NOT NULL)",
			"CREATE UNIQUE INDEX panels_one_default ON panels(is_default) WHERE is_default = 1",
			"CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)",
			"CREATE TABLE account (id INTEGER PRIMARY KEY CHECK (id = 1), password_hash TEXT NOT NULL)",
			"CREATE TABLE sessions (token TEXT PRIMARY KEY, expires BIGINT NOT NULL)",
			"CREATE INDEX sessions_expiry ON sessions(expires)",
			"CREATE TABLE heartbeats (id " + id + ", monitor_id BIGINT NOT NULL REFERENCES monitors(id) ON DELETE CASCADE, time BIGINT NOT NULL, status TEXT NOT NULL, latency DOUBLE PRECISION NOT NULL, data TEXT NOT NULL)",
			"CREATE INDEX heartbeats_monitor_time ON heartbeats(monitor_id, time DESC, id DESC)",
			"CREATE INDEX heartbeats_time ON heartbeats(time)",
			"CREATE TABLE monitor_logs (id " + id + ", monitor_id BIGINT NOT NULL REFERENCES monitors(id) ON DELETE CASCADE, time BIGINT NOT NULL, status TEXT NOT NULL, message TEXT NOT NULL)",
			"CREATE INDEX logs_monitor_time ON monitor_logs(monitor_id, time DESC, id DESC)",
			"CREATE INDEX logs_time ON monitor_logs(time)",
			"INSERT INTO schema_version(version) VALUES(1)",
		}
		for _, q := range queries {
			if _, err = tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("初始化数据库: %w", err)
			}
		}
	}
	if version < 2 {
		if _, err = tx.ExecContext(ctx, "ALTER TABLE monitor_groups ADD COLUMN parent_id BIGINT NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		// 在后台分组结构改变前，冻结旧面板的分组名称与展示顺序。
		if err = s.migratePanelGroups(ctx, tx); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO schema_version(version) VALUES(2)"); err != nil {
			return err
		}
	}
	if version < 3 {
		if err = s.migrateNotifications(ctx, tx); err != nil {
			return err
		}
	}
	if version < 4 {
		if _, err = tx.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS heartbeats_summary ON heartbeats(monitor_id,time,status,latency)"); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO schema_version(version) VALUES(4)"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// migratePerformance 在版本 7 之后统一心跳覆盖索引、添加待发通知部分索引并初始化 5 分钟统计汇总表。
func (s *Store) migratePerformance(ctx context.Context) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.dialect == "postgres" {
		if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(78542169)"); err != nil {
			return err
		}
	}
	var migrated bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM schema_version WHERE version=8)").Scan(&migrated); err != nil || migrated {
		return err
	}
	start := time.Now()
	slog.Info("正在执行数据库结构迁移", "version", 8)
	coverIndex := "CREATE INDEX IF NOT EXISTS heartbeats_cover ON heartbeats(monitor_id, time DESC, id DESC, status, latency)"
	if s.dialect == "postgres" {
		coverIndex = "CREATE INDEX IF NOT EXISTS heartbeats_cover ON heartbeats(monitor_id, time DESC, id DESC) INCLUDE (status, latency)"
	}
	// 先删除被替代的旧索引释放空闲页，再建立新覆盖索引，减少大库磁盘与 WAL 膨胀。
	queries := []string{
		"DROP INDEX IF EXISTS heartbeats_monitor_time",
		"DROP INDEX IF EXISTS heartbeats_summary",
		coverIndex,
		"CREATE INDEX IF NOT EXISTS notification_active ON notification_deliveries(status, next_attempt, id) WHERE status IN ('pending','sending')",
		`CREATE TABLE IF NOT EXISTS heartbeat_rollups (
			monitor_id BIGINT NOT NULL REFERENCES monitors(id) ON DELETE CASCADE,
			bucket_start BIGINT NOT NULL,
			total_count BIGINT NOT NULL,
			up_count BIGINT NOT NULL,
			latency_sum DOUBLE PRECISION NOT NULL,
			latency_count BIGINT NOT NULL,
			PRIMARY KEY(monitor_id, bucket_start)
		)`,
		"CREATE INDEX IF NOT EXISTS heartbeat_rollups_bucket ON heartbeat_rollups(bucket_start)",
		"DELETE FROM heartbeat_rollups",
	}
	for _, q := range queries {
		if _, err = tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	// 按监控范围回填最近 48 小时的 5 分钟汇总桶，直接利用新建的覆盖索引避免回表。
	backfillStart := time.Now().Add(-48 * time.Hour).UnixMilli()
	backfillQuery := `INSERT INTO heartbeat_rollups(monitor_id, bucket_start, total_count, up_count, latency_sum, latency_count)
		SELECT monitor_id, (time / 300000) * 300000,
			COUNT(*),
			COALESCE(SUM(CASE WHEN status='up' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status='up' THEN latency ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status='up' THEN 1 ELSE 0 END), 0)
		FROM heartbeats
		WHERE monitor_id IN (SELECT id FROM monitors WHERE deleting=0) AND time>=?
		GROUP BY monitor_id, (time / 300000) * 300000`
	if _, err = tx.ExecContext(ctx, s.Q(backfillQuery), backfillStart); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO schema_version(version) VALUES(8)"); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	slog.Info("数据库结构迁移完成", "version", 8, "duration", time.Since(start).Round(time.Millisecond))
	return nil
}

func encode(v any) string { b, _ := json.Marshal(v); return string(b) }

func (s *Store) Monitors(ctx context.Context) ([]model.Monitor, error) {
	return s.monitors(ctx, "SELECT id, data FROM monitors WHERE deleting=0 ORDER BY id")
}

// MonitorsByIDs 仅读取面板选中的监控，避免解码无关配置和凭据。
func (s *Store) MonitorsByIDs(ctx context.Context, ids []int64) ([]model.Monitor, error) {
	items := []model.Monitor{}
	for start := 0; start < len(ids); start += sqlBatchSize {
		batch := ids[start:min(start+sqlBatchSize, len(ids))]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		monitors, err := s.monitors(ctx, "SELECT id, data FROM monitors WHERE deleting=0 AND id IN ("+placeholders+") ORDER BY id", args...)
		if err != nil {
			return nil, err
		}
		items = append(items, monitors...)
	}
	return items, nil
}

func (s *Store) monitors(ctx context.Context, query string, args ...any) ([]model.Monitor, error) {
	rows, err := s.readDB.QueryContext(ctx, s.Q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []model.Monitor{}
	for rows.Next() {
		var m model.Monitor
		var data string
		if err := rows.Scan(&m.ID, &data); err != nil {
			return nil, err
		}
		id := m.ID
		if err := s.openJSON(secretDomain("monitors", id), data, &m); err != nil {
			return nil, err
		}
		m.ID = id
		items = append(items, m)
	}
	return items, rows.Err()
}

func (s *Store) Monitor(ctx context.Context, id int64) (model.Monitor, error) {
	var m model.Monitor
	var data string
	err := s.readDB.QueryRowContext(ctx, s.Q("SELECT data FROM monitors WHERE id=? AND deleting=0"), id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, err
	}
	err = s.openJSON(secretDomain("monitors", id), data, &m)
	m.ID = id
	return m, err
}

// SaveMonitor 在同一事务内检查所属分组，避免出现悬空分组引用。
func (s *Store) SaveMonitor(ctx context.Context, m model.Monitor, snapshots ...model.Monitor) (model.Monitor, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return m, err
	}
	defer tx.Rollback()
	if err = s.validateAlertChannels(ctx, tx, m); err != nil {
		return m, err
	}
	if m.GroupID != 0 {
		var id int64
		q := "SELECT id FROM monitor_groups WHERE id=?"
		if s.dialect == "postgres" {
			q += " FOR SHARE"
		}
		if err = tx.QueryRowContext(ctx, s.Q(q), m.GroupID).Scan(&id); errors.Is(err, sql.ErrNoRows) {
			return m, ErrNotFound
		}
		if err != nil {
			return m, err
		}
	}
	if m.ID == 0 {
		// 先分配主键，再将记录身份绑定到密文；占位值不会在事务外可见。
		if err = tx.QueryRowContext(ctx, "INSERT INTO monitors(data) VALUES('') RETURNING id").Scan(&m.ID); err != nil {
			return m, err
		}
	} else if len(snapshots) > 0 {
		// 凭据合并后若配置已变化，拒绝保存，避免旧快照覆盖刚更新的凭据。
		query := "SELECT data FROM monitors WHERE id=? AND deleting=0"
		if s.dialect == "postgres" {
			query += " FOR UPDATE"
		}
		var data string
		if err = tx.QueryRowContext(ctx, s.Q(query), m.ID).Scan(&data); errors.Is(err, sql.ErrNoRows) {
			return m, ErrNotFound
		}
		if err != nil {
			return m, err
		}
		var current model.Monitor
		if err = s.openJSON(secretDomain("monitors", m.ID), data, &current); err != nil {
			return m, err
		}
		current.ID = m.ID
		if !reflect.DeepEqual(current, snapshots[0]) {
			return m, ErrStale
		}
	}
	data, err := s.sealJSON(secretDomain("monitors", m.ID), m)
	if err != nil {
		return m, err
	}
	result, err := tx.ExecContext(ctx, s.Q("UPDATE monitors SET data=? WHERE id=? AND deleting=0"), data, m.ID)
	if err != nil {
		return m, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		if err != nil {
			return m, err
		}
		return m, ErrNotFound
	}
	if err = s.resetChangedAlerts(ctx, tx, m); err != nil {
		return m, err
	}
	return m, s.commitChange(tx)
}

func (s *Store) DeleteMonitor(ctx context.Context, id int64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 与面板保存采用同一锁序，避免删除监控时覆盖并发调整的面板分组。
	if s.dialect == "postgres" {
		if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(78542170)"); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, s.Q("UPDATE monitors SET deleting=1 WHERE id=? AND deleting=0"), id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	// 面板引用与待删除状态一起提交，后台再清理心跳和日志。
	rows, err := tx.QueryContext(ctx, "SELECT id, data FROM panels")
	if err != nil {
		return err
	}
	panels := []model.Panel{}
	for rows.Next() {
		var p model.Panel
		var data string
		if err = rows.Scan(&p.ID, &data); err != nil {
			rows.Close()
			return err
		}
		pid := p.ID
		if err = json.Unmarshal([]byte(data), &p); err != nil {
			rows.Close()
			return err
		}
		p.ID = pid
		matches := func(mid int64) bool { return mid == id }
		oldLen := len(p.MonitorIDs)
		p.MonitorIDs = slices.DeleteFunc(p.MonitorIDs, matches)
		changed := len(p.MonitorIDs) != oldLen
		for i := range p.Groups {
			group := &p.Groups[i]
			oldLen := len(group.MonitorIDs)
			group.MonitorIDs = slices.DeleteFunc(group.MonitorIDs, matches)
			changed = changed || len(group.MonitorIDs) != oldLen
		}
		if changed {
			panels = append(panels, p)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, p := range panels {
		if _, err = tx.ExecContext(ctx, s.Q("UPDATE panels SET data=? WHERE id=?"), encode(p), p.ID); err != nil {
			return err
		}
	}
	if err = s.commitChange(tx); err != nil {
		return err
	}
	select {
	case s.purgeWake <- struct{}{}:
	default:
	}
	return nil
}

func (s *Store) Groups(ctx context.Context) ([]model.Group, error) {
	rows, err := s.readDB.QueryContext(ctx, "SELECT id, name, parent_id FROM monitor_groups ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []model.Group{}
	for rows.Next() {
		var g model.Group
		if err = rows.Scan(&g.ID, &g.Name, &g.ParentID); err != nil {
			return nil, err
		}
		items = append(items, g)
	}
	return items, rows.Err()
}

func (s *Store) SaveGroup(ctx context.Context, g model.Group) (model.Group, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return g, err
	}
	defer tx.Rollback()
	if err = s.lockGroups(ctx, tx); err != nil {
		return g, err
	}
	if err = validateGroupParent(ctx, tx, g); err != nil {
		return g, err
	}
	if g.ID == 0 {
		err = tx.QueryRowContext(ctx, s.Q("INSERT INTO monitor_groups(name,parent_id) VALUES(?,?) RETURNING id"), g.Name, g.ParentID).Scan(&g.ID)
	} else {
		var result sql.Result
		result, err = tx.ExecContext(ctx, s.Q("UPDATE monitor_groups SET name=?,parent_id=? WHERE id=?"), g.Name, g.ParentID, g.ID)
		if err == nil {
			n, _ := result.RowsAffected()
			if n == 0 {
				return g, ErrNotFound
			}
		}
	}
	if err != nil {
		return g, conflict(err)
	}
	return g, s.commitChange(tx)
}

// DeleteGroup 将组内监控移到未分组，不删除监控或其历史数据。
func (s *Store) DeleteGroup(ctx context.Context, id int64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockGroups(ctx, tx); err != nil {
		return err
	}
	var parentID int64
	if err = tx.QueryRowContext(ctx, s.Q("SELECT parent_id FROM monitor_groups WHERE id=?"), id).Scan(&parentID); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	// 子分组上移一级，组内直属监控仍移到未分组；独立面板分组不受影响。
	if _, err = tx.ExecContext(ctx, s.Q("UPDATE monitor_groups SET parent_id=? WHERE parent_id=?"), parentID, id); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, s.Q("DELETE FROM monitor_groups WHERE id=?"), id)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	q := "SELECT id, data FROM monitors WHERE deleting=0"
	if s.dialect == "postgres" {
		q += " FOR UPDATE"
	}
	rows, err := tx.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	changed := []model.Monitor{}
	for rows.Next() {
		var m model.Monitor
		var data string
		if err = rows.Scan(&m.ID, &data); err != nil {
			rows.Close()
			return err
		}
		mid := m.ID
		if err = s.openJSON(secretDomain("monitors", mid), data, &m); err != nil {
			rows.Close()
			return err
		}
		m.ID = mid
		if m.GroupID == id {
			m.GroupID = 0
			changed = append(changed, m)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, m := range changed {
		data, err := s.sealJSON(secretDomain("monitors", m.ID), m)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, s.Q("UPDATE monitors SET data=? WHERE id=?"), data, m.ID); err != nil {
			return err
		}
	}
	return s.commitChange(tx)
}

func (s *Store) Panels(ctx context.Context) ([]model.Panel, error) {
	rows, err := s.readDB.QueryContext(ctx, "SELECT id, slug, is_default, data FROM panels ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []model.Panel{}
	for rows.Next() {
		var p model.Panel
		var data, slug string
		var id int64
		var d int
		if err = rows.Scan(&id, &slug, &d, &data); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(data), &p); err != nil {
			return nil, err
		}
		p.ID = id
		p.Slug = slug
		p.IsDefault = d == 1
		items = append(items, p)
	}
	return items, rows.Err()
}

func (s *Store) PanelBySlug(ctx context.Context, slug string) (model.Panel, error) {
	var p model.Panel
	var data string
	var id int64
	var isDefault int
	err := s.readDB.QueryRowContext(ctx, s.Q("SELECT id, is_default, data FROM panels WHERE slug=?"), slug).Scan(&id, &isDefault, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	if err = json.Unmarshal([]byte(data), &p); err != nil {
		return p, err
	}
	p.ID = id
	p.Slug = slug
	p.IsDefault = isDefault == 1
	return p, nil
}

func (s *Store) SavePanel(ctx context.Context, p model.Panel) (model.Panel, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	// 所有面板写入均串行化，保证默认面板唯一且删除后能正确递补。
	if s.dialect == "postgres" {
		if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(78542170)"); err != nil {
			return p, err
		}
	}
	if p.Groups == nil {
		groups, names, err := s.legacyGroupData(ctx, tx)
		if err != nil {
			return p, err
		}
		for _, id := range p.MonitorIDs {
			if _, exists := groups[id]; !exists {
				return p, ErrNotFound
			}
		}
		p.Groups = legacyPanelGroups(p.MonitorIDs, groups, names)
	}
	if err = normalizePanelGroups(&p); err != nil {
		return p, err
	}
	if err = s.verifyMonitorsExist(ctx, tx, p.MonitorIDs); err != nil {
		return p, err
	}
	var defaults int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM panels WHERE is_default=1").Scan(&defaults); err != nil {
		return p, err
	}
	if defaults == 0 {
		p.IsDefault = true
	}
	if p.IsDefault {
		if _, err = tx.ExecContext(ctx, "UPDATE panels SET is_default=0"); err != nil {
			return p, err
		}
	}
	d := 0
	if p.IsDefault {
		d = 1
	}
	if p.ID == 0 {
		err = tx.QueryRowContext(ctx, s.Q("INSERT INTO panels(slug,is_default,data) VALUES(?,?,?) RETURNING id"), p.Slug, d, encode(p)).Scan(&p.ID)
	} else {
		var result sql.Result
		result, err = tx.ExecContext(ctx, s.Q("UPDATE panels SET slug=?,is_default=?,data=? WHERE id=?"), p.Slug, d, encode(p), p.ID)
		if err == nil {
			n, _ := result.RowsAffected()
			if n == 0 {
				return p, ErrNotFound
			}
		}
	}
	if err != nil {
		return p, conflict(err)
	}
	// 取消当前默认面板时，仍保留一个有效默认入口。
	if _, err = tx.ExecContext(ctx, "UPDATE panels SET is_default=1 WHERE id=(SELECT MIN(id) FROM panels) AND NOT EXISTS (SELECT 1 FROM panels WHERE is_default=1)"); err != nil {
		return p, err
	}
	return p, s.commitChange(tx)
}

// verifyMonitorsExist 分批校验监控是否存在且未待删除，避免大量监控时产生 N+1 查询。
func (s *Store) verifyMonitorsExist(ctx context.Context, tx *sql.Tx, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	unique := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	const batchSize = 200
	for start := 0; start < len(unique); start += batchSize {
		end := min(start+batchSize, len(unique))
		batch := unique[start:end]
		args := make([]any, len(batch))
		placeholders := make([]string, len(batch))
		for i, id := range batch {
			args[i] = id
			placeholders[i] = "?"
		}
		q := "SELECT id FROM monitors WHERE id IN (" + strings.Join(placeholders, ",") + ") AND deleting=0"
		if s.dialect == "postgres" {
			q += " FOR SHARE"
		}
		rows, err := tx.QueryContext(ctx, s.Q(q), args...)
		if err != nil {
			return err
		}
		found := 0
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			found++
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if found != len(batch) {
			return ErrNotFound
		}
	}
	return nil
}

func (s *Store) DeletePanel(ctx context.Context, id int64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.dialect == "postgres" {
		if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(78542170)"); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, s.Q("DELETE FROM panels WHERE id=?"), id)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if _, err = tx.ExecContext(ctx, "UPDATE panels SET is_default=1 WHERE id=(SELECT MIN(id) FROM panels) AND NOT EXISTS (SELECT 1 FROM panels WHERE is_default=1)"); err != nil {
		return err
	}
	return s.commitChange(tx)
}

func (s *Store) Settings(ctx context.Context) (model.Settings, error) {
	if cached := s.settings.Load(); cached != nil {
		return cloneSettings(*cached), nil
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if cached := s.settings.Load(); cached != nil {
		return cloneSettings(*cached), nil
	}
	v := model.DefaultSettings()
	var data string
	err := s.readDB.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='system'").Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	} else if err == nil {
		err = json.Unmarshal([]byte(data), &v)
	}
	if err != nil {
		return v, err
	}
	s.settings.Store(&v)
	return cloneSettings(v), nil
}

func (s *Store) SaveSettings(ctx context.Context, v model.Settings) error {
	// 串行提交和发布缓存，避免并发保存把旧设置覆盖到新缓存。
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	v = cloneSettings(v)
	_, err := s.DB.ExecContext(ctx, s.Q("INSERT INTO settings(key,value) VALUES('system',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value"), encode(v))
	if err == nil {
		s.settings.Store(&v)
	}
	s.publicVersion.Add(1)
	return err
}

func cloneSettings(v model.Settings) model.Settings {
	v.TrustedProxies = slices.Clone(v.TrustedProxies)
	return v
}

func conflict(err error) error {
	if err == nil {
		return nil
	}
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "unique") || strings.Contains(text, "23505") {
		return ErrConflict
	}
	return err
}

// Cleanup 使用统一截止时间分批清理，批次间释放连接；中断后可再次执行。
func (s *Store) Cleanup(ctx context.Context, days int) (map[string]int64, error) {
	deletedPublic := false
	// 仅在实际清理到公开相关历史后，于结束时统一失效一次缓存，避免每批 500 行反复冲刷缓存。
	defer func() {
		if deletedPublic {
			s.publicVersion.Add(1)
		}
	}()
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	counts := map[string]int64{"heartbeats": 0, "logs": 0}
	for _, item := range []struct{ table, id, time, key string }{
		{"heartbeats", "id", "time", "heartbeats"},
		{"monitor_logs", "id", "time", "logs"},
		{"sessions", "token", "expires", ""},
	} {
		before := cutoff
		if item.table == "sessions" {
			before = time.Now().UnixMilli()
		}
		for {
			query := "DELETE FROM " + item.table + " WHERE " + item.id + " IN (SELECT " + item.id + " FROM " + item.table + " WHERE " + item.time + "<? ORDER BY " + item.time + "," + item.id + " LIMIT 500)"
			result, err := s.DB.ExecContext(ctx, s.Q(query), before)
			if err != nil {
				return counts, err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return counts, err
			}
			if item.key != "" {
				counts[item.key] += n
				if n > 0 {
					deletedPublic = true
				}
			}
			if n < 500 {
				// 并发清理可能已经删掉本批选中的行；确认没有剩余过期数据再结束。
				var remaining bool
				query = "SELECT EXISTS(SELECT 1 FROM " + item.table + " WHERE " + item.time + "<?)"
				if err = s.readDB.QueryRowContext(ctx, s.Q(query), before).Scan(&remaining); err != nil {
					return counts, err
				}
				if !remaining {
					break
				}
			}
			select {
			case <-ctx.Done():
				return counts, ctx.Err()
			case <-time.After(time.Millisecond):
			}
		}
	}
	// 同步清理已过期的 5 分钟汇总桶，防止汇总表无限增长。
	if _, err := s.DB.ExecContext(ctx, s.Q("DELETE FROM heartbeat_rollups WHERE bucket_start<?"), rollupBucketStart(cutoff)); err != nil {
		return counts, err
	}
	if err := s.cleanupNotifications(ctx, cutoff); err != nil {
		return counts, err
	}
	if s.dialect == "sqlite" {
		_, _ = s.DB.ExecContext(ctx, "PRAGMA optimize")
	}
	return counts, nil
}
