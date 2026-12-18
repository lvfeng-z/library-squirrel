// Package probe 行为不变的分段计时诊断测点内核：环境变量门控的 JSONL 事件流。
//
// 门控：进程启动时环境变量 LIBSQ_PROBE_DIR 指向输出目录即启用；未设置时全部测点
// 收敛为一处原子读直通，不产生任何 I/O 与格式化开销。事件仅记录观测值（时间戳、
// 事件类型、关联 ID、耗时、尺寸字段），不参与任何业务分支，不改变既有行为。
//
// 事件行格式（JSONL，逐行一条 JSON 对象，键按字母序输出）：
//
//	{"event":…,"pid":…,"seq":…,"ts":UTC RFC3339 纳秒,"up_ms":进程内毫秒,…业务字段…}
//
// ts 为墙钟时间（与后端日志 server.log 同钟可对齐），up_ms 取进程单调钟，
// seq 进程内单调递增保证行序；跨两钟的换算以 probe_meta 事件的 start_ts 为锚。
package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// EnvDir 测点输出目录的环境变量名：非空（指向可写目录）即启用测点
const EnvDir = "LIBSQ_PROBE_DIR"

var (
	startWall = time.Now() // 进程内墙钟锚点（写进 probe_meta 供跨进程对齐）
	startMono = time.Now() // 进程内单调钟锚点（up_ms 基准，不受系统校时影响）

	enabled atomic.Bool
	once    sync.Once
	dir     string

	seq atomic.Uint64

	mu   sync.Mutex // 保护 file 的懒创建与逐行写入（多 goroutine 事件并发产生）
	file *os.File
)

// On 测点是否启用（进程内只解析一次环境变量，此后为原子读）
func On() bool {
	once.Do(resolve)
	return enabled.Load()
}

// ResetForTest 测试钩子：关闭当前事件文件并把门控切换到给定状态（d 非空=启用并指向
// 该输出目录，空=停用）。生产代码不得调用——生产门控只认进程启动时的环境变量，运行期恒定
func ResetForTest(d string) {
	mu.Lock()
	if file != nil {
		_ = file.Close()
		file = nil
	}
	mu.Unlock()
	once.Do(func() {}) // 钉死环境变量解析，防此后 On() 按环境覆盖测试状态
	dir = d
	enabled.Store(d != "")
}

func resolve() {
	d := os.Getenv(EnvDir)
	if d == "" {
		return
	}
	dir = d
	enabled.Store(true)
}

// Emit 点事件：fields 为 nil 安全；未启用时零开销直通
func Emit(event string, fields map[string]any) {
	if !On() {
		return
	}
	write(event, fields)
}

// Span 计时段：Start 未启用返回 nil，End 对 nil 接收者空安全——调用方无需判空即可 defer
type Span struct {
	event string
	start time.Time
	base  map[string]any
}

// Start 开启计时段，base 为随段收口一并输出的固定字段（可为 nil）
func Start(event string, base map[string]any) *Span {
	if !On() {
		return nil
	}
	return &Span{event: event, start: time.Now(), base: base}
}

// End 收口计时段：追加 dur_ms 并写出（含 base 与 fields 的并集，同名以 fields 为准）
func (s *Span) End(fields map[string]any) {
	if s == nil {
		return
	}
	merged := make(map[string]any, len(s.base)+len(fields)+1)
	for k, v := range s.base {
		merged[k] = v
	}
	for k, v := range fields {
		merged[k] = v
	}
	merged["dur_ms"] = Ms(time.Since(s.start))
	write(s.event, merged)
}

// write 组装单行 JSON 并落盘；文件懒创建，写失败即整体停用（诊断流不反噬业务）
func write(event string, fields map[string]any) {
	mu.Lock()
	defer mu.Unlock()
	if file == nil {
		if !enabled.Load() {
			return
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			enabled.Store(false)
			return
		}
		name := filepath.Join(dir, fmt.Sprintf("probe-%d-%d.jsonl", time.Now().UnixMilli(), os.Getpid()))
		f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
		if err != nil {
			enabled.Store(false)
			return
		}
		file = f
		emitLocked("probe_meta", map[string]any{
			"pid":      os.Getpid(),
			"dir":      dir,
			"env":      EnvDir,
			"start_ts": startWall.UTC().Format(time.RFC3339Nano),
		})
	}
	rec := make(map[string]any, len(fields)+5)
	rec["event"] = event
	for k, v := range fields {
		if v != nil {
			rec[k] = v
		}
	}
	rec["seq"] = seq.Add(1)
	rec["ts"] = time.Now().UTC().Format(time.RFC3339Nano)
	rec["up_ms"] = Ms(time.Since(startMono))
	rec["pid"] = os.Getpid()
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	b = append(b, '\n')
	if _, err := file.Write(b); err != nil {
		_ = file.Close()
		file = nil
		enabled.Store(false)
	}
}

// emitLocked 在已持 mu 时写一条事件（probe_meta 首行用）
func emitLocked(event string, fields map[string]any) {
	rec := make(map[string]any, len(fields)+5)
	rec["event"] = event
	for k, v := range fields {
		rec[k] = v
	}
	rec["seq"] = seq.Add(1)
	rec["ts"] = time.Now().UTC().Format(time.RFC3339Nano)
	rec["up_ms"] = Ms(time.Since(startMono))
	rec["pid"] = os.Getpid()
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_, _ = file.Write(append(b, '\n'))
}

// Ms 时长转毫秒浮点（事件统一耗时字段单位）
func Ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}

// Snip 文本截断（SQL 语句等长文本按上限截断，避免逐行事件被超大语句撑爆）
func Snip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// CutIds ID 列表截断复制（批量事件只带前 max 个，配 count 字段表达全量）
func CutIds(ids []int64, max int) []int64 {
	if len(ids) <= max {
		return ids
	}
	return ids[:max]
}

// NextConnSeq 物理连接序号（进程内递增，区分连接池重建出的不同连接）
func NextConnSeq() int64 {
	return seqConn.Add(1)
}

var seqConn atomic.Int64

// callerKey 调用来源标识的 ctx 私有键：打标方经 WithCaller 写入，测点经 CallerOf 读出
type callerKey struct{}

// WithCaller 在 ctx 上打查询调用来源标识（值仅为观测标注，不参与业务分支）
func WithCaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

// CallerOf 读取 ctx 上的调用来源标识，未打标返回空串
func CallerOf(ctx context.Context) string {
	if v, ok := ctx.Value(callerKey{}).(string); ok {
		return v
	}
	return ""
}
