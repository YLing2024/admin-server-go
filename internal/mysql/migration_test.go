package mysql_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"admin-server-go/internal/mysql"
	"admin-server-go/internal/testsupport"
)

// TestMigrateMetricsResetsLegacyAggregatesOnce 验证聚合口径升级：
// 旧库（无 agg_mode 标记）在启动迁移时清空三个物化表可查询范围内的旧口径行，
// 保留 raw 与更早的历史行，并写入 agg_mode=avg；标记写入后再次启动不再清空新数据。
func TestMigrateMetricsResetsLegacyAggregatesOnce(t *testing.T) {
	dsn := testsupport.SchemaDSN(t, "aggmode")
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	d := mysql.New()

	// 先跑一次新迁移建齐表并写入 avg 标记，再模拟成旧库（删标记 + 旧口径聚合行）。
	if err := d.MigrateMetrics(ctx, db); err != nil {
		t.Fatalf("初始迁移失败: %v", err)
	}
	now := time.Now().Unix()
	cur1m := (now / 60) * 60
	cur1h := (now / 3600) * 3600
	cur1d := (now / 86400) * 86400
	if _, err := db.ExecContext(ctx, "DELETE FROM metrics_meta WHERE meta_key = 'agg_mode'"); err != nil {
		t.Fatalf("删除标记失败: %v", err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO metrics (ts, cpu) VALUES (?, 1.5)", cur1m+1); err != nil {
		t.Fatalf("写 raw 失败: %v", err)
	}
	legacyRows := []struct {
		table  string
		bucket int64
	}{
		{"metrics_1m", cur1m},
		{"metrics_1h", cur1h},
		{"metrics_1d", cur1d},
		{"metrics_1m", 60}, // 超出 raw 保留期 / 查询范围的远古桶应保留
	}
	for _, r := range legacyRows {
		if _, err := db.ExecContext(ctx,
			"INSERT INTO "+r.table+" (bucket_start, cpu, sample_count) VALUES (?, 99, 1)", r.bucket); err != nil {
			t.Fatalf("写旧聚合行 %s 失败: %v", r.table, err)
		}
	}

	if err := d.MigrateMetrics(ctx, db); err != nil {
		t.Fatalf("升级迁移失败: %v", err)
	}

	// 可查询范围内的旧行全部清空。
	for _, table := range []string{"metrics_1m", "metrics_1h", "metrics_1d"} {
		var n int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE bucket_start >= ?", now-int64(30*24*3600)).Scan(&n); err != nil {
			t.Fatalf("统计 %s 失败: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s 可查询范围内的旧口径行应清空，实际剩 %d 行", table, n)
		}
	}
	var ancient int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM metrics_1m WHERE bucket_start = 60").Scan(&ancient); err != nil {
		t.Fatalf("统计远古桶失败: %v", err)
	}
	if ancient != 1 {
		t.Errorf("查询范围外的历史桶应保留，实际 %d 行", ancient)
	}
	var rawCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM metrics").Scan(&rawCount); err != nil {
		t.Fatalf("统计 raw 失败: %v", err)
	}
	if rawCount != 1 {
		t.Errorf("raw 行应保留 1 行，实际 %d", rawCount)
	}
	var mode string
	if err := db.QueryRowContext(ctx, "SELECT meta_value FROM metrics_meta WHERE meta_key = 'agg_mode'").Scan(&mode); err != nil {
		t.Fatalf("读取标记失败: %v", err)
	}
	if mode != "avg" {
		t.Errorf("agg_mode 应为 avg，实际 %q", mode)
	}

	// 标记已为 avg：写入新聚合行后再跑迁移不得清空。
	if _, err := db.ExecContext(ctx,
		"INSERT INTO metrics_1m (bucket_start, cpu, sample_count) VALUES (?, 2.5, 3)", cur1m); err != nil {
		t.Fatalf("写新聚合行失败: %v", err)
	}
	if err := d.MigrateMetrics(ctx, db); err != nil {
		t.Fatalf("再次迁移失败: %v", err)
	}
	var kept int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM metrics_1m WHERE bucket_start = ?", cur1m).Scan(&kept); err != nil {
		t.Fatalf("统计新聚合行失败: %v", err)
	}
	if kept != 1 {
		t.Errorf("已标记 avg 后新聚合行应保留，实际 %d 行", kept)
	}
}

// TestClearAggregateTables 验证搬运工具使用的清空逻辑：只删三个物化表全部行，不动 raw。
func TestClearAggregateTables(t *testing.T) {
	dsn := testsupport.SchemaDSN(t, "clearagg")
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	d := mysql.New()
	if err := d.MigrateMetrics(ctx, db); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO metrics (ts, cpu) VALUES (120, 1)"); err != nil {
		t.Fatalf("写 raw 失败: %v", err)
	}
	for _, table := range []string{"metrics_1m", "metrics_1h", "metrics_1d"} {
		if _, err := db.ExecContext(ctx, "INSERT INTO "+table+" (bucket_start, cpu) VALUES (120, 99)"); err != nil {
			t.Fatalf("写 %s 失败: %v", table, err)
		}
	}
	if err := d.ClearAggregateTables(ctx, db); err != nil {
		t.Fatalf("清空聚合表失败: %v", err)
	}
	for _, table := range []string{"metrics_1m", "metrics_1h", "metrics_1d"} {
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
			t.Fatalf("统计 %s 失败: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s 应清空，实际 %d 行", table, n)
		}
	}
	var rawCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM metrics").Scan(&rawCount); err != nil {
		t.Fatalf("统计 raw 失败: %v", err)
	}
	if rawCount != 1 {
		t.Errorf("raw 应保留 1 行，实际 %d", rawCount)
	}
}
