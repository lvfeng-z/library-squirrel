package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/base/model"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/probe"
	"github.com/library-squirrel/backend/database"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 本文件单测 ListBySiteAndSiteWorkIDs 批量匹配语义与查询计划（方案阶段2：
// 排序映射查询改写候选——批内逐对 OR 改写为按站点分组的等值 IN）。
// 断言面：
//  1. 结果集与行多重性和原逐对 OR 实现（本文件 orGold 逐字复刻改写前实现，
//     repository.go @ 9d872459+测点改动 的批循环条件构造）一致；
//  2. 边界：同站匹配 / 跨站同 ID / 重复请求键 / 未命中 / 软删与复活 / 多批尾部返回；
//  3. 真实绑定 SQL 的访问路径命中复合部分唯一身份索引 idx_work_site_site_work_active
//     （EXPLAIN QUERY PLAN，迁移原句建索引 migrate.go:324）；
//  4. 测点 dup_query/dup_batch 逐批接线不变（批次上限/尺寸/来源标识）。

// newWorkTestRepo 建独立临时文件库（WAL 同生产 DSN 形态）+ work 表 + 两枚索引，
// 返回仓储与底层库；sqlite_version 一并返回供应用同版本证据留档
func newWorkTestRepo(t *testing.T) (*WorkRepository, string) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "work.db") + "?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, e := db.DB(); e == nil {
			_ = sqlDB.Close()
		}
	})
	if err := db.AutoMigrate(&domain.Work{}); err != nil {
		t.Fatalf("迁移 work 表失败: %v", err)
	}
	// 部分唯一身份索引：迁移原句（migration/migrate.go:324 逐字）
	if err := db.Exec(`CREATE UNIQUE INDEX idx_work_site_site_work_active ON work(site_id, site_work_id) WHERE deleted_at = 0`).Error; err != nil {
		t.Fatalf("创建部分唯一身份索引失败: %v", err)
	}
	var ver string
	if err := db.Raw("SELECT sqlite_version()").Scan(&ver).Error; err != nil {
		t.Fatalf("读 sqlite_version 失败: %v", err)
	}
	return NewRepository(db), ver
}

// insertWork 落一行作品（deleted=true 软删）；返回自增 ID
func insertWork(t *testing.T, r *WorkRepository, siteId int64, siteWorkId string, deleted bool) int64 {
	t.Helper()
	w := &domain.Work{
		BaseEntity:   &model.BaseEntity{},
		SiteID:       sql.NullInt64{Int64: siteId, Valid: true},
		SiteWorkID:   sql.NullString{String: siteWorkId, Valid: true},
		SiteWorkName: sql.NullString{String: "作品" + siteWorkId, Valid: true},
	}
	if deleted {
		w.DeletedAt = 1700000000000 // 任意非零毫秒时间戳 = 已删
	}
	if err := r.GORM().Create(w).Error; err != nil {
		t.Fatalf("落作品行失败 site=%d key=%s: %v", siteId, siteWorkId, err)
	}
	return w.ID
}

// seedFixture 建标准素材库：
// 站点1：a1..a8 活行、sdel1 软删行、dupe 活行 + dupe 软删行（同键并存）
// 站点2：a1..a5 活行（与站点1同 ID 跨站并存）、b1..b3 活行
// 站点3：c1..c3 活行
func seedFixture(t *testing.T, r *WorkRepository) {
	t.Helper()
	for i := 1; i <= 8; i++ {
		insertWork(t, r, 1, "a"+strconv.Itoa(i), false)
	}
	insertWork(t, r, 1, "sdel1", true)
	insertWork(t, r, 1, "dupe", false)
	insertWork(t, r, 1, "dupe", true) // 部分索引放行：软删行不占活跃身份
	for i := 1; i <= 5; i++ {
		insertWork(t, r, 2, "a"+strconv.Itoa(i), false)
	}
	for i := 1; i <= 3; i++ {
		insertWork(t, r, 2, "b"+strconv.Itoa(i), false)
	}
	for i := 1; i <= 3; i++ {
		insertWork(t, r, 3, "c"+strconv.Itoa(i), false)
	}
}

// orGold 逐字复刻改写前的批量查询实现（repository.go @ 9d872459+测点改动）：
// 逐批 clause.Or(And(site_id, site_work_id)…) 金样本对照基准
func orGold(ctx context.Context, r *WorkRepository, siteIds []int64, siteWorkIds []string) ([]*domain.Work, error) {
	var all []*domain.Work
	for start := 0; start < len(siteIds); start += batchSizeOfSiteWorkQuery {
		end := min(start+batchSizeOfSiteWorkQuery, len(siteIds))
		conds := make([]clause.Expression, 0, end-start)
		for i := start; i < end; i++ {
			conds = append(conds, clause.And(
				clause.Eq{Column: "site_id", Value: siteIds[i]},
				clause.Eq{Column: "site_work_id", Value: siteWorkIds[i]},
			))
		}
		batch, err := r.List(ctx, &database.QueryOption{Conditions: []clause.Expression{clause.Or(conds...)}})
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
	}
	return all, nil
}

// workIds 提取行 ID 集升序（调用方 applySiteSortOrders 以 siteWorkId→id 映射消费，
// 行序无关，集合相等即语义等价）
func workIds(works []*domain.Work) []int64 {
	out := make([]int64, 0, len(works))
	for _, w := range works {
		out = append(out, w.GetID())
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func assertIntSliceEq(t *testing.T, name string, got, want []int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s：行数 = %d, want %d（got=%v want=%v）", name, len(got), len(want), got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s：结果集不一致 @%d got=%v want=%v", name, i, got, want)
		}
	}
}

// assertGoldEq 候选结果与原逐对 OR 金样本等价（集合口径，理由见 workIds）
func assertGoldEq(t *testing.T, name string, got, gold []*domain.Work) {
	t.Helper()
	assertIntSliceEq(t, name+"（vs 原OR金样本）", workIds(got), workIds(gold))
}

type pairSet struct {
	sids []int64
	wids []string
}

// keyPairs 构造 (siteId, key) 平行数组（dup 控制重复请求键形态）
func keyPairs(siteId int64, dup int, keys ...string) pairSet {
	var p pairSet
	for d := 0; d < dup; d++ {
		for _, k := range keys {
			p.sids = append(p.sids, siteId)
			p.wids = append(p.wids, k)
		}
	}
	return p
}

func mergePairs(parts ...pairSet) ([]int64, []string) {
	var sids []int64
	var wids []string
	for _, p := range parts {
		sids = append(sids, p.sids...)
		wids = append(wids, p.wids...)
	}
	return sids, wids
}

func TestListBySiteAndSiteWorkIDs_Semantics(t *testing.T) {
	r, ver := newWorkTestRepo(t)
	t.Logf("应用同版本驱动 sqlite_version()=%s", ver)
	seedFixture(t, r)
	ctx := context.Background()

	t.Run("同站匹配_部分命中", func(t *testing.T) {
		sids, wids := mergePairs(keyPairs(1, 1, "a1", "a3", "a8"))
		got, err := r.ListBySiteAndSiteWorkIDs(ctx, sids, wids)
		if err != nil {
			t.Fatalf("查询失败: %v", err)
		}
		gold, err := orGold(ctx, r, sids, wids)
		if err != nil {
			t.Fatalf("金样本查询失败: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("命中行数 = %d, want 3", len(got))
		}
		for _, w := range got {
			if !w.SiteWorkID.Valid || w.DeletedAt != 0 {
				t.Errorf("命中行含软删或异常行: %+v", w)
			}
		}
		assertGoldEq(t, "同站部分命中", got, gold)
	})

	t.Run("跨站同ID_各自独立", func(t *testing.T) {
		sids, wids := mergePairs(keyPairs(1, 1, "a1", "a2"), keyPairs(2, 1, "a1", "a2"))
		got, err := r.ListBySiteAndSiteWorkIDs(ctx, sids, wids)
		if err != nil {
			t.Fatalf("查询失败: %v", err)
		}
		gold, _ := orGold(ctx, r, sids, wids)
		if len(got) != 4 {
			t.Fatalf("跨站同 ID 应各回各站行，命中行数 = %d, want 4", len(got))
		}
		seen := map[string]bool{}
		for _, w := range got {
			seen[strconv.FormatInt(w.SiteID.Int64, 10)+"|"+w.SiteWorkID.String] = true
		}
		for _, k := range []string{"1|a1", "1|a2", "2|a1", "2|a2"} {
			if !seen[k] {
				t.Errorf("缺少身份行 %s: %v", k, seen)
			}
		}
		assertGoldEq(t, "跨站同ID", got, gold)
	})

	t.Run("重复请求键_不放大行数", func(t *testing.T) {
		// 同站重复 ×6、跨站重复 ×2、与未命中键混排——多重性须与原 OR 等价（每行恰一次）
		sids, wids := mergePairs(keyPairs(1, 3, "a1", "a1"), keyPairs(2, 2, "a1"), keyPairs(1, 1, "zzz"))
		got, err := r.ListBySiteAndSiteWorkIDs(ctx, sids, wids)
		if err != nil {
			t.Fatalf("查询失败: %v", err)
		}
		gold, _ := orGold(ctx, r, sids, wids)
		if len(got) != 2 {
			t.Fatalf("重复键应去重命中，行数 = %d, want 2（站点1 a1 + 站点2 a1）", len(got))
		}
		assertGoldEq(t, "重复请求键", got, gold)
	})

	t.Run("全未命中", func(t *testing.T) {
		sids, wids := mergePairs(keyPairs(1, 1, "nope1", "nope2"))
		got, err := r.ListBySiteAndSiteWorkIDs(ctx, sids, wids)
		if err != nil {
			t.Fatalf("查询失败: %v", err)
		}
		gold, _ := orGold(ctx, r, sids, wids)
		if len(got) != 0 {
			t.Fatalf("未命中应回空，行数 = %d", len(got))
		}
		assertGoldEq(t, "全未命中", got, gold)
	})

	t.Run("软删不命中_复活后命中_同键并存只回活行", func(t *testing.T) {
		// 软删行 sdel1 不命中；dupe 键活+软删并存只回活行
		sids, wids := mergePairs(keyPairs(1, 1, "sdel1", "dupe"))
		got, err := r.ListBySiteAndSiteWorkIDs(ctx, sids, wids)
		if err != nil {
			t.Fatalf("查询失败: %v", err)
		}
		gold, _ := orGold(ctx, r, sids, wids)
		if len(got) != 1 || got[0].SiteWorkID.String != "dupe" || got[0].DeletedAt != 0 {
			t.Fatalf("软删键不应命中、dupe 只回活行: got=%d", len(got))
		}
		assertGoldEq(t, "软删并存", got, gold)

		// 复活 sdel1（deleted_at 置 0）→ 命中
		if err := r.GORM().Exec(`UPDATE work SET deleted_at = 0 WHERE site_id = 1 AND site_work_id = 'sdel1' AND deleted_at > 0`).Error; err != nil {
			t.Fatalf("复活失败: %v", err)
		}
		got2, err := r.ListBySiteAndSiteWorkIDs(ctx, sids, wids)
		if err != nil {
			t.Fatalf("查询失败: %v", err)
		}
		gold2, _ := orGold(ctx, r, sids, wids)
		if len(got2) != 2 {
			t.Fatalf("复活后应命中 2 行，实际 %d", len(got2))
		}
		assertGoldEq(t, "复活", got2, gold2)
		// 还原软删（fixture 口径复原）
		if err := r.GORM().Exec(`UPDATE work SET deleted_at = 1700000000000 WHERE site_id = 1 AND site_work_id = 'sdel1' AND deleted_at = 0`).Error; err != nil {
			t.Fatalf("还原软删失败: %v", err)
		}
	})

	t.Run("多批尾部返回_405对3批", func(t *testing.T) {
		// 200×站点1 + 200×站点2 + 5×站点3 → 批 200/200/5；站点1与站点2同键跨站并存
		var sids []int64
		var wids []string
		mkeys := make200Keys()
		for i := 0; i < 200; i++ {
			insertWork(t, r, 1, mkeys[i], false)
			insertWork(t, r, 2, mkeys[i], false) // 同键跨站并存
		}
		for i := 0; i < 200; i++ {
			sids, wids = append(sids, 1), append(wids, mkeys[i])
		}
		for i := 0; i < 200; i++ {
			sids, wids = append(sids, 2), append(wids, mkeys[i])
		}
		for _, k := range []string{"c1", "c2", "c3", "c4", "c5"} {
			sids, wids = append(sids, 3), append(wids, k) // c4/c5 未落行 → 尾批真实未命中面
		}
		got, err := r.ListBySiteAndSiteWorkIDs(ctx, sids, wids)
		if err != nil {
			t.Fatalf("查询失败: %v", err)
		}
		gold, _ := orGold(ctx, r, sids, wids)
		if len(got) != 403 { // 400 跨站 + c1..c3
			t.Fatalf("多批返回行数 = %d, want 403", len(got))
		}
		assertGoldEq(t, "多批尾部", got, gold)
	})

	t.Run("空输入返回空切片", func(t *testing.T) {
		got, err := r.ListBySiteAndSiteWorkIDs(ctx, nil, nil)
		if err != nil {
			t.Fatalf("空输入应无错: %v", err)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("空输入应返回空切片非 nil: %#v", got)
		}
	})
}

func TestSiteWorkBatchCond_SQLShape(t *testing.T) {
	t.Run("单站批_等值IN形态", func(t *testing.T) {
		sids, wids := mergePairs(keyPairs(7, 1, "k1", "k2", "k1")) // 重复键并入同组
		sql, vars := siteWorkBatchCond(sids, wids)
		want := "(site_id = ? AND site_work_id IN (?,?,?))"
		if sql != want {
			t.Fatalf("单站 SQL = %q, want %q", sql, want)
		}
		if len(vars) != 4 || vars[0] != int64(7) || vars[1] != "k1" || vars[2] != "k2" || vars[3] != "k1" {
			t.Fatalf("绑定参数 = %#v, want [7 k1 k2 k1]（重复键保序并入，等值语义下无影响）", vars)
		}
	})
	t.Run("跨站批_OR分支+外层括号", func(t *testing.T) {
		sids, wids := mergePairs(keyPairs(1, 1, "a", "b"), keyPairs(2, 1, "a"))
		sql, vars := siteWorkBatchCond(sids, wids)
		want := "((site_id = ? AND site_work_id IN (?,?)) OR (site_id = ? AND site_work_id IN (?)))"
		if sql != want {
			t.Fatalf("跨站 SQL = %q, want %q", sql, want)
		}
		if len(vars) != 5 || vars[0] != int64(1) || vars[3] != int64(2) || vars[4] != "a" {
			t.Fatalf("绑定参数 = %#v, want [1 a b 2 a]", vars)
		}
	})
}

func TestListBySiteAndSiteWorkIDs_AccessPathAndTrace(t *testing.T) {
	r, ver := newWorkTestRepo(t)
	seedFixture(t, r)

	// DryRun 取真实绑定 SQL（含 soft_delete 插件附加的 deleted_at 条件），
	// 供 EQP 断言与 sql 形态留档
	buildSQL := func(sids []int64, wids []string) (string, []any) {
		condSQL, vars := siteWorkBatchCond(sids, wids)
		sess := r.GORM().Session(&gorm.Session{DryRun: true})
		var rows []*domain.Work
		rb := sess.Where(clause.Expr{SQL: condSQL, Vars: vars}).Find(&rows)
		return rb.Statement.SQL.String(), rb.Statement.Vars
	}

	t.Run("DryRun单站SQL形态", func(t *testing.T) {
		sids, wids := mergePairs(keyPairs(1, 1, "a1", "a2"))
		sql, vars := buildSQL(sids, wids)
		if !strings.HasPrefix(sql, "SELECT") || !strings.Contains(sql, "(site_id = ? AND site_work_id IN (?,?))") {
			t.Fatalf("SQL 形态异常: %s", sql)
		}
		if !strings.Contains(sql, `"work"."deleted_at" = ?`) && !strings.Contains(sql, "`work`.`deleted_at` = ?") {
			t.Fatalf("软删过滤条件缺失: %s", sql)
		}
		if len(vars) != 4 { // site + 2键 + 软删
			t.Fatalf("绑定参数数 = %d, want 4（site+2键+软删）", len(vars))
		}
		t.Logf("DryRun SQL: %s", sql)
	})

	t.Run("EQP单站200对命中身份索引", func(t *testing.T) {
		sids, wids := mergePairs(keyPairs(1, 1, make200Keys()...))
		sql, vars := buildSQL(sids, wids)
		plan := explainQueryPlan(t, r, sql, vars)
		assertPlanUsesIdentityIndex(t, "单站200对", plan)
	})

	t.Run("EQP跨站批_计划取证", func(t *testing.T) {
		// 跨站批 OR 分支不触发 OR 优化与部分索引（SQLite 限制），回退 deleted_at 索引搜索——
		// 与改写前逐对 OR 同访问级（且分支数≤对数），语义等价由金样本用例保证。
		// 生产唯一调用方 applySiteSortOrders（service.go:1226-1232）恒为单站批。
		sids, wids := mergePairs(keyPairs(1, 1, make200Keys()...), keyPairs(2, 1, make200Keys()...))
		sql, vars := buildSQL(sids, wids)
		plan := explainQueryPlan(t, r, sql, vars)
		if !strings.Contains(plan, "idx_work_site_site_work_active") && !strings.Contains(plan, "idx_work_deleted_at") {
			t.Fatalf("跨站批：EQP 既无身份索引也无软删索引搜索（计划退化）。\n计划:\n%s", plan)
		}
		t.Logf("跨站批 EQP（计划取证）:\n%s", plan)
	})

	t.Run("测点dup_query_dup_batch逐批接线", func(t *testing.T) {
		dir := t.TempDir()
		probe.ResetForTest(dir)
		defer probe.ResetForTest("")
		ctx := probe.WithCaller(context.Background(), "test.repository_site_work")
		// 405 对 → 3 批（200/200/5），站点3 尾批 c1..c3 命中
		var sids []int64
		var wids []string
		qkeys := make200Keys()
		for i := 0; i < 200; i++ {
			sids, wids = append(sids, 1), append(wids, qkeys[i])
		}
		for i := 0; i < 200; i++ {
			sids, wids = append(sids, 2), append(wids, qkeys[i])
		}
		for _, k := range []string{"c1", "c2", "c3", "c4", "c5"} {
			sids, wids = append(sids, 3), append(wids, k)
		}
		got, err := r.ListBySiteAndSiteWorkIDs(ctx, sids, wids)
		if err != nil {
			t.Fatalf("查询失败: %v", err)
		}
		if len(got) != 3 { // 站点3 c1..c3 命中
			t.Fatalf("行数 = %d, want 3", len(got))
		}
		events := readProbeEvents(t, dir)
		var query *probeEvent
		var batches []probeEvent
		for i := range events {
			if events[i].Event == "dup_query" {
				query = &events[i]
			}
			if events[i].Event == "dup_batch" {
				batches = append(batches, events[i])
			}
		}
		if query == nil {
			t.Fatalf("缺 dup_query 事件（事件总数 %d）", len(events))
		}
		if f64(query.Fields, "pairs") != 405 || f64(query.Fields, "batches") != 3 {
			t.Fatalf("dup_query pairs/batches = %v/%v, want 405/3", query.Fields["pairs"], query.Fields["batches"])
		}
		if s(query.Fields, "caller") != "test.repository_site_work" {
			t.Fatalf("caller 透传断裂: %v", query.Fields["caller"])
		}
		if len(batches) != 3 {
			t.Fatalf("dup_batch 条数 = %d, want 3", len(batches))
		}
		wantSizes := []float64{200, 200, 5}
		for i, b := range batches {
			if f64(b.Fields, "batch_size") != wantSizes[i] || f64(b.Fields, "batch_index") != float64(i+1) {
				t.Fatalf("批%d batch_size/index = %v/%v", i+1, b.Fields["batch_size"], b.Fields["batch_index"])
			}
		}
	})
	_ = ver
}

// make200Keys 生成 200 个去重键（k-0 … k-199）
func make200Keys() []string {
	keys := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		keys = append(keys, "k-"+strconv.Itoa(i))
	}
	return keys
}

// explainQueryPlan 以真实绑定参数执行 EXPLAIN QUERY PLAN，返回 detail 拼接
func explainQueryPlan(t *testing.T, r *WorkRepository, sqlText string, vars []interface{}) string {
	t.Helper()
	sqlDB, err := r.GORM().DB()
	if err != nil {
		t.Fatalf("取底层 sql.DB 失败: %v", err)
	}
	rows, err := sqlDB.Query("EXPLAIN QUERY PLAN "+sqlText, vars...)
	if err != nil {
		t.Fatalf("EQP 执行失败: %v（sql=%s）", err, sqlText)
	}
	defer rows.Close()
	var sb strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("EQP 行扫描失败: %v", err)
		}
		sb.WriteString(detail)
		sb.WriteByte('\n')
	}
	return sb.String()
}

// assertPlanUsesIdentityIndex 断言计划命中身份索引且不走软删索引/全表扫描
func assertPlanUsesIdentityIndex(t *testing.T, name, plan string) {
	t.Helper()
	if !strings.Contains(plan, "idx_work_site_site_work_active") {
		t.Fatalf("%s：EQP 未命中身份索引 idx_work_site_site_work_active。\n计划:\n%s", name, plan)
	}
	if strings.Contains(plan, "idx_work_deleted_at") || strings.Contains(plan, "SCAN work") {
		t.Fatalf("%s：EQP 出现软删索引/全表扫描。\n计划:\n%s", name, plan)
	}
	t.Logf("%s EQP:\n%s", name, plan)
}

// probeEvent / readProbeEvents 读取测点 JSONL 事件（dup_query/dup_batch 接线断言用）
type probeEvent struct {
	Event  string
	Fields map[string]any
}

func (e *probeEvent) UnmarshalJSON(b []byte) error {
	raw := map[string]any{}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	e.Event, _ = raw["event"].(string)
	delete(raw, "event")
	delete(raw, "seq")
	delete(raw, "ts")
	delete(raw, "up_ms")
	delete(raw, "pid")
	e.Fields = raw
	return nil
}

func readProbeEvents(t *testing.T, dir string) []probeEvent {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读测点目录失败: %v", err)
	}
	var out []probeEvent
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "probe-") || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("读测点文件失败: %v", err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var ev probeEvent
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("测点行解析失败: %v（%s）", err, line)
			}
			out = append(out, ev)
		}
	}
	return out
}

func f64(m map[string]any, k string) float64 {
	v, _ := m[k].(float64)
	return v
}

func s(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return v
}
