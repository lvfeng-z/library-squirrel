package persistentStore

// 下载提交记录保护投影与通用入库恢复的协同：被未收口提交记录关联的登记行跳过通用
// 撤回（保全在途提交的文件）；保护范围无法确定时整轮跳过；保护解除后照常收口。

import (
	"context"
	"testing"

	domain "github.com/library-squirrel/backend/base/model/entity"
)

type fakeCommitProtection struct {
	ids      []int64
	complete bool
}

func (f *fakeCommitProtection) ProtectedIngestIntentIDs() ([]int64, bool) {
	return f.ids, f.complete
}

func TestRecoverIngestSkipsCommitProtectedJournals(t *testing.T) {
	svc, workDir, _ := newIngestTxTestService(t)
	ctx := context.Background()
	insertJournal(t, svc, "store/work/protected.mp4", "staging/download/protected", workDir, domain.AbortActionDiscard)
	insertJournal(t, svc, "store/work/free.mp4", "staging/download/free", workDir, domain.AbortActionDiscard)
	protected := journalByFilePath(t, svc, "store/work/protected.mp4")
	if protected == nil {
		t.Fatalf("播种受保护登记行失败")
	}
	writeFileAt(t, workDir, "store/work/protected.mp4", "in-flight")
	writeFileAt(t, workDir, "store/work/free.mp4", "stale")

	protection := &fakeCommitProtection{ids: []int64{protected.GetID()}, complete: true}
	svc.SetCommitProtection(protection)
	n, err := svc.RecoverIngest(ctx)
	if err != nil {
		t.Fatalf("恢复执行失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("仅未被提交记录关联的登记行应被通用恢复收口，n=%d", n)
	}
	if journalByFilePath(t, svc, "store/work/protected.mp4") == nil {
		t.Fatal("被提交记录关联的登记行必须保留待其提交记录收口")
	}
	assertFileContent(t, workDir, "store/work/protected.mp4", "in-flight")
	if journalByFilePath(t, svc, "store/work/free.mp4") != nil {
		t.Fatal("未受保护登记行应收口删除")
	}
	assertFileGone(t, workDir, "store/work/free.mp4")

	// 保护范围无法确定：整轮跳过（宁留勿毁），新增可收口行也不动
	insertJournal(t, svc, "store/work/free2.mp4", "staging/download/free2", workDir, domain.AbortActionDiscard)
	writeFileAt(t, workDir, "store/work/free2.mp4", "pending")
	protection.complete = false
	if n, err := svc.RecoverIngest(ctx); err != nil || n != 0 {
		t.Fatalf("保护范围不确定时整轮应跳过，n=%d err=%v", n, err)
	}
	if journalByFilePath(t, svc, "store/work/protected.mp4") == nil || journalByFilePath(t, svc, "store/work/free2.mp4") == nil {
		t.Fatal("保护范围不确定时全部登记行应保全")
	}
	assertFileContent(t, workDir, "store/work/protected.mp4", "in-flight")
	assertFileContent(t, workDir, "store/work/free2.mp4", "pending")

	// 保护解除（记录已收口/销记）：通用恢复按原协议收口剩余登记行
	protection.ids = nil
	protection.complete = true
	n, err = svc.RecoverIngest(ctx)
	if err != nil || n != 2 {
		t.Fatalf("保护解除后应恢复剩余 2 条，n=%d err=%v", n, err)
	}
	if journalByFilePath(t, svc, "store/work/protected.mp4") != nil || journalByFilePath(t, svc, "store/work/free2.mp4") != nil {
		t.Fatal("保护解除后登记行应已收口")
	}
	assertFileGone(t, workDir, "store/work/protected.mp4")
	assertFileGone(t, workDir, "store/work/free2.mp4")
}
