package fsmonitor

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/library-squirrel/backend/util/fingerprint"
)

// stubFingerprinter 测试用指纹器：返回固定摘要（processMove 不用指纹，仅供 Process 非 nil 守卫通过）。
type stubFingerprinter struct{ digest string }

func (s stubFingerprinter) Fingerprint(ctx context.Context, absPath string) (fingerprint.Fingerprint, error) {
	return fingerprint.Fingerprint{Digest: s.digest}, nil
}

// mockStoreReader 测试用 StoreReader：按路径表查记录。
type mockStoreReader struct {
	byPath map[string]StoreRecord
}

func (m mockStoreReader) GetByFilePathComplete(ctx context.Context, filePath string) (*StoreRecord, error) {
	if r, ok := m.byPath[filePath]; ok {
		rec := r
		return &rec, nil
	}
	return nil, nil
}
func (m mockStoreReader) ListByFingerprint(ctx context.Context, fingerprint string, excludePath string) ([]StoreRecord, error) {
	var out []StoreRecord
	for _, r := range m.byPath {
		if r.ContentFingerprint == fingerprint && r.FilePath != excludePath {
			out = append(out, r)
		}
	}
	// 模拟生产契约 ORDER BY id 升序（persistentStore.ListByFingerprint 确定性排序）
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func (m mockStoreReader) ListValidComplete(ctx context.Context) ([]StoreRecord, error) {
	return nil, nil
}

func newTestCorrelator(store map[string]StoreRecord) *Correlator {
	return NewCorrelator(stubFingerprinter{digest: "fp"}, mockStoreReader{byPath: store}, func() string { return "X:/wd" })
}

// TestProcessMove_TrackedFile 验证：DB 有旧路径记录时，USN 已配对的 ChangeMove 产 SemanticMove（不依赖指纹）。
func TestProcessMove_TrackedFile(t *testing.T) {
	store := map[string]StoreRecord{
		"store/work/A/旧.jpg": {ID: 42, FilePath: "store/work/A/旧.jpg", ContentFingerprint: "fp"},
	}
	c := newTestCorrelator(store)
	sc := c.Process(context.Background(), FileChange{
		Kind: ChangeMove, Path: "store/work/A/旧.jpg", ToPath: "store/work/B/新.jpg", DetectedAt: 100,
	})
	if sc == nil {
		t.Fatal("期望产 SemanticMove，got nil")
	}
	if sc.Kind != SemanticMove {
		t.Fatalf("Kind = %v want SemanticMove", sc.Kind)
	}
	if sc.FromPath != "store/work/A/旧.jpg" || sc.ToPath != "store/work/B/新.jpg" {
		t.Fatalf("路径错误: From=%q To=%q", sc.FromPath, sc.ToPath)
	}
	if sc.StoreID != 42 {
		t.Fatalf("StoreID = %d want 42", sc.StoreID)
	}
	if sc.DetectedAt != 100 {
		t.Fatalf("DetectedAt = %d want 100", sc.DetectedAt)
	}
}

// TestProcessMove_UntrackedFile 验证：DB 无旧路径记录（非本库文件 rename）→ 不报告（对账兜底）。
func TestProcessMove_UntrackedFile(t *testing.T) {
	c := newTestCorrelator(map[string]StoreRecord{})
	sc := c.Process(context.Background(), FileChange{
		Kind: ChangeMove, Path: "store/work/外部/x.jpg", ToPath: "store/work/外部/y.jpg",
	})
	if sc != nil {
		t.Fatalf("非本库文件 rename 应返回 nil，got %+v", sc)
	}
}

// TestProcessMove_Directory 验证：ChangeMove(IsDir) 返回 nil（目录改名走 ChangeCreate+processDirCreate，不经此分支）。
func TestProcessMove_Directory(t *testing.T) {
	// 即便目录路径碰巧在 DB（实际不会，目录无记录），IsDir 也应短路返回 nil
	store := map[string]StoreRecord{
		"store/work/旧目录": {ID: 1, FilePath: "store/work/旧目录"},
	}
	c := newTestCorrelator(store)
	sc := c.Process(context.Background(), FileChange{
		Kind: ChangeMove, IsDir: true, Path: "store/work/旧目录", ToPath: "store/work/新目录",
	})
	if sc != nil {
		t.Fatalf("目录 ChangeMove 应返回 nil（走 processDirCreate），got %+v", sc)
	}
}

// TestProcessCreate_Regression 回归：ChangeCreate 仍按指纹配对产 SemanticMove/Untracked。
func TestProcessCreate_Regression(t *testing.T) {
	store := map[string]StoreRecord{
		"store/work/old.jpg": {ID: 7, FilePath: "store/work/old.jpg", ContentFingerprint: "fp"},
	}
	// stubFingerprinter 返回 "fp"，命中 DB 同指纹旧记录 → Move
	c := NewCorrelator(stubFingerprinter{digest: "fp"}, mockStoreReader{byPath: store}, func() string { return "X:/wd" })
	sc := c.Process(context.Background(), FileChange{
		Kind: ChangeCreate, Path: "store/work/new.jpg", DetectedAt: 5,
	})
	if sc == nil || sc.Kind != SemanticMove || sc.StoreID != 7 {
		t.Fatalf("Create 回归：期望 SemanticMove(storeID=7)，got %+v", sc)
	}
}

// TestProcessRemove_Regression 回归：ChangeRemove 查 DB 路径命中 → SemanticDelete。
func TestProcessRemove_Regression(t *testing.T) {
	store := map[string]StoreRecord{
		"store/work/gone.jpg": {ID: 9, FilePath: "store/work/gone.jpg"},
	}
	c := newTestCorrelator(store)
	sc := c.Process(context.Background(), FileChange{
		Kind: ChangeRemove, Path: "store/work/gone.jpg", DetectedAt: 8,
	})
	if sc == nil || sc.Kind != SemanticDelete || sc.StoreID != 9 {
		t.Fatalf("Remove 回归：期望 SemanticDelete(storeID=9)，got %+v", sc)
	}
}

// TestProcess_NilDeps 验证：Fingerprinter 或 StoreReader 为 nil 时 Process 降级返回 nil。
func TestProcess_NilDeps(t *testing.T) {
	c := NewCorrelator(nil, nil, func() string { return "X:/wd" })
	sc := c.Process(context.Background(), FileChange{Kind: ChangeMove, Path: "a", ToPath: "b"})
	if sc != nil {
		t.Fatalf("能力 nil 时应降级返回 nil，got %+v", sc)
	}
}

// TestProcessCreate_SameFingerprintTwoCopiesMoveB 同指纹双副本误关联回归（VERIFY-host-fingerprint 路3，
// 修复前红：指纹首条命中仍在原位的 A 记录 → A 被改写到 B 新位、删除腿再软删 B，记录层双错位）。
// 场景：A、B 两份库内副本同指纹（A 先入库 id 小），外部移动 B（旧路径已空），新路径以未配对
// ChangeCreate 到达。修复后：候选源活性检查跳过源仍在盘的 A，命中源已失活的 B；随后的 B 旧路径
// Remove 被 recentMoves 去重窗口吸收，不再软删 B（两腿不双错位）。
func TestProcessCreate_SameFingerprintTwoCopiesMoveB(t *testing.T) {
	workDir := t.TempDir()
	aRel := "store/work/A/orig.mp4"
	bRel := "store/work/B/copy.mp4"
	if err := os.MkdirAll(filepath.Join(workDir, "store", "work", "A"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A 副本仍在盘（源活跃）；B 旧路径已空（源失活，模拟已被移走）
	if err := os.WriteFile(filepath.Join(workDir, "store", "work", "A", "orig.mp4"), []byte("same"), 0o644); err != nil {
		t.Fatal(err)
	}
	reader := mockStoreReader{byPath: map[string]StoreRecord{
		aRel: {ID: 1, FilePath: aRel, ContentFingerprint: "fp"},
		bRel: {ID: 2, FilePath: bRel, ContentFingerprint: "fp"},
	}}
	c := NewCorrelator(stubFingerprinter{digest: "fp"}, reader, func() string { return workDir })
	sc := c.Process(context.Background(), FileChange{Kind: ChangeCreate, Path: "store/work/C/moved.mp4", DetectedAt: 10})
	if sc == nil || sc.Kind != SemanticMove {
		t.Fatalf("B 源失活应判 SemanticMove，got %+v", sc)
	}
	if sc.StoreID != 2 || sc.FromPath != bRel {
		t.Fatalf("应命中源已失活的 B(id=2, %s)，got StoreID=%d FromPath=%q（不得误关联在位的 A）", bRel, sc.StoreID, sc.FromPath)
	}
	// 删除腿（真 Remove）应被去重吸收：B 记录不再被软删
	if sc2 := c.Process(context.Background(), FileChange{Kind: ChangeRemove, Path: bRel, DetectedAt: 11}); sc2 != nil {
		t.Fatalf("B 旧路径 Remove 应被移动去重窗口吸收，实际产出 %+v（将误软删 B）", sc2)
	}
}

// TestProcessCreate_SameFingerprintAllAliveUntracked 纯外部复制形态（路1-②）：库内已有两份同指纹
// 副本且都在盘，新出现的同指纹文件不得判移动改写任一在位记录 → Untracked。
func TestProcessCreate_SameFingerprintAllAliveUntracked(t *testing.T) {
	workDir := t.TempDir()
	aRel := "store/work/A/orig.mp4"
	bRel := "store/work/B/copy.mp4"
	for _, rel := range []string{aRel, bRel} {
		abs := filepath.Join(workDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("same"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reader := mockStoreReader{byPath: map[string]StoreRecord{
		aRel: {ID: 1, FilePath: aRel, ContentFingerprint: "fp"},
		bRel: {ID: 2, FilePath: bRel, ContentFingerprint: "fp"},
	}}
	c := NewCorrelator(stubFingerprinter{digest: "fp"}, reader, func() string { return workDir })
	sc := c.Process(context.Background(), FileChange{Kind: ChangeCreate, Path: "store/work/C/外部.mp4", DetectedAt: 10})
	if sc == nil || sc.Kind != SemanticUntracked || sc.ToPath != "store/work/C/外部.mp4" {
		t.Fatalf("全部候选源仍在盘应判 Untracked，got %+v", sc)
	}
}

// TestProcessCreate_DeleteLegFirstNoMisassign 删除腿先到的次序语义：B 记录已被删除腿软删
// （指纹查询不再返回），新建腿仅剩在位的 A 候选 → 源活性检查跳过 A，判 Untracked——
// 不得把错位转嫁 A（最小正确语义：B 行保持软删终态、新位文件按外部新增处理，交人工/重导）。
func TestProcessCreate_DeleteLegFirstNoMisassign(t *testing.T) {
	workDir := t.TempDir()
	aRel := "store/work/A/orig.mp4"
	if err := os.MkdirAll(filepath.Join(workDir, "store", "work", "A"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "store", "work", "A", "orig.mp4"), []byte("same"), 0o644); err != nil {
		t.Fatal(err)
	}
	// B 行已被删除腿 ack 软删 → 指纹查询（GORM 软删 scope）不返回，候选集仅 A
	reader := mockStoreReader{byPath: map[string]StoreRecord{
		aRel: {ID: 1, FilePath: aRel, ContentFingerprint: "fp"},
	}}
	c := NewCorrelator(stubFingerprinter{digest: "fp"}, reader, func() string { return workDir })
	sc := c.Process(context.Background(), FileChange{Kind: ChangeCreate, Path: "store/work/C/moved.mp4", DetectedAt: 10})
	if sc == nil || sc.Kind != SemanticUntracked {
		t.Fatalf("仅剩在位候选应判 Untracked（不转嫁 A），got %+v", sc)
	}
	if sc.StoreID != 0 {
		t.Fatalf("Untracked 不应携带 StoreID，got %d", sc.StoreID)
	}
}

// TestProcessCreate_FingerprintCandidatesDeterministic 首条确定性：多个源均已失活的候选中
// 取 id 最小者（入库序）——不再依赖引擎扫描序（「碰巧正确」消除）。
func TestProcessCreate_FingerprintCandidatesDeterministic(t *testing.T) {
	store := map[string]StoreRecord{
		"store/work/A/first.mp4":  {ID: 1, FilePath: "store/work/A/first.mp4", ContentFingerprint: "fp"},
		"store/work/B/second.mp4": {ID: 2, FilePath: "store/work/B/second.mp4", ContentFingerprint: "fp"},
	}
	c := NewCorrelator(stubFingerprinter{digest: "fp"}, mockStoreReader{byPath: store}, func() string { return t.TempDir() })
	sc := c.Process(context.Background(), FileChange{Kind: ChangeCreate, Path: "store/work/C/moved.mp4", DetectedAt: 10})
	if sc == nil || sc.Kind != SemanticMove || sc.StoreID != 1 || sc.FromPath != "store/work/A/first.mp4" {
		t.Fatalf("多失活候选应确定性取 id 最小者 id=1，got %+v", sc)
	}
}
