package fsmonitor

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/storeRegistry"
)

// EventEmitter 前端事件发射器(由 Wails EventManager 实现)。
// 本地定义避免反向依赖 taskManager/plugin 包(与 resource/merge_service.go 的本地接口同模式)。
type EventEmitter interface {
	Emit(eventName string, data ...any) bool
}

// changeSource 语义变更来源：live=运行时实时事件；offline=启动离线对账。
// 自动修复仅对 live 生效（决策2）：离线批量高发诱因是环境异常（挂载断开/云盘占位/杀软隔离），
// 自动处理会造成无感知批量失效
type changeSource int

const (
	changeSourceLive changeSource = iota
	changeSourceOffline
)

// Service 工作目录监控编排服务。
// 持有平台依赖集合(Deps)，编排实时事件源/关联/通知/修复。store 域与 backup 域分立关联
// (Correlator / backupWatcher)，共用事件源、确认流与修复队列
type Service struct {
	deps          *Deps
	correlator    *Correlator    // store 域关联层（Fingerprinter + StoreReader 就绪时启用，否则 nil 降级）
	backupWatcher *backupWatcher // backup 域关联层（BackupReader 就绪时启用，否则 nil 降级）
	repair        *RepairManager // 修复层（StoreRepairer/BackupRepairer 就绪时启用，否则 nil 仅通知）
	workDirGetter func() string
	emitter       func() EventEmitter // 闭包延迟读取，避开初始化时序(SetEventEmitter 之前)

	initialWorkDir string
	liveCancel     context.CancelFunc
	liveDone       chan struct{}

	stopOnce sync.Once
	stopCh   chan struct{}
}

// NewService 创建监控服务。
// workDirGetter/emitter 均为闭包延迟读取，构造期其底层依赖未就绪也无妨。
// correlator 在 Fingerprinter + StoreReader 都就绪时构造；backupWatcher 在 BackupReader 就绪时构造；
// repair 在 StoreRepairer 就绪时构造。
func NewService(deps *Deps, workDirGetter func() string, emitter func() EventEmitter) *Service {
	s := &Service{
		deps:           deps,
		workDirGetter:  workDirGetter,
		emitter:        emitter,
		initialWorkDir: workDirGetter(),
		stopCh:         make(chan struct{}),
	}
	if deps.Fingerprinter != nil && deps.StoreReader != nil {
		s.correlator = NewCorrelator(deps.Fingerprinter, deps.StoreReader, workDirGetter)
	}
	if deps.BackupReader != nil {
		s.backupWatcher = newBackupWatcher(deps.BackupReader, workDirGetter)
	}
	if deps.StoreRepairer != nil {
		s.repair = NewRepairManager(deps.StoreRepairer, deps.BackupRepairer, deps.BackupMissingConfirmer, workDirGetter)
		if deps.BackupFileRestorer != nil {
			s.repair.SetBackupFileRestorer(deps.BackupFileRestorer)
		}
	}
	return s
}

// ListPendingChanges 列出待修复变更（供前端展示确认列表）
func (s *Service) ListPendingChanges() []PendingChange {
	if s == nil || s.repair == nil {
		return nil
	}
	return s.repair.ListPending()
}

// ConfirmChange 用户确认修复动作（sync/restore/ack）
func (s *Service) ConfirmChange(ctx context.Context, id int64, action RepairAction) error {
	if s == nil || s.repair == nil {
		return fmt.Errorf("修复能力不可用")
	}
	return s.repair.Confirm(ctx, id, action)
}

// SetAutoRepairReader 注入自动修复设置读取器（app 装配闭包适配 settings.Service；nil 关闭自动修复）。
// 读取时点执行——用户运行时改开关/策略即时生效。repair 层不可用时自动修复无承载
func (s *Service) SetAutoRepairReader(reader func() AutoRepairConfig) {
	if s.repair != nil {
		s.repair.SetAutoRepairReader(reader)
	}
}

// Start 启动监控：离线对账(启动时一次性) + 实时事件源消费 + workDir 变更轮询。
// 实时事件源未注入(nil)时仅跳过事件消费，离线对账与 workDir 轮询仍执行。
// 工作目录未配置（空串）时整体不启动：路径层把空串相对化为进程工作目录而非资源库根，
// 以空串为基准的监控与对账不具资源库语义
func (s *Service) Start() {
	if s.workDirGetter() == "" {
		logger.Log.Infof("[fsmonitor] 工作目录未配置，文件监控与启动对账未启动")
		return
	}
	// 离线对账：检测软件未运行期间的变更（启动时一次性）
	if s.deps != nil && s.deps.Scanner != nil && s.correlator != nil {
		go s.runOfflineReconcile()
	}
	if s.deps != nil && s.deps.LiveSource != nil {
		s.startLive()
		logger.Log.Infof("[fsmonitor] 工作目录监控已启动: %s", s.initialWorkDir)
	} else {
		logger.Log.Warnf("[fsmonitor] 实时事件源未注入，运行时监控不可用")
	}
	go s.watchWorkDir()
}

// dedupKey 离线追溯变更去重键（D7）：USN 段与对账段可能对同一变更各报一次，按业务身份去重。
// domain 参与键——两域变更的 ID 空间互不相干，不区分会误撞
type dedupKey struct {
	domain   ChangeDomain
	kind     SemanticKind
	fromPath string
	toPath   string
	storeID  int64
}

func makeDedupKey(sc *SemanticChange) dedupKey {
	return dedupKey{domain: sc.Domain, kind: sc.Kind, fromPath: sc.FromPath, toPath: sc.ToPath, storeID: sc.StoreID}
}

// runOfflineReconcile 离线追溯：USN 精确补账（OfflineProvider 可用）+ 全量对账兜底（D2）。
// USN 段产出 []FileChange 经 Correlator 关联后 dispatch；对账段始终再跑，命中 USN 已报键则跳过（D7 去重），
// 补齐 USN 未覆盖项（游标失效/降级/历史遗留）。USN 失败（含游标失效 R3）→ 降级纯对账。
func (s *Service) runOfflineReconcile() {
	ctx := context.Background()
	reported := make(map[dedupKey]bool) // 已 dispatch 的变更键（USN 段填充，对账段查重）
	// dispatchNew 去重 dispatch：已报键跳过，否则记键 + dispatch。返回是否实际 dispatch（novel）。
	dispatchNew := func(sc *SemanticChange) bool {
		k := makeDedupKey(sc)
		if reported[k] {
			return false
		}
		reported[k] = true
		s.dispatchSemanticChange(ctx, sc, changeSourceOffline)
		return true
	}

	// 1. USN 精确追溯段（OfflineProvider 可用 + 关联层就绪）
	if s.deps != nil && s.deps.OfflineProvider != nil && s.correlator != nil {
		changes, _, err := s.deps.OfflineProvider.ChangesSince(ctx, nil)
		switch {
		case err != nil:
			logger.Log.Warnf("[fsmonitor] USN 离线追溯失败，降级全量对账: %v", err)
		default:
			var produced, novel, dedup int // 关联产出 / 新报 / 段内去重（同变更多次产出同一语义）
			for _, ch := range changes {
				if storeRegistry.InBackupDir(ch.Path) {
					// backup 域：仅 Remove 与 ChangeMove 有语义（Create 不消费）
					if s.backupWatcher == nil {
						continue
					}
					for _, sc := range s.backupWatcher.Process(ctx, ch) {
						produced++
						if dispatchNew(sc) {
							novel++
						} else {
							dedup++
						}
					}
					continue
				}
				sc := s.correlator.Process(ctx, ch)
				if sc == nil {
					continue
				}
				produced++
				if dispatchNew(sc) {
					novel++
				} else {
					dedup++
				}
			}
			logger.Log.Infof("[fsmonitor] USN 段完成：%d 条原始变更 → 关联产出 %d 条，新报 %d 条（段内去重 %d 条）",
				len(changes), produced, novel, dedup)
		}
	}

	// 2. 全量对账段（始终，D2 兜底；与 USN 去重）
	diff, err := s.deps.Scanner.Scan(ctx)
	if err != nil {
		logger.Log.Warnf("[fsmonitor] 离线对账失败: %v", err)
		return
	}
	if len(diff.Missing) == 0 && len(diff.Untracked) == 0 && len(diff.BackupMissing) == 0 {
		logger.Log.Infof("[fsmonitor] 离线对账完成：无变更（USN 已报 %d 条）", len(reported))
		return
	}
	// 全量查 DB 有效记录（带指纹），构建 Missing 记录的 ID→指纹映射用于配对
	dbRecords, _ := s.deps.StoreReader.ListValidComplete(ctx)
	fpByID := make(map[int64]string, len(dbRecords))
	for _, r := range dbRecords {
		fpByID[r.ID] = r.ContentFingerprint
	}
	// Untracked 现场算指纹 → 路径→指纹
	workDir := s.workDirGetter()
	untrackedFP := make(map[string]string, len(diff.Untracked))
	for _, u := range diff.Untracked {
		abs := joinWorkDir(workDir, u.FilePath)
		fp, err := s.deps.Fingerprinter.Fingerprint(ctx, abs)
		if err != nil {
			logger.Log.Warnf("[fsmonitor] 离线对账：算指纹失败 %s: %v", u.FilePath, err)
			continue
		}
		untrackedFP[u.FilePath] = fp.Digest
	}
	// 指纹配对：Missing 的 DB 指纹 == Untracked 的现场指纹 → Move（dispatch 前去重）
	var reconNovel, reconDedup int // 对账段新报 / 去重（命中 USN 段或段内已报）
	reconDispatch := func(sc *SemanticChange) {
		if dispatchNew(sc) {
			reconNovel++
		} else {
			reconDedup++
		}
	}
	usedUntracked := make(map[string]bool)
	for _, m := range diff.Missing {
		dbFP := fpByID[m.StoreID]
		if dbFP == "" {
			continue // Missing 记录无落库指纹，无法配对 → 留作 Delete
		}
		matched := ""
		for uPath, uFP := range untrackedFP {
			if usedUntracked[uPath] {
				continue
			}
			if uFP == dbFP {
				matched = uPath
				break
			}
		}
		if matched != "" {
			usedUntracked[matched] = true
			reconDispatch(&SemanticChange{
				Kind: SemanticMove, FromPath: m.FilePath, ToPath: matched, StoreID: m.StoreID, DetectedAt: now(),
			})
		} else {
			// 无配对 Untracked → 删除
			reconDispatch(&SemanticChange{
				Kind: SemanticDelete, FromPath: m.FilePath, StoreID: m.StoreID, DetectedAt: now(),
			})
		}
	}
	// 剩余未配对 Untracked → 外部新增
	for _, u := range diff.Untracked {
		if !usedUntracked[u.FilePath] {
			reconDispatch(&SemanticChange{
				Kind: SemanticUntracked, ToPath: u.FilePath, DetectedAt: now(),
			})
		}
	}
	// backup 段：清单行 × 磁盘比对（无指纹配对；孤儿文件不产出）
	for _, m := range diff.BackupMissing {
		reconDispatch(&SemanticChange{
			Domain: DomainBackup, Kind: SemanticDelete, FromPath: m.FilePath, BackupID: m.BackupID, DetectedAt: now(),
		})
	}
	logger.Log.Infof("[fsmonitor] 离线对账完成：Missing=%d Untracked=%d BackupMissing=%d（新报 %d 条，去重跳过 %d 条 USN/段内已报）",
		len(diff.Missing), len(diff.Untracked), len(diff.BackupMissing), reconNovel, reconDedup)
}

// dispatchSemanticChange 派发语义变更：live 变更在自动模式下按策略自动处理，否则入队待修复 + 通知前端。
// offline（启动离线对账）一律入队人工确认（决策2）；自动执行失败降级入队；事件带 autoHandled 供前端区分
func (s *Service) dispatchSemanticChange(ctx context.Context, sc *SemanticChange, source changeSource) {
	logger.Log.Infof("[fsmonitor] %s", formatSemanticChange(sc))
	pendingID := int64(0)
	autoHandled := false
	// 自动修复仅 live 生效；repair 层不可用时无自动处理（仅通知）
	if source == changeSourceLive && s.repair != nil {
		autoHandled = s.repair.AutoApply(ctx, sc)
	}
	if !autoHandled && s.repair != nil {
		pendingID = s.repair.Enqueue(sc)
	}
	if em := s.emitter(); em != nil {
		em.Emit("fsmonitor:change", map[string]any{
			"id":          pendingID,
			"domain":      int(sc.Domain),
			"kind":        int(sc.Kind),
			"fromPath":    sc.FromPath,
			"toPath":      sc.ToPath,
			"storeId":     sc.StoreID,
			"backupId":    sc.BackupID,
			"autoHandled": autoHandled,
		})
	}
}

// now 当前毫秒时间戳（集中导入点，便于测试替换）
func now() int64 {
	return time.Now().UnixMilli()
}

// startLive 启动实时事件源与事件消费 goroutine。
func (s *Service) startLive() {
	ctx, cancel := context.WithCancel(context.Background())
	events, errs, err := s.deps.LiveSource.Start(ctx)
	if err != nil {
		logger.Log.Warnf("[fsmonitor] 启动实时事件源失败: %v", err)
		cancel()
		return
	}
	s.liveCancel = cancel
	s.liveDone = make(chan struct{})
	go func() {
		defer close(s.liveDone)
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					return
				}
				s.handleFileChange(ctx, ev)
			case err, ok := <-errs:
				if !ok {
					return
				}
				logger.Log.Warnf("[fsmonitor] 实时事件源错误，运行时监控降级: %v", err)
				return
			}
		}
	}()
}

// handleFileChange 处理一个原始文件变更：按路径域路由——backup 子树走 backup 域关联
// （仅 Remove 与 ChangeMove），store 白名单子树走 store 域关联，其余目录直接丢弃。
// 产物语义变更入队待修复 + 通知前端 + 日志
func (s *Service) handleFileChange(ctx context.Context, ev FileChange) {
	// backup 域路由：事件源路径命中备份根子树。Create 不消费（无指纹配对，
	// 外部文件落入 backup/ 不构成清单行变更）；watcher 未注入（能力降级）时丢弃
	if storeRegistry.InBackupDir(ev.Path) {
		if s.backupWatcher == nil {
			return
		}
		// 内部操作抑制：软件自身的 backup/ 文件操作（还原移出、清理删除）登记的路径，
		// 命中即丢弃，不进关联层。Move 事件两端任一命中都抑制
		if storeRegistry.IsSuppressed(ev.Path) {
			return
		}
		if ev.ToPath != "" && storeRegistry.IsSuppressed(ev.ToPath) {
			return
		}
		for _, sc := range s.backupWatcher.Process(ctx, ev) {
			s.dispatchSemanticChange(ctx, sc, changeSourceLive)
		}
		return
	}
	// store 域白名单过滤：仅关心 store/ 子树，log/ 等其他目录的事件直接丢弃
	// （与离线 USN 段的 emit 过滤同一口径；内部 MoveToBackup 写入 backup/ 的事件在 backup 域
	// 只剩 Create（源端 Remove 由 backup 模块自登记抑制），不报语义变更）
	if !storeRegistry.InScanDirs(ev.Path) && (ev.ToPath == "" || !storeRegistry.InScanDirs(ev.ToPath)) {
		return
	}
	// 改名旧名腿不进 store 域关联：store 域的改名检出走 Create(新名) 指纹配对产 Move，
	// 旧名腿若再产 Delete 会与 Move 双报告（Remove 先到、配对发生在 Create 后，去重窗口方向相反）
	if ev.Kind == ChangeRemove && ev.FromRename {
		return
	}
	// 内部操作抑制：软件自身的 store/ 写入登记的路径，命中即丢弃，不进关联层
	if storeRegistry.IsSuppressed(ev.Path) {
		return
	}
	if ev.ToPath != "" && storeRegistry.IsSuppressed(ev.ToPath) {
		return // Move 事件两端任一命中都抑制
	}
	// 关联层未就绪（Fingerprinter/StoreReader 缺失）：仅记录原始事件
	if s.correlator == nil {
		logger.Log.Debugf("[fsmonitor] 原始事件(关联降级): %+v", ev)
		return
	}
	sc := s.correlator.Process(ctx, ev)
	if sc == nil {
		return // 无需报告（如外部无关文件删除、去重跳过）
	}
	s.dispatchSemanticChange(ctx, sc, changeSourceLive)
}

// formatSemanticChange 语义变更的可读串（含移动前后路径对比；backup 域带清单行 ID）
func formatSemanticChange(sc *SemanticChange) string {
	if sc.Domain == DomainBackup {
		switch sc.Kind {
		case SemanticMove:
			return "备份文件移动/改名: " + sc.FromPath + " → " + sc.ToPath + " (backupID=" + strconv.FormatInt(sc.BackupID, 10) + ")"
		case SemanticDelete:
			return "备份文件缺失: " + sc.FromPath + " (backupID=" + strconv.FormatInt(sc.BackupID, 10) + ")"
		default:
			return "未知备份变更"
		}
	}
	switch sc.Kind {
	case SemanticMove:
		return formatMove(sc.FromPath, sc.ToPath, sc.StoreID)
	case SemanticDelete:
		return formatDelete(sc.FromPath, sc.StoreID)
	case SemanticUntracked:
		return formatUntracked(sc.ToPath)
	case SemanticDirMove:
		return "目录移动/改名: " + sc.FromPath + " → " + sc.ToPath + " (下级文件路径需批量同步)"
	default:
		return "未知变更"
	}
}

func formatMove(from, to string, storeID int64) string {
	return "文件移动/重命名: " + from + " → " + to + " (storeID=" + strconv.FormatInt(storeID, 10) + ")"
}
func formatDelete(path string, storeID int64) string {
	return "文件删除: " + path + " (storeID=" + strconv.FormatInt(storeID, 10) + ")"
}
func formatUntracked(path string) string {
	return "外部新增文件(未追踪): " + path
}

// watchWorkDir 周期检查 workDir 是否变更，变更则暂停监控并通知前端提示重启。
func (s *Service) watchWorkDir() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			current := s.workDirGetter()
			if current != "" && current != s.initialWorkDir {
				logger.Log.Infof("[fsmonitor] 工作目录变更 %s → %s，暂停监控等待重启", s.initialWorkDir, current)
				s.pauseForWorkDirChange()
				return
			}
		}
	}
}

// pauseForWorkDirChange 停止实时事件源并通知前端提示重启。
func (s *Service) pauseForWorkDirChange() {
	if s.liveCancel != nil {
		s.liveCancel()
		if s.liveDone != nil {
			<-s.liveDone
		}
		s.liveCancel = nil
	}
	if s.deps != nil && s.deps.LiveSource != nil {
		s.deps.LiveSource.Stop()
		s.deps.LiveSource = nil // 标记运行时监控下线
	}
	if em := s.emitter(); em != nil {
		em.Emit("fsmonitor:workdir-changed")
	}
}

// Stop 停止监控并释放资源。须在数据库关闭前调用。
func (s *Service) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
		if s.liveCancel != nil {
			s.liveCancel()
			if s.liveDone != nil {
				<-s.liveDone
			}
		}
		if s.deps != nil && s.deps.LiveSource != nil {
			s.deps.LiveSource.Stop()
		}
	})
}
