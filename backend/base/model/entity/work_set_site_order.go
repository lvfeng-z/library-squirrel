package entity

import "database/sql"

// WorkSetMemberSiteOrderState 作品集成员的排序现态投影行（原站序 diff 同步的读取基线）。
// 成员关联行（re_work_work_set）JOIN 其作品行（work）：work 侧按 site_id 与软删过滤——
// 与 ListBySiteAndSiteWorkIDs 的「同站匹配 + 活跃行」语义逐条对齐，跨站挂联成员
// （work.site_id ≠ 同步站点）与软删作品成员天然排除，不进入 diff
type WorkSetMemberSiteOrderState struct {
	WorkID        int64          `gorm:"column:work_id"`         // 作品内部 DB ID（写回目标键）
	SiteWorkID    sql.NullString `gorm:"column:site_work_id"`    // 作品站点身份键（与插件全序条目对齐）
	SiteSortOrder sql.NullInt64  `gorm:"column:site_sort_order"` // 成员当前原站序（NULL=从未同步）
}

// WorkSetMissingSiteOrderPair 存在 site_sort_order 缺失成员的 (站点, 作品集) 对
// （重启恢复扫描投影：待办可从库态重建，无需持久化队列）
type WorkSetMissingSiteOrderPair struct {
	SiteID        int64  `gorm:"column:site_id"`          // 作品集归属站点（成员作品的站点轨）
	SiteWorkSetID string `gorm:"column:site_work_set_id"` // 作品集站点侧身份键（插件拉取寻址）
}
