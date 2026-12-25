package backup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/settings"
	"github.com/library-squirrel/backend/storeRegistry"
	"github.com/library-squirrel/backend/util"

	"gorm.io/gorm"
)

// 独占落位编排：备份目标位置由本模块独占分配，同卷移动使用文件系统级禁止覆盖原语，
// 复制先独占创建暂存、落盘确认后禁止覆盖发布；目标被占用有限次换名重试，其他错误保留真实原因。
// 可能移走唯一副本的动作先落恢复账本（backup/recovery/），崩溃窗口由 recovery.go 的状态机收敛。

const (
	// recoveryDirName 恢复账本目录名（backup/ 根下；backup 域不消费 Create 事件，
	// 且账本路径无清单行、Remove 事件无命中不报告，故账本读写不引发缺失误报）
	recoveryDirName = "recovery"
	// tempFilePrefix 暂存文件名前缀（复制/跨卷路径独占创建，名字内嵌操作标识保证唯一）
	tempFilePrefix = "~bktmp-"
	// journalFileExt / journalTmpExt 恢复账本文件扩展名与写临时扩展名
	journalFileExt = ".json"
	journalTmpExt  = ".tmp"
	// maxTargetNameRetries 目标被占用时的有限换名重试次数
	maxTargetNameRetries = 50
	// opIDMaxLen 操作标识最大长度（调用方提供时校验，防账本路径注入）
	opIDMaxLen = 100
)

// placementPhase 落位操作阶段（恢复账本 phase 字段；先于破坏性动作落账，逐段推进）
type placementPhase string

const (
	phasePlacePending        placementPhase = "place_pending"         // 破坏性动作尚未发生（同卷移动未尝试、暂存未创建）
	phaseStaged              placementPhase = "staged"                // 暂存副本已完整落盘（复制/跨卷路径）
	phasePublished           placementPhase = "published"             // 文件已以禁止覆盖方式发布到目标路径
	phaseRecordCommitted     placementPhase = "record_committed"      // 清单行已提交（待认领或随行清理）
	phaseSourceDeletePending placementPhase = "source_delete_pending" // 跨卷移动：清单已提交，源删除待核验完成
)

// 落位操作形态（恢复账本 kind 字段）
const (
	kindCopy = "copy"
	kindMove = "move"
)

// recoveryJournal 恢复账本：可能移走唯一副本前持久化的恢复信息。
// 源身份（大小/修改时间）证明源路径上的文件确为原文件；暂存身份记录复制产物的
// 实际大小与修改时间，目标路径上的文件按「暂存身份优先、同卷移动回退源身份」核验——
// 复制/跨卷发布的文件时间戳是暂存文件的，与源身份必然不同，不能以源身份核验目标。
// 内容摘要仅在复制路径随复制计算（同卷移动无复制过程，不做全量读取）
type recoveryJournal struct {
	OpID                string `json:"opId"`
	Kind                string `json:"kind"`
	Phase               string `json:"phase"`
	SourcePath          string `json:"sourcePath"`
	TargetPath          string `json:"targetPath"`
	TempPath            string `json:"tempPath,omitempty"`
	Workdir             string `json:"workdir"`
	ManifestID          int64  `json:"manifestId"`
	CrossVolume         bool   `json:"crossVolume,omitempty"`
	SizeBytes           int64  `json:"sizeBytes"`
	MtimeUnixNano       int64  `json:"mtimeUnixNano"`
	StagedSizeBytes     int64  `json:"stagedSizeBytes,omitempty"`
	StagedMtimeUnixNano int64  `json:"stagedMtimeUnixNano,omitempty"`
	SHA256              string `json:"sha256,omitempty"`
	CreateTime          int64  `json:"createTime"`
}

// validateOperationID 校验操作标识：仅允许文件名安全字符，防账本路径注入
func validateOperationID(opID string) error {
	if opID == "" || len(opID) > opIDMaxLen {
		return fmt.Errorf("备份操作标识为空或超长: %q", opID)
	}
	for _, r := range opID {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return fmt.Errorf("备份操作标识含非法字符: %q", opID)
		}
	}
	if strings.Contains(opID, "..") {
		return fmt.Errorf("备份操作标识含相对路径片段: %q", opID)
	}
	return nil
}

// newOperationID 生成本模块内部操作标识（毫秒时间戳 + 随机段，文件名安全）
func newOperationID() string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return fmt.Sprintf("%d-%s", time.Now().UnixMilli(), hex.EncodeToString(buf))
}

// randomHex 生成 n 字节的随机十六进制串（候选名后缀去重用）
func randomHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// recoveryDirAbs 恢复账本目录绝对路径
func recoveryDirAbs(workDir string) string {
	return filepath.Join(workDir, BackupRootDirName, recoveryDirName)
}

// journalPath 恢复账本文件绝对路径
func journalPath(workDir, opID string) string {
	return filepath.Join(recoveryDirAbs(workDir), opID+journalFileExt)
}

// loadJournal 读取恢复账本；账本不存在返回 (nil, nil)
func loadJournal(workDir, opID string) (*recoveryJournal, error) {
	data, err := os.ReadFile(journalPath(workDir, opID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取恢复账本失败: %w", err)
	}
	var j recoveryJournal
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("解析恢复账本失败: %w", err)
	}
	return &j, nil
}

// writeJournal 持久化恢复账本：写临时文件并 Sync 落盘后原子改名就位，
// 保证「先账本后破坏性动作」的承诺在进程任意时刻崩溃下不落空
func writeJournal(workDir string, j *recoveryJournal) error {
	dir := recoveryDirAbs(workDir)
	if err := util.CreateDirIfNotExists(dir); err != nil {
		return fmt.Errorf("创建恢复账本目录失败: %w", err)
	}
	data, err := json.Marshal(j)
	if err != nil {
		return fmt.Errorf("序列化恢复账本失败: %w", err)
	}
	tmpPath := filepath.Join(dir, "."+j.OpID+journalFileExt+journalTmpExt)
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("创建恢复账本临时文件失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("写入恢复账本失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("落盘恢复账本失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭恢复账本临时文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, journalPath(workDir, j.OpID)); err != nil {
		return fmt.Errorf("恢复账本就位失败: %w", err)
	}
	return nil
}

// deleteJournal 撤除恢复账本（不存在视为已撤）
func deleteJournal(workDir, opID string) error {
	err := os.Remove(journalPath(workDir, opID))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("撤除恢复账本失败: %w", err)
	}
	return nil
}

// listJournals 列出当前全部恢复账本（损坏账本告警跳过，不阻断其余账本收敛）
func listJournals(workDir string) ([]*recoveryJournal, error) {
	entries, err := os.ReadDir(recoveryDirAbs(workDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取恢复账本目录失败: %w", err)
	}
	journals := make([]*recoveryJournal, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), journalFileExt) || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		opID := strings.TrimSuffix(entry.Name(), journalFileExt)
		j, err := loadJournal(workDir, opID)
		if err != nil {
			logger.Log.Warnw("恢复账本解析失败（保留文件，跳过收敛）", "file", entry.Name(), "error", err)
			continue
		}
		if j == nil {
			continue
		}
		journals = append(journals, j)
	}
	return journals, nil
}

// backupRelativeDir 备份日期目录（workDir 相对正斜杠路径，relPath 域）
func backupRelativeDir(now time.Time) string {
	return path.Join(
		BackupRootDirName,
		fmt.Sprintf("%04d", now.Year()),
		fmt.Sprintf("%02d", now.Month()),
		fmt.Sprintf("%02d", now.Day()),
	)
}

// nextCandidateFileName 生成下一候选文件名：原名（保留扩展名）+ 时间戳与随机段后缀，
// 候选名的唯一性由禁止覆盖发布兜底（同毫秒同名并发时占用方胜出、后到者换名）
func nextCandidateFileName(baseName string) string {
	suffix := fmt.Sprintf("_%d-%s", util.GetCurrentTimestamp(), randomHex(4))
	return addSuffix(baseName, suffix)
}

// fileExistsAt 路径上存在文件（目录亦真）
func fileExistsAt(absPath string) bool {
	_, err := os.Stat(absPath)
	return err == nil
}

// sourceIdentityMatches 核验路径上文件与账本源身份一致（大小 + 修改时间）。
// 同卷移动（rename 类原语）原样保留二者，一致即强证据；不一致或无法读取返回 false
func sourceIdentityMatches(j *recoveryJournal, absPath string) bool {
	info, err := os.Stat(absPath)
	if err != nil {
		return false
	}
	return info.Size() == j.SizeBytes && info.ModTime().UnixNano() == j.MtimeUnixNano
}

// placedIdentityMatches 核验目标路径上文件与账本落位身份一致：
// 记录过暂存身份（复制/跨卷路径）按暂存身份核验，否则（同卷移动）回退源身份
func placedIdentityMatches(j *recoveryJournal, absPath string) bool {
	info, err := os.Stat(absPath)
	if err != nil {
		return false
	}
	if j.StagedSizeBytes != 0 || j.StagedMtimeUnixNano != 0 {
		return info.Size() == j.StagedSizeBytes && info.ModTime().UnixNano() == j.StagedMtimeUnixNano
	}
	return info.Size() == j.SizeBytes && info.ModTime().UnixNano() == j.MtimeUnixNano
}

// recordStagedIdentity 记录暂存副本的实际身份（落账于 staged 阶段）
func recordStagedIdentity(j *recoveryJournal, tempPath string) {
	if info, err := os.Stat(tempPath); err == nil {
		j.StagedSizeBytes = info.Size()
		j.StagedMtimeUnixNano = info.ModTime().UnixNano()
	}
}

// fileHashSHA256 流式计算文件内容摘要（恢复时核验「源文件确为原文件」用）
func fileHashSHA256(absPath string) (string, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyToExclusiveTemp 独占创建暂存文件并复制源内容，边复制边算摘要，写满后 Sync 确认落盘。
// 暂存名须带操作标识保证唯一；返回内容摘要
func copyToExclusiveTemp(sourcePath, tempPath string) (string, error) {
	src, err := os.Open(sourcePath)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dst, err := os.OpenFile(tempPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(dst, h), src)
	syncErr := dst.Sync()
	closeErr := dst.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if syncErr != nil {
		return "", syncErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// relSlashPath 绝对路径转 workDir 相对正斜杠路径（relPath 域；逃逸时报错）
func relSlashPath(workDir, absPath string) (string, error) {
	rel, err := filepath.Rel(workDir, absPath)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

// targetRelDir 目标绝对路径的 workDir 相对正斜杠目录（清单占用键查询用；
// 逃逸时返回空串——占用查询按空目录跳过匹配，换名不受阻）
func targetRelDir(workDir, targetAbs string) string {
	rel, err := filepath.Rel(workDir, filepath.Dir(targetAbs))
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

// samePathString 路径字符串同指判定（Windows 文件系统大小写不敏感）
func samePathString(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// createBackupRow 建保管清单行（file_path 存 relPath 域正斜杠相对路径；
// 规范化键与路径唯一索引共用同一规范化函数——写入侧键列维护点）
func (s *Service) createBackupRow(ctx context.Context, fileName, relPath, workDir string) (*entity.Backup, error) {
	row := entity.NewBackup()
	row.FileName = sql.NullString{String: fileName, Valid: true}
	row.FilePath = sql.NullString{String: relPath, Valid: true}
	row.Workdir = sql.NullString{String: workDir, Valid: true}
	if workDir != "" && relPath != "" {
		row.WorkdirKey = sql.NullString{String: entity.NormalizeBackupWorkdirKey(workDir), Valid: true}
		row.FilePathKey = sql.NullString{String: entity.NormalizeBackupRelPathKey(relPath), Valid: true}
	}
	if err := s.repo.Create(ctx, row); err != nil {
		return nil, err
	}
	return row, nil
}

// manifestPathOccupied 规范化路径键上已有清单行占用——缺文件但旧清单仍在的路径同样占用
// （新备份避开该路径，防止覆盖语义上仍有效的旧清单行）。键列 NULL 的行不参与判定
// （键列完备性由启动迁移回填保证）
func (s *Service) manifestPathOccupied(ctx context.Context, workDir, relPath string) bool {
	workdirKey := entity.NormalizeBackupWorkdirKey(workDir)
	if workdirKey == "" || relPath == "" {
		return false
	}
	rows, err := s.repo.ListByKey(ctx, workdirKey, entity.NormalizeBackupRelPathKey(relPath))
	if err != nil {
		// 查询失败保守视为占用（换名重试无害）；记录诊断日志
		logger.Log.Warnw("备份路径清单占用查询失败（按占用处理）", "relPath", relPath, "error", err)
		return true
	}
	return len(rows) > 0
}

// nextManifestFreeName 生成下一个既无文件系统占用（由禁止覆盖原语兜底）也无清单占用的
// 候选名（保留扩展名 + 时间戳与随机段后缀，循环避开清单占用键）
func (s *Service) nextManifestFreeName(ctx context.Context, workDir, relDir, baseName string) string {
	name := nextCandidateFileName(baseName)
	for attempt := 0; attempt < maxTargetNameRetries && s.manifestPathOccupied(ctx, workDir, path.Join(relDir, name)); attempt++ {
		name = nextCandidateFileName(baseName)
	}
	return name
}

// kindOf 落位形态常量
func kindOf(copyKind bool) string {
	if copyKind {
		return kindCopy
	}
	return kindMove
}

// lockSourceForPlacement 取源文件的落位互斥（库根内源文件）；返回释放函数（永不为 nil）。
// 库根外源文件（相对化逃逸）跳过加锁——其身份无法表达为 relPath 锁键，落位竞争由
// 禁止覆盖原语与占用消解兜底
func (s *Service) lockSourceForPlacement(ctx context.Context, workDir, sourcePath string) (func(), error) {
	if s.mutationLocker == nil {
		return func() {}, nil
	}
	rel, err := filepath.Rel(workDir, sourcePath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return func() {}, nil
	}
	guard, err := s.mutationLocker.Acquire(ctx, resourceMutation.FileLockKey(workDir, filepath.ToSlash(rel)))
	if err != nil {
		return nil, fmt.Errorf("备份落位等待同源互斥失败: %w", err)
	}
	return guard.Release, nil
}

// placeStoreFile 备份收存汇口：copyKind=true 复制保留源文件，false 移动（唯一副本转移）。
// opID 为操作标识（调用方提供用于重试认领，或内部生成）；claimable 表示调用方持有该标识、
// 完成后账本保留供同标识重入认领，内部标识则在完成返回后即时撤账本。
// sourceLocked=true 表示调用方已持有源文件的 resourceMutation 文件锁（业务链锁凭据显式
// 传递，本方法不再重复取锁——锁不可重入）。
// 返回的 row 与 err 可同时非空（跨卷移动源删除待核验：备份已建成，错误仅描述源删除待收敛）
func (s *Service) placeStoreFile(ctx context.Context, sourcePath string, opID string, copyKind bool, claimable bool, sourceLocked bool) (*entity.Backup, error) {
	// 备份目录与清单行 Workdir 都以已配置的库根为基准，未配置即拒绝
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "backup"); err != nil {
		return nil, err
	}
	if err := validateOperationID(opID); err != nil {
		return nil, err
	}
	workDir := s.getWorkDir()

	// 同源落位串行（阶段2 L 基础）：源文件在库根内时以共享互斥的文件锁串行化对同一
	// 源文件的并发落位——Windows MoveFileEx 无替换标志对同源同目标并发双成功（阶段1
	// 取证场景D），同源互斥是「同源移动仅消费一次」的既定主线（计划 §5.1）；锁等待
	// 期间不持任何数据库连接（本方法在锁后才触库）。库根外源文件（如插件安装包暂存）
	// 无 relPath 身份，不取锁，由禁止覆盖原语与占用消解兜底。锁不可重入：调用方已持有
	// 源文件锁的业务链（阶段3 软删链经 MoveToBackupSourceLocked 传入）跳过取锁；本方法内
	// 无嵌套落位，其余调用方按 作品锁 → 文件锁 顺序申请（阶段4/5 接入）
	releaseSourceLock := func() {}
	if !sourceLocked {
		var err error
		releaseSourceLock, err = s.lockSourceForPlacement(ctx, workDir, sourcePath)
		if err != nil {
			return nil, err
		}
	}
	defer releaseSourceLock()

	// 同操作标识重入：先按恢复状态机收敛既有账本，收敛为已提交即按认领返回既有清单行
	if existing, err := loadJournal(workDir, opID); err != nil {
		return nil, err
	} else if existing != nil {
		row, rolledBack, err := s.resumeJournalOperation(ctx, workDir, existing)
		if err != nil {
			return nil, err
		}
		if row != nil {
			return row, nil
		}
		if !rolledBack {
			return nil, fmt.Errorf("备份操作 %s 的先前现场未能收敛，待启动恢复处理", opID)
		}
		// 账本已收敛回源（先前操作干净回滚），以同一操作标识执行全新落位
	}

	// 移动形态重试（无操作标识的重试无法携带原标识）：源路径存在待删核验账本时
	// 收敛并认领既有清单行，避免同一源文件被重复备份
	if !copyKind {
		pending, err := s.findPendingSourceDeleteJournal(workDir, sourcePath)
		if err != nil {
			return nil, err
		}
		if pending != nil {
			row, _, err := s.resumeJournalOperation(ctx, workDir, pending)
			if err != nil {
				return nil, err
			}
			if row != nil {
				if !claimable {
					_ = deleteJournal(workDir, pending.OpID)
				}
				return row, nil
			}
			return nil, fmt.Errorf("源文件 %s 的上次备份现场未能收敛，待启动恢复处理", sourcePath)
		}
	}

	info, err := os.Stat(sourcePath)
	if err != nil || info.IsDir() {
		return nil, fmt.Errorf("备份失败，源文件不存在: %s", sourcePath)
	}

	now := time.Now()
	relativeDir := backupRelativeDir(now)
	absoluteDir := filepath.Join(workDir, relativeDir)
	if err := util.CreateDirIfNotExists(absoluteDir); err != nil {
		return nil, err
	}

	baseName := filepath.Base(sourcePath)
	// 初始目标名避开清单占用：缺文件但旧清单仍在的路径同样占用（该路径语义上仍是
	// 旧清单行的保管位），换名让位；文件系统占用由下方禁止覆盖原语兜底
	if s.manifestPathOccupied(ctx, workDir, path.Join(relativeDir, baseName)) {
		baseName = s.nextManifestFreeName(ctx, workDir, relativeDir, baseName)
	}
	j := &recoveryJournal{
		OpID:          opID,
		Kind:          kindOf(copyKind),
		Phase:         string(phasePlacePending),
		SourcePath:    sourcePath,
		TargetPath:    filepath.Join(absoluteDir, baseName),
		Workdir:       workDir,
		SizeBytes:     info.Size(),
		MtimeUnixNano: info.ModTime().UnixNano(),
		CreateTime:    util.GetCurrentTimestamp(),
	}
	// 暂存路径在落账时一并确定（复制与跨卷移动共用独占暂存流；名字内嵌操作标识保证唯一）
	j.TempPath = filepath.Join(absoluteDir, tempFilePrefix+opID+"-"+baseName)
	// 先账本后动作：唯一副本可能转移前恢复信息必须已在盘
	if err := writeJournal(workDir, j); err != nil {
		return nil, fmt.Errorf("备份失败，恢复账本写入出错: %w", err)
	}

	// 源文件移出扫描目录会触发旧路径 Remove 事件，操作点登记抑制
	if !copyKind {
		if rel, err := filepath.Rel(workDir, sourcePath); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			storeRegistry.Suppress(rel)
			defer storeRegistry.Release(rel)
		}
	}

	if copyKind {
		if err := s.placeByCopy(ctx, workDir, j); err != nil {
			return nil, err
		}
	} else {
		backupPlacementFault("before_move", j)
		consumed, err := s.placeByMove(ctx, workDir, j, baseName)
		if err != nil {
			return nil, err
		}
		backupPlacementFault("after_move_before_manifest", j)
		// 清单提交；同卷移动源已消费，清单失败须恢复原路径（补偿在 compensateRecordFailure）
		row, err := s.commitManifestRow(ctx, workDir, j, relativeDir, consumed)
		if err != nil {
			return nil, err
		}
		j.ManifestID = row.GetID()
		if j.CrossVolume {
			// 跨卷移动：清单已提交，核验后删除源文件；失败转入待核验账本并返回可诊断状态
			if err := s.deleteMovedSourceAfterCommit(workDir, j); err != nil {
				return row, err
			}
		}
		j.Phase = string(phaseRecordCommitted)
		if err := writeJournal(workDir, j); err != nil {
			logger.Log.Warnw("恢复账本阶段推进失败（清单已提交，账本待启动恢复收敛）", "opId", j.OpID, "error", err)
		}
		if !claimable {
			_ = deleteJournal(workDir, j.OpID)
		}
		return row, nil
	}

	// 复制形态：清单提交（源文件全程保留，清单失败清理已发布副本即干净失败）
	row, err := s.commitManifestRow(ctx, workDir, j, relativeDir, false)
	if err != nil {
		return nil, err
	}
	j.ManifestID = row.GetID()
	j.Phase = string(phaseRecordCommitted)
	if err := writeJournal(workDir, j); err != nil {
		logger.Log.Warnw("恢复账本阶段推进失败（清单已提交，账本待启动恢复收敛）", "opId", j.OpID, "error", err)
	}
	if !claimable {
		_ = deleteJournal(workDir, j.OpID)
	}
	return row, nil
}

// placeByCopy 复制落位：源文件全程不动。独占创建暂存 → Sync 落盘确认 → 禁止覆盖发布
func (s *Service) placeByCopy(ctx context.Context, workDir string, j *recoveryJournal) error {
	hash, err := copyToExclusiveTemp(j.SourcePath, j.TempPath)
	if err != nil {
		_ = os.Remove(j.TempPath)
		_ = deleteJournal(workDir, j.OpID)
		return fmt.Errorf("备份失败，复制暂存出错: %w", err)
	}
	j.Phase = string(phaseStaged)
	j.SHA256 = hash
	if err := writeJournal(workDir, j); err != nil {
		_ = os.Remove(j.TempPath)
		_ = deleteJournal(workDir, j.OpID)
		return fmt.Errorf("备份失败，恢复账本写入出错: %w", err)
	}
	return s.publishStaged(ctx, workDir, j)
}

// placeByMove 移动落位：先尝试同卷禁止覆盖移动（O(1) 且原子），报跨卷时转
// 「暂存复制 → 禁止覆盖发布」，源删除在清单提交后核验执行。
// 返回是否已消费源文件（同卷移动成功即消费；跨卷路径源保留至删源步骤）
func (s *Service) placeByMove(ctx context.Context, workDir string, j *recoveryJournal, baseName string) (bool, error) {
	for attempt := 0; attempt < maxTargetNameRetries; attempt++ {
		if ctx.Err() != nil {
			_ = deleteJournal(workDir, j.OpID)
			return false, fmt.Errorf("备份失败，上下文已取消: %w", ctx.Err())
		}
		err := moveNoReplace(j.SourcePath, j.TargetPath)
		if err == nil {
			j.Phase = string(phasePublished)
			if writeErr := writeJournal(workDir, j); writeErr != nil {
				logger.Log.Warnw("恢复账本阶段推进失败（移动已完成，待启动恢复收敛）", "opId", j.OpID, "error", writeErr)
			}
			return true, nil
		}
		if isTargetOccupiedErr(err) {
			// 换名候选同时避开清单占用键（随机段候选撞旧清单键的概率极低，仍按同一口径规避）
			nextName := s.nextManifestFreeName(ctx, workDir, targetRelDir(workDir, j.TargetPath), filepath.Base(j.TargetPath))
			j.TargetPath = filepath.Join(filepath.Dir(j.TargetPath), nextName)
			if writeErr := writeJournal(workDir, j); writeErr != nil {
				_ = deleteJournal(workDir, j.OpID)
				return false, fmt.Errorf("备份失败，恢复账本写入出错: %w", writeErr)
			}
			continue
		}
		if isCrossVolumeErr(err) {
			if err := s.placeByMoveCrossVolume(ctx, workDir, j); err != nil {
				return false, err
			}
			return false, nil
		}
		_ = deleteJournal(workDir, j.OpID)
		return false, fmt.Errorf("备份失败，移动文件出错: %w", err)
	}
	_ = deleteJournal(workDir, j.OpID)
	return false, fmt.Errorf("备份失败，目标名称冲突重试次数超限: %s", baseName)
}

// placeByMoveCrossVolume 跨卷移动前半程：暂存复制 → 禁止覆盖发布。
// 此阶段任何失败源文件仍在，清理现场即干净失败；源删除在清单提交后核验执行
func (s *Service) placeByMoveCrossVolume(ctx context.Context, workDir string, j *recoveryJournal) error {
	j.CrossVolume = true
	hash, err := copyToExclusiveTemp(j.SourcePath, j.TempPath)
	if err != nil {
		_ = os.Remove(j.TempPath)
		_ = deleteJournal(workDir, j.OpID)
		return fmt.Errorf("备份失败，跨卷复制暂存出错: %w", err)
	}
	j.Phase = string(phaseStaged)
	j.SHA256 = hash
	recordStagedIdentity(j, j.TempPath)
	if err := writeJournal(workDir, j); err != nil {
		_ = os.Remove(j.TempPath)
		_ = deleteJournal(workDir, j.OpID)
		return fmt.Errorf("备份失败，恢复账本写入出错: %w", err)
	}
	return s.publishStaged(ctx, workDir, j)
}

// publishStaged 将已落盘暂存以禁止覆盖方式发布到账本目标路径；
// 目标被占用时换名并更新账本，其他错误清理暂存与账本后保留真实原因
func (s *Service) publishStaged(ctx context.Context, workDir string, j *recoveryJournal) error {
	for attempt := 0; attempt < maxTargetNameRetries; attempt++ {
		if ctx.Err() != nil {
			_ = os.Remove(j.TempPath)
			_ = deleteJournal(workDir, j.OpID)
			return fmt.Errorf("备份失败，上下文已取消: %w", ctx.Err())
		}
		err := moveNoReplace(j.TempPath, j.TargetPath)
		if err == nil {
			j.Phase = string(phasePublished)
			j.TempPath = ""
			if writeErr := writeJournal(workDir, j); writeErr != nil {
				logger.Log.Warnw("恢复账本阶段推进失败（发布已完成，待启动恢复收敛）", "opId", j.OpID, "error", writeErr)
			}
			return nil
		}
		if isTargetOccupiedErr(err) {
			// 换名候选同时避开清单占用键（同 placeByMove 换名口径）
			nextName := s.nextManifestFreeName(ctx, workDir, targetRelDir(workDir, j.TargetPath), filepath.Base(j.TargetPath))
			j.TargetPath = filepath.Join(filepath.Dir(j.TargetPath), nextName)
			if writeErr := writeJournal(workDir, j); writeErr != nil {
				_ = os.Remove(j.TempPath)
				_ = deleteJournal(workDir, j.OpID)
				return fmt.Errorf("备份失败，恢复账本写入出错: %w", writeErr)
			}
			continue
		}
		_ = os.Remove(j.TempPath)
		_ = deleteJournal(workDir, j.OpID)
		return fmt.Errorf("备份失败，发布文件出错: %w", err)
	}
	_ = os.Remove(j.TempPath)
	_ = deleteJournal(workDir, j.OpID)
	return fmt.Errorf("备份失败，目标名称冲突重试次数超限: %s", filepath.Base(j.TargetPath))
}

// commitManifestRow 发布后建清单行，并对「确定的目标占用」做有界换名兜底（阶段2 L
// 基础防御，计划 §5.1：仅对确定的目标占用换名，真实磁盘/数据库错误按失败补偿）。
// 占用判定不以错误文本为准，以插入失败后的占用查询复核为准：键被其他清单行占用
// （清单占用预检与建行之间的 TOCTOU）→ 占用行文件在位 = 文件归属占用行（或同源并发
// 双成功的共享副本），唯一副本保留、本操作转失败补偿（补偿按占用分支干净失败）；
// 占用行文件缺失（陈旧行让位）且目标位文件经身份核验确为本操作所放 → 有界换名
// 重发布+重试建行，本操作保留成功语义。非占用（真实磁盘/数据库错误）→ 直接失败补偿，
// 不做无界重试
func (s *Service) commitManifestRow(ctx context.Context, workDir string, j *recoveryJournal, relativeDir string, consumedSource bool) (*entity.Backup, error) {
	var cause error
	for attempt := 0; attempt < maxTargetNameRetries; attempt++ {
		if ctx.Err() != nil {
			cause = ctx.Err()
			break
		}
		relPath := path.Join(relativeDir, filepath.Base(j.TargetPath))
		row, err := s.createBackupRow(ctx, filepath.Base(j.TargetPath), relPath, workDir)
		if err == nil {
			return row, nil
		}
		cause = err
		if !s.manifestPathOccupied(ctx, workDir, relPath) {
			// 非占用（真实磁盘/数据库错误）→ 按失败补偿，不做换名重试（真实失败不被无界重试掩盖）
			break
		}
		// 确定的目标占用（TOCTOU）：按占用行文件在位与否与目标位归属判定能否换名。
		// 换名兜底以同源互斥已装配为前提（s.mutationLocker != nil）——同源双成功形态下
		// 目标位文件与本操作同源同身份，无法凭身份消歧归属，未装配互斥时退回补偿占用
		// 分支干净失败（不换名）
		if s.mutationLocker == nil || !s.occupationResolvableByRename(ctx, workDir, j) {
			break
		}
		nextName := s.nextManifestFreeName(ctx, workDir, relativeDir, filepath.Base(j.TargetPath))
		newTarget := filepath.Join(filepath.Dir(j.TargetPath), nextName)
		if moveErr := moveNoReplace(j.TargetPath, newTarget); moveErr != nil {
			if isTargetOccupiedErr(moveErr) {
				continue // 新候选位被并发抢占：循环重取（占用上限由 maxTargetNameRetries 把守）
			}
			cause = fmt.Errorf("占用换名移动失败: %w", moveErr)
			break
		}
		j.TargetPath = newTarget
		if writeErr := writeJournal(workDir, j); writeErr != nil {
			logger.Log.Warnw("恢复账本目标推进失败（文件已就位，待启动恢复收敛）", "opId", j.OpID, "error", writeErr)
		}
	}
	if cause == nil {
		cause = fmt.Errorf("清单占用换名重试次数超限: %s", filepath.Base(j.TargetPath))
	}
	return nil, s.compensateRecordFailure(ctx, workDir, j, consumedSource, cause)
}

// occupationResolvableByRename 判定确定的清单占用能否以换名兜底（调用前提：同源互斥
// 已装配——否则同源双成功共享副本无法凭身份消歧，一律不换名）。逐占用行核验：
// 占用位文件在位且身份与本操作不符 = 他人文件，不换名；占用位文件在位且身份核验即
// 本操作所放 = 占用行为陈旧行（其保管文件已让位，本操作文件经禁止覆盖原语合法落位
// 于该路径），换名让位不破坏任何在位文件。查询失败保守判定不可换名（转失败补偿按
// 占用分支干净失败）
func (s *Service) occupationResolvableByRename(ctx context.Context, workDir string, j *recoveryJournal) bool {
	rel, relErr := relSlashPath(workDir, j.TargetPath)
	if relErr != nil {
		return false
	}
	workdirKey := entity.NormalizeBackupWorkdirKey(workDir)
	if workdirKey == "" {
		return false
	}
	rows, err := s.repo.ListByKey(ctx, workdirKey, entity.NormalizeBackupRelPathKey(rel))
	if err != nil {
		logger.Log.Warnw("清单占用归属查询失败（按不可换名处理）", "relPath", rel, "error", err)
		return false
	}
	for _, row := range rows {
		if row.FilePath.Valid && row.FilePath.String != "" {
			p := s.GetBackupPath(row)
			if fileExistsAt(p) && !placedIdentityMatches(j, p) {
				return false
			}
		}
	}
	return placedIdentityMatches(j, j.TargetPath)
}

// compensateRecordFailure 清单写入失败的补偿：复制/跨卷（源仍在）清理已发布副本即干净失败；
// 同卷移动（源已消费）回移前核验目标位文件归属（阶段2 L 基础防御——阶段1取证缺陷机制：
// 败者补偿回移共享目标位上胜者的备份文件，胜者清单行悬空、备份副本实际丢失）：
// ① 目标键已被其他清单行占用 → 文件归属既有清单行，唯一副本保留、账本撤除、干净失败
// （账本不保留——恢复流程按目标路径找回清单行会误认领他人清单行）；
// ② 目标位文件身份核验不过（非本操作所放）→ 不回移他人文件，保留待决账本由启动恢复收敛；
// ③ 归属核验通过 → 禁止覆盖回移原路径，原路径被占用或回移失败则保留已移动文件与账本待恢复
func (s *Service) compensateRecordFailure(ctx context.Context, workDir string, j *recoveryJournal, consumedSource bool, cause error) error {
	if !consumedSource {
		_ = os.Remove(j.TargetPath)
		if j.TempPath != "" {
			_ = os.Remove(j.TempPath)
		}
		_ = deleteJournal(workDir, j.OpID)
		return fmt.Errorf("备份失败，清单写入出错（已发布副本已清理，源文件保留）: %w", cause)
	}
	// ① 目标键被其他清单行占用：文件归属既有清单行，唯一副本保留
	if rel, relErr := relSlashPath(workDir, j.TargetPath); relErr == nil && s.manifestPathOccupied(ctx, workDir, rel) {
		_ = deleteJournal(workDir, j.OpID)
		return fmt.Errorf("备份失败，清单写入出错（目标保管位已被其他清单行占用，备份文件归属既有清单行，唯一副本保留）: %w", cause)
	}
	// ② 目标位文件身份核验不过：非本操作所放，不回移，保留待决现场（恢复流程对身份
	// 不符同样保留待决，不猜测处置）
	if !placedIdentityMatches(j, j.TargetPath) {
		return fmt.Errorf("备份失败，清单写入出错且目标位文件身份核验未通过（非本操作所放），文件保留于 %s 待恢复流程收敛: %w", j.TargetPath, cause)
	}
	// ③ 原路径被占用（占用类错误）或恢复失败：保留已移动文件与账本，由启动恢复收敛
	// （恢复受阻时源父目录可能已被清理，补偿回源前先确保存在；恢复流程同）
	if err := util.CreateDirIfNotExists(filepath.Dir(j.SourcePath)); err == nil {
		release := s.suppressWithinWorkDir(j.SourcePath)
		errRestore := moveNoReplace(j.TargetPath, j.SourcePath)
		release()
		if errRestore == nil {
			_ = deleteJournal(workDir, j.OpID)
			return fmt.Errorf("备份失败，清单写入出错（文件已恢复原路径）: %w", cause)
		}
	}
	// 原路径被占用（占用类错误）或恢复失败：保留已移动文件与账本，由启动恢复收敛
	return fmt.Errorf("备份失败，清单写入出错且原路径恢复受阻，备份文件保留于 %s，待恢复流程收敛: %w", j.TargetPath, cause)
}

// deleteMovedSourceAfterCommit 跨卷移动清单提交后的删源步骤：先核验源文件仍是复制时的文件
// （身份 + 摘要），不符即停止删除并转入待核验账本，保留备份与现场
func (s *Service) deleteMovedSourceAfterCommit(workDir string, j *recoveryJournal) error {
	info, err := os.Stat(j.SourcePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		j.Phase = string(phaseSourceDeletePending)
		_ = writeJournal(workDir, j)
		return fmt.Errorf("备份已建但源文件状态无法核验，停止删除源文件: %w", err)
	}
	if info.Size() != j.SizeBytes || info.ModTime().UnixNano() != j.MtimeUnixNano {
		j.Phase = string(phaseSourceDeletePending)
		_ = writeJournal(workDir, j)
		return fmt.Errorf("备份已建但源文件在复制后发生变化，停止删除源文件，待恢复流程核验")
	}
	if j.SHA256 != "" {
		hash, hashErr := fileHashSHA256(j.SourcePath)
		if hashErr != nil || hash != j.SHA256 {
			j.Phase = string(phaseSourceDeletePending)
			_ = writeJournal(workDir, j)
			return fmt.Errorf("备份已建但源文件内容核验未通过，停止删除源文件: %v", hashErr)
		}
	}
	release := s.suppressWithinWorkDir(j.SourcePath)
	rmErr := s.removeSource(j.SourcePath)
	release()
	if rmErr != nil && !os.IsNotExist(rmErr) {
		j.Phase = string(phaseSourceDeletePending)
		_ = writeJournal(workDir, j)
		return fmt.Errorf("备份已建但源文件删除失败，备份与源文件均保留，重试或启动恢复将核验后完成: %w", rmErr)
	}
	return nil
}

// findPendingSourceDeleteJournal 按源路径查找「清单已提交、源删除待核验」的账本
func (s *Service) findPendingSourceDeleteJournal(workDir, sourcePath string) (*recoveryJournal, error) {
	journals, err := listJournals(workDir)
	if err != nil {
		return nil, err
	}
	for _, j := range journals {
		if j.Kind == kindMove && placementPhase(j.Phase) == phaseSourceDeletePending && samePathString(j.SourcePath, sourcePath) {
			return j, nil
		}
	}
	return nil, nil
}

// resumeJournalOperation 同操作标识重入：收敛既有账本后解读结果。
// 返回 row=既有清单行（可直接认领返回）；rolledBack=账本已收敛回源、可执行全新落位
func (s *Service) resumeJournalOperation(ctx context.Context, workDir string, j *recoveryJournal) (*entity.Backup, bool, error) {
	pending, err := s.resolveJournal(ctx, workDir, j)
	if err != nil {
		return nil, false, fmt.Errorf("备份操作 %s 的先前现场收敛失败: %w", j.OpID, err)
	}
	if pending {
		return nil, false, nil
	}
	fresh, err := loadJournal(workDir, j.OpID)
	if err != nil {
		return nil, false, err
	}
	if fresh == nil {
		return nil, true, nil
	}
	if placementPhase(fresh.Phase) == phaseRecordCommitted && fresh.ManifestID > 0 {
		row, err := s.repo.GetById(ctx, fresh.ManifestID)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, false, fmt.Errorf("认领备份 %d 失败: %w", fresh.ManifestID, err)
		}
		if err != nil || row == nil {
			// 清单行已不存在（随治理清理/确认删除）：账本收口，按全新落位继续
			_ = deleteJournal(workDir, fresh.OpID)
			return nil, true, nil
		}
		return row, false, nil
	}
	return nil, true, nil
}

// backupPlacementFault 在指定测试标记存在时终止移动进程，保留操作账本。
func backupPlacementFault(point string, j *recoveryJournal) {
	marker := os.Getenv("LIBSQ_TEST_BACKUP_FAULT_FILE")
	if marker == "" {
		return
	}
	value, err := os.ReadFile(marker)
	if err != nil || string(value) != point {
		return
	}
	logger.Log.Warnw("备份移动故障注入命中", "point", point, "opId", j.OpID, "source", j.SourcePath, "target", j.TargetPath)
	os.Exit(70)
}
