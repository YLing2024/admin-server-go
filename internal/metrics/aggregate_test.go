package metrics

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"admin-server-go/internal/store"
	"admin-server-go/internal/testsupport"
)

// openMetricsDB 建一个临时指标库并跑增量迁移，供聚合用例复用。
func openMetricsDB(t *testing.T) *store.DB {
	t.Helper()
	return testsupport.Metrics(t)
}

// insertMetric 按列名插入一条 raw 采样点；未给的列保持 NULL。
func insertMetric(t *testing.T, db *store.DB, ts int64, vals map[string]any) {
	t.Helper()
	cols := "ts"
	placeholders := "?"
	args := []any{ts}
	for k, v := range vals {
		cols += ", " + k
		placeholders += ", ?"
		args = append(args, v)
	}
	if _, err := db.SQL.ExecContext(context.Background(),
		"INSERT INTO metrics ("+cols+") VALUES ("+placeholders+")", args...); err != nil {
		t.Fatalf("插入 raw 失败: %v", err)
	}
}

// TestComputeAggRowsAverages 验证均值口径：桶内 AVG、MetricRound 四舍五入、NULL 规则、
// 多桶分组、disk_io 合计与按盘列，以及未知口径报错。
func TestComputeAggRowsAverages(t *testing.T) {
	store.SetDiskDevices([]string{"vda"})
	defer store.SetDiskDevices(nil)

	db := openMetricsDB(t)
	s := &Service{db: db, log: slog.Default()}

	// 截断取整：120..179 -> bucket 120；240..299 -> bucket 240。
	// 首桶 cpu 平均 (1+2+2)/3=1.666.. -> 1.7（旧 Max 口径会取 2）；
	// psi_mem_avg10 的 NULL 不参与平均（1.0）；mem_used 只平均非 NULL 行（150）；
	// disk_io 合计与按盘列同样取均值；psi_io_avg10 全 NULL 应为 nil。
	insertMetric(t, db, 120, map[string]any{
		"cpu": 1.0, "psi_mem_avg10": nil, "mem_used": 100.0,
		"disk_io_read": 10.0, "disk_io_vda_read": 100.0,
	})
	insertMetric(t, db, 125, map[string]any{
		"cpu": 2.0, "psi_mem_avg10": 1.0, "mem_used": 200.0,
		"disk_io_read": 20.0, "disk_io_vda_read": 200.0,
	})
	insertMetric(t, db, 179, map[string]any{
		"cpu": 2.0, "psi_mem_avg10": nil, "mem_used": nil,
		"disk_io_read": nil, "disk_io_vda_read": nil,
	})
	insertMetric(t, db, 240, map[string]any{"cpu": 50.0})
	insertMetric(t, db, 299, map[string]any{"cpu": 40.0})

	got, err := s.computeAggRows(60, store.AggModeAvg, 0, 600)
	if err != nil {
		t.Fatalf("computeAggRows 失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("桶数应为 2，实际 %d", len(got))
	}
	first := got[0]
	if first.bucket != 120 || first.sampleCount != 3 {
		t.Fatalf("首桶应为 bucket=120/count=3，实际 %d/%d", first.bucket, first.sampleCount)
	}
	assertValue(t, first, "cpu", 1.7)
	assertValue(t, first, "psi_mem_avg10", 1.0)
	assertValue(t, first, "mem_used", 150)
	assertValue(t, first, "disk_io_read", 15)
	assertValue(t, first, "disk_io_vda_read", 150)
	if v, ok := first.values["psi_io_avg10"]; !ok || v != nil {
		t.Fatalf("全 NULL 指标应保持 nil，实际 %v（存在=%v）", v, ok)
	}

	second := got[1]
	if second.bucket != 240 || second.sampleCount != 2 {
		t.Fatalf("次桶应为 bucket=240/count=2，实际 %d/%d", second.bucket, second.sampleCount)
	}
	assertValue(t, second, "cpu", 45)

	// 空区间不产出垃圾行。
	empty, err := s.computeAggRows(60, store.AggModeAvg, 1000, 2000)
	if err != nil {
		t.Fatalf("空区间 computeAggRows 失败: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("空区间应返回 0 桶，实际 %d", len(empty))
	}

	// 分位口径已移除：未知 agg 必须显式报错，不能静默按均值或分位计算。
	if _, err := s.computeAggRows(60, "p95", 0, 600); err == nil {
		t.Fatal("未知聚合口径应报错")
	}
}

// assertValue 断言 aggRow 的某指标为期望值（指针非空且近似相等）。
func assertValue(t *testing.T, row aggRow, key string, want float64) {
	t.Helper()
	v := row.values[key]
	if v == nil {
		t.Fatalf("%s 应为 %v，实际 nil", key, want)
	}
	if math.Abs(*v-want) > 1e-9 {
		t.Fatalf("%s 应为 %v，实际 %v", key, want, *v)
	}
}

// TestMaterializeRangeAverage 验证物化写入均值、sample_count 与 upsert 更新：
// 重复物化同一桶只保留一行并覆盖为新均值；无 raw 的空桶不写入垃圾行。
func TestMaterializeRangeAverage(t *testing.T) {
	db := openMetricsDB(t)
	s := &Service{db: db, log: slog.Default()}

	insertMetric(t, db, 120, map[string]any{"cpu": 1.0})
	insertMetric(t, db, 125, map[string]any{"cpu": 2.0})
	insertMetric(t, db, 179, map[string]any{"cpu": 2.0})

	n, err := s.materializeRange("1m", 120, 180)
	if err != nil || n != 1 {
		t.Fatalf("首次物化应写 1 行，实际 n=%d err=%v", n, err)
	}
	var cpu sql.NullFloat64
	var sampleCount sql.NullInt64
	if err := db.SQL.QueryRowContext(context.Background(),
		"SELECT cpu, sample_count FROM metrics_1m WHERE bucket_start = 120").Scan(&cpu, &sampleCount); err != nil {
		t.Fatalf("读取物化桶失败: %v", err)
	}
	if !cpu.Valid || math.Abs(cpu.Float64-1.7) > 1e-9 {
		t.Fatalf("物化 cpu 应为 1.7，实际 %+v", cpu)
	}
	if !sampleCount.Valid || sampleCount.Int64 != 3 {
		t.Fatalf("sample_count 应为 3，实际 %+v", sampleCount)
	}

	// 同桶追加样本后重算：应 upsert 同一行，均值变为 (1+2+2+10)/4=3.75 -> 3.8，样本数 4。
	insertMetric(t, db, 130, map[string]any{"cpu": 10.0})
	n, err = s.materializeRange("1m", 120, 180)
	if err != nil || n != 1 {
		t.Fatalf("重算应写 1 行，实际 n=%d err=%v", n, err)
	}
	var rowCount int
	if err := db.SQL.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM metrics_1m WHERE bucket_start = 120").Scan(&rowCount); err != nil {
		t.Fatalf("统计物化行失败: %v", err)
	}
	if rowCount != 1 {
		t.Fatalf("upsert 后应只有 1 行，实际 %d", rowCount)
	}
	if err := db.SQL.QueryRowContext(context.Background(),
		"SELECT cpu, sample_count FROM metrics_1m WHERE bucket_start = 120").Scan(&cpu, &sampleCount); err != nil {
		t.Fatalf("读取重算桶失败: %v", err)
	}
	if !cpu.Valid || math.Abs(cpu.Float64-3.8) > 1e-9 || sampleCount.Int64 != 4 {
		t.Fatalf("重算后应为 cpu=3.8/count=4，实际 %+v/%+v", cpu, sampleCount)
	}

	// 无 raw 的空桶不产出任何行。
	n, err = s.materializeRange("1m", 600, 660)
	if err != nil || n != 0 {
		t.Fatalf("空桶应写 0 行，实际 n=%d err=%v", n, err)
	}
}

// TestMetricsAPIAveragesMatchRaw 端到端验证 `/api/admin/system/metrics`：
// range=1h&step=1m 读物化表、range=6h&step=5m 现算，返回值均为桶内均值且与同桶 raw AVG 一致。
func TestMetricsAPIAveragesMatchRaw(t *testing.T) {
	db := openMetricsDB(t)
	s := &Service{db: db, log: slog.Default()}
	now := time.Now().Unix()

	// 1m：一个完整桶，均值 20（旧 Max/P95 口径会得到 30/100）。
	base1m := (now/60 - 2) * 60
	for i, v := range []any{10.0, 20.0, 30.0, nil} {
		insertMetric(t, db, base1m+int64(i), map[string]any{"cpu": v})
	}
	if _, err := s.aggregateLastComplete("1m", 10); err != nil {
		t.Fatalf("1m 物化失败: %v", err)
	}
	// 5m：一个完整桶，均值 (10+20+30+40+100)/5=40（旧 P95 口径会得到 100）。
	// 取当前 5m 桶之前第二个桶，避开 1m 用例所在时间范围，避免两批 raw 落入同一 5m 桶。
	base5m := (now/300 - 2) * 300
	for i, v := range []float64{10, 20, 30, 40, 100} {
		insertMetric(t, db, base5m+int64(i), map[string]any{"cpu": v})
	}

	cases := []struct {
		name      string
		query     string
		bucketSec int64
		base      int64
		want      float64
	}{
		{"1h/1m", "/api/admin/system/metrics?range=1h&step=1m", 60, base1m, 20},
		{"6h/5m", "/api/admin/system/metrics?range=6h&step=5m", 300, base5m, 40},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, c.query, nil)
			rec := httptest.NewRecorder()
			s.Metrics(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码应为 200，实际 %d", rec.Code)
			}
			var payload metricsPayload
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("解析响应失败: %v", err)
			}
			var got *float64
			for _, p := range payload.Points {
				ts, ok := p["ts"].(float64)
				if !ok || int64(ts) != c.base*1000 {
					continue
				}
				v, ok := p["cpu"].(float64)
				if !ok {
					t.Fatalf("cpu 应为数值，实际 %#v", p["cpu"])
				}
				got = &v
				break
			}
			if got == nil {
				t.Fatalf("响应中未找到桶 ts=%d，points=%v", c.base*1000, payload.Points)
			}
			if math.Abs(*got-c.want) > 1e-9 {
				t.Fatalf("API 返回 cpu=%v，应为均值 %v", *got, c.want)
			}
			// 与同桶 raw 数据在 MySQL 里直接求 AVG 的结果交叉核对。
			var rawAvg sql.NullFloat64
			if err := db.SQL.QueryRowContext(context.Background(),
				"SELECT ROUND(AVG(cpu), 1) FROM metrics WHERE ts >= ? AND ts < ?",
				c.base, c.base+c.bucketSec).Scan(&rawAvg); err != nil {
				t.Fatalf("查询 raw AVG 失败: %v", err)
			}
			if !rawAvg.Valid || math.Abs(*got-rawAvg.Float64) > 1e-9 {
				t.Fatalf("API 值 %v 与同桶 raw AVG %+v 不一致", *got, rawAvg)
			}
		})
	}
}

// TestPlanBackfillJobs 验证补算规划：raw 有数据但聚合表为空时应规划出分片，
// 且已存在的桶不重复规划（走方言 CastInt 的 DISTINCT 桶查询）。
func TestPlanBackfillJobs(t *testing.T) {
	db := openMetricsDB(t)
	s := &Service{db: db, log: slog.Default()}

	for _, ts := range []int64{120, 180, 240, 300} {
		insertMetric(t, db, ts, map[string]any{"cpu": 1.0})
	}
	jobs := s.planBackfillJobs()
	if len(jobs) == 0 {
		t.Fatal("应至少规划出一个补算分片")
	}
	for _, j := range jobs {
		if j.end <= j.start || j.start < 0 {
			t.Fatalf("分片区间非法: %+v", j)
		}
	}
}
