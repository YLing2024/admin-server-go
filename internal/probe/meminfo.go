package probe

import (
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// Meminfo 是 /proc/meminfo 与 /proc/swaps 的解析结果（单位字节）。
// Used 取真实占用（total − available，不含内核可回收的页缓存/缓冲），
// 旧口径 total − free 会把页缓存算成已用，导致面板虚高。
// SwapTotal / SwapUsed / SwapFree / SwapPercent 只统计普通 swap（非 zram，通常是 swapfile / 分区）；
// zram 的压缩数据实际占用物理内存，计入 Used，因此另给 ZramUsed 与 UsedWithoutZram 做内存拆分。
type Meminfo struct {
	Total     float64
	Used      float64
	Free      float64
	Available *float64
	BuffCache *float64
	// SwapTotal / SwapUsed / SwapFree 是普通 swap（不含 zram）的容量 / 已用 / 剩余（字节）。
	SwapTotal float64
	SwapUsed  float64
	SwapFree  float64
	// SwapPercent 是普通 swap 使用率（百分比，一位小数）；无普通 swap 为 0。
	SwapPercent float64
	// ZramUsed 是 zram 实际占用的物理内存（mm_stat 的 mem_used_total，字节）；无 zram 为 0。
	ZramUsed float64
	// UsedWithoutZram 是 Used 剔除 zram 物理占用后的普通内存（字节，下限 0）。
	UsedWithoutZram float64
	// ZramSwapTotal / ZramSwapUsed 是 /proc/swaps 里 zram 条目的逻辑容量 / 已用（字节）。
	ZramSwapTotal float64
	ZramSwapUsed  float64
	// Zram 是首选 zram 设备（按名字排序第一个，通常 zram0）的明细；无 zram 为 nil。
	Zram *ZramInfo
}

// ZramInfo 是单个 zram 设备的明细（单位字节）。
// Total 是逻辑容量（disksize），Used 是实际占用的物理内存（mm_stat 的 mem_used_total），
// OrigSize / ComprSize 是压缩前 / 后数据量；SwapTotal / SwapUsed 取自 /proc/swaps（逻辑 swap 用量）。
type ZramInfo struct {
	Total     float64 `json:"total"`
	Used      float64 `json:"used"`
	OrigSize  float64 `json:"origSize"`
	ComprSize float64 `json:"comprSize"`
	// Algorithm 是当前压缩算法名（comp_algorithm 里中括号标出的那一项）；读不到为 nil。
	Algorithm any     `json:"algorithm"`
	SwapTotal float64 `json:"swapTotal"`
	SwapUsed  float64 `json:"swapUsed"`
}

// swapStats 是 /proc/swaps 的聚合结果（单位字节）：普通 swap（非 zram）与 zram 分开累计。
type swapStats struct {
	regularTotal   float64
	regularUsed    float64
	regularFree    float64
	regularPercent float64
	zramTotal      float64
	zramUsed       float64
	zramFree       float64
}

var meminfoLineRe = regexp.MustCompile(`^(\w+):\s+(\d+)\s*kB`)

// zramSwapNameRe 匹配 /proc/swaps 的 Filename：/dev/zram0、zram0 等，按路径末尾设备名识别。
var zramSwapNameRe = regexp.MustCompile(`(?:^|/)zram\d+$`)

// parseMeminfoKV 解析 /proc/meminfo 的 `Key: N kB` 行，换算为字节。
func parseMeminfoKV(content string) map[string]float64 {
	kv := map[string]float64{}
	for _, line := range strings.Split(content, "\n") {
		if m := meminfoLineRe.FindStringSubmatch(line); m != nil {
			n, _ := strconv.ParseFloat(m[2], 64)
			kv[m[1]] = n * 1024
		}
	}
	return kv
}

// readMeminfoKV 读取并解析 /proc/meminfo；不可读时返回空表，由调用方回退 sysinfo。
func readMeminfoKV() map[string]float64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return map[string]float64{}
	}
	return parseMeminfoKV(string(data))
}

// ReadMeminfo 解析 /proc/meminfo 与 /proc/swaps；字段缺失回退 sysinfo，整体不可读回退全部 sysinfo。
// Swap* 字段只含普通 swap；zram 物理占用单独放进 ZramUsed / Zram，不计入 Swap*。
func ReadMeminfo() Meminfo {
	kv := readMeminfoKV()
	sysTotal, sysFree := sysinfoTotals()
	swaps := readSwapStats(kv["SwapTotal"], kv["SwapFree"])
	zram := getZram()
	return assembleMeminfo(kv, sysTotal, sysFree, swaps, zram)
}

// assembleMeminfo 把 /proc/meminfo 的 KV、sysinfo 回退值与已解析的 swap / zram 组装成 Meminfo。
// 抽成纯函数便于用固定夹具验证：swap* 不含 zram、zram 计入 used 拆分、zram 对象附带 swap 用量。
func assembleMeminfo(kv map[string]float64, sysTotal, sysFree float64, swaps swapStats, zram *ZramInfo) Meminfo {
	total, free := sysTotal, sysFree
	if v, ok := kv["MemTotal"]; ok && v > 0 {
		total = v
	}
	if v, ok := kv["MemFree"]; ok {
		free = v
	}

	var available, buffCache *float64
	if v, ok := kv["MemAvailable"]; ok {
		available = &v
	}
	if buffers, ok := kv["Buffers"]; ok {
		if cached, ok2 := kv["Cached"]; ok2 {
			sum := buffers + cached
			buffCache = &sum
		}
	}

	used := total - free
	if available != nil {
		used = total - *available
	}
	if used < 0 {
		used = 0
	}

	zramUsed := 0.0
	if zram != nil {
		// 复制一份再补 swap 字段，避免纯函数修改调用方传入的结构体。
		copied := *zram
		copied.SwapTotal = swaps.zramTotal
		copied.SwapUsed = swaps.zramUsed
		zram = &copied
		zramUsed = copied.Used
	}
	usedWithoutZram := used - zramUsed
	if usedWithoutZram < 0 {
		usedWithoutZram = 0
	}

	return Meminfo{
		Total:           total,
		Used:            used,
		Free:            free,
		Available:       available,
		BuffCache:       buffCache,
		SwapTotal:       swaps.regularTotal,
		SwapUsed:        swaps.regularUsed,
		SwapFree:        swaps.regularFree,
		SwapPercent:     swaps.regularPercent,
		ZramUsed:        zramUsed,
		UsedWithoutZram: usedWithoutZram,
		ZramSwapTotal:   swaps.zramTotal,
		ZramSwapUsed:    swaps.zramUsed,
		Zram:            zram,
	}
}

// parseSwaps 解析 /proc/swaps（Filename Type Size Used Priority）并分离 zram。
// Size / Used 列为 KiB，换算为字节；缺列、非数字、负值行跳过，避免一行脏数据拖垮整表。
// used > size 的行夹到 size，保证百分比不超过 100。
func parseSwaps(content string) swapStats {
	var stats swapStats
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "Filename") {
			continue
		}
		cols := strings.Fields(trimmed)
		if len(cols) < 4 {
			continue
		}
		sizeKB, errSize := strconv.ParseFloat(cols[2], 64)
		usedKB, errUsed := strconv.ParseFloat(cols[3], 64)
		if errSize != nil || errUsed != nil ||
			math.IsNaN(sizeKB) || math.IsInf(sizeKB, 0) ||
			math.IsNaN(usedKB) || math.IsInf(usedKB, 0) ||
			sizeKB < 0 || usedKB < 0 {
			continue
		}
		size := sizeKB * 1024
		used := usedKB * 1024
		if used > size {
			used = size
		}
		if isZramSwapDevice(cols[0]) {
			stats.zramTotal += size
			stats.zramUsed += used
		} else {
			stats.regularTotal += size
			stats.regularUsed += used
		}
	}
	finalizeSwapStats(&stats)
	return stats
}

// isZramSwapDevice 按 /proc/swaps 的 Filename 识别 zram 设备（/dev/zram0、zram0）。
func isZramSwapDevice(name string) bool {
	return zramSwapNameRe.MatchString(name)
}

// finalizeSwapStats 计算普通 swap 与 zram 的剩余量与百分比，并夹住异常累计值。
func finalizeSwapStats(s *swapStats) {
	if s.regularUsed < 0 {
		s.regularUsed = 0
	}
	if s.regularUsed > s.regularTotal {
		s.regularUsed = s.regularTotal
	}
	s.regularFree = s.regularTotal - s.regularUsed
	s.regularPercent = 0
	if s.regularTotal > 0 {
		s.regularPercent = round1((s.regularUsed / s.regularTotal) * 100)
	}

	if s.zramUsed < 0 {
		s.zramUsed = 0
	}
	if s.zramUsed > s.zramTotal {
		s.zramUsed = s.zramTotal
	}
	s.zramFree = s.zramTotal - s.zramUsed
}

// resolveSwapStats 是可单测的纯决策：/proc/swaps 可读时按条目拆分，不可读时走回退。
// swapsErr 非 nil 表示 /proc/swaps 不可读，此时按 meminfo 总量减去 sysfs 的 zram 容量 / 用量。
func resolveSwapStats(
	swapsData []byte,
	swapsErr error,
	memSwapTotal, memSwapFree, zramDiskSize, zramSwapUsed float64,
) swapStats {
	if swapsErr == nil {
		return parseSwaps(string(swapsData))
	}
	return swapFallback(memSwapTotal, memSwapFree, zramDiskSize, zramSwapUsed)
}

// swapFallback 在 /proc/swaps 不可读时按 /proc/meminfo 口径兜底，并减去 zram 的容量与用量。
// zramDiskSize 是 /sys/block/zram*/disksize 之和；zramSwapUsed 是各设备 mm_stat 的
// orig_data_size 之和（近似写入 zram 的未压缩页数，与 /proc/swaps 的 Used 不完全相等）。
// 读不到 sysfs 时两者为 0，只能保证「无法判定就不扣减」且仍返回可用结构，不会把总量算负。
func swapFallback(memSwapTotal, memSwapFree, zramDiskSize, zramSwapUsed float64) swapStats {
	if memSwapTotal < 0 {
		memSwapTotal = 0
	}
	if memSwapFree < 0 {
		memSwapFree = 0
	}
	if zramDiskSize < 0 {
		zramDiskSize = 0
	}
	if zramSwapUsed < 0 {
		zramSwapUsed = 0
	}
	memSwapUsed := memSwapTotal - memSwapFree
	if memSwapUsed < 0 {
		memSwapUsed = 0
	}
	if memSwapUsed > memSwapTotal {
		memSwapUsed = memSwapTotal
	}

	regularTotal := memSwapTotal - zramDiskSize
	if regularTotal < 0 {
		regularTotal = 0
	}
	regularUsed := memSwapUsed - zramSwapUsed
	if regularUsed < 0 {
		regularUsed = 0
	}
	if regularUsed > regularTotal {
		regularUsed = regularTotal
	}
	stats := swapStats{
		regularTotal: regularTotal,
		regularUsed:  regularUsed,
		zramTotal:    zramDiskSize,
		zramUsed:     zramSwapUsed,
	}
	finalizeSwapStats(&stats)
	return stats
}

// readSwapStats 读取 /proc/swaps；不可读时回退 meminfo + sysfs zram 容量 / 用量。
func readSwapStats(memSwapTotal, memSwapFree float64) swapStats {
	data, err := os.ReadFile("/proc/swaps")
	if err == nil {
		return resolveSwapStats(data, nil, memSwapTotal, memSwapFree, 0, 0)
	}
	disksize, orig := readZramSysfsTotals()
	return resolveSwapStats(nil, err, memSwapTotal, memSwapFree, disksize, orig)
}

// readZramSysfsTotals 汇总全部 /sys/block/zram*/ 的 disksize 与 mm_stat 压缩前数据量，
// 仅用于 /proc/swaps 不可读时的回退。
func readZramSysfsTotals() (disksize, orig float64) {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		name := e.Name()
		if !zramNameRe.MatchString(name) {
			continue
		}
		if data, err := os.ReadFile("/sys/block/" + name + "/disksize"); err == nil {
			disksize += atof(strings.TrimSpace(string(data)))
		}
		if data, err := os.ReadFile("/sys/block/" + name + "/mm_stat"); err == nil {
			cols := splitFields(strings.TrimSpace(string(data)))
			if len(cols) >= 1 {
				orig += atof(cols[0])
			}
		}
	}
	return disksize, orig
}

// sysinfoTotals 是 /proc 不可读时的回退（对齐旧实现 os.totalmem / os.freemem）。
func sysinfoTotals() (total, free float64) {
	var si syscall.Sysinfo_t
	if err := syscall.Sysinfo(&si); err != nil {
		return 0, 0
	}
	unit := float64(si.Unit)
	return float64(si.Totalram) * unit, float64(si.Freeram) * unit
}

// MemPercent 返回内存使用率（百分比，一位小数），真实占用口径 total − MemAvailable。
func MemPercent() float64 {
	kv := readMeminfoKV()
	if total, ok := kv["MemTotal"]; ok && total > 0 {
		if avail, ok2 := kv["MemAvailable"]; ok2 {
			return round1(((total - avail) / total) * 100)
		}
	}
	total, free := sysinfoTotals()
	if total <= 0 {
		return 0
	}
	return round1(((total - free) / total) * 100)
}

// SwapPercent 返回普通 swap（不含 zram）使用率（百分比，一位小数）；无普通 swap 返回 0。
func SwapPercent() float64 {
	kv := readMeminfoKV()
	return readSwapStats(kv["SwapTotal"], kv["SwapFree"]).regularPercent
}

var zramNameRe = regexp.MustCompile(`^zram\d+$`)

// getZram 扫描 /sys/block/zram*，返回首选压缩设备（zram0）的明细；无 zram 返回 nil。
// Used 取 mm_stat 第 3 列 mem_used_total，即 zram 压缩数据实际占用的物理内存。
func getZram() *ZramInfo {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return nil
	}
	var zramDevs []string
	for _, e := range entries {
		if zramNameRe.MatchString(e.Name()) {
			zramDevs = append(zramDevs, e.Name())
		}
	}
	if len(zramDevs) == 0 {
		return nil
	}
	sort.Strings(zramDevs)
	comp := zramDevs[0]

	readInt := func(file string) float64 {
		data, err := os.ReadFile("/sys/block/" + comp + "/" + file)
		if err != nil {
			return 0
		}
		return atof(strings.TrimSpace(string(data)))
	}

	var algorithm any
	if data, err := os.ReadFile("/sys/block/" + comp + "/comp_algorithm"); err == nil {
		raw := strings.TrimSpace(string(data))
		algorithm = extractBracketed(raw)
	}

	var orig, compr, used float64
	if data, err := os.ReadFile("/sys/block/" + comp + "/mm_stat"); err == nil {
		cols := splitFields(strings.TrimSpace(string(data)))
		if len(cols) >= 3 {
			orig = atof(cols[0])
			compr = atof(cols[1])
			used = atof(cols[2])
		}
	}
	if used == 0 {
		// 老内核 / 非常规驱动可能没有 mm_stat，退回独立的 mem_used_total 文件。
		used = readInt("mem_used_total")
	}
	comprSize := compr
	if comprSize == 0 {
		comprSize = readInt("mem_used_total")
	}
	if comprSize == 0 {
		comprSize = used
	}
	return &ZramInfo{
		Total:     readInt("disksize"),
		Used:      used,
		OrigSize:  orig,
		ComprSize: comprSize,
		Algorithm: algorithm,
	}
}

// extractBracketed 取 "[lzo] lz4" 里的当前算法名；无中括号则取整串（空返回 nil）。
func extractBracketed(raw string) any {
	if i := strings.Index(raw, "["); i >= 0 {
		if j := strings.Index(raw[i:], "]"); j > 0 {
			return raw[i+1 : i+j]
		}
	}
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil
	}
	return v
}
