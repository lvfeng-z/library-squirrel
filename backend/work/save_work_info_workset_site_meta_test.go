package work

import (
	"context"
	"database/sql"
	"testing"

	entity2 "github.com/library-squirrel/backend/base/model/entity"
	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"

	"gorm.io/gorm"
)

// ========== 作品集声明站点侧元数据（契约 23 五个 optional 字段）与封面「集无封面才写」集成测试 ==========
// 覆盖方案场景1–7 与边界条件：optional presence 映射（不填保留/填空串清空）、同批重复键首个携带者、
// 跨站引用不写新字段、封面仅在无封面时写且所指作品须在传递包含内、封面指向声明者本作品（证明
// 自身落库+建关联之后求值）。

func strPtr(s string) *string { return &s }

func int64Ptr(v int64) *int64 { return &v }

// findWorkSetRow 按站点键回查活行作品集（失败即 Fatal）
func findWorkSetRow(t *testing.T, db *gorm.DB, siteId int64, siteWorkSetId string) *entity2.WorkSet {
	t.Helper()
	var ws entity2.WorkSet
	if err := db.Where("site_id = ? AND site_work_set_id = ? AND deleted_at = 0", siteId, siteWorkSetId).First(&ws).Error; err != nil {
		t.Fatalf("回查作品集失败 siteWorkSetId=%s: %v", siteWorkSetId, err)
	}
	return &ws
}

// seedWorkRow 直接插作品行（站点键可解析的「已入库作品」，封面引用/成员目标 seed 用）
func seedWorkRow(t *testing.T, db *gorm.DB, siteId int64, siteWorkId string) int64 {
	t.Helper()
	w := entity2.NewWork()
	w.SiteID = sql.NullInt64{Int64: siteId, Valid: true}
	w.SiteWorkID = sql.NullString{String: siteWorkId, Valid: true}
	if err := db.Create(w).Error; err != nil {
		t.Fatalf("插作品行失败 siteWorkId=%s: %v", siteWorkId, err)
	}
	return w.GetID()
}

// saveWorkDeclaring 以作品集声明入库一件作品（返回作品 DB ID）；siteWorkId 由调用方保证站点内唯一
func saveWorkDeclaring(t *testing.T, svc *Service, siteId int64, siteWorkId string, workSets []*sdkdto.TaskWorkSetDTO) int64 {
	t.Helper()
	task, wt := newWorkTaskOfSite(siteId)
	workResp := &sdkdto.WorkResponse{
		Work:     &sdkdto.WorkDTO{SiteWorkId: &siteWorkId, SiteWorkName: &siteWorkId},
		WorkSets: workSets,
	}
	workId, err := svc.saveWorkInfoInTx(context.Background(), task, wt, workResp)
	if err != nil {
		t.Fatalf("入库作品失败 siteWorkId=%s: %v", siteWorkId, err)
	}
	return workId
}

// TestSaveWorkInfoWorkSetSiteFieldsWritten 场景2：站点作者/简介/两个时间写入对应列
func TestSaveWorkInfoWorkSetSiteFieldsWritten(t *testing.T) {
	svc, db := newCrossSiteTestEnv(t)
	pixiv := seedSite(t, db, "pixiv")

	saveWorkDeclaring(t, svc, pixiv.GetID(), "work-1", []*sdkdto.TaskWorkSetDTO{{
		SiteWorkSetId:          "ws-1",
		WorkSetName:            "集名",
		SiteAuthorId:           strPtr("author-1"),
		SiteWorkSetDescription: strPtr("简介正文"),
		SiteUploadTime:         int64Ptr(111),
		SiteUpdateTime:         int64Ptr(222),
	}})

	ws := findWorkSetRow(t, db, pixiv.GetID(), "ws-1")
	if !ws.SiteAuthorID.Valid || ws.SiteAuthorID.String != "author-1" {
		t.Fatalf("site_author_id 应写入 author-1，实际 %+v", ws.SiteAuthorID)
	}
	if !ws.SiteWorkSetDescription.Valid || ws.SiteWorkSetDescription.String != "简介正文" {
		t.Fatalf("site_work_set_description 应写入简介正文，实际 %+v", ws.SiteWorkSetDescription)
	}
	if !ws.SiteUploadTime.Valid || ws.SiteUploadTime.Int64 != 111 {
		t.Fatalf("site_upload_time 应写入 111，实际 %+v", ws.SiteUploadTime)
	}
	if !ws.SiteUpdateTime.Valid || ws.SiteUpdateTime.Int64 != 222 {
		t.Fatalf("site_update_time 应写入 222，实际 %+v", ws.SiteUpdateTime)
	}
}

// TestSaveWorkInfoWorkSetOptionalUnfilledKeepsThenEmptyClears 场景1+3：不填新字段时四个站点侧列
// 保留「别的通道」已写入的值；填了空串/0 才清空为 NULL；名称仍每声明覆盖
func TestSaveWorkInfoWorkSetOptionalUnfilledKeepsThenEmptyClears(t *testing.T) {
	svc, db := newCrossSiteTestEnv(t)
	pixiv := seedSite(t, db, "pixiv")

	// 「别的通道」先写入的集行（模拟压缩包导入等），四列均非空
	seed := entity2.NewWorkSet()
	seed.SiteID = sql.NullInt64{Int64: pixiv.GetID(), Valid: true}
	seed.SiteWorkSetID = sql.NullString{String: "ws-keep", Valid: true}
	seed.SiteWorkSetName = sql.NullString{String: "旧名", Valid: true}
	seed.SiteAuthorID = sql.NullString{String: "author-old", Valid: true}
	seed.SiteWorkSetDescription = sql.NullString{String: "desc-old", Valid: true}
	seed.SiteUploadTime = sql.NullInt64{Int64: 11, Valid: true}
	seed.SiteUpdateTime = sql.NullInt64{Int64: 22, Valid: true}
	if err := db.Create(seed).Error; err != nil {
		t.Fatalf("预置集行失败: %v", err)
	}

	// 场景1：新字段全不填（指针 nil）→ 四列维持旧值，名称照旧覆盖
	saveWorkDeclaring(t, svc, pixiv.GetID(), "work-unfilled", []*sdkdto.TaskWorkSetDTO{{
		SiteWorkSetId: "ws-keep",
		WorkSetName:   "新名",
	}})
	ws := findWorkSetRow(t, db, pixiv.GetID(), "ws-keep")
	if ws.SiteWorkSetName.String != "新名" {
		t.Fatalf("名称应覆盖为新名，实际 %q", ws.SiteWorkSetName.String)
	}
	if !ws.SiteAuthorID.Valid || ws.SiteAuthorID.String != "author-old" {
		t.Fatalf("不填作者时应在库值保留 author-old，实际 %+v", ws.SiteAuthorID)
	}
	if !ws.SiteWorkSetDescription.Valid || ws.SiteWorkSetDescription.String != "desc-old" {
		t.Fatalf("不填简介时应在库值保留 desc-old，实际 %+v", ws.SiteWorkSetDescription)
	}
	if !ws.SiteUploadTime.Valid || ws.SiteUploadTime.Int64 != 11 {
		t.Fatalf("不填上传时间时应在库值保留 11，实际 %+v", ws.SiteUploadTime)
	}
	if !ws.SiteUpdateTime.Valid || ws.SiteUpdateTime.Int64 != 22 {
		t.Fatalf("不填更新时间时应在库值保留 22，实际 %+v", ws.SiteUpdateTime)
	}

	// 场景3：填空串/0 → 清空为 NULL（指针非 nil 即「填了」）
	saveWorkDeclaring(t, svc, pixiv.GetID(), "work-emptied", []*sdkdto.TaskWorkSetDTO{{
		SiteWorkSetId:          "ws-keep",
		WorkSetName:            "新名2",
		SiteAuthorId:           strPtr(""),
		SiteWorkSetDescription: strPtr(""),
		SiteUploadTime:         int64Ptr(0),
		SiteUpdateTime:         int64Ptr(0),
	}})
	ws = findWorkSetRow(t, db, pixiv.GetID(), "ws-keep")
	if ws.SiteAuthorID.Valid || ws.SiteWorkSetDescription.Valid || ws.SiteUploadTime.Valid || ws.SiteUpdateTime.Valid {
		t.Fatalf("填空串/0 应清空四列，实际 author=%+v desc=%+v upload=%+v update=%+v",
			ws.SiteAuthorID, ws.SiteWorkSetDescription, ws.SiteUploadTime, ws.SiteUpdateTime)
	}
}

// TestSaveWorkInfoWorkSetCoverWrittenWhenEmpty 场景4 + 自身落库后求值：集无封面时写入；封面指认
// 声明者本作品——本作品落库与其成员关联已在封面求值前完成，故必可解析
func TestSaveWorkInfoWorkSetCoverWrittenWhenEmpty(t *testing.T) {
	svc, db := newCrossSiteTestEnv(t)
	pixiv := seedSite(t, db, "pixiv")

	workId := saveWorkDeclaring(t, svc, pixiv.GetID(), "work-self", []*sdkdto.TaskWorkSetDTO{{
		SiteWorkSetId:   "ws-cover",
		WorkSetName:     "集",
		CoverSiteWorkId: strPtr("work-self"),
	}})

	ws := findWorkSetRow(t, db, pixiv.GetID(), "ws-cover")
	if !ws.CoverWorkID.Valid || ws.CoverWorkID.Int64 != workId {
		t.Fatalf("集无封面时应写入声明者本作品 %d，实际 %+v", workId, ws.CoverWorkID)
	}
}

// TestSaveWorkInfoWorkSetCoverKeepsExisting 场景5：集已有封面（用户设置）时不覆盖
func TestSaveWorkInfoWorkSetCoverKeepsExisting(t *testing.T) {
	svc, db := newCrossSiteTestEnv(t)
	pixiv := seedSite(t, db, "pixiv")

	// 用户先设了封面：预置一个集行并指向已入库作品
	userCoverWorkId := seedWorkRow(t, db, pixiv.GetID(), "user-cover-work")
	seed := entity2.NewWorkSet()
	seed.SiteID = sql.NullInt64{Int64: pixiv.GetID(), Valid: true}
	seed.SiteWorkSetID = sql.NullString{String: "ws-has-cover", Valid: true}
	seed.SiteWorkSetName = sql.NullString{String: "集", Valid: true}
	seed.CoverWorkID = sql.NullInt64{Int64: userCoverWorkId, Valid: true}
	if err := db.Create(seed).Error; err != nil {
		t.Fatalf("预置带封面集行失败: %v", err)
	}

	saveWorkDeclaring(t, svc, pixiv.GetID(), "work-declaring", []*sdkdto.TaskWorkSetDTO{{
		SiteWorkSetId:   "ws-has-cover",
		WorkSetName:     "集",
		CoverSiteWorkId: strPtr("work-declaring"),
	}})

	ws := findWorkSetRow(t, db, pixiv.GetID(), "ws-has-cover")
	if !ws.CoverWorkID.Valid || ws.CoverWorkID.Int64 != userCoverWorkId {
		t.Fatalf("已有封面不应被插件声明覆盖（应保持 %d），实际 %+v", userCoverWorkId, ws.CoverWorkID)
	}
}

// TestSaveWorkInfoWorkSetCoverSkippedWhenTargetUnusable 场景6：封面所指作品不在本集传递包含内，
// 或（站点，站点作品标识）解析不到——均不写、不报错、不中断入库
func TestSaveWorkInfoWorkSetCoverSkippedWhenTargetUnusable(t *testing.T) {
	svc, db := newCrossSiteTestEnv(t)
	pixiv := seedSite(t, db, "pixiv")

	// 同站点已入库但不属于该集的作品
	seedWorkRow(t, db, pixiv.GetID(), "outsider-work")

	saveWorkDeclaring(t, svc, pixiv.GetID(), "work-a", []*sdkdto.TaskWorkSetDTO{
		{SiteWorkSetId: "ws-outside", WorkSetName: "集A", CoverSiteWorkId: strPtr("outsider-work")},
		{SiteWorkSetId: "ws-ghost", WorkSetName: "集B", CoverSiteWorkId: strPtr("ghost-work")},
	})

	if ws := findWorkSetRow(t, db, pixiv.GetID(), "ws-outside"); ws.CoverWorkID.Valid {
		t.Fatalf("集外作品不应写入封面，实际 %+v", ws.CoverWorkID)
	}
	if ws := findWorkSetRow(t, db, pixiv.GetID(), "ws-ghost"); ws.CoverWorkID.Valid {
		t.Fatalf("解析不到的作品不应写入封面，实际 %+v", ws.CoverWorkID)
	}
}

// TestSaveWorkInfoWorkSetRepeatDeclarationCoverOnlyFirst 场景7：同一集再次声明时站点侧字段照最新
// 声明覆盖，封面只在首次写入（后续因「已有封面」不再写）
func TestSaveWorkInfoWorkSetRepeatDeclarationCoverOnlyFirst(t *testing.T) {
	svc, db := newCrossSiteTestEnv(t)
	pixiv := seedSite(t, db, "pixiv")

	firstId := saveWorkDeclaring(t, svc, pixiv.GetID(), "work-1", []*sdkdto.TaskWorkSetDTO{{
		SiteWorkSetId:   "ws-repeat",
		WorkSetName:     "v1",
		SiteAuthorId:    strPtr("author-1"),
		CoverSiteWorkId: strPtr("work-1"),
	}})
	secondId := saveWorkDeclaring(t, svc, pixiv.GetID(), "work-2", []*sdkdto.TaskWorkSetDTO{{
		SiteWorkSetId:          "ws-repeat",
		WorkSetName:            "v2",
		SiteAuthorId:           strPtr("author-2"),
		SiteWorkSetDescription: strPtr("desc-2"),
		CoverSiteWorkId:        strPtr("work-2"),
	}})

	ws := findWorkSetRow(t, db, pixiv.GetID(), "ws-repeat")
	if ws.SiteWorkSetName.String != "v2" || ws.SiteAuthorID.String != "author-2" || ws.SiteWorkSetDescription.String != "desc-2" {
		t.Fatalf("再次声明应覆盖站点侧字段，实际 name=%q author=%+v desc=%+v",
			ws.SiteWorkSetName.String, ws.SiteAuthorID, ws.SiteWorkSetDescription)
	}
	if !ws.CoverWorkID.Valid || ws.CoverWorkID.Int64 != firstId {
		t.Fatalf("封面应停在首次写入的作品 %d（第二次声明 %d 不覆盖），实际 %+v", firstId, secondId, ws.CoverWorkID)
	}
}

// TestSaveWorkInfoCrossSiteWorkSetSiteFieldsNotWritten 跨站引用的集：只读挂联，新字段与封面均不写
// （既有「不建行不改行」语义），行保持原值
func TestSaveWorkInfoCrossSiteWorkSetSiteFieldsNotWritten(t *testing.T) {
	svc, db := newCrossSiteTestEnv(t)
	pixiv := seedSite(t, db, "pixiv")
	bili := seedSite(t, db, "bilibili")

	biliWs := entity2.NewWorkSet()
	biliWs.SiteID = sql.NullInt64{Int64: bili.GetID(), Valid: true}
	biliWs.SiteWorkSetID = sql.NullString{String: "bili-ws1", Valid: true}
	biliWs.SiteWorkSetName = sql.NullString{String: "既有集名-不可覆盖", Valid: true}
	biliWs.SiteAuthorID = sql.NullString{String: "既有作者-不可覆盖", Valid: true}
	biliWs.SiteWorkSetDescription = sql.NullString{String: "既有简介-不可覆盖", Valid: true}
	biliWs.SiteUploadTime = sql.NullInt64{Int64: 99, Valid: true}
	biliWs.SiteUpdateTime = sql.NullInt64{Int64: 98, Valid: true}
	if err := db.Create(biliWs).Error; err != nil {
		t.Fatalf("插跨站作品集行失败: %v", err)
	}

	workId := saveWorkDeclaring(t, svc, pixiv.GetID(), "work-cross", []*sdkdto.TaskWorkSetDTO{{
		SiteKey:                "bilibili",
		SiteWorkSetId:          "bili-ws1",
		WorkSetName:            "DTO声明名-不应落库",
		SiteAuthorId:           strPtr("DTO作者-不应落库"),
		SiteWorkSetDescription: strPtr("DTO简介-不应落库"),
		SiteUploadTime:         int64Ptr(1),
		SiteUpdateTime:         int64Ptr(2),
		CoverSiteWorkId:        strPtr("whatever-work"),
	}})

	ws := findWorkSetRow(t, db, bili.GetID(), "bili-ws1")
	if ws.SiteWorkSetName.String != "既有集名-不可覆盖" ||
		ws.SiteAuthorID.String != "既有作者-不可覆盖" ||
		ws.SiteWorkSetDescription.String != "既有简介-不可覆盖" ||
		ws.SiteUploadTime.Int64 != 99 || ws.SiteUpdateTime.Int64 != 98 {
		t.Fatalf("跨站引用的集不应被改写，实际 name=%q author=%q desc=%q upload=%+v update=%+v",
			ws.SiteWorkSetName.String, ws.SiteAuthorID.String, ws.SiteWorkSetDescription.String,
			ws.SiteUploadTime, ws.SiteUpdateTime)
	}
	if ws.CoverWorkID.Valid {
		t.Fatalf("跨站引用不应写封面，实际 %+v", ws.CoverWorkID)
	}
	// 挂联照常（指向既有跨站行）
	if n := countRows(t, db, &entity2.ReWorkWorkSet{}, "work_id = ? AND work_set_id = ?", workId, biliWs.GetID()); n != 1 {
		t.Fatalf("作品集关联应指向既有跨站行，实际 %d 条", n)
	}
	// 不为跨站键造行
	if n := countRows(t, db, &entity2.WorkSet{}, "site_id = ?", bili.GetID()); n != 1 {
		t.Fatalf("跨站作品集不应新建行，实际 %d 行", n)
	}
}

// TestSaveWorkInfoWorkSetDuplicateKeyFirstPresence 同批重复键（同一 siteWorkSetId 在一条声明的
// workSets 里出现多次）：站点侧字段取第一个携带该字段的条目、名称取首次出现，只落一行；
// 封面取第一个满足条件者（首条未声明封面，第二条声明 → 写入）
func TestSaveWorkInfoWorkSetDuplicateKeyFirstPresence(t *testing.T) {
	svc, db := newCrossSiteTestEnv(t)
	pixiv := seedSite(t, db, "pixiv")

	siteWorkId := "work-dup"
	workId := saveWorkDeclaring(t, svc, pixiv.GetID(), siteWorkId, []*sdkdto.TaskWorkSetDTO{
		{
			SiteWorkSetId:  "ws-dup",
			WorkSetName:    "首次名",
			SiteAuthorId:   strPtr("author-first"),
			SiteUploadTime: int64Ptr(11),
		},
		{
			SiteWorkSetId:          "ws-dup",
			WorkSetName:            "次次名",
			SiteAuthorId:           strPtr("author-second"),
			SiteWorkSetDescription: strPtr("desc-second"),
			SiteUpdateTime:         int64Ptr(22),
			CoverSiteWorkId:        strPtr(siteWorkId),
		},
	})

	if n := countRows(t, db, &entity2.WorkSet{}, "site_id = ? AND site_work_set_id = ?", pixiv.GetID(), "ws-dup"); n != 1 {
		t.Fatalf("同批重复键应只落一行，实际 %d 行", n)
	}
	ws := findWorkSetRow(t, db, pixiv.GetID(), "ws-dup")
	if ws.SiteWorkSetName.String != "首次名" {
		t.Fatalf("名称应取首次出现「首次名」，实际 %q", ws.SiteWorkSetName.String)
	}
	if ws.SiteAuthorID.String != "author-first" {
		t.Fatalf("作者应取第一个携带者 author-first，实际 %q", ws.SiteAuthorID.String)
	}
	if ws.SiteWorkSetDescription.String != "desc-second" {
		t.Fatalf("简介只有第二条携带，应写入 desc-second，实际 %q", ws.SiteWorkSetDescription.String)
	}
	if !ws.SiteUploadTime.Valid || ws.SiteUploadTime.Int64 != 11 {
		t.Fatalf("上传时间应取第一条携带值 11，实际 %+v", ws.SiteUploadTime)
	}
	if !ws.SiteUpdateTime.Valid || ws.SiteUpdateTime.Int64 != 22 {
		t.Fatalf("更新时间应取第二条携带值 22，实际 %+v", ws.SiteUpdateTime)
	}
	if !ws.CoverWorkID.Valid || ws.CoverWorkID.Int64 != workId {
		t.Fatalf("封面应由第一条满足条件的声明写入 %d，实际 %+v", workId, ws.CoverWorkID)
	}
	// 重复键的成员关联折叠为一条
	if n := countRows(t, db, &entity2.ReWorkWorkSet{}, "work_id = ? AND work_set_id = ?", workId, ws.GetID()); n != 1 {
		t.Fatalf("重复键的成员关联应折叠为 1 条，实际 %d 条", n)
	}
}

// TestWorkSetWriterUpsertPartialDelegation 守护：测试环境的 WorkSetWriter 真实件（嵌入仓储）与
// 生产 workSetWriterAdapter 同构，UpsertPartial 走仓储按列集落库（未携带列不清空）
func TestWorkSetWriterUpsertPartialDelegation(t *testing.T) {
	svc, db := newCrossSiteTestEnv(t)
	pixiv := seedSite(t, db, "pixiv")

	// 先由声明通道写入作者
	saveWorkDeclaring(t, svc, pixiv.GetID(), "work-1", []*sdkdto.TaskWorkSetDTO{{
		SiteWorkSetId: "ws-1",
		WorkSetName:   "名",
		SiteAuthorId:  strPtr("author-1"),
	}})
	// 再走 writer 的按列集 upsert（只带名称），作者保留
	fresh := entity2.NewWorkSet()
	fresh.SiteID = sql.NullInt64{Int64: pixiv.GetID(), Valid: true}
	fresh.SiteWorkSetID = sql.NullString{String: "ws-1", Valid: true}
	fresh.SiteWorkSetName = sql.NullString{String: "名2", Valid: true}
	if err := svc.workSetWriter.UpsertPartial(context.Background(), fresh, []string{"site_work_set_name"}); err != nil {
		t.Fatalf("UpsertPartial 失败: %v", err)
	}
	got := findWorkSetRow(t, db, pixiv.GetID(), "ws-1")
	if got.SiteWorkSetName.String != "名2" || got.SiteAuthorID.String != "author-1" {
		t.Fatalf("按列集 upsert 应只改名称、保留作者，实际 name=%q author=%q", got.SiteWorkSetName.String, got.SiteAuthorID.String)
	}
}
