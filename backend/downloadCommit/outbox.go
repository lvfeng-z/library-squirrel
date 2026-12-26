package downloadCommit

// 提交后可靠事件 outbox：与业务事务同登记（稳定事件键唯一），提交后才投递；投递成功即删除
// 待发行，崩溃在「投递成功→删除待发行」之间时由启动重放再次投递，接收端在同一事务以唯一
// 键去重只产生一次业务效果。outbox 行独立于提交记录与叶终态销记保留。

import (
	"context"
	"errors"
	"fmt"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// OutboxPublisher 事件接收端（journal.Service.AppendOnce 实现）：同事务唯一键去重投递。
type OutboxPublisher interface {
	DeliverOnce(ctx context.Context, eventKey, eventType string, subjectID int64, payload string) error
}

// OutboxParams 待发事件登记参数
type OutboxParams struct {
	EventKey    string
	ExecutionID string
	TaskID      int64
	EventType   string
	SubjectID   int64
	Payload     string
}

// SetOutboxPublisher 注入事件投递端（app.go 装配 journal 去重追加适配器）
func (s *Service) SetOutboxPublisher(p OutboxPublisher) { s.outboxPublisher = p }

// EnqueueOutbox 在调用方业务事务内登记待发事件。event_key 唯一，重复登记幂等忽略。
func (s *Service) EnqueueOutbox(ctx context.Context, p OutboxParams) error {
	if _, ok := ctx.Value(database.TxKey).(*gorm.DB); !ok {
		return errors.New("EnqueueOutbox 须在调用方业务事务内调用")
	}
	if p.EventKey == "" || p.EventType == "" || p.SubjectID <= 0 {
		return fmt.Errorf("待发事件缺少事件键/类型/对象(eventKey=%q type=%q subject=%d)", p.EventKey, p.EventType, p.SubjectID)
	}
	row := entity.NewDownloadCommitOutbox()
	row.EventKey = p.EventKey
	row.ExecutionID = p.ExecutionID
	row.TaskID = p.TaskID
	row.EventType = p.EventType
	row.SubjectID = p.SubjectID
	row.Payload = p.Payload
	return s.repo.dbFromCtx(ctx).WithContext(ctx).
		Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "event_key"}}, DoNothing: true}).
		Create(row).Error
}

// OutboxReport 一轮待发事件投递结果
type OutboxReport struct {
	Delivered int
	Failed    int
}

// PublishOutbox 投递当前待发事件（业务事务提交后调用；启动恢复时重放）。投递失败保留待发
// 行（attempts/last_error 留痕）下次重试；投递成功后删除待发行，删除失败时行保留、下次
// 重复投递由接收端唯一键去重（不重复产生业务效果）。
func (s *Service) PublishOutbox(ctx context.Context) OutboxReport {
	var report OutboxReport
	if s.outboxPublisher == nil {
		logger.Log.Warnw("下载提交待发事件投递端未装配（待发行保留，装配后重放）")
		return report
	}
	db := s.repo.DB().WithContext(ctx)
	var rows []*entity.DownloadCommitOutbox
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		logger.Log.Warnw("读取下载提交待发事件失败（下次重试）", "error", err)
		report.Failed++
		return report
	}
	for _, row := range rows {
		if err := s.outboxPublisher.DeliverOnce(ctx, row.EventKey, row.EventType, row.SubjectID, row.Payload); err != nil {
			report.Failed++
			logger.Log.Warnw("下载提交待发事件投递失败（待发行保留，下次重试）",
				"eventKey", row.EventKey, "error", err)
			_ = db.Model(&entity.DownloadCommitOutbox{}).Where("id = ?", row.ID).Updates(map[string]any{
				"attempts":   gorm.Expr("attempts + 1"),
				"last_error": truncateError(err.Error()),
			}).Error
			continue
		}
		// 阶段4 验收 A11 强杀点（仅 LIBSQ_TEST_FAULT=outbox_crash_after_deliver 生效，
		// 未设置环境变量零行为差异）：接收端已消费（唯一键去重落账）、发送方尚未确认
		// （待发行未删除）——强杀后重启重放由接收端去重，验证只一次业务效果。
		crashPointAfterOutboxDeliver(row.EventKey)
		if err := db.Where("id = ?", row.ID).Delete(&entity.DownloadCommitOutbox{}).Error; err != nil {
			report.Failed++
			logger.Log.Warnw("下载提交待发事件投递成功但删除待发行失败（下次重放由接收端去重）",
				"eventKey", row.EventKey, "error", err)
			continue
		}
		report.Delivered++
	}
	return report
}

func truncateError(s string) string {
	const maxRunes = 500
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes])
	}
	return s
}
