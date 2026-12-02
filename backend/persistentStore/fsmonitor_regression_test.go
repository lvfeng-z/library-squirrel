package persistentStore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/fsmonitor"
	"github.com/library-squirrel/backend/storeRegistry"
	"github.com/library-squirrel/backend/util/fingerprint"
)

// fsmonReaderAdapter 测试适配器：persistentStore.Service → fsmonitor.StoreReader
// （生产形态 app.go storeReaderAdapter 的测试内等价物，避免 fsmonitor 依赖 domain 实体）
type fsmonReaderAdapter struct{ svc *Service }

func (a fsmonReaderAdapter) ListByFingerprint(ctx context.Context, fp string, excludePath string) ([]fsmonitor.StoreRecord, error) {
	rows, err := a.svc.ListByFingerprint(ctx, fp, excludePath)
	if err != nil {
		return nil, err
	}
	out := make([]fsmonitor.StoreRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, toFsmonStoreRecord(r))
	}
	return out, nil
}

func (a fsmonReaderAdapter) GetByFilePathComplete(ctx context.Context, filePath string) (*fsmonitor.StoreRecord, error) {
	r, err := a.svc.GetByFilePathComplete(ctx, filePath)
	if err != nil || r == nil {
		return nil, err
	}
	rec := toFsmonStoreRecord(r)
	return &rec, nil
}

func (a fsmonReaderAdapter) ListValidComplete(ctx context.Context) ([]fsmonitor.StoreRecord, error) {
	rows, err := a.svc.ListValidComplete(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]fsmonitor.StoreRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, toFsmonStoreRecord(r))
	}
	return out, nil
}

// fsmonRepairerAdapter 测试适配器：persistentStore.Service → fsmonitor.StoreRepairer
type fsmonRepairerAdapter struct{ svc *Service }

func (a fsmonRepairerAdapter) UpdateFilePath(ctx context.Context, id int64, newFilePath string) error {
	return a.svc.UpdateFilePath(ctx, id, newFilePath)
}

func (a fsmonRepairerAdapter) MarkInvalid(ctx context.Context, id int64) error {
	return a.svc.MarkInvalid(ctx, id)
}

func (a fsmonRepairerAdapter) RenameDirectoryPrefix(ctx context.Context, oldPrefix string, newPrefix string) (int64, error) {
	return a.svc.RenameDirectoryPrefix(ctx, oldPrefix, newPrefix)
}

// toFsmonStoreRecord domain.PersistentStore → fsmonitor.StoreRecord
func toFsmonStoreRecord(r *domain.PersistentStore) fsmonitor.StoreRecord {
	rec := fsmonitor.StoreRecord{ID: r.GetID()}
	if r.FilePath.Valid {
		rec.FilePath = r.FilePath.String
	}
	if r.ContentFingerprint.Valid {
		rec.ContentFingerprint = r.ContentFingerprint.String
	}
	return rec
}

// writeLibFile 在库根下写入相对路径文件（自动建父目录）
func writeLibFile(t *testing.T, workDir, relPath string, content []byte) {
	t.Helper()
	abs := filepath.Join(workDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("建父目录失败: %v", err)
	}
	if err := os.WriteFile(abs, content, 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
}

// TestFsMonitorSameFingerprintMoveBNoMisassign 同指纹双副本误关联端到端回归（VERIFY-host-fingerprint
// 路3 红转绿；真实内存 SQLite + 真实头指纹器 + 真实磁盘文件，经真实 Service/Correlator/RepairManager）。
// 场景：A、B 两份库内副本同指纹（A 先入库），外部移动 B（os.Rename 拆分形态——旧名腿 FromRename
// 丢弃、新名腿以未配对 ChangeCreate 到达）。断言：①新建腿命中源已失活的 B（不误关联在位的 A）；
// ②B 旧路径删除腿被移动去重窗口吸收、B 行不被软删；③sync 后 B 行指向新位、A 行路径与指纹不动
// 且仍可按路径查得；④两份实际文件互不串改。
func TestFsMonitorSameFingerprintMoveBNoMisassign(t *testing.T) {
	svc, workDir := newLifecycleTestService(t)
	ctx := context.Background()

	// UpdateFilePath 须命中已注册子树（生产由 resource 装配注册，测试内登记）
	if err := storeRegistry.Register(storeRegistry.StoreDir{Path: "store/work", Owner: "fsmonitor-regression-test"}); err != nil &&
		!errors.Is(err, storeRegistry.ErrDuplicateDir) {
		t.Fatalf("注册 store/work 失败: %v", err)
	}

	content := []byte("same-fingerprint-regression-content")
	aRel, bRel, cRel := "store/work/A/orig.mp4", "store/work/B/copy.mp4", "store/work/C/moved.mp4"
	writeLibFile(t, workDir, aRel, content)
	writeLibFile(t, workDir, bRel, content)

	fp, err := fingerprint.NewHeadComputer().Fingerprint(ctx, filepath.Join(workDir, filepath.FromSlash(aRel)))
	if err != nil {
		t.Fatalf("算指纹失败: %v", err)
	}
	rowA := insertFingerprintRow(t, svc, aRel, fp.Digest, true)
	rowB := insertFingerprintRow(t, svc, bRel, fp.Digest, true)

	// 外部移动 B：模拟 Windows fsnotify 拆分形态（运行时不产 ChangeMove，correlator.go 决策与约束）
	if err := os.MkdirAll(filepath.Join(workDir, "store", "work", "C"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(workDir, filepath.FromSlash(bRel)), filepath.Join(workDir, filepath.FromSlash(cRel))); err != nil {
		t.Fatal(err)
	}

	correlator := fsmonitor.NewCorrelator(fingerprint.NewHeadComputer(), fsmonReaderAdapter{svc}, func() string { return workDir })

	// ① 新建腿：候选源活性检查命中源已失活的 B
	sc := correlator.Process(ctx, fsmonitor.FileChange{Kind: fsmonitor.ChangeCreate, Path: cRel, DetectedAt: 100})
	if sc == nil || sc.Kind != fsmonitor.SemanticMove || sc.StoreID != rowB.GetID() || sc.FromPath != bRel {
		t.Fatalf("新建腿应产 SemanticMove(B id=%d, from=%s)，实际 %+v", rowB.GetID(), bRel, sc)
	}

	// ② 删除腿（真 Remove）：被去重窗口吸收，B 行不被软删
	if sc2 := correlator.Process(ctx, fsmonitor.FileChange{Kind: fsmonitor.ChangeRemove, Path: bRel, DetectedAt: 101}); sc2 != nil {
		t.Fatalf("B 旧路径删除腿应被移动去重吸收，实际产出 %+v（将误软删 B）", sc2)
	}

	// ③ 自动修复 sync（store:Move 默认动作）经真实修复管理器执行
	rm := fsmonitor.NewRepairManager(fsmonRepairerAdapter{svc}, nil, nil, func() string { return workDir })
	pendingID := rm.Enqueue(sc)
	if pendingID == 0 {
		t.Fatal("store Move 应入队（repairer 就绪）")
	}
	if err := rm.Confirm(ctx, pendingID, fsmonitor.ActionSync); err != nil {
		t.Fatalf("sync 确认失败: %v", err)
	}

	// A 行：路径与指纹不动（修复前此处被改写为 B 新位——记录层串位核心断言）
	gotA := getRowById(t, svc, rowA.GetID())
	if !gotA.FilePath.Valid || gotA.FilePath.String != aRel {
		t.Fatalf("A 行路径不得被改写（应仍为 %s），实际 %v", aRel, gotA.FilePath)
	}
	if !gotA.ContentFingerprint.Valid || gotA.ContentFingerprint.String != fp.Digest {
		t.Fatalf("A 行指纹不得被改写，实际 %v", gotA.ContentFingerprint)
	}
	if got, err := svc.GetByFilePathComplete(ctx, aRel); err != nil || got == nil || got.GetID() != rowA.GetID() {
		t.Fatalf("A 行应仍可按路径正常查得，实际 got=%v err=%v", got, err)
	}

	// B 行：未被软删，最终指向 B 新位
	gotB := getRowById(t, svc, rowB.GetID())
	if gotB.DeletedAt != 0 {
		t.Fatalf("B 行不得被软删，实际 deleted_at=%v", gotB.DeletedAt)
	}
	if !gotB.FilePath.Valid || gotB.FilePath.String != cRel {
		t.Fatalf("B 行应指向新位 %s，实际 %v", cRel, gotB.FilePath)
	}

	// ④ 两份实际文件互不串改
	if got, err := os.ReadFile(filepath.Join(workDir, filepath.FromSlash(aRel))); err != nil || string(got) != string(content) {
		t.Fatalf("A 原位文件不得被串改，实际 err=%v len=%d", err, len(got))
	}
	if got, err := os.ReadFile(filepath.Join(workDir, filepath.FromSlash(cRel))); err != nil || string(got) != string(content) {
		t.Fatalf("B 新位文件不得被串改，实际 err=%v len=%d", err, len(got))
	}
}
