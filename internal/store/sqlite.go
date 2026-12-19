package store

import (
	"net/url"
	"strings"
)

func sqliteMemory(dsn string) bool {
	name, query, _ := strings.Cut(dsn, "?")
	values, _ := url.ParseQuery(query)
	return name == ":memory:" || name == "file::memory:" || values.Get("mode") == "memory"
}

// sqliteDSN 在读写池的每个新建或重建连接上应用外键、繁忙等待、WAL 与性能参数。
// 读池禁止写入，写事务提前获得写锁，避免只在迁移连接上设置 PRAGMA。
func sqliteDSN(dsn string, readOnly bool) (string, error) {
	name, query, _ := strings.Cut(dsn, "?")
	values, err := url.ParseQuery(query)
	if err != nil {
		return "", err
	}
	// 同步覆盖驱动别名，避免自定义 DSN 中的旧参数抵消应用约束。
	values.Set("_foreign_keys", "on")
	values.Set("_fk", "on")
	values.Set("_busy_timeout", "5000")
	values.Set("_timeout", "5000")
	values.Set("_journal_mode", "WAL")
	values.Set("_journal", "WAL")
	values.Set("_synchronous", "NORMAL")
	values.Set("_sync", "NORMAL")
	// 过滤重复的性能 PRAGMA，避免读池基于写池 DSN 二次构造时叠加参数。
	setSQLitePragma(values, "cache_size", "cache_size(-32000)")
	setSQLitePragma(values, "temp_store", "temp_store(MEMORY)")
	if readOnly {
		removeSQLitePragma(values, "journal_size_limit")
		values.Set("_txlock", "deferred")
		values.Set("_query_only", "on")
	} else {
		setSQLitePragma(values, "journal_size_limit", "journal_size_limit(67108864)")
		values.Set("_txlock", "immediate")
	}
	return name + "?" + values.Encode(), nil
}

// setSQLitePragma 替换同名 _pragma 项，避免重复追加。
func setSQLitePragma(values url.Values, name, expr string) {
	removeSQLitePragma(values, name)
	values.Add("_pragma", expr)
}

// removeSQLitePragma 移除指定名称的 _pragma 项。
func removeSQLitePragma(values url.Values, name string) {
	prefix := strings.ToLower(name)
	existing := values["_pragma"]
	if len(existing) == 0 {
		return
	}
	kept := make([]string, 0, len(existing))
	for _, item := range existing {
		trimmed := strings.ToLower(strings.TrimSpace(item))
		if strings.HasPrefix(trimmed, prefix+"(") || strings.HasPrefix(trimmed, prefix+"=") || strings.HasPrefix(trimmed, prefix+" ") {
			continue
		}
		kept = append(kept, item)
	}
	if len(kept) == 0 {
		values.Del("_pragma")
		return
	}
	values["_pragma"] = kept
}
