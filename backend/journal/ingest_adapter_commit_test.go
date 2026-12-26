package journal

import (
	"context"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

type fakeWorkInfoTxSaver struct {
	afterCalls int
}

func (f *fakeWorkInfoTxSaver) SaveWorkInfoInTx(_ context.Context, _ *entity.Task, _ *entity.WorkTask, _ *sdkdto.WorkResponse) (int64, error) {
	return 42, nil
}

func (f *fakeWorkInfoTxSaver) AfterSaveWorkInfoCommitted(_ *entity.WorkTask, _ *sdkdto.WorkResponse) {
	f.afterCalls++
}

// TestAfterWorkInfoCommitLeavesIngestEventToOutbox 提交后回调只触发异步同步，不再自行
// 落 work_ingested 账行：下载提交的入库事件由持久 outbox 在同一业务事务内登记并投递，
// 否则一次提交会留下两条 work_ingested 账行（实机 smoke2 复现）。
func TestAfterWorkInfoCommitLeavesIngestEventToOutbox(t *testing.T) {
	_, repo := newTestService(t)
	f := &fakeWorkInfoTxSaver{}
	d := NewSaveWorkInfoTxCommitter(f)

	d.AfterWorkInfoCommit(nil, nil, 42)

	if f.afterCalls != 1 {
		t.Fatalf("提交后异步同步应调用一次，实际 %d", f.afterCalls)
	}
	if n := countRows(t, repo); n != 0 {
		t.Fatalf("AfterWorkInfoCommit 不应自行写入库事件账行，实际 %d 行", n)
	}
}
