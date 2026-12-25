package backup

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/util"

	"gorm.io/gorm"
)

// 独占落位与中断恢复测试：同名并发落位各保留原始内容、预置目标保持原样；
// 复制中断、源路径被新文件占用、清单提交后尚未写入业务引用三种重启恢复；
// 跨卷删源失败的核验重试；清单写入失败的各分支补偿。

// newPlacementTestEnv 内存库 + 真实 backup 服务 + 工作目录（源文件须落在工作目录内
// 才与备份目录同卷，移动形态才走同卷禁止覆盖原语）
func newPlacementTestEnv(t *testing.T) (*Service, string, *gorm.DB) {
	t.Helper()
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	if err := db.AutoMigrate(&entity.Backup{}); err != nil {
		t.Fatalf("迁移测试实体失败: %v", err)
	}
	workDir := t.TempDir()
	return NewService(NewRepository(db), func() string { return workDir }), workDir, db
}

// writeWorkFile 在工作目录内写文件，返回绝对路径
func writeWorkFile(t *testing.T, workDir, relPath, content string) string {
	t.Helper()
	abs := filepath.Join(workDir, relPath)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return abs
}

// readWorkFile 读文件内容并断言存在
func readWorkFile(t *testing.T, absPath string) string {
	t.Helper()
	data, err := os.ReadFile(absPath)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", absPath, err)
	}
	return string(data)
}

// statIdent 读取文件身份（大小 + 修改时间纳秒）
func statIdent(t *testing.T, absPath string) (int64, int64) {
	t.Helper()
	info, err := os.Stat(absPath)
	if err != nil {
		t.Fatalf("Stat %s 失败: %v", absPath, err)
	}
	return info.Size(), info.ModTime().UnixNano()
}

// craftJournal 写一条手工构造的恢复账本（模拟各类崩溃窗口的现场；mutate 内填齐
// 形态、阶段、路径与身份字段后落盘）
func craftJournal(t *testing.T, workDir string, mutate func(j *recoveryJournal)) *recoveryJournal {
	t.Helper()
	j := &recoveryJournal{
		OpID:       "cj-" + randomHex(6),
		CreateTime: util.GetCurrentTimestamp(),
	}
	mutate(j)
	if err := writeJournal(workDir, j); err != nil {
		t.Fatalf("构造恢复账本失败: %v", err)
	}
	return j
}

// loadJournalPhase 读取账本当前阶段（账本不存在返回空串）
func loadJournalPhase(t *testing.T, workDir, opID string) string {
	t.Helper()
	j, err := loadJournal(workDir, opID)
	if err != nil {
		t.Fatalf("读取恢复账本失败: %v", err)
	}
	if j == nil {
		return ""
	}
	return j.Phase
}

// TestMoveSameNameKeepsAllContents 多个同名移动各自保留原始内容：三条同基础名源文件
// 依次移动，落位路径互不相同、内容与各自源一致、源文件全部移除、完成后无残留账本
func TestMoveSameNameKeepsAllContents(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	contents := []string{"内容A", "内容B", "内容C"}
	paths := make([]string, 0, len(contents))
	ids := make([]int64, 0, len(contents))
	for i, c := range contents {
		src := writeWorkFile(t, workDir, path.Join("store", string(rune('a'+i)), "x.mp4"), c)
		id, err := svc.MoveToBackup(ctx, src)
		if err != nil {
			t.Fatalf("第 %d 个同名移动失败: %v", i+1, err)
		}
		row, err := svc.GetById(ctx, id)
		if err != nil || row == nil {
			t.Fatalf("清单行 %d 查询失败: %v", id, err)
		}
		abs := svc.GetBackupPath(row)
		for _, prev := range paths {
			if prev == abs {
				t.Fatalf("同名移动落位路径撞车: %s", abs)
			}
		}
		paths = append(paths, abs)
		if got := readWorkFile(t, abs); got != c {
			t.Fatalf("备份内容应为其源内容 %q，实际 %q", c, got)
		}
		if fileExistsAt(src) {
			t.Fatalf("移动后源文件应消失: %s", src)
		}
		ids = append(ids, id)
	}
	if journals, _ := listJournals(workDir); len(journals) != 0 {
		t.Fatalf("移动完成后不应残留恢复账本，实际 %d 条", len(journals))
	}
}

// TestCopyPreSeededTargetKeepsTarget 复制形态：预置目标保持原样，新备份以候选名落位，
// 源文件保留
func TestCopyPreSeededTargetKeepsTarget(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	relDir := backupRelativeDir(time.Now())
	preseeded := writeWorkFile(t, workDir, path.Join(relDir, "clip.png"), "pre")
	src := writeWorkFile(t, workDir, "incoming/clip.png", "new")

	row, err := svc.CreateBackup(ctx, src)
	if err != nil {
		t.Fatalf("复制备份失败: %v", err)
	}
	if row.FilePath.String == path.Join(relDir, "clip.png") {
		t.Fatalf("预置目标被覆盖: %s", row.FilePath.String)
	}
	if got := readWorkFile(t, preseeded); got != "pre" {
		t.Fatalf("预置目标应保持原样，实际 %q", got)
	}
	if got := readWorkFile(t, svc.GetBackupPath(row)); got != "new" {
		t.Fatalf("新备份内容应为源内容，实际 %q", got)
	}
	if got := readWorkFile(t, src); got != "new" {
		t.Fatalf("复制后源文件应保留，实际 %q", got)
	}
}

// TestMovePreSeededTargetKeepsTarget 移动形态：预置目标保持原样，源文件以候选名移入备份
func TestMovePreSeededTargetKeepsTarget(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	relDir := backupRelativeDir(time.Now())
	preseeded := writeWorkFile(t, workDir, path.Join(relDir, "mv.mp4"), "pre")
	src := writeWorkFile(t, workDir, path.Join("store", "mv.mp4"), "new")

	id, err := svc.MoveToBackup(ctx, src)
	if err != nil {
		t.Fatalf("移动备份失败: %v", err)
	}
	row, _ := svc.GetById(ctx, id)
	if row.FilePath.String == path.Join(relDir, "mv.mp4") {
		t.Fatalf("预置目标被覆盖: %s", row.FilePath.String)
	}
	if got := readWorkFile(t, preseeded); got != "pre" {
		t.Fatalf("预置目标应保持原样，实际 %q", got)
	}
	if got := readWorkFile(t, svc.GetBackupPath(row)); got != "new" {
		t.Fatalf("移动后的备份内容应为源内容，实际 %q", got)
	}
	if fileExistsAt(src) {
		t.Fatalf("移动后源文件应消失: %s", src)
	}
}

// TestMoveNoReplacePrimitive 禁止覆盖移动原语：目标被占用时报占用错误且两边文件
// 原样；目标空闲时整体完成
func TestMoveNoReplacePrimitive(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(a, []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("B"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := moveNoReplace(a, b)
	if err == nil {
		t.Fatal("目标被占用时禁止覆盖移动应失败")
	}
	if !isTargetOccupiedErr(err) {
		t.Fatalf("占用错误应被识别为占用类，实际 %v", err)
	}
	if isCrossVolumeErr(err) {
		t.Fatal("占用错误不应被识别为跨卷")
	}
	if got, _ := os.ReadFile(a); string(got) != "A" {
		t.Fatalf("占用失败后源文件应原样，实际 %q", got)
	}
	if got, _ := os.ReadFile(b); string(got) != "B" {
		t.Fatalf("占用失败后目标应原样，实际 %q", got)
	}

	if err := moveNoReplace(a, filepath.Join(dir, "c.txt")); err != nil {
		t.Fatalf("目标空闲时移动应成功: %v", err)
	}
	if fileExistsAt(a) {
		t.Fatal("移动后源应消失")
	}
}

// TestRecoveryCopyStagedInterruptCleanup 复制中断恢复（暂存阶段）：暂存副本清理、
// 账本撤除、源文件保留、不产生清单行
func TestRecoveryCopyStagedInterruptCleanup(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	src := writeWorkFile(t, workDir, "outside/stage-src.bin", "s-content")
	relDir := backupRelativeDir(time.Now())
	absDir := filepath.Join(workDir, relDir)
	if err := util.CreateDirIfNotExists(absDir); err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(absDir, tempFilePrefix+"stale-1.bin")
	if err := os.WriteFile(temp, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	size, mtime := statIdent(t, src)
	craftJournal(t, workDir, func(j *recoveryJournal) {
		j.Kind = kindCopy
		j.Phase = string(phaseStaged)
		j.SourcePath = src
		j.TargetPath = filepath.Join(absDir, "stage-src.bin")
		j.TempPath = temp
		j.Workdir = workDir
		j.SizeBytes = size
		j.MtimeUnixNano = mtime
	})

	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if fileExistsAt(temp) {
		t.Fatal("中断的暂存副本应被清理")
	}
	if journals, _ := listJournals(workDir); len(journals) != 0 {
		t.Fatal("收敛完成后账本应撤除")
	}
	if ids, _ := svc.ListAllIDs(ctx); len(ids) != 0 {
		t.Fatalf("复制中断不应产生清单行，实际 %d", len(ids))
	}
	if got := readWorkFile(t, src); got != "s-content" {
		t.Fatalf("源文件应保留，实际 %q", got)
	}
}

// TestRecoveryCopyPublishedOrphanDiscard 复制中断恢复（发布后清单未提交）：
// 已发布副本按账本身份证明归属后清理（源仍在、备份可再生），现场收口
func TestRecoveryCopyPublishedOrphanDiscard(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	src := writeWorkFile(t, workDir, "outside/orphan-src.bin", "o-src")
	relDir := backupRelativeDir(time.Now())
	target := writeWorkFile(t, workDir, path.Join(relDir, "orphan.bin"), "o-content")
	size, mtime := statIdent(t, target)
	srcSize, srcMtime := statIdent(t, src)
	craftJournal(t, workDir, func(j *recoveryJournal) {
		j.Kind = kindCopy
		j.Phase = string(phasePublished)
		j.SourcePath = src
		j.TargetPath = target
		j.Workdir = workDir
		j.SizeBytes = srcSize
		j.MtimeUnixNano = srcMtime
		j.StagedSizeBytes = size
		j.StagedMtimeUnixNano = mtime
	})

	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if fileExistsAt(target) {
		t.Fatal("无清单的已发布副本应被清理")
	}
	if journals, _ := listJournals(workDir); len(journals) != 0 {
		t.Fatal("收敛完成后账本应撤除")
	}
	if got := readWorkFile(t, src); got != "o-src" {
		t.Fatalf("源文件应保留，实际 %q", got)
	}
}

// TestRecoveryMoveSourceOccupiedForwardCompletes 移动重启恢复（源路径被新文件占用）：
// 已移动文件保留在备份位、前向补建清单行，占用源路径的新文件不受影响
func TestRecoveryMoveSourceOccupiedForwardCompletes(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	relDir := backupRelativeDir(time.Now())
	target := writeWorkFile(t, workDir, path.Join(relDir, "orig.mp4"), "orig-content")
	source := writeWorkFile(t, workDir, path.Join("store", "new", "orig.mp4"), "newfile")
	size, mtime := statIdent(t, target)
	j := craftJournal(t, workDir, func(j *recoveryJournal) {
		j.Kind = kindMove
		j.Phase = string(phasePublished)
		j.SourcePath = source
		j.TargetPath = target
		j.Workdir = workDir
		j.SizeBytes = size
		j.MtimeUnixNano = mtime
	})

	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	relTarget := path.Join(relDir, "orig.mp4")
	row, err := svc.GetByFilePath(ctx, relTarget)
	if err != nil || row == nil {
		t.Fatalf("恢复应前向补建清单行，row=%v err=%v", row, err)
	}
	if got := readWorkFile(t, target); got != "orig-content" {
		t.Fatalf("已移动文件应保留原始内容，实际 %q", got)
	}
	if got := readWorkFile(t, source); got != "newfile" {
		t.Fatalf("占用源路径的新文件应不受影响，实际 %q", got)
	}
	if phase := loadJournalPhase(t, workDir, j.OpID); phase != string(phaseRecordCommitted) {
		t.Fatalf("账本应转入已提交阶段，实际 %s", phase)
	}
}

// TestRecoveryMoveRestoresToSource 移动重启恢复（原路径空闲）：文件以禁止覆盖方式
// 恢复原路径，备份位文件与账本撤除，不产生清单行（调用方视图：操作失败、文件在源路径）
func TestRecoveryMoveRestoresToSource(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	relDir := backupRelativeDir(time.Now())
	target := writeWorkFile(t, workDir, path.Join(relDir, "back.mp4"), "b-content")
	source := filepath.Join(workDir, "store", "gone", "back.mp4")
	size, mtime := statIdent(t, target)
	craftJournal(t, workDir, func(j *recoveryJournal) {
		j.Kind = kindMove
		j.Phase = string(phasePublished)
		j.SourcePath = source
		j.TargetPath = target
		j.Workdir = workDir
		j.SizeBytes = size
		j.MtimeUnixNano = mtime
	})

	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readWorkFile(t, source); got != "b-content" {
		t.Fatalf("文件应恢复到原路径，实际读取 %q", got)
	}
	if fileExistsAt(target) {
		t.Fatal("恢复原路径后备份位文件应消失")
	}
	if journals, _ := listJournals(workDir); len(journals) != 0 {
		t.Fatal("收敛完成后账本应撤除")
	}
	if ids, _ := svc.ListAllIDs(ctx); len(ids) != 0 {
		t.Fatalf("恢复回源不应产生清单行，实际 %d", len(ids))
	}
}

// TestRecoveryMovePlacePendingWindows 同卷移动的「账本已落、移动未确认」崩溃窗口：
// 源在且身份一致 → 重执行后按原路径空闲收敛回源；源被替换 → 停止不动保留待决；
// 源不在目标在 → 视为移动已完成并收敛回源
func TestRecoveryMovePlacePendingWindows(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	// 窗口一：源在且身份一致（崩溃发生在移动系统调用完成之前）
	relDir := backupRelativeDir(time.Now())
	srcA := writeWorkFile(t, workDir, path.Join("store", "w1", "live.mp4"), "live-content")
	sizeA, mtimeA := statIdent(t, srcA)
	craftJournal(t, workDir, func(j *recoveryJournal) {
		j.Kind = kindMove
		j.Phase = string(phasePlacePending)
		j.SourcePath = srcA
		j.TargetPath = filepath.Join(workDir, relDir, "live.mp4")
		j.Workdir = workDir
		j.SizeBytes = sizeA
		j.MtimeUnixNano = mtimeA
	})
	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readWorkFile(t, srcA); got != "live-content" {
		t.Fatalf("窗口一应收敛回源，源内容实际 %q", got)
	}
	if ids, _ := svc.ListAllIDs(ctx); len(ids) != 0 {
		t.Fatalf("收敛回源不应产生清单行，实际 %d", len(ids))
	}

	// 窗口二：源路径已被其他文件替换（身份不符）→ 不得移动他人文件，保留待决
	srcB := writeWorkFile(t, workDir, path.Join("store", "w2", "swap.mp4"), "replaced")
	jb := craftJournal(t, workDir, func(j *recoveryJournal) {
		j.Kind = kindMove
		j.Phase = string(phasePlacePending)
		j.SourcePath = srcB
		j.TargetPath = filepath.Join(workDir, relDir, "swap.mp4")
		j.Workdir = workDir
		j.SizeBytes = 999999
		j.MtimeUnixNano = 12345
	})
	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readWorkFile(t, srcB); got != "replaced" {
		t.Fatalf("被替换的源文件不得移动，实际 %q", got)
	}
	if phase := loadJournalPhase(t, workDir, jb.OpID); phase != string(phasePlacePending) {
		t.Fatalf("身份不符的账本应保留待决，实际阶段 %s", phase)
	}
	if ids, _ := svc.ListAllIDs(ctx); len(ids) != 0 {
		t.Fatalf("待决现场不应产生清单行，实际 %d", len(ids))
	}

	// 窗口三：源已不在、目标在（崩溃发生在移动完成之后、阶段落账之前）
	targetC := writeWorkFile(t, workDir, path.Join(relDir, "done.mp4"), "moved-content")
	sourceC := filepath.Join(workDir, "store", "w3", "done.mp4")
	sizeC, mtimeC := statIdent(t, targetC)
	craftJournal(t, workDir, func(j *recoveryJournal) {
		j.Kind = kindMove
		j.Phase = string(phasePlacePending)
		j.SourcePath = sourceC
		j.TargetPath = targetC
		j.Workdir = workDir
		j.SizeBytes = sizeC
		j.MtimeUnixNano = mtimeC
	})
	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readWorkFile(t, sourceC); got != "moved-content" {
		t.Fatalf("窗口三应按移动已完成收敛回源，源内容实际 %q", got)
	}
	if fileExistsAt(targetC) {
		t.Fatal("收敛回源后备份位文件应消失")
	}
}

// TestCrossVolumeMoveSourceDeleteFailRetry 跨卷移动删源失败与重试：删源失败返回
// 可诊断状态并保留可恢复副本；重试核验身份与摘要确为原文件后才删并认领既有清单行；
// 源文件已被替换时停止删除、保留备份与现场
func TestCrossVolumeMoveSourceDeleteFailRetry(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	source := writeWorkFile(t, workDir, path.Join("store", "v", "cross.mp4"), "cross-content")
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	relDir := backupRelativeDir(now)
	absDir := filepath.Join(workDir, relDir)
	if err := util.CreateDirIfNotExists(absDir); err != nil {
		t.Fatal(err)
	}
	opID := newOperationID()
	j := &recoveryJournal{
		OpID:          opID,
		Kind:          kindMove,
		Phase:         string(phasePlacePending),
		SourcePath:    source,
		TargetPath:    filepath.Join(absDir, "cross.mp4"),
		TempPath:      filepath.Join(absDir, tempFilePrefix+opID+"-cross.mp4"),
		Workdir:       workDir,
		SizeBytes:     info.Size(),
		MtimeUnixNano: info.ModTime().UnixNano(),
		CreateTime:    util.GetCurrentTimestamp(),
	}
	if err := writeJournal(workDir, j); err != nil {
		t.Fatal(err)
	}

	// 跨卷复制 + 发布（源保留至清单提交后删源）
	if err := svc.placeByMoveCrossVolume(ctx, workDir, j); err != nil {
		t.Fatalf("跨卷复制发布失败: %v", err)
	}
	if got := readWorkFile(t, j.TargetPath); got != "cross-content" {
		t.Fatalf("发布的备份内容应与源一致，实际 %q", got)
	}
	relTarget := path.Join(relDir, filepath.Base(j.TargetPath))
	row, err := svc.createBackupRow(ctx, filepath.Base(j.TargetPath), relTarget, workDir)
	if err != nil {
		t.Fatal(err)
	}
	j.ManifestID = row.GetID()

	// 注入删源失败（模拟源文件被占用/只读时删除报错的真实形态）：账本转待核验、源保留
	svc.removeSource = func(string) error { return errors.New("模拟删源失败：文件被占用") }
	if err := svc.deleteMovedSourceAfterCommit(workDir, j); err == nil {
		t.Fatal("删源失败应返回可诊断错误")
	}
	if !fileExistsAt(source) {
		t.Fatal("删源失败后源文件应保留")
	}
	if phase := loadJournalPhase(t, workDir, opID); phase != string(phaseSourceDeletePending) {
		t.Fatalf("账本应转入待核验阶段，实际 %s", phase)
	}

	// 重试（无操作标识路径：按源路径找回待核验账本，核验确为原文件后删除）
	svc.removeSource = os.Remove
	id, err := svc.MoveToBackup(ctx, source)
	if err != nil {
		t.Fatalf("删源重试应成功: %v", err)
	}
	if id != row.GetID() {
		t.Fatalf("重试应认领既有清单行 %d，实际返回 %d", row.GetID(), id)
	}
	if fileExistsAt(source) {
		t.Fatal("核验通过后源文件应删除")
	}
	if got := readWorkFile(t, svc.GetBackupPath(row)); got != "cross-content" {
		t.Fatalf("备份副本内容应与原源一致，实际 %q", got)
	}
	if j2, err := loadJournal(workDir, opID); err != nil {
		t.Fatalf("读取账本失败: %v", err)
	} else if j2 != nil {
		t.Fatal("重试完成后账本应撤除")
	}

	// 源文件已被替换：身份与摘要核验不过，停止删除、保留备份与现场
	source2 := writeWorkFile(t, workDir, path.Join("store", "v2", "swap.mp4"), "original")
	size2, mtime2 := statIdent(t, source2)
	hash2, err := fileHashSHA256(source2)
	if err != nil {
		t.Fatal(err)
	}
	relDir2 := backupRelativeDir(time.Now())
	target2 := writeWorkFile(t, workDir, path.Join(relDir2, "swap.mp4"), "backup-copy")
	row2, err := svc.createBackupRow(ctx, "swap.mp4", path.Join(relDir2, "swap.mp4"), workDir)
	if err != nil {
		t.Fatal(err)
	}
	j2 := craftJournal(t, workDir, func(x *recoveryJournal) {
		x.Kind = kindMove
		x.Phase = string(phaseSourceDeletePending)
		x.SourcePath = source2
		x.TargetPath = target2
		x.Workdir = workDir
		x.ManifestID = row2.GetID()
		x.SizeBytes = size2
		x.MtimeUnixNano = mtime2
		x.SHA256 = hash2
	})
	if err := os.WriteFile(source2, []byte("replaced-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readWorkFile(t, source2); got != "replaced-content" {
		t.Fatalf("替换后的源文件不得删除，实际 %q", got)
	}
	if got := readWorkFile(t, target2); got != "backup-copy" {
		t.Fatalf("备份副本应保留，实际 %q", got)
	}
	if phase := loadJournalPhase(t, workDir, j2.OpID); phase != string(phaseSourceDeletePending) {
		t.Fatalf("核验不过的账本应保留待核验阶段，实际 %s", phase)
	}
}

// TestGovernanceExcludesRecoveringRow 恢复中的清单行排除在治理清理候选之外，
// 恢复收敛后恢复参与
func TestGovernanceExcludesRecoveringRow(t *testing.T) {
	svc, workDir, db := newPlacementTestEnv(t)
	ctx := context.Background()

	source := writeWorkFile(t, workDir, path.Join("store", "gov.mp4"), "gov-content")
	size, mtime := statIdent(t, source)
	hash, err := fileHashSHA256(source)
	if err != nil {
		t.Fatal(err)
	}
	relDir := backupRelativeDir(time.Now())
	target := writeWorkFile(t, workDir, path.Join(relDir, "gov.mp4"), "gov-content")
	row := entity.NewBackup()
	row.FileName.Valid = true
	row.FileName.String = "gov.mp4"
	row.FilePath.Valid = true
	row.FilePath.String = path.Join(relDir, "gov.mp4")
	row.Workdir.Valid = true
	row.Workdir.String = workDir
	if err := db.Create(row).Error; err != nil {
		t.Fatal(err)
	}
	j := craftJournal(t, workDir, func(x *recoveryJournal) {
		x.Kind = kindMove
		x.Phase = string(phaseSourceDeletePending)
		x.SourcePath = source
		x.TargetPath = target
		x.Workdir = workDir
		x.ManifestID = row.GetID()
		x.SizeBytes = size
		x.MtimeUnixNano = mtime
		x.SHA256 = hash
	})
	_ = j

	before, err := svc.ListCreatedBefore(ctx, util.GetCurrentTimestamp()+100000)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range before {
		if r.GetID() == row.GetID() {
			t.Fatal("恢复中的清单行不应进入治理清理候选")
		}
	}

	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := svc.ListCreatedBefore(ctx, util.GetCurrentTimestamp()+100000)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range after {
		if r.GetID() == row.GetID() {
			found = true
		}
	}
	if !found {
		t.Fatal("恢复收敛后清单行应恢复参与治理候选")
	}
	if fileExistsAt(source) {
		t.Fatal("收敛应完成源删除")
	}
}

// failCreateRepo 注入清单写入失败的仓储（可选拆台：Create 前在指定路径写入占用文件，
// 模拟「恢复原路径时源路径已被新文件占用」）
type failCreateRepo struct {
	*BackupRepository
	occupyPath string
}

func (r *failCreateRepo) Create(ctx context.Context, b *entity.Backup) error {
	if r.occupyPath != "" {
		if err := os.WriteFile(r.occupyPath, []byte("occupant"), 0o644); err != nil {
			return err
		}
	}
	return errors.New("注入清单写入失败")
}

// TestRecordCommitFailureCompensation 清单写入失败的补偿分支：
// 同卷移动恢复原路径（原路径空闲）；原路径被占用保留已移动文件与账本待启动恢复；
// 复制清理已发布副本源文件保留
func TestRecordCommitFailureCompensation(t *testing.T) {
	ctx := context.Background()

	// 分支一：同卷移动、清单失败、原路径空闲 → 文件恢复原路径、账本撤除、无清单行
	svc, workDir, db := newPlacementTestEnv(t)
	svcFail := NewService(&failCreateRepo{BackupRepository: NewRepository(db)}, func() string { return workDir })
	src := writeWorkFile(t, workDir, path.Join("store", "f1", "a.mp4"), "a-content")
	if _, err := svcFail.MoveToBackup(ctx, src); err == nil {
		t.Fatal("清单写入失败应返回错误")
	}
	if got := readWorkFile(t, src); got != "a-content" {
		t.Fatalf("文件应恢复原路径，实际读取 %q", got)
	}
	if journals, _ := listJournals(workDir); len(journals) != 0 {
		t.Fatal("干净失败后账本应撤除")
	}
	if ids, _ := svc.ListAllIDs(ctx); len(ids) != 0 {
		t.Fatalf("干净失败不应产生清单行，实际 %d", len(ids))
	}

	// 分支二：同卷移动、清单失败、原路径在失败瞬间被新文件占用 → 备份文件与账本保留，
	// 启动恢复前向补建清单行，占用文件不受影响
	svc2, workDir2, db2 := newPlacementTestEnv(t)
	src2 := writeWorkFile(t, workDir2, path.Join("store", "f2", "b.mp4"), "b-content")
	occupant := filepath.Join(workDir2, "store", "f2", "b.mp4")
	svcFail2 := NewService(&failCreateRepo{BackupRepository: NewRepository(db2), occupyPath: occupant}, func() string { return workDir2 })
	if _, err := svcFail2.MoveToBackup(ctx, src2); err == nil {
		t.Fatal("清单写入失败应返回错误")
	}
	relDir := backupRelativeDir(time.Now())
	backupTarget := filepath.Join(workDir2, relDir, "b.mp4")
	if got := readWorkFile(t, backupTarget); got != "b-content" {
		t.Fatalf("原路径受阻时应保留已移动文件，实际读取 %q", got)
	}
	if got := readWorkFile(t, occupant); got != "occupant" {
		t.Fatalf("占用源路径的新文件应不受影响，实际 %q", got)
	}
	if journals, _ := listJournals(workDir2); len(journals) != 1 {
		t.Fatalf("恢复受阻应保留一条待决账本，实际 %d", len(journals))
	}
	if err := svc2.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	row, err := svc2.GetByFilePath(ctx, path.Join(relDir, "b.mp4"))
	if err != nil || row == nil {
		t.Fatalf("启动恢复应前向补建清单行，row=%v err=%v", row, err)
	}
	if got := readWorkFile(t, backupTarget); got != "b-content" {
		t.Fatalf("补建后备份文件内容应保持，实际 %q", got)
	}

	// 分支三：复制、清单失败 → 已发布副本清理、源文件保留、账本撤除
	svc3, workDir3, db3 := newPlacementTestEnv(t)
	svcFail3 := NewService(&failCreateRepo{BackupRepository: NewRepository(db3)}, func() string { return workDir3 })
	src3 := writeWorkFile(t, workDir3, "incoming/c.png", "c-content")
	if _, err := svcFail3.CreateBackup(ctx, src3); err == nil {
		t.Fatal("清单写入失败应返回错误")
	}
	if got := readWorkFile(t, src3); got != "c-content" {
		t.Fatalf("复制失败后源文件应保留，实际 %q", got)
	}
	backupTarget3 := filepath.Join(workDir3, relDir, "c.png")
	if fileExistsAt(backupTarget3) {
		t.Fatal("复制失败后已发布副本应被清理")
	}
	if ids, _ := svc3.ListAllIDs(ctx); len(ids) != 0 {
		t.Fatalf("复制失败不应产生清单行，实际 %d", len(ids))
	}
	if journals, _ := listJournals(workDir3); len(journals) != 0 {
		t.Fatal("干净失败后账本应撤除")
	}
}

// TestRecordCommittedCrashWindowAndClaim 清单提交后尚未写入业务引用的崩溃窗口：
// 阶段未推进的账本经启动恢复补记为已提交；调用方以同一操作标识重入与认领均取回
// 同一备份；行已随治理清理的账本被清扫；未知标识报错
func TestRecordCommittedCrashWindowAndClaim(t *testing.T) {
	svc, workDir, db := newPlacementTestEnv(t)
	ctx := context.Background()

	relDir := backupRelativeDir(time.Now())
	target := writeWorkFile(t, workDir, path.Join(relDir, "claim.mp4"), "claim-content")
	row := entity.NewBackup()
	row.FileName.Valid = true
	row.FileName.String = "claim.mp4"
	row.FilePath.Valid = true
	row.FilePath.String = path.Join(relDir, "claim.mp4")
	row.Workdir.Valid = true
	row.Workdir.String = workDir
	if err := db.Create(row).Error; err != nil {
		t.Fatal(err)
	}
	size, mtime := statIdent(t, target)
	opID := "caller-op-1"
	craftJournal(t, workDir, func(j *recoveryJournal) {
		j.OpID = opID
		j.Kind = kindMove
		j.Phase = string(phasePublished)
		j.SourcePath = filepath.Join(workDir, "store", "claim.mp4")
		j.TargetPath = target
		j.Workdir = workDir
		j.SizeBytes = size
		j.MtimeUnixNano = mtime
	})

	// 启动恢复：清单在、文件在 → 账本补记为已提交并回填清单 ID
	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if phase := loadJournalPhase(t, workDir, opID); phase != string(phaseRecordCommitted) {
		t.Fatalf("恢复应把账本补记为已提交，实际 %s", phase)
	}

	// 同操作标识重入：取回同一清单行，账本保留供继续认领
	id, err := svc.MoveToBackupWithOperation(ctx, opID, filepath.Join(workDir, "store", "claim.mp4"))
	if err != nil {
		t.Fatalf("同操作标识重入应认领既有清单行: %v", err)
	}
	if id != row.GetID() {
		t.Fatalf("重入应返回既有清单行 %d，实际 %d", row.GetID(), id)
	}
	if phase := loadJournalPhase(t, workDir, opID); phase == "" {
		t.Fatal("认领后账本应保留至清单行清理")
	}

	// 认领 API：同标识取回同一备份；账本保留——认领后调用方仍可能在业务引用落库前
	// 再次崩溃，须可跨重启重复认领，直至清单行随治理清理后由启动恢复清扫
	claimed, err := svc.ClaimBackupByOperation(ctx, opID)
	if err != nil {
		t.Fatalf("认领失败: %v", err)
	}
	if claimed != row.GetID() {
		t.Fatalf("认领应返回清单行 %d，实际 %d", row.GetID(), claimed)
	}
	claimed2, err := svc.ClaimBackupByOperation(ctx, opID)
	if err != nil || claimed2 != row.GetID() {
		t.Fatalf("重复认领应幂等取回同一清单行，claimed2=%d err=%v", claimed2, err)
	}
	if phase := loadJournalPhase(t, workDir, opID); phase != string(phaseRecordCommitted) {
		t.Fatalf("认领后账本应保留在已提交阶段，实际 %q", phase)
	}

	// 未知操作标识
	if _, err := svc.ClaimBackupByOperation(ctx, "no-such-op"); err == nil {
		t.Fatal("未知操作标识认领应报错")
	}

	// 行已随治理清理的已提交账本 → 启动恢复清扫
	goneOp := "swept-op"
	craftJournal(t, workDir, func(j *recoveryJournal) {
		j.OpID = goneOp
		j.Kind = kindMove
		j.Phase = string(phaseRecordCommitted)
		j.SourcePath = filepath.Join(workDir, "store", "x.mp4")
		j.TargetPath = filepath.Join(workDir, relDir, "x.mp4")
		j.Workdir = workDir
		j.ManifestID = 999999
	})
	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if phase := loadJournalPhase(t, workDir, goneOp); phase != "" {
		t.Fatal("清单行已删除的账本应被清扫")
	}
}

// TestRecoverSkipsUnconfiguredWorkDir 工作目录未配置时启动恢复跳过（不报错）
func TestRecoverSkipsUnconfiguredWorkDir(t *testing.T) {
	svc := NewService(nil, func() string { return "" })
	if err := svc.RecoverPendingOperations(context.Background()); err != nil {
		t.Fatalf("未配置工作目录的恢复应跳过且不报错，实际 %v", err)
	}
}

// ---------- 阶段3：路径唯一约束与旧数据处理 ----------

// todayBackupRelDir 当天的保管日期目录（正斜杠；种子行与新落位共用同一目录才构成同键冲突）
func todayBackupRelDir() string {
	return backupRelativeDir(time.Now())
}

// seedManifestRow 经生产写入面种一条指定保管路径的清单行（键列随写入维护），返回清单行 ID
func seedManifestRow(t *testing.T, svc *Service, workDir, relPath string) int64 {
	t.Helper()
	row, err := svc.createBackupRow(context.Background(), filepath.Base(relPath), relPath, workDir)
	if err != nil {
		t.Fatalf("种清单行失败: %v", err)
	}
	return row.GetID()
}

// dropBackupPathUniqueIndex 摘除唯一索引（模拟唯一索引安装前的存量库形态——
// 历史重复组只存在于该窗口，迁移报告为阻塞项）
func dropBackupPathUniqueIndex(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec("DROP INDEX idx_backup_path_key").Error; err != nil {
		t.Fatalf("摘除唯一索引失败: %v", err)
	}
}

// TestNewBackupAvoidsStaleManifestPath 新增备份避开「缺文件但旧清单仍在」的路径：
// 旧清单行指向的保管路径上无文件，同源名新备份落位时换名让位，旧清单行原样
func TestNewBackupAvoidsStaleManifestPath(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	staleRel := path.Join(todayBackupRelDir(), "同名.mp4")
	staleID := seedManifestRow(t, svc, workDir, staleRel)

	srcAbs := writeWorkFile(t, workDir, "src/同名.mp4", "新内容")
	row, err := svc.CreateBackup(ctx, srcAbs)
	if err != nil {
		t.Fatal(err)
	}
	if row.FilePath.String == staleRel {
		t.Fatalf("新备份应避开缺文件但旧清单在的路径 %s，实际落位同一路径", staleRel)
	}
	if got := readWorkFile(t, filepath.Join(workDir, filepath.FromSlash(row.FilePath.String))); got != "新内容" {
		t.Fatalf("新备份文件内容应与源一致，实际 %q", got)
	}
	// 旧清单行原样（归属未动）
	old, err := svc.GetById(ctx, staleID)
	if err != nil || old == nil {
		t.Fatalf("旧清单行应保全: %v", err)
	}
	if old.FilePath.String != staleRel {
		t.Fatalf("旧清单行保管路径不应被改写，实际 %q", old.FilePath.String)
	}
}

// TestAmbiguousPathRejectedOnConsume 历史重复组消费拒绝：唯一索引安装前的存量库中，
// 共享同一物理路径的多条清单行，删除（文件/记录）与路径解析一律拒绝、文件与记录保全
func TestAmbiguousPathRejectedOnConsume(t *testing.T) {
	svc, workDir, db := newPlacementTestEnv(t)
	ctx := context.Background()

	sharedRel := path.Join(todayBackupRelDir(), "dup.mp4")
	id1 := seedManifestRow(t, svc, workDir, sharedRel)
	// 模拟阻塞库形态：摘索引后种同键第二行（历史重复组只存在于索引安装前的库）
	dropBackupPathUniqueIndex(t, db)
	if err := db.Exec(
		"INSERT INTO backup (file_name, file_path, workdir, workdir_key, file_path_key, create_time, update_time) VALUES (?, ?, ?, ?, ?, 0, 0)",
		"dup.mp4", sharedRel, workDir,
		entity.NormalizeBackupWorkdirKey(workDir), entity.NormalizeBackupRelPathKey(sharedRel),
	).Error; err != nil {
		t.Fatalf("种重复组第二行失败: %v", err)
	}
	var id2 int64
	if err := db.Raw("SELECT id FROM backup WHERE file_path = ? AND id != ?", sharedRel, id1).Scan(&id2).Error; err != nil {
		t.Fatal(err)
	}

	// 文件在位（两行共享同一物理文件）
	writeWorkFile(t, workDir, sharedRel, "共享内容")

	// 删文件拒绝
	if err := svc.DeleteBackupFile(ctx, id1); !errors.Is(err, ErrAmbiguousBackupPath) {
		t.Fatalf("歧义路径删文件应拒绝（ErrAmbiguousBackupPath），实际 %v", err)
	}
	// 删记录拒绝
	if err := svc.DeleteBackupRecord(ctx, id2); !errors.Is(err, ErrAmbiguousBackupPath) {
		t.Fatalf("歧义路径删记录应拒绝，实际 %v", err)
	}
	// 组合删除拒绝
	if err := svc.DeleteBackup(ctx, id1); !errors.Is(err, ErrAmbiguousBackupPath) {
		t.Fatalf("歧义路径组合删除应拒绝，实际 %v", err)
	}
	// 路径解析拒绝（资源预览/插件重装入口）
	if _, err := svc.ResolveBackupPathById(ctx, id1); !errors.Is(err, ErrAmbiguousBackupPath) {
		t.Fatalf("歧义路径解析应拒绝，实际 %v", err)
	}
	// 还原拒绝
	if err := svc.RestoreBackupById(ctx, id1, filepath.Join(workDir, "store", "t.mp4")); !errors.Is(err, ErrAmbiguousBackupPath) {
		t.Fatalf("歧义路径还原应拒绝，实际 %v", err)
	}

	// 保全：两行仍在、文件仍在
	var cnt int64
	if err := db.Raw("SELECT COUNT(*) FROM backup WHERE file_path = ?", sharedRel).Scan(&cnt).Error; err != nil {
		t.Fatal(err)
	}
	if cnt != 2 {
		t.Fatalf("重复组两行应保全，实际 %d 行", cnt)
	}
	if !fileExistsAt(filepath.Join(workDir, filepath.FromSlash(sharedRel))) {
		t.Fatal("共享物理文件应保全")
	}

	// 单行无共享路径时守卫放行（守卫不误伤正常行）
	soloRel := path.Join(todayBackupRelDir(), "solo.mp4")
	soloID := seedManifestRow(t, svc, workDir, soloRel)
	if _, err := svc.ResolveBackupPathById(ctx, soloID); err != nil {
		t.Fatalf("无共享路径的行解析应放行，实际 %v", err)
	}
}

// TestUpdateFilePathConflictRejected 路径同步冲突：目标键被其他清单行占用时拒绝改写
// （不覆盖文件、不动其他记录）；同步到本行自身的等价路径（大小写变体）放行
func TestUpdateFilePathConflictRejected(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	relA := path.Join(todayBackupRelDir(), "a.mp4")
	relB := path.Join(todayBackupRelDir(), "b.mp4")
	idA := seedManifestRow(t, svc, workDir, relA)
	idB := seedManifestRow(t, svc, workDir, relB)

	// A 同步到 B 的路径：拒绝
	if err := svc.UpdateFilePath(ctx, idA, relB); !errors.Is(err, ErrBackupPathOccupied) {
		t.Fatalf("同步到他人路径应拒绝（ErrBackupPathOccupied），实际 %v", err)
	}
	// 两行原样（冲突不改写）
	rowA, _ := svc.GetById(ctx, idA)
	rowB, _ := svc.GetById(ctx, idB)
	if rowA.FilePath.String != relA || rowB.FilePath.String != relB {
		t.Fatalf("冲突同步不得改写任何记录，实际 A=%q B=%q", rowA.FilePath.String, rowB.FilePath.String)
	}

	// 本行自身等价路径（Windows 大小写变体；非 Windows 平台直接用原路径大小写形态跳过）
	selfTarget := relA
	if runtime.GOOS == "windows" {
		selfTarget = strings.Replace(relA, "a.mp4", "A.MP4", 1)
	}
	if err := svc.UpdateFilePath(ctx, idA, selfTarget); err != nil {
		t.Fatalf("同步到本行等价路径应放行，实际 %v", err)
	}
	rowA, _ = svc.GetById(ctx, idA)
	if rowA.FilePath.String != selfTarget {
		t.Fatalf("自身等价同步应生效，实际 %q", rowA.FilePath.String)
	}
}

// TestRestoreBackupFileConflictKeepsBoth 文件监听「复原」冲突保留两边文件：
// 目标保管位置已被其他文件占用时拒绝覆盖移动，当前位置与目标位置文件原样保留
func TestRestoreBackupFileConflictKeepsBoth(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	homeRel := path.Join(todayBackupRelDir(), "复原.mp4")
	id := seedManifestRow(t, svc, workDir, homeRel)

	// 文件被外部移到新位置，原位置被另一文件占用
	currentRel := path.Join(todayBackupRelDir(), "复原-移位.mp4")
	writeWorkFile(t, workDir, currentRel, "本行文件")
	writeWorkFile(t, workDir, homeRel, "占用者文件")

	err := svc.RestoreBackupFile(ctx, id, currentRel)
	if !errors.Is(err, ErrRestoreTargetOccupied) {
		t.Fatalf("复原目标占用应返回冲突错误，实际 %v", err)
	}
	// 两边文件保全、内容原样
	if got := readWorkFile(t, filepath.Join(workDir, filepath.FromSlash(currentRel))); got != "本行文件" {
		t.Fatalf("当前位置文件应保全，实际 %q", got)
	}
	if got := readWorkFile(t, filepath.Join(workDir, filepath.FromSlash(homeRel))); got != "占用者文件" {
		t.Fatalf("目标位置占用文件应保全，实际 %q", got)
	}

	// 对照：目标空闲时复原成功（文件移回、当前位置消失、清单行不动）
	if err := os.Remove(filepath.Join(workDir, filepath.FromSlash(homeRel))); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestoreBackupFile(ctx, id, currentRel); err != nil {
		t.Fatalf("目标空闲的复原应成功，实际 %v", err)
	}
	if got := readWorkFile(t, filepath.Join(workDir, filepath.FromSlash(homeRel))); got != "本行文件" {
		t.Fatalf("复原后文件应在保管位置，实际 %q", got)
	}
	if fileExistsAt(filepath.Join(workDir, filepath.FromSlash(currentRel))) {
		t.Fatal("复原后当前位置不应残留文件")
	}
	row, _ := svc.GetById(ctx, id)
	if row.FilePath.String != homeRel {
		t.Fatalf("复原后清单行保管路径应不变，实际 %q", row.FilePath.String)
	}
}

// TestAuditBackupPathsReadOnly 只读审计：重复组逐行记录清单 ID 与文件状态、内容校验值，
// 无效路径行单列；审计不改写任何记录、不触碰任何文件
func TestAuditBackupPathsReadOnly(t *testing.T) {
	svc, workDir, db := newPlacementTestEnv(t)
	ctx := context.Background()

	sharedRel := path.Join(todayBackupRelDir(), "audit-dup.mp4")
	writeWorkFile(t, workDir, sharedRel, "审计共享内容")
	seedManifestRow(t, svc, workDir, sharedRel)
	dropBackupPathUniqueIndex(t, db)
	if err := db.Exec(
		"INSERT INTO backup (file_path, workdir, workdir_key, file_path_key, create_time, update_time) VALUES (?, ?, ?, ?, 0, 0)",
		sharedRel, workDir,
		entity.NormalizeBackupWorkdirKey(workDir), entity.NormalizeBackupRelPathKey(sharedRel),
	).Error; err != nil {
		t.Fatal(err)
	}
	seedManifestRow(t, svc, workDir, path.Join(todayBackupRelDir(), "audit-ok.mp4"))
	if err := db.Exec("INSERT INTO backup (file_path, workdir, create_time, update_time) VALUES ('', '', 0, 0)").Error; err != nil {
		t.Fatal(err)
	}

	report, err := svc.AuditBackupPaths(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Duplicates) != 1 {
		t.Fatalf("应报 1 个重复组，实际 %d 个", len(report.Duplicates))
	}
	g := report.Duplicates[0]
	if len(g.Rows) != 2 {
		t.Fatalf("重复组应含 2 行，实际 %d 行", len(g.Rows))
	}
	for _, r := range g.Rows {
		if r.ManifestID == 0 || !r.FilePresent || r.SHA256 == "" {
			t.Fatalf("重复组行应含清单 ID、文件在位与内容校验值，实际 %+v", r)
		}
	}
	if len(report.InvalidRows) != 1 {
		t.Fatalf("应报 1 条无效路径行，实际 %d 条", len(report.InvalidRows))
	}
	// 只读：行数不变
	var cnt int64
	if err := db.Raw("SELECT COUNT(*) FROM backup").Scan(&cnt).Error; err != nil {
		t.Fatal(err)
	}
	if cnt != 4 {
		t.Fatalf("审计不得改写记录，应仍为 4 行，实际 %d 行", cnt)
	}
}

// TestEnsureConsumableInsideTransaction 消费守卫事务感知回归：治理缺失确认链在单事务内
// 调 DeleteBackupRecord，守卫的键占用查询须沿用调用方事务连接——仓储另取连接会在
// 单写者连接池下永久等待（死锁，实测踩中）。守卫在事务内正常放行单行删除
func TestEnsureConsumableInsideTransaction(t *testing.T) {
	svc, workDir, db := newPlacementTestEnv(t)
	ctx := context.Background()

	rel := path.Join(todayBackupRelDir(), "tx-guard.mp4")
	id := seedManifestRow(t, svc, workDir, rel)

	err := db.Transaction(func(tx *gorm.DB) error {
		txCtx := context.WithValue(ctx, database.TxKey, tx)
		return svc.DeleteBackupRecord(txCtx, id)
	})
	if err != nil {
		t.Fatalf("事务内守卫删除应正常完成（沿用事务连接），实际 %v", err)
	}
	var cnt int64
	if err := db.Raw("SELECT COUNT(*) FROM backup WHERE id = ?", id).Scan(&cnt).Error; err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("事务内删除应已提交，清单行 %d 应不存在", id)
	}
}

// TestNormalizeBackupKeyForms 规范化键形态：分隔符统一正斜杠、尾部斜杠去除，
// Windows 上大小写折叠；不同工作目录键互异（同名文件可独立登记的基础）
func TestNormalizeBackupKeyForms(t *testing.T) {
	workKey := entity.NormalizeBackupWorkdirKey(`D:\LS\`)
	relKey := entity.NormalizeBackupRelPathKey(`backup\2026\06\08\A.MP4`)
	if runtime.GOOS == "windows" {
		if workKey != "d:/ls" || relKey != "backup/2026/06/08/a.mp4" {
			t.Fatalf("Windows 键应折叠大小写并统一正斜杠，实际 (%q, %q)", workKey, relKey)
		}
	} else if workKey != "D:/LS" || relKey != `backup\2026\06\08\A.MP4` {
		t.Fatalf("键应统一正斜杠且保留大小写（非 Windows），实际 (%q, %q)", workKey, relKey)
	}
	if entity.NormalizeBackupWorkdirKey("") != "" {
		t.Fatal("空工作目录键应为空串（键落 NULL）")
	}
	// 不同工作目录同相对路径：键互异
	if entity.NormalizeBackupWorkdirKey(`D:\LS`) == entity.NormalizeBackupWorkdirKey(`E:\LS2`) {
		t.Fatal("不同工作目录的键应互异")
	}
	// 等价路径（Windows 大小写/分隔符变体）键相同
	if runtime.GOOS == "windows" &&
		entity.NormalizeBackupRelPathKey(`backup\X.MP4`) != entity.NormalizeBackupRelPathKey("backup/x.mp4") {
		t.Fatal("Windows 等价路径变体的键应相同")
	}
	// 无效形态描述
	if entity.BackupFilePathAnomaly("") == "" || entity.BackupFilePathAnomaly("backup/../x.mp4") == "" ||
		entity.BackupFilePathAnomaly("/abs/x.mp4") == "" {
		t.Fatal("空路径/上溯段/绝对形态应报异常")
	}
	if entity.BackupFilePathAnomaly("backup/2026/06/08/x.mp4") != "" {
		t.Fatal("正常路径不应报异常")
	}
}

// ---------- 阶段2：共享互斥与同源/同目标竞争安全（L 基础） ----------

// uniqueKeySignature 唯一键错误签名（阶段1取证缺陷的原始形态；回归断言零命中）
const uniqueKeySignature = "UNIQUE constraint failed: backup"

// occupationOnceRepo 首建清单失败 + 预检窗口占用隐身：模拟「清单占用预检（不可见）→
// 建行（唯一键占用）」的 TOCTOU——首次 Create 失败，ListByKey 在首次 Create 前返回空
// （占用行当时不可见）、其后返回真值（占用行已出现）
type occupationOnceRepo struct {
	*BackupRepository
	creates int32
}

func (r *occupationOnceRepo) ListByKey(ctx context.Context, workdirKey, filePathKey string) ([]*entity.Backup, error) {
	if atomic.LoadInt32(&r.creates) == 0 {
		return nil, nil
	}
	return r.BackupRepository.ListByKey(ctx, workdirKey, filePathKey)
}

func (r *occupationOnceRepo) Create(ctx context.Context, b *entity.Backup) error {
	if atomic.AddInt32(&r.creates, 1) == 1 {
		return errors.New("注入首次清单写入失败（占用冲突形态）")
	}
	return r.BackupRepository.Create(ctx, b)
}

// seedManifestRowRaw 直接落一条清单行（绕过服务写入面，供构造陈旧行/占用行现场）
func seedManifestRowRaw(t *testing.T, db *gorm.DB, workDir, relPath string) int64 {
	t.Helper()
	row := entity.NewBackup()
	row.FileName.Valid = true
	row.FileName.String = filepath.Base(relPath)
	row.FilePath.Valid = true
	row.FilePath.String = relPath
	row.Workdir.Valid = true
	row.Workdir.String = workDir
	row.WorkdirKey.Valid = true
	row.WorkdirKey.String = entity.NormalizeBackupWorkdirKey(workDir)
	row.FilePathKey.Valid = true
	row.FilePathKey.String = entity.NormalizeBackupRelPathKey(relPath)
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("种清单行失败: %v", err)
	}
	return row.GetID()
}

// TestSameSourceMoveConsumedOnceWithMutex 同源并发移动仅消费一次（阶段2 L 基础回归）：
// 共享互斥注入后，多路同源移动串行——仅一路真实消费成功，其余受控失败（源文件已不存在）；
// 清单行恰一条且文件在位内容一致；唯一键错误签名零命中；无残留账本
func TestSameSourceMoveConsumedOnceWithMutex(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	svc.SetMutationLocker(resourceMutation.NewMutex())
	ctx := context.Background()

	content := "同源竞争受害内容"
	src := writeWorkFile(t, workDir, path.Join("store", "same-src", "victim.jpg"), content)

	const attempts = 4
	var wg sync.WaitGroup
	start := make(chan struct{})
	type outcome struct {
		id  int64
		err error
	}
	results := make([]outcome, attempts)
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			<-start
			id, err := svc.MoveToBackup(ctx, src)
			results[slot] = outcome{id: id, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	successes := 0
	for i, r := range results {
		if r.err == nil {
			successes++
			if r.id <= 0 {
				t.Fatalf("第 %d 路成功但清单行 ID 非法: %d", i+1, r.id)
			}
			continue
		}
		if !strings.Contains(r.err.Error(), "源文件不存在") {
			t.Fatalf("第 %d 路应为受控失败（源文件不存在），实际: %v", i+1, r.err)
		}
		if strings.Contains(r.err.Error(), uniqueKeySignature) {
			t.Fatalf("第 %d 路命中唯一键错误签名（阶段1缺陷回归）: %v", i+1, r.err)
		}
	}
	if successes != 1 {
		t.Fatalf("同源移动应仅成功一路，实际 %d 路（共 %d 路）", successes, attempts)
	}
	rows, err := svc.ListAllInWorkDir(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("同源移动应恰产生一条清单行，实际 %d 条", len(rows))
	}
	if got := readWorkFile(t, filepath.Join(workDir, filepath.FromSlash(rows[0].FilePath.String))); got != content {
		t.Fatalf("保管副本内容应与源一致，实际 %q", got)
	}
	if fileExistsAt(src) {
		t.Fatal("源文件应已被唯一成功者消费")
	}
	if journals, _ := listJournals(workDir); len(journals) != 0 {
		t.Fatalf("不应残留恢复账本，实际 %d 条", len(journals))
	}
}

// TestDifferentSourceSameNameBothPreserved 异源同名可消歧（互斥注入下异键真并行）：
// 两个不同源文件同基础名并发移动，双双成功、保管键互异、内容与各自源一一对应
func TestDifferentSourceSameNameBothPreserved(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	svc.SetMutationLocker(resourceMutation.NewMutex())
	ctx := context.Background()

	srcA := writeWorkFile(t, workDir, path.Join("store", "src-a", "dupe.jpg"), "内容A")
	srcB := writeWorkFile(t, workDir, path.Join("store", "src-b", "dupe.jpg"), "内容B")

	var wg sync.WaitGroup
	start := make(chan struct{})
	type outcome struct {
		id   int64
		err  error
		want string // 该路源内容（信道接收序不定，逐路配对断言）
	}
	ch := make(chan outcome, 2)
	runner := func(src, want string) {
		defer wg.Done()
		<-start
		id, err := svc.MoveToBackup(ctx, src)
		ch <- outcome{id: id, err: err, want: want}
	}
	wg.Add(2)
	go runner(srcA, "内容A")
	go runner(srcB, "内容B")
	close(start)
	wg.Wait()

	for i := 0; i < 2; i++ {
		r := <-ch
		if r.err != nil {
			t.Fatalf("异源同名移动应双双成功，失败: %v", r.err)
		}
		row, err := svc.GetById(ctx, r.id)
		if err != nil || row == nil {
			t.Fatalf("清单行 %d 查询失败: %v", r.id, err)
		}
		got := readWorkFile(t, filepath.Join(workDir, filepath.FromSlash(row.FilePath.String)))
		if got != r.want {
			t.Fatalf("清单行 %d 保管内容应与源对应（%q），实际 %q", r.id, r.want, got)
		}
	}
	// 两路清单行互异（各自独立登记）
	rows, err := svc.ListAllInWorkDir(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("异源同名应产生两条清单行，实际 %d 条", len(rows))
	}
	if rows[0].FilePath.String == rows[1].FilePath.String {
		t.Fatalf("异源同名落位键应互异，实际相同: %s", rows[0].FilePath.String)
	}
}

// TestManifestOccupationRenameFallback 建行 TOCTOU 的确定占用换名兜底：占用行在预检
// 窗口不可见（陈旧行、文件缺失）、首次建行撞唯一键 → 经归属核验（占用行文件缺失 +
// 目标位文件为本操作所放）换名重发布并建行成功；陈旧行原样、无账本残留
func TestManifestOccupationRenameFallback(t *testing.T) {
	_, workDir, db := newPlacementTestEnv(t)
	ctx := context.Background()

	staleRel := path.Join(todayBackupRelDir(), "tgt.mp4")
	staleID := seedManifestRowRaw(t, db, workDir, staleRel) // 陈旧行：文件缺失

	content := "占用换名兜底内容"
	src := writeWorkFile(t, workDir, path.Join("store", "occ", "tgt.mp4"), content)

	svc := NewService(&occupationOnceRepo{BackupRepository: NewRepository(db)}, func() string { return workDir })
	// 换名兜底以同源互斥已装配为前提（同源双成功共享副本不可凭身份消歧），生产装配恒注入
	svc.SetMutationLocker(resourceMutation.NewMutex())
	id, err := svc.MoveToBackup(ctx, src)
	if err != nil {
		t.Fatalf("占用换名兜底应保住本操作成功语义: %v", err)
	}
	row, err := svc.GetById(ctx, id)
	if err != nil || row == nil {
		t.Fatalf("清单行 %d 查询失败: %v", id, err)
	}
	if row.FilePath.String == staleRel {
		t.Fatalf("应换名让位陈旧行，实际仍落位 %s", staleRel)
	}
	if got := readWorkFile(t, filepath.Join(workDir, filepath.FromSlash(row.FilePath.String))); got != content {
		t.Fatalf("换名后保管内容应与源一致，实际 %q", got)
	}
	// 陈旧行原样（归属未动、文件仍缺失）
	old, err := svc.GetById(ctx, staleID)
	if err != nil || old == nil || old.FilePath.String != staleRel {
		t.Fatalf("陈旧行应保全原样: row=%v err=%v", old, err)
	}
	if fileExistsAt(filepath.Join(workDir, filepath.FromSlash(staleRel))) {
		t.Fatal("陈旧行路径不应被新文件占用")
	}
	if journals, _ := listJournals(workDir); len(journals) != 0 {
		t.Fatalf("兜底成功后不应残留账本，实际 %d 条", len(journals))
	}
}

// TestCompensateKeepsCopyWhenTargetOccupied 补偿归属核验①：目标键已被其他清单行占用
// （文件在位）时，回移必须让位——占用行文件原样保留、本操作账本撤除、干净失败。
// 阶段1取证缺陷形态（败者回移胜者备份文件致其悬空）在此被阻断
func TestCompensateKeepsCopyWhenTargetOccupied(t *testing.T) {
	svc, workDir, db := newPlacementTestEnv(t)
	ctx := context.Background()

	relDir := todayBackupRelDir()
	// 占用行 + 其保管文件在位（模拟已提交清单的他方操作）
	occupyRel := path.Join(relDir, "shared.mp4")
	occupyID := seedManifestRowRaw(t, db, workDir, occupyRel)
	writeWorkFile(t, workDir, occupyRel, "胜者保管内容")

	// 构造败者现场：账本已发布、目标即占用位、身份=占用位文件（共享副本形态）
	size, mtime := statIdent(t, filepath.Join(workDir, filepath.FromSlash(occupyRel)))
	j := craftJournal(t, workDir, func(x *recoveryJournal) {
		x.Kind = kindMove
		x.Phase = string(phasePublished)
		x.SourcePath = filepath.Join(workDir, "store", "loser.mp4")
		x.TargetPath = filepath.Join(workDir, filepath.FromSlash(occupyRel))
		x.Workdir = workDir
		x.SizeBytes = size
		x.MtimeUnixNano = mtime
	})

	err := svc.compensateRecordFailure(ctx, workDir, j, true, errors.New("注入清单写入失败"))
	if err == nil {
		t.Fatal("占用分支应返回错误（干净失败）")
	}
	if !strings.Contains(err.Error(), "占用") {
		t.Fatalf("错误应指明目标占用，实际: %v", err)
	}
	if got := readWorkFile(t, filepath.Join(workDir, filepath.FromSlash(occupyRel))); got != "胜者保管内容" {
		t.Fatalf("占用行保管文件不得被回移破坏，实际 %q", got)
	}
	if fileExistsAt(filepath.Join(workDir, "store", "loser.mp4")) {
		t.Fatal("败者源路径不应出现任何文件（回移被阻断）")
	}
	if j, _ := loadJournal(workDir, j.OpID); j != nil {
		t.Fatal("占用分支应撤除败者账本（恢复流程按路径找回清单行会误认领他人清单行）")
	}
	if _, err := svc.GetById(ctx, occupyID); err != nil {
		t.Fatalf("占用清单行应保全: %v", err)
	}
}

// TestCompensatePendingWhenTargetForeign 补偿归属核验②：目标位文件身份核验不过
// （非本操作所放）时不得回移他人文件——文件原样保留、账本保留待决、启动恢复收敛
// 同样保留待决（不猜测处置）
func TestCompensatePendingWhenTargetForeign(t *testing.T) {
	svc, workDir, _ := newPlacementTestEnv(t)
	ctx := context.Background()

	relDir := todayBackupRelDir()
	foreignRel := path.Join(relDir, "foreign.mp4")
	writeWorkFile(t, workDir, foreignRel, "他人文件")

	// 账本身份与目标位文件不符（他方文件落位）且目标键无清单行占用
	j := craftJournal(t, workDir, func(x *recoveryJournal) {
		x.Kind = kindMove
		x.Phase = string(phasePublished)
		x.SourcePath = filepath.Join(workDir, "store", "mine.mp4")
		x.TargetPath = filepath.Join(workDir, filepath.FromSlash(foreignRel))
		x.Workdir = workDir
		x.SizeBytes = 12345
		x.MtimeUnixNano = 1700000000000000000
	})

	err := svc.compensateRecordFailure(ctx, workDir, j, true, errors.New("注入清单写入失败"))
	if err == nil || !strings.Contains(err.Error(), "身份核验未通过") {
		t.Fatalf("身份核验不过应报待恢复错误，实际: %v", err)
	}
	if got := readWorkFile(t, filepath.Join(workDir, filepath.FromSlash(foreignRel))); got != "他人文件" {
		t.Fatalf("他人文件不得被回移破坏，实际 %q", got)
	}
	if j, _ := loadJournal(workDir, j.OpID); j == nil {
		t.Fatal("待决账本应保留供启动恢复收敛")
	}
	// 启动恢复：身份不符同样保留待决（不猜测处置）
	if err := svc.RecoverPendingOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if j, _ := loadJournal(workDir, j.OpID); j == nil {
		t.Fatal("启动恢复应保留身份不符的待决账本")
	}
}
