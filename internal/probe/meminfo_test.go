package probe

import (
	"errors"
	"math"
	"testing"
)

const (
	testKiB = 1024.0
	testMiB = 1024.0 * testKiB
	testGiB = 1024.0 * testMiB
)

// swapsSplitFixture 模拟常见混合布局：4 GiB 普通 swapfile（未用）+ 8 GiB zram0（已用 1.5 GiB）。
// 数值正好是 KiB 整数，便于精确断言。
const swapsSplitFixture = `Filename				Type		Size		Used		Priority
/swapfile                               file		4194304		0		-2
/dev/zram0                              partition	8388608		1572864		100
`

func approx(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

func TestParseSwapsMixed(t *testing.T) {
	got := parseSwaps(swapsSplitFixture)
	approx(t, "regularTotal", got.regularTotal, 4*testGiB)
	approx(t, "regularUsed", got.regularUsed, 0)
	approx(t, "regularFree", got.regularFree, 4*testGiB)
	approx(t, "regularPercent", got.regularPercent, 0)
	approx(t, "zramTotal", got.zramTotal, 8*testGiB)
	approx(t, "zramUsed", got.zramUsed, 1.5*testGiB)
	approx(t, "zramFree", got.zramFree, 6.5*testGiB)
}

func TestParseSwapsOnlyZram(t *testing.T) {
	got := parseSwaps("Filename Type Size Used Priority\n/dev/zram0 partition 1024 256 100\n")
	approx(t, "regularTotal", got.regularTotal, 0)
	approx(t, "regularUsed", got.regularUsed, 0)
	approx(t, "regularFree", got.regularFree, 0)
	approx(t, "regularPercent", got.regularPercent, 0)
	approx(t, "zramTotal", got.zramTotal, 1*testMiB)
	approx(t, "zramUsed", got.zramUsed, 256*testKiB)
	approx(t, "zramFree", got.zramFree, 768*testKiB)
}

func TestParseSwapsOnlySwapfile(t *testing.T) {
	got := parseSwaps("Filename Type Size Used Priority\n/swapfile file 4096 1024 -2\n")
	approx(t, "regularTotal", got.regularTotal, 4*testMiB)
	approx(t, "regularUsed", got.regularUsed, 1*testMiB)
	approx(t, "regularFree", got.regularFree, 3*testMiB)
	approx(t, "regularPercent", got.regularPercent, 25)
	approx(t, "zramTotal", got.zramTotal, 0)
	approx(t, "zramUsed", got.zramUsed, 0)
}

// TestParseSwapsMalformedLines 守住异常行不会污染合计：缺列、非数字、负值跳过，
// used > size 夹到 size，保证百分比不超过 100。
func TestParseSwapsMalformedLines(t *testing.T) {
	content := `Filename Type Size Used Priority

garbage
/swapfile file 1000 250 -2
/short file 100
/badnum file abc 10 -1
/neg file -1 1 0
/overflow file 100 200 0
/dev/zram0 partition 500 100 100
/dev/zram9 file 500 abc 10
`
	got := parseSwaps(content)
	// 有效普通条目：/swapfile(1000/250) + /overflow(100/100) = 1100/350 KiB。
	approx(t, "regularTotal", got.regularTotal, 1100*testKiB)
	approx(t, "regularUsed", got.regularUsed, 350*testKiB)
	approx(t, "regularFree", got.regularFree, 750*testKiB)
	approx(t, "regularPercent", got.regularPercent, 31.8)
	approx(t, "zramTotal", got.zramTotal, 500*testKiB)
	approx(t, "zramUsed", got.zramUsed, 100*testKiB)
}

func TestIsZramSwapDevice(t *testing.T) {
	cases := map[string]bool{
		"/dev/zram0":   true,
		"zram12":       true,
		"/swapfile":    false,
		"/dev/sda2":    false,
		"/dev/zram":    false,
		"/dev/zram0p1": false,
	}
	for name, want := range cases {
		if got := isZramSwapDevice(name); got != want {
			t.Errorf("isZramSwapDevice(%q)=%v want %v", name, got, want)
		}
	}
}

// TestResolveSwapStatsFallbackOnReadError 守住 /proc/swaps 不可读时的回退：
// 从 meminfo 的 swap 总量中减去 sysfs 的 zram 容量与用量，普通 swap 仍不含 zram。
func TestResolveSwapStatsFallbackOnReadError(t *testing.T) {
	readErr := errors.New("permission denied")
	got := resolveSwapStats(nil, readErr, 12*testMiB, 10*testMiB, 8*testMiB, 1.5*testMiB)
	approx(t, "regularTotal", got.regularTotal, 4*testMiB)
	approx(t, "regularUsed", got.regularUsed, 0.5*testMiB)
	approx(t, "regularFree", got.regularFree, 3.5*testMiB)
	approx(t, "regularPercent", got.regularPercent, 12.5)
	approx(t, "zramTotal", got.zramTotal, 8*testMiB)
	approx(t, "zramUsed", got.zramUsed, 1.5*testMiB)
	approx(t, "zramFree", got.zramFree, 6.5*testMiB)

	// 无 zram 时普通 swap 等于 meminfo 原值。
	plain := resolveSwapStats(nil, readErr, 4*testMiB, 3*testMiB, 0, 0)
	approx(t, "plain regularTotal", plain.regularTotal, 4*testMiB)
	approx(t, "plain regularUsed", plain.regularUsed, 1*testMiB)
	approx(t, "plain regularPercent", plain.regularPercent, 25)
	approx(t, "plain zramTotal", plain.zramTotal, 0)

	// sysfs 也读不到（zram 容量 / 用量为 0）时仍返回可用结构，且不把普通 swap 算负。
	unknown := resolveSwapStats(nil, readErr, 2*testMiB, 1*testMiB, 0, 0)
	approx(t, "unknown regularTotal", unknown.regularTotal, 2*testMiB)
	approx(t, "unknown regularUsed", unknown.regularUsed, 1*testMiB)

	// zram 容量大于 meminfo swap 总量时普通 swap 下限为 0。
	clamped := resolveSwapStats(nil, readErr, 4*testMiB, 2*testMiB, 8*testMiB, 1*testMiB)
	approx(t, "clamped regularTotal", clamped.regularTotal, 0)
	approx(t, "clamped regularUsed", clamped.regularUsed, 0)
	approx(t, "clamped regularPercent", clamped.regularPercent, 0)
}

// TestResolveSwapStatsPrefersProcSwaps 确保 /proc/swaps 可读时以它为准，不再叠加 meminfo。
func TestResolveSwapStatsPrefersProcSwaps(t *testing.T) {
	got := resolveSwapStats([]byte(swapsSplitFixture), nil, 12*testGiB, 10.5*testGiB, 8*testGiB, 1.5*testGiB)
	approx(t, "regularTotal", got.regularTotal, 4*testGiB)
	approx(t, "zramTotal", got.zramTotal, 8*testGiB)
	approx(t, "zramUsed", got.zramUsed, 1.5*testGiB)
}

func TestAssembleMeminfoBreakdown(t *testing.T) {
	kv := map[string]float64{
		"MemTotal":     16 * testGiB,
		"MemFree":      3 * testGiB,
		"MemAvailable": 10.5 * testGiB,
		"Buffers":      1 * testGiB,
		"Cached":       4 * testGiB,
		"SwapTotal":    12 * testGiB,
		"SwapFree":     10.5 * testGiB,
	}
	swaps := parseSwaps(swapsSplitFixture)
	zram := &ZramInfo{
		Total:     8 * testGiB,
		Used:      0.5 * testGiB,
		OrigSize:  1.5 * testGiB,
		ComprSize: 0.45 * testGiB,
		Algorithm: "zstd",
	}
	mem := assembleMeminfo(kv, 0, 0, swaps, zram)

	approx(t, "Total", mem.Total, 16*testGiB)
	approx(t, "Used", mem.Used, 5.5*testGiB)
	approx(t, "UsedWithoutZram", mem.UsedWithoutZram, 5*testGiB)
	approx(t, "ZramUsed", mem.ZramUsed, 0.5*testGiB)
	approx(t, "SwapTotal", mem.SwapTotal, 4*testGiB)
	approx(t, "SwapUsed", mem.SwapUsed, 0)
	approx(t, "SwapFree", mem.SwapFree, 4*testGiB)
	approx(t, "SwapPercent", mem.SwapPercent, 0)
	approx(t, "ZramSwapTotal", mem.ZramSwapTotal, 8*testGiB)
	approx(t, "ZramSwapUsed", mem.ZramSwapUsed, 1.5*testGiB)
	if mem.Zram == nil {
		t.Fatal("Zram = nil, want detail")
	}
	approx(t, "Zram.SwapTotal", mem.Zram.SwapTotal, 8*testGiB)
	approx(t, "Zram.SwapUsed", mem.Zram.SwapUsed, 1.5*testGiB)
	if zram.SwapTotal != 0 || zram.SwapUsed != 0 {
		t.Errorf("assembleMeminfo 不应修改入参 zram: %+v", zram)
	}
}

// TestMemoryPayloadExcludesZramFromSwap 守住 /api/admin/system 的 memory 段契约：
// swap* 只含普通 swap，zram 只进入 zramUsed / usedWithoutZram / zram 对象。
func TestMemoryPayloadExcludesZramFromSwap(t *testing.T) {
	kv := map[string]float64{
		"MemTotal":     16 * testGiB,
		"MemFree":      3 * testGiB,
		"MemAvailable": 10.5 * testGiB,
	}
	swaps := parseSwaps(swapsSplitFixture)
	zram := &ZramInfo{Total: 8 * testGiB, Used: 0.5 * testGiB, OrigSize: 1.5 * testGiB, Algorithm: "zstd"}
	mem := assembleMeminfo(kv, 0, 0, swaps, zram)
	payload := memoryPayload(mem)

	approx(t, "payload.used", payload["used"].(float64), 5.5*testGiB)
	approx(t, "payload.zramUsed", payload["zramUsed"].(float64), 0.5*testGiB)
	approx(t, "payload.usedWithoutZram", payload["usedWithoutZram"].(float64), 5*testGiB)
	approx(t, "payload.swapTotal", payload["swapTotal"].(float64), 4*testGiB)
	approx(t, "payload.swapUsed", payload["swapUsed"].(float64), 0)
	approx(t, "payload.swapFree", payload["swapFree"].(float64), 4*testGiB)
	approx(t, "payload.swapPercent", payload["swapPercent"].(float64), 0)
	approx(t, "payload.percent", payload["percent"].(float64), 34.4)

	obj, ok := payload["zram"].(*ZramInfo)
	if !ok || obj == nil {
		t.Fatalf("payload.zram = %#v, want *ZramInfo", payload["zram"])
	}
	approx(t, "payload.zram.swapTotal", obj.SwapTotal, 8*testGiB)
	approx(t, "payload.zram.swapUsed", obj.SwapUsed, 1.5*testGiB)
}

// TestMemoryPayloadWithoutZram 守住无 zram 机器的正常显示与边界：
// zramUsed=0、usedWithoutZram=used，普通 swap 仍按 /proc/swaps 计算。
func TestMemoryPayloadWithoutZram(t *testing.T) {
	kv := map[string]float64{
		"MemTotal":     16 * testGiB,
		"MemFree":      6 * testGiB,
		"MemAvailable": 8 * testGiB,
	}
	swaps := parseSwaps("Filename Type Size Used Priority\n/swapfile file 1048576 524288 -2\n")
	mem := assembleMeminfo(kv, 0, 0, swaps, nil)
	payload := memoryPayload(mem)

	approx(t, "used", payload["used"].(float64), 8*testGiB)
	approx(t, "zramUsed", payload["zramUsed"].(float64), 0)
	approx(t, "usedWithoutZram", payload["usedWithoutZram"].(float64), 8*testGiB)
	approx(t, "swapTotal", payload["swapTotal"].(float64), 1*testGiB)
	approx(t, "swapUsed", payload["swapUsed"].(float64), 0.5*testGiB)
	approx(t, "swapPercent", payload["swapPercent"].(float64), 50)
	if payload["zram"] != nil {
		t.Errorf("无 zram 时 payload.zram 应为 nil，实际 %#v", payload["zram"])
	}

	// zram.Used 大于 memory.Used 时 usedWithoutZram 下限为 0。
	clamped := assembleMeminfo(kv, 0, 0, swapStats{}, &ZramInfo{Used: 20 * testGiB})
	approx(t, "clamped usedWithoutZram", clamped.UsedWithoutZram, 0)
}
