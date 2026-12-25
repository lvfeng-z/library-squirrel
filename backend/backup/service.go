package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/settings"
	"github.com/library-squirrel/backend/storeRegistry"
	"github.com/library-squirrel/backend/util"

	"gorm.io/gorm"
)

// BackupRootDirName 备份根目录名（单一源在 storeRegistry.BackupDirPath，本常量供模块内外引用）
const BackupRootDirName = storeRegistry.BackupDirPath

// 保管路径消费守卫错误（调用方按 errors.Is 分流；文案为用户可读原因）
var (
	// ErrAmbiguousBackupPath 多条清单行共享同一规范化保管路径（历史重复组，归属未核对）：
	// 拒绝删除/还原/路径解析等直接消费，文件与记录保全，待核对后处置
	ErrAmbiguousBackupPath = errors.New("备份路径由多条清单行共享（历史重复未核对），已拒绝操作以保全文件")
	// ErrBackupPathOccupied 目标保管路径已被其他清单行占用（路径同步/移动同步拒绝改写，
	// 不覆盖文件、不动其他记录）
	ErrBackupPathOccupied = errors.New("备份路径已被其他清单行占用，拒绝改写")
	// ErrRestoreTargetOccupied 复原移动的目标位置已被占用：禁止覆盖，两边文件保留
	ErrRestoreTargetOccupied = errors.New("复原目标位置已有文件，两边文件均保留，请人工核对")
)

// Repository 备份仓储接口（由 service 定义需要的数据库操作方法）
type Repository interface {
	// Create 新建备份清单行
	Create(ctx context.Context, backup *entity.Backup) error
	// GetById 根据ID获取
	GetById(ctx context.Context, id int64) (*entity.Backup, error)
	// Delete 删除备份清单行
	Delete(ctx context.Context, id int64) error
	// ListCreatedBefore 查询创建时间早于 beforeMs（毫秒）的清单行（治理正向无主候选扫描）
	ListCreatedBefore(ctx context.Context, beforeMs int64) ([]*entity.Backup, error)
	// ListAllIDs 全量投影清单行 ID（治理反向悬空判定的现存集）
	ListAllIDs(ctx context.Context) ([]int64, error)
	// CountAll 全量清单行计数（审计报告的总量预读）
	CountAll(ctx context.Context) (int64, error)
	// PageBackups 分页查询保管清单（create_time 倒序）；includeIDs/excludeIDs 为 ID 集过滤，nil=无该向过滤
	PageBackups(ctx context.Context, pageNumber, pageSize int, includeIDs []int64, excludeIDs []int64) (*model.Page[entity.Backup], error)
	// GetByFilePathInWorkDir 按保管路径精确查指定工作目录的清单行（无命中返回 nil）
	GetByFilePathInWorkDir(ctx context.Context, workDir string, filePath string) (*entity.Backup, error)
	// ListByKey 按规范化保管路径键查清单行（唯一索引键列匹配；键列未回填的行不命中——
	// 键列由迁移回填与写入侧维护保证完备）。占用检查、消费守卫与路径同步冲突判定共用
	ListByKey(ctx context.Context, workdirKey string, filePathKey string) ([]*entity.Backup, error)
	// ListByPathPrefixInWorkDir 按路径前缀查指定工作目录的清单行（目录前缀圈定受影响行）
	ListByPathPrefixInWorkDir(ctx context.Context, workDir string, prefix string) ([]*entity.Backup, error)
	// ListAllInWorkDir 全量查指定工作目录中保管路径有效的清单行（离线对账数据源）
	ListAllInWorkDir(ctx context.Context, workDir string) ([]*entity.Backup, error)
	// UpdateFilePath 更新清单行保管路径及其规范化键（移动同步；键由调用方按规范化函数算好传入）
	UpdateFilePath(ctx context.Context, id int64, filePath string, filePathKey string) error
	// NormalizeFilePaths 规范化 file_path 分隔符为正斜杠，返回修正行数（启动迁移：历史反斜杠行修正）
	NormalizeFilePaths(ctx context.Context) (int64, error)
}

// MutationLocker 资源变更共享互斥（消费方定义的窄接口，由 app.go 装配的
// resourceMutation.Mutex 实现——SERVICE_DEPENDENCY_VIA_INTERFACE）。
// 同源落位串行（阶段2 L 基础）依赖它；nil=未装配退化无锁，仅限测试与独立使用，
// 生产装配必须注入（见 SetMutationLocker 与 app.go 装配点）
type MutationLocker interface {
	Acquire(ctx context.Context, keys ...string) (*resourceMutation.Guard, error)
}

// Service 备份服务（纯文件仓库：移入保管/取回/清理，不感知备份来源）。
// 新备份文件的独占落位与中断恢复由本模块独家负责：调用方只提供源路径并消费结果，
// 禁止预检目标、拼备份文件名、加锁、占位、序列化任务或自行换名重试
type Service struct {
	repo          Repository
	workDirGetter func() string // 每次调用获取最新的 workDir（从设置管理器读取）
	// mutationLocker 资源变更共享互斥（app.go 装配注入）：源文件在库根内的落位以其
	// 文件锁串行化——Windows MoveFileEx 无替换标志对同源同目标并发双成功（阶段1取证
	// 场景D 2/2），同源互斥是同源移动仅消费一次的既定主线（计划 §5.1）
	mutationLocker MutationLocker
	// removeSourceFile 跨卷移动的源文件删除口（默认 os.Remove；唯一注入用途是
	// 测试模拟删除失败——文件被占用/只读时删除报错的真实形态）
	removeSource func(path string) error
}

// NewService 创建备份服务
func NewService(repo Repository, workDirGetter func() string) *Service {
	return &Service{repo: repo, workDirGetter: workDirGetter, removeSource: os.Remove}
}

// SetMutationLocker 注入资源变更共享互斥（app.go 装配调用；以 setter 形态注入是
// 因为既有 NewService 调用点分布于其他模块的既有测试，构造签名变更会溢出本阶段
// 涉及文件清单）。nil 退化无锁，仅限测试与独立使用
func (s *Service) SetMutationLocker(l MutationLocker) {
	s.mutationLocker = l
}

// getWorkDir 获取当前 workDir（每次从设置管理器读取最新值）
func (s *Service) getWorkDir() string {
	return s.workDirGetter()
}

// suppressWithinWorkDir 对 workDir 内的绝对路径登记 fsmonitor 操作抑制，返回释放函数。
// 本模块对 backup/ 域的文件操作（移出还原、删除清理）触发 Remove 事件，事件命中尚存的
// 清单行会误报为外部删除，故操作点登记。路径在 workDir 外（工作目录迁移前的旧行）或
// 相对路径逃逸时不登记——监控树外本就无事件。抑制键为 workDir 相对正斜杠路径
func (s *Service) suppressWithinWorkDir(absPath string) func() {
	workDir := s.getWorkDir()
	rel, err := filepath.Rel(workDir, absPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return func() {}
	}
	storeRegistry.Suppress(rel)
	return func() { storeRegistry.Release(rel) }
}

// CreateBackup 复制源文件到备份目录并建保管清单行（保留源文件；供安装包备份等需保留源的场景）。
// 落位由本模块独占完成：同名并发各自保留原始内容，预置目标不受影响
func (s *Service) CreateBackup(ctx context.Context, sourcePath string) (*entity.Backup, error) {
	return s.placeStoreFile(ctx, sourcePath, newOperationID(), true, false, false)
}

// CreateBackupWithOperation 带调用方操作标识的复制备份：调用方在发起前生成操作标识，
// 清单提交后调用方未拿到 ID（进程中断）时，可凭同一标识重试或经 ClaimBackupByOperation
// 认领同一备份，不会产生重复备份
func (s *Service) CreateBackupWithOperation(ctx context.Context, opID string, sourcePath string) (*entity.Backup, error) {
	return s.placeStoreFile(ctx, sourcePath, opID, true, true, false)
}

// MoveToBackup 移动源文件到备份目录并建保管清单行，返回清单行 ID
// （供 store 软删链：文件离开 store/ 移入 backup/，行内嵌 backup_id 引用本清单行）。
// 同卷移动使用文件系统级禁止覆盖操作，跨卷自动转暂存复制并在清单提交后核验删源
func (s *Service) MoveToBackup(ctx context.Context, absFilePath string) (int64, error) {
	backup, err := s.placeStoreFile(ctx, absFilePath, newOperationID(), false, false, false)
	if err != nil {
		return 0, err
	}
	return backup.GetID(), nil
}

// MoveToBackupWithOperation 带调用方操作标识的移动备份（幂等语义同 CreateBackupWithOperation）
func (s *Service) MoveToBackupWithOperation(ctx context.Context, opID string, absFilePath string) (int64, error) {
	backup, err := s.placeStoreFile(ctx, absFilePath, opID, false, true, false)
	if err != nil {
		return 0, err
	}
	return backup.GetID(), nil
}

// MoveToBackupSourceLocked 调用方已持有源文件锁的移动备份（带操作标识，幂等语义同
// MoveToBackupWithOperation）。锁凭据显式传递——共享互斥不可重入，业务链（软删等）持有
// resourceMutation.FileLockKey(workDir, rel(源路径)) 覆盖「读取到软删更新」全窗口时，
// 落位不再重复取同一把锁（重复申请会自我等待）。调用方契约：必须已持有上述文件锁，
// 且锁范围覆盖本调用的完整生命周期
func (s *Service) MoveToBackupSourceLocked(ctx context.Context, opID string, absFilePath string) (int64, error) {
	backup, err := s.placeStoreFile(ctx, absFilePath, opID, false, true, true)
	if err != nil {
		return 0, err
	}
	return backup.GetID(), nil
}

// GetById 根据ID获取备份清单行
func (s *Service) GetById(ctx context.Context, id int64) (*entity.Backup, error) {
	return s.repo.GetById(ctx, id)
}

// ListCreatedBefore 查询创建时间早于 beforeMs 的备份清单行
// （实现 backupGovernance.BackupCatalog：正向无主候选的扫描数据源）。
// 仍处于恢复中的清单行排除在候选之外——恢复未收敛前不受保留期清理
func (s *Service) ListCreatedBefore(ctx context.Context, beforeMs int64) ([]*entity.Backup, error) {
	rows, err := s.repo.ListCreatedBefore(ctx, beforeMs)
	if err != nil {
		return nil, err
	}
	recovering := s.pendingRecoveryManifestIDs()
	if len(recovering) == 0 || len(rows) == 0 {
		return rows, nil
	}
	recoveringSet := make(map[int64]struct{}, len(recovering))
	for _, id := range recovering {
		recoveringSet[id] = struct{}{}
	}
	filtered := make([]*entity.Backup, 0, len(rows))
	for _, row := range rows {
		if _, hit := recoveringSet[row.GetID()]; !hit {
			filtered = append(filtered, row)
		}
	}
	return filtered, nil
}

// ListAllIDs 全量投影备份清单行 ID（实现 backupGovernance.BackupCatalog：反向悬空判定的现存集）。
// 全量真值面，不排除恢复中的行——已写入业务引用的行不可被判定悬空清列
func (s *Service) ListAllIDs(ctx context.Context) ([]int64, error) {
	return s.repo.ListAllIDs(ctx)
}

// PageBackups 分页查询保管清单（实现 backupGovernance.BackupCatalog：备份管理面板的清单分页）。
// 引用态过滤由治理方折算成 ID 集传入，本方法只做纯 ID 集过滤与分页
func (s *Service) PageBackups(ctx context.Context, pageNumber, pageSize int, includeIDs []int64, excludeIDs []int64) (*model.Page[entity.Backup], error) {
	return s.repo.PageBackups(ctx, pageNumber, pageSize, includeIDs, excludeIDs)
}

// GetByFilePath 按保管路径精确查当前工作目录的清单行，无命中返回 nil。
// 供 fsmonitor backup 域：文件 Remove 事件按路径定位清单行。
// 工作目录过滤排除迁移前旧行（其文件不在当前监控树内，路径字符串可能撞车）
func (s *Service) GetByFilePath(ctx context.Context, filePath string) (*entity.Backup, error) {
	return s.repo.GetByFilePathInWorkDir(ctx, s.getWorkDir(), filePath)
}

// ListByPathPrefix 按路径前缀查当前工作目录的清单行（含多级下级）。
// 供 fsmonitor backup 域：目录 Remove 事件按前缀圈定受影响清单行
func (s *Service) ListByPathPrefix(ctx context.Context, prefix string) ([]*entity.Backup, error) {
	return s.repo.ListByPathPrefixInWorkDir(ctx, s.getWorkDir(), prefix)
}

// ListAllInWorkDir 全量查当前工作目录中保管路径有效的清单行。
// 供 fsmonitor backup 域离线对账：清单行 × 磁盘文件比对的数据源
func (s *Service) ListAllInWorkDir(ctx context.Context) ([]*entity.Backup, error) {
	return s.repo.ListAllInWorkDir(ctx, s.getWorkDir())
}

// UpdateFilePath 更新清单行保管路径（fsmonitor backup 域移动同步：行路径跟随文件新位置）。
// 目标规范化键已被其他清单行占用时拒绝（ErrBackupPathOccupied）——路径同步不得覆盖文件
// 或把其他记录改写出歧义；同步到本行自身的等价路径（大小写/分隔符变体）放行
func (s *Service) UpdateFilePath(ctx context.Context, id int64, newFilePath string) error {
	row, err := s.repo.GetById(ctx, id)
	if err != nil {
		return fmt.Errorf("查询备份 %d 失败: %w", id, err)
	}
	if row == nil {
		return nil
	}
	newKey := entity.NormalizeBackupRelPathKey(newFilePath)
	if err := s.ensureKeyFreeFor(ctx, row, newKey); err != nil {
		return err
	}
	return s.repo.UpdateFilePath(ctx, id, newFilePath, newKey)
}

// ensureKeyFreeFor 校验目标规范化键未被其他清单行占用（本行自身等价路径放行）。
// 行的规范化键无效（缺工作目录或路径异常）时跳过占用判定——此类行由审计报告为阻塞项
func (s *Service) ensureKeyFreeFor(ctx context.Context, row *entity.Backup, newKey string) error {
	if newKey == "" || !row.Workdir.Valid || entity.NormalizeBackupWorkdirKey(row.Workdir.String) == "" {
		return nil
	}
	others, err := s.repo.ListByKey(ctx, entity.NormalizeBackupWorkdirKey(row.Workdir.String), newKey)
	if err != nil {
		return fmt.Errorf("查询备份路径占用失败: %w", err)
	}
	for _, other := range others {
		if other.GetID() != row.GetID() {
			return fmt.Errorf("%w: 清单行 %d 已占用 %s", ErrBackupPathOccupied, other.GetID(), newKey)
		}
	}
	return nil
}

// ensureConsumable 消费守卫：该行与其他清单行共享同一物理保管路径（规范化键相同）时
// 拒绝消费（ErrAmbiguousBackupPath）——历史重复组归属未核对，删除/还原/预览一律拒绝，
// 文件与记录保全待核对。行的路径形态无效（空路径/异常形态）时跳过判定，由审计报告暴露。
// 唯一索引生效后新重复不可再产生，守卫覆盖存量阻塞库与索引安装前的窗口
func (s *Service) ensureConsumable(ctx context.Context, row *entity.Backup) error {
	if !row.Workdir.Valid || row.Workdir.String == "" || !row.FilePath.Valid {
		return nil
	}
	if entity.BackupFilePathAnomaly(row.FilePath.String) != "" {
		return nil
	}
	others, err := s.repo.ListByKey(ctx, entity.NormalizeBackupWorkdirKey(row.Workdir.String), entity.NormalizeBackupRelPathKey(row.FilePath.String))
	if err != nil {
		return fmt.Errorf("查询备份路径占用失败: %w", err)
	}
	if len(others) > 1 {
		ids := make([]int64, 0, len(others))
		for _, other := range others {
			ids = append(ids, other.GetID())
		}
		return fmt.Errorf("%w: 清单行 %v 共享路径 %s", ErrAmbiguousBackupPath, ids, row.FilePath.String)
	}
	return nil
}

// NormalizeFilePaths 规范化 file_path 分隔符为正斜杠（启动时调用一次；镜像 persistentStore 同名迁移）
func (s *Service) NormalizeFilePaths(ctx context.Context) (int64, error) {
	return s.repo.NormalizeFilePaths(ctx)
}

// GetBackupPath 获取备份文件的完整路径
func (s *Service) GetBackupPath(backup *entity.Backup) string {
	var workdir, filePath string
	if backup.Workdir.Valid {
		workdir = backup.Workdir.String
	}
	if backup.FilePath.Valid {
		filePath = backup.FilePath.String
	}
	return filepath.Join(workdir, filePath)
}

// ResolveBackupPathById 按清单行 ID 取备份文件绝对路径（消费守卫入口：歧义路径拒绝，
// 记录缺失/无保管位置返回空串）。供 /store/ 文件服务（软删记录按行内 backup_id 定位
// 备份文件）与插件重装（安装包按 BackupID 定位）——各消费入口统一经本方法判断
// 记录是否共享实际文件，模块内拒绝歧义路径
func (s *Service) ResolveBackupPathById(ctx context.Context, backupId int64) (string, error) {
	if backupId <= 0 {
		return "", nil
	}
	backup, err := s.repo.GetById(ctx, backupId)
	if err != nil || backup == nil {
		return "", err
	}
	if err := s.ensureConsumable(ctx, backup); err != nil {
		return "", err
	}
	return s.GetBackupPath(backup), nil
}

// RestoreBackupById 把清单行 ID 指向的备份文件还原到目标绝对路径（回收站复原与替换回滚
// 的统一还原入口）。消费守卫：歧义路径（历史重复组）拒绝还原，文件与记录保全。
// 目标落在 store/ 白名单内的 fsmonitor 操作抑制由调用方负责（抑制键为 workDir 相对路径）；
// 源端（backup/ 域）抑制在本方法内登记
func (s *Service) RestoreBackupById(ctx context.Context, id int64, targetAbs string) error {
	backup, err := s.repo.GetById(ctx, id)
	if err != nil {
		return fmt.Errorf("查询备份 %d 失败: %w", id, err)
	}
	if backup == nil {
		return fmt.Errorf("备份清单行 %d 不存在", id)
	}
	if err := s.ensureConsumable(ctx, backup); err != nil {
		return err
	}
	return s.RestoreFile(ctx, s.GetBackupPath(backup), targetAbs)
}

// RestoreBackupByIdIfTargetFree 把清单行备份文件复原到目标绝对路径，仅当目标位空闲：
// 目标已有文件（或复原窗口内被并发占用）即拒绝移动，两边文件保留返回 false——软删补偿
// 与启动恢复的复原纪律（计划 §6.2：不覆盖、不删除他方文件）。歧义路径拒绝。
// 源端（backup/ 域）抑制在本方法内登记；目标端 store/ 抑制由调用方登记
func (s *Service) RestoreBackupByIdIfTargetFree(ctx context.Context, id int64, targetAbs string) (bool, error) {
	backup, err := s.repo.GetById(ctx, id)
	if err != nil {
		return false, fmt.Errorf("查询备份 %d 失败: %w", id, err)
	}
	if backup == nil {
		return false, fmt.Errorf("备份清单行 %d 不存在", id)
	}
	if err := s.ensureConsumable(ctx, backup); err != nil {
		return false, err
	}
	if !backup.FilePath.Valid || backup.FilePath.String == "" {
		return false, fmt.Errorf("备份 %d 缺少保管位置，无法复原", id)
	}
	if fileExistsAt(targetAbs) {
		// 目标已有文件：拒绝移动（真实 Stat 错误按「占用」保守处理——两边文件保留优先）
		return false, nil
	}
	if err := util.CreateDirIfNotExists(filepath.Dir(targetAbs)); err != nil {
		return false, fmt.Errorf("复原失败，创建目标目录出错: %w", err)
	}
	fromAbs := s.GetBackupPath(backup)
	release := s.suppressWithinWorkDir(fromAbs)
	moveErr := moveNoReplace(fromAbs, targetAbs)
	release()
	if moveErr == nil {
		return true, nil
	}
	if isTargetOccupiedErr(moveErr) {
		// 目标位在 Stat 与移动之间被并发占用：两边文件保留
		return false, nil
	}
	return false, fmt.Errorf("复原移动失败: %w", moveErr)
}

// BackupFilePresentById 按清单行 ID 检查保管路径当前是否有文件（三态语义同
// BackupFilePresent；供操作恢复记录收口在补写引用前核验备份在位——不落指向缺失文件的死引用）
func (s *Service) BackupFilePresentById(ctx context.Context, id int64) (bool, error) {
	backup, err := s.repo.GetById(ctx, id)
	if err != nil {
		return false, fmt.Errorf("查询备份 %d 失败: %w", id, err)
	}
	if backup == nil {
		return false, fmt.Errorf("备份清单行 %d 不存在", id)
	}
	return s.BackupFilePresent(ctx, backup)
}

// RestoreBackupFile 文件监听「复原」的备份文件移回：把备份文件从当前位置（清单行记录
// 位置之外的新位置）移回清单行记录的保管位置。currentRelPath 为文件当前位置
// （workDir 相对正斜杠路径）；目标取清单行当前记录。禁止覆盖移动——目标被占用返回
// ErrRestoreTargetOccupied，两边文件保留；消费守卫拒绝歧义路径。两端登记操作抑制
// （复原触发的移动事件会同时命中本行旧路径与新位置）
func (s *Service) RestoreBackupFile(ctx context.Context, id int64, currentRelPath string) error {
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "backup"); err != nil {
		return err
	}
	backup, err := s.repo.GetById(ctx, id)
	if err != nil {
		return fmt.Errorf("查询备份 %d 失败: %w", id, err)
	}
	if backup == nil {
		return nil
	}
	if err := s.ensureConsumable(ctx, backup); err != nil {
		return err
	}
	if !backup.FilePath.Valid || backup.FilePath.String == "" {
		return fmt.Errorf("备份 %d 缺少保管位置，无法复原", id)
	}
	workDir := s.getWorkDir()
	fromAbs := filepath.Join(workDir, filepath.FromSlash(currentRelPath))
	toAbs := filepath.Join(workDir, filepath.FromSlash(backup.FilePath.String))
	if !util.FileExists(fromAbs) {
		return fmt.Errorf("复原失败，备份文件在当前位置不存在: %s", fromAbs)
	}
	// 确保目标目录存在（复原期间原目录可能已被外部删除）
	if err := util.CreateDirIfNotExists(filepath.Dir(toAbs)); err != nil {
		return fmt.Errorf("复原失败，创建目标目录出错: %w", err)
	}
	releaseFrom := s.suppressWithinWorkDir(fromAbs)
	defer releaseFrom()
	releaseTo := s.suppressWithinWorkDir(toAbs)
	defer releaseTo()
	if err := moveNoReplace(fromAbs, toAbs); err != nil {
		if isTargetOccupiedErr(err) {
			return fmt.Errorf("%w: 备份 %d 复原目标 %s 已被占用", ErrRestoreTargetOccupied, id, backup.FilePath.String)
		}
		return fmt.Errorf("复原失败，文件移回出错: %w", err)
	}
	return nil
}

// BackupFilePresent 检查清单行保管路径当前是否有文件，供缺失确认链核验误报。
// 三态返回：(true,nil)=在位；(false,nil)=确定缺失；(false,err)=无法核验——
// 清单行缺保管位置（历史空路径行）或 Stat 报出非缺失错误（权限/设备/路径非法）
// 时缺失与故障不可区分，调用方必须保留记录并按诊断错误处理
func (s *Service) BackupFilePresent(ctx context.Context, backup *entity.Backup) (bool, error) {
	if !backup.Workdir.Valid || !backup.FilePath.Valid || backup.Workdir.String == "" || backup.FilePath.String == "" {
		return false, fmt.Errorf("备份 %d 缺少保管位置，无法核验文件状态", backup.GetID())
	}
	_, err := os.Stat(s.GetBackupPath(backup))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("核验备份 %d 的文件状态失败: %w", backup.GetID(), err)
}

// DeleteBackup 删除备份的磁盘文件与清单行（文件缺失容忍；行不存在幂等成功——
// 并发删除/确认流重复条目确认时行可能已先被清）。真实删除失败（非文件缺失）
// 不删记录并返回错误：文件还在就删记录会使记录失真（RECORD_STATE_TRUTHFUL），
// 由调用方决定仅删记录（DeleteBackupRecord）或放弃。两阶段拆分见 DeleteBackupFile/DeleteBackupRecord
func (s *Service) DeleteBackup(ctx context.Context, id int64) error {
	if err := s.DeleteBackupFile(ctx, id); err != nil {
		return err
	}
	return s.DeleteBackupRecord(ctx, id)
}

// DeleteBackupFile 仅删除备份的磁盘文件（清单行不动）——文件缺失容忍，真实删除失败返回错误。
// 供删除流「先文件后记录」两阶段的 Phase A：文件删不动即中止（记录未动），由调用方决定
// 仅删记录或放弃
func (s *Service) DeleteBackupFile(ctx context.Context, id int64) error {
	backup, err := s.repo.GetById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("查询备份 %d 失败: %w", id, err)
	}
	if backup == nil {
		return nil
	}
	// 消费守卫：歧义路径（历史重复组）拒绝删除，文件保全待核对
	if err := s.ensureConsumable(ctx, backup); err != nil {
		return err
	}
	if absPath := s.GetBackupPath(backup); absPath != "" {
		// 文件先删、清单行后删的窗口内 Remove 事件会命中本行，登记抑制防误报
		release := s.suppressWithinWorkDir(absPath)
		err := os.Remove(absPath)
		release()
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("删除备份文件失败（记录已保留）: %w", err)
		}
	}
	return nil
}

// DeleteBackupRecord 仅删除备份清单行（不动磁盘文件）——用户对文件删除失败明确选择
// 「仅删记录」的降级路径（Phase B 记录侧）：文件被占用/只读保留在磁盘，记录不再指向它
// （与 DeleteBackup 的「文件缺失容忍」同属用户知情例外，缺省路径仍是不删记录）。
// 歧义路径（历史重复组）拒绝删行——共享路径的记录组归属未核对，删除单行会破坏组完整性
func (s *Service) DeleteBackupRecord(ctx context.Context, id int64) error {
	backup, err := s.repo.GetById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("查询备份 %d 失败: %w", id, err)
	}
	if backup == nil {
		return nil
	}
	if err := s.ensureConsumable(ctx, backup); err != nil {
		return err
	}
	return s.repo.Delete(ctx, id)
}

// RestoreFile 从备份路径还原文件到目标路径
// targetPath 为绝对路径（文件操作）；目标落在 store/ 白名单内时的 fsmonitor 操作抑制由调用方负责
// （抑制键为 workDir 相对路径，与绝对路径不同构，调用方编排时两者皆知）；
// 源端（backup/ 域）的抑制在本方法内登记——文件移出备份目录即触发 backup 域 Remove 事件，
// 此时清单行尚未被调用方删除，命中即误报为外部删除
func (s *Service) RestoreFile(ctx context.Context, backupPath string, targetPath string) error {
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "backup"); err != nil {
		return err
	}
	if !util.FileExists(backupPath) {
		return fmt.Errorf("还原失败，备份文件不存在: %s", backupPath)
	}
	releaseSource := s.suppressWithinWorkDir(backupPath)
	defer releaseSource()
	// 确保目标目录存在
	if err := util.CreateDirIfNotExists(filepath.Dir(targetPath)); err != nil {
		return fmt.Errorf("还原失败，创建目标目录出错: %w", err)
	}
	// 目标文件已存在时（如新下载的部分文件），先删除
	if util.FileExists(targetPath) {
		if err := os.Remove(targetPath); err != nil {
			return fmt.Errorf("还原失败，无法删除已存在的目标文件: %w", err)
		}
	}
	// 移动文件（同文件系统 O(1)）
	if err := os.Rename(backupPath, targetPath); err != nil {
		// 跨文件系统回退为复制
		logger.Log.Warnf("还原文件移动失败（回退为复制）: %v", err)
		if copyErr := util.CopyFile(backupPath, targetPath); copyErr != nil {
			return fmt.Errorf("还原失败，回退复制也失败: %w（原始移动错误: %v）", copyErr, err)
		}
		_ = os.Remove(backupPath)
	}
	return nil
}

// addSuffix 在文件名（不含扩展名）后添加后缀，保留扩展名
func addSuffix(filename string, suffix string) string {
	ext := filepath.Ext(filename)
	name := filename[:len(filename)-len(ext)]
	return name + suffix + ext
}

// BackupPathRowAudit 审计视图：清单行快照 + 文件实况（只读核对用，逐组记录
// 旧清单 ID、文件状态与内容校验值；引用方标注由装配方补齐——本模块不感知业务引用）
type BackupPathRowAudit struct {
	ManifestID   int64
	Workdir      string
	FilePath     string
	Anomaly      string // 路径无效形态描述（空路径/绝对形态/../上溯），正常为空串
	FilePresent  bool   // 保管路径当前是否有文件
	SizeBytes    int64
	SHA256       string   // 文件在位时计算的内容校验值，缺失/不可读为空串
	ReferencedBy []string // 引用方名清单（装配方经 BackupReferencer 枚举补齐）
}

// BackupPathGroupAudit 重复路径组：同规范化键下的多条清单行（归属未核对的历史重复组）
type BackupPathGroupAudit struct {
	WorkdirKey  string
	FilePathKey string
	Rows        []BackupPathRowAudit
}

// BackupPathAuditReport 保管路径审计报告（只读）：重复组与无效路径行。
// 唯一索引安装的阻塞面 = Duplicates；InvalidRows 不阻塞索引（键 NULL 或单键不撞唯一性）
// 但属核对清单的一部分
type BackupPathAuditReport struct {
	Duplicates  []BackupPathGroupAudit
	InvalidRows []BackupPathRowAudit
}

// AuditBackupPaths 只读审计全部清单行的保管路径：按规范化键分组找出共享同一物理路径
// 的重复组，逐组记录清单 ID、文件状态与内容校验值；无效路径行（空路径/绝对形态/../上溯）
// 单列。不改写任何记录、不触碰任何文件——历史重复组的归属核对与处置由用户主导，
// 禁止按最早/最新 ID 猜测归属或复制文件冒充多份
func (s *Service) AuditBackupPaths(ctx context.Context) (*BackupPathAuditReport, error) {
	total, err := s.repo.CountAll(ctx)
	if err != nil {
		return nil, err
	}
	report := &BackupPathAuditReport{Duplicates: []BackupPathGroupAudit{}, InvalidRows: []BackupPathRowAudit{}}
	if total == 0 {
		return report, nil
	}
	// 分页拉全量（治理面板同款分页面，大清单逐页取，避免一次性载入上限）
	groups := make(map[string]*BackupPathGroupAudit)
	for page := 1; page <= maxAuditPages; page++ {
		pageRows, err := s.repo.PageBackups(ctx, page, auditPageSize, nil, nil)
		if err != nil {
			return nil, err
		}
		for _, row := range pageRows.Data {
			audit := s.auditRow(ctx, row)
			if audit.Anomaly != "" {
				report.InvalidRows = append(report.InvalidRows, *audit)
				continue
			}
			key := entity.NormalizeBackupWorkdirKey(audit.Workdir) + "\x00" + entity.NormalizeBackupRelPathKey(audit.FilePath)
			g := groups[key]
			if g == nil {
				g = &BackupPathGroupAudit{WorkdirKey: entity.NormalizeBackupWorkdirKey(audit.Workdir), FilePathKey: entity.NormalizeBackupRelPathKey(audit.FilePath)}
				groups[key] = g
			}
			g.Rows = append(g.Rows, *audit)
		}
		if int64(page*auditPageSize) >= total {
			break
		}
	}
	for _, g := range groups {
		if len(g.Rows) > 1 {
			report.Duplicates = append(report.Duplicates, *g)
		}
	}
	return report, nil
}

const (
	auditPageSize = 500
	maxAuditPages = 1000
)

// auditRow 单行只读快照：Stat 文件在位 + 在位时流式算内容摘要（重复组罕见，逐行全量读取可接受）
func (s *Service) auditRow(ctx context.Context, row *entity.Backup) *BackupPathRowAudit {
	audit := &BackupPathRowAudit{ManifestID: row.GetID(), ReferencedBy: []string{}}
	if row.Workdir.Valid {
		audit.Workdir = row.Workdir.String
	}
	if row.FilePath.Valid {
		audit.FilePath = row.FilePath.String
	}
	audit.Anomaly = entity.BackupFilePathAnomaly(audit.FilePath)
	if audit.Workdir == "" || audit.Anomaly != "" {
		return audit
	}
	info, err := os.Stat(s.GetBackupPath(row))
	if err != nil {
		return audit
	}
	audit.FilePresent = true
	audit.SizeBytes = info.Size()
	if hash, hashErr := fileHashSHA256(s.GetBackupPath(row)); hashErr == nil {
		audit.SHA256 = hash
	}
	return audit
}
