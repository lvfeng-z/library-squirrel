package search

// 阶段4b 参数化回归锚定（统一数据库访问代理层方案 阶段4 子批 4b）：本仓储六处分页
// LIMIT/OFFSET 数值内嵌改绑定参数（决策5）后的等价、模板复用与边界回归，以及
// GetRecycleStoreMount Row() 错误保真缺口修正（阶段3 登记 :357）的取证。判据：
//   - 模板复用：同结构不同页码/页大小捕获到同一 SQL 模板文本（缓存键=完整参数化文本）；
//     排序白名单两态（ORDER BY 不可绑定）各自同模板；
//   - 结果等价：新绑定形态与改写前内嵌数值参照形态（捕获模板原位内嵌 LIMIT/OFFSET、
//     剥离末两个绑定变量的 legacy 语句）同种子数据 ID/Value 序列逐项一致，含排序语义；
//   - 边界：首页/中页/末页/越界页（合法空页）/页大小超总量/空库全零行；LIMIT/OFFSET
//     为单值绑定，无变量数放大（对照 task 双份 IN 形态的 21k 边界），深页仅需 2 绑定；
//   - 错误保真：统一入口连接选择失败（分类器关闭态）经 Rows 错误面保真上抛——旧
//     Row() 形态会经代理空行句柄把失败 Scan 成 ErrNoRows，误判「无挂载」；
//   - 两态取证：LIBSQ_ACCESS_ROUTER 关（基线旧路径）与开（统一入口）同判据断言通过。

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/library-squirrel/backend/base/model/dto"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"

	"gorm.io/gorm"
)

// pageSQLCapture 捕获执行期完整 SQL 模板文本与绑定变量（Statement.SQL / Vars）——
// 前者是统一入口分类缓存的键文本来源，后者供 legacy 参照语句剥离分页绑定项
type pageSQLCapture struct {
	mu     sync.Mutex
	record []capturedPageSQL
}

type capturedPageSQL struct {
	sql  string
	vars []any
}

func (c *pageSQLCapture) register(t *testing.T, db *gorm.DB) {
	t.Helper()
	capture := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		c.mu.Lock()
		c.record = append(c.record, capturedPageSQL{
			sql:  tx.Statement.SQL.String(),
			vars: append([]any{}, tx.Statement.Vars...),
		})
		c.mu.Unlock()
	}
	for _, chain := range []struct {
		label string
		reg   func(string, func(*gorm.DB)) error
	}{
		{"query", db.Callback().Query().Before("gorm:query").Register},
		{"row", db.Callback().Row().Before("gorm:row").Register},
		{"raw", db.Callback().Raw().Before("gorm:raw").Register},
	} {
		if err := chain.reg("page_params_capture_"+chain.label, capture); err != nil {
			t.Fatalf("注册 SQL 捕获回调（%s）失败: %v", chain.label, err)
		}
	}
}

// matching 按 marker 取全部捕获（new 形态执行后如需快照请立即取，legacy 参照执行
// 会被同 marker 捕获但不携带 LIMIT ? OFFSET ? 绑定形态，不影响断言）
func (c *pageSQLCapture) matching(marker string) []capturedPageSQL {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]capturedPageSQL, 0, 2)
	for _, item := range c.record {
		if strings.Contains(item.sql, marker) {
			out = append(out, item)
		}
	}
	return out
}

// pageFixture 种子行 ID 存根（排序语义硬锚用）
type pageFixture struct {
	workIds       []int64 // 活作品（update_time 升序 = id 升序）
	workSetIds    []int64 // 活作品集
	deletedStores []int64 // 软删 store（deleted_at 升序 = id 升序）
}

// seedPaginationFixture 六分页查询共用种子面：7 活作品 + 2 软删作品（回收站作品页）、
// 5 活作品集 + 2 软删作品集（回收站作品集页）、4 软删 store + 2 活 store（回收站文件页）、
// 输入搜索四源（3 本地标签 + 2 站点标签 + 2 本地作者 + 1 站点作者，last_use 互异降序）。
// 各排序键互异保证新/参照两形态的行序确定性
func seedPaginationFixture(t *testing.T, db *gorm.DB) *pageFixture {
	t.Helper()
	f := &pageFixture{}

	// 站点（不建：各查询对 site 均 LEFT JOIN / 不引用，NULL 容忍即排序确定性来源在自身列）
	for i := 0; i < 7; i++ {
		w := domain.NewWork()
		w.SiteWorkName = sql.NullString{String: fmt.Sprintf("作品%02d", i), Valid: true}
		w.SetUpdateTime(1700000000000 + int64(i))
		if err := db.Create(w).Error; err != nil {
			t.Fatalf("插活作品失败: %v", err)
		}
		f.workIds = append(f.workIds, w.GetID())
	}
	for i := 0; i < 2; i++ {
		w := domain.NewWork()
		w.SiteWorkName = sql.NullString{String: fmt.Sprintf("已删作品%02d", i), Valid: true}
		w.SetUpdateTime(1700000000100 + int64(i))
		if err := db.Create(w).Error; err != nil {
			t.Fatalf("插软删作品失败: %v", err)
		}
		if err := db.Exec(`UPDATE work SET deleted_at = ? WHERE id = ?`, 1700000002000+int64(i), w.GetID()).Error; err != nil {
			t.Fatalf("软删作品失败: %v", err)
		}
	}

	for i := 0; i < 5; i++ {
		ws := domain.NewWorkSet()
		ws.SiteWorkSetName = sql.NullString{String: fmt.Sprintf("作品集%02d", i), Valid: true}
		ws.SetUpdateTime(1700000003000 + int64(i))
		if err := db.Create(ws).Error; err != nil {
			t.Fatalf("插活作品集失败: %v", err)
		}
		f.workSetIds = append(f.workSetIds, ws.GetID())
	}
	for i := 0; i < 2; i++ {
		ws := domain.NewWorkSet()
		ws.SiteWorkSetName = sql.NullString{String: fmt.Sprintf("已删作品集%02d", i), Valid: true}
		ws.SetUpdateTime(1700000003100 + int64(i))
		if err := db.Create(ws).Error; err != nil {
			t.Fatalf("插软删作品集失败: %v", err)
		}
		if err := db.Exec(`UPDATE work_set SET deleted_at = ? WHERE id = ?`, 1700000005000+int64(i), ws.GetID()).Error; err != nil {
			t.Fatalf("软删作品集失败: %v", err)
		}
	}

	for i := 0; i < 2; i++ {
		s := domain.NewPersistentStore()
		s.FileName = sql.NullString{String: fmt.Sprintf("活行文件%02d.mp4", i), Valid: true}
		s.FilePath = sql.NullString{String: fmt.Sprintf("store/work/桶/活行文件%02d.mp4", i), Valid: true}
		s.FilenameExtension = sql.NullString{String: ".mp4", Valid: true}
		s.CompletedAt = 1
		if err := db.Create(s).Error; err != nil {
			t.Fatalf("插活 store 失败: %v", err)
		}
	}
	for i := 0; i < 4; i++ {
		s := domain.NewPersistentStore()
		s.FileName = sql.NullString{String: fmt.Sprintf("回收站文件%02d.mp4", i), Valid: true}
		s.FilePath = sql.NullString{String: fmt.Sprintf("store/work/桶/回收站文件%02d.mp4", i), Valid: true}
		s.FilenameExtension = sql.NullString{String: ".mp4", Valid: true}
		s.CompletedAt = 1
		if err := db.Create(s).Error; err != nil {
			t.Fatalf("插软删 store 失败: %v", err)
		}
		if err := db.Exec(`UPDATE persistent_store SET deleted_at = ? WHERE id = ?`, 1700000006000+int64(i), s.GetID()).Error; err != nil {
			t.Fatalf("软删 store 失败: %v", err)
		}
		f.deletedStores = append(f.deletedStores, s.GetID())
	}

	newLocalTag := func(name string, lastUse int64) {
		lt := domain.NewLocalTag()
		lt.LocalTagName = sql.NullString{String: name, Valid: true}
		lt.LastUse = sql.NullInt64{Int64: lastUse, Valid: true}
		if err := db.Create(lt).Error; err != nil {
			t.Fatalf("插本地标签失败: %v", err)
		}
	}
	newLocalTag("本地标签甲", 900)
	newLocalTag("本地标签乙", 800)
	newLocalTag("本地标签丙", 700)
	newSiteTag := func(name string, lastUse int64) {
		st := domain.NewSiteTag()
		st.SiteTagName = sql.NullString{String: name, Valid: true}
		st.LastUse = sql.NullInt64{Int64: lastUse, Valid: true}
		if err := db.Create(st).Error; err != nil {
			t.Fatalf("插站点标签失败: %v", err)
		}
	}
	newSiteTag("站点标签甲", 600)
	newSiteTag("站点标签乙", 500)
	newLocalAuthor := func(name string, lastUse int64) {
		la := domain.NewLocalAuthor()
		la.AuthorName = sql.NullString{String: name, Valid: true}
		la.LastUse = sql.NullInt64{Int64: lastUse, Valid: true}
		if err := db.Create(la).Error; err != nil {
			t.Fatalf("插本地作者失败: %v", err)
		}
	}
	newLocalAuthor("本地作者甲", 400)
	newLocalAuthor("本地作者乙", 300)
	sa := domain.NewSiteAuthor()
	sa.AuthorName = sql.NullString{String: "站点作者甲", Valid: true}
	sa.LastUse = sql.NullInt64{Int64: 200, Valid: true}
	if err := db.Create(sa).Error; err != nil {
		t.Fatalf("插站点作者失败: %v", err)
	}
	return f
}

// newPaginationEnv 内存全量迁移库 + 真实搜索仓储 + 模板捕获
func newPaginationEnv(t *testing.T) (*gorm.DB, *SearchRepository, *pageSQLCapture) {
	t.Helper()
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	cap := &pageSQLCapture{}
	cap.register(t, db)
	return db, NewRepository(db), cap
}

// firstColumnString 首列值归一为可比字符串（id 整列/value 文本列统一口径）
func firstColumnString(v any) string {
	switch x := v.(type) {
	case int64:
		return strconv.FormatInt(x, 10)
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprintf("%v", x)
	}
}

// assertPageEquivalence 分页等价差分：新绑定形态的 ID/Value 序列与改写前内嵌数值
// 参照形态逐项一致。参照语句 = 最后一次捕获的同 marker 绑定模板，将 LIMIT ? OFFSET ?
// 原位内嵌页码/页大小并剥离末两个绑定变量——只差分分页形态本身，谓词与排序不变
func assertPageEquivalence(t *testing.T, db *gorm.DB, cap *pageSQLCapture, marker string, got []string, pageSize, offset int, label string) {
	t.Helper()
	matched := cap.matching(marker)
	if len(matched) == 0 {
		t.Fatalf("%s：未捕获到分页模板（marker=%s）", label, marker)
	}
	captured := matched[len(matched)-1]
	if !strings.Contains(captured.sql, "LIMIT ? OFFSET ?") {
		t.Fatalf("%s：模板应为 LIMIT ? OFFSET ? 绑定形态: %s", label, captured.sql)
	}
	legacySQL := strings.Replace(captured.sql, "LIMIT ? OFFSET ?", fmt.Sprintf("LIMIT %d OFFSET %d", pageSize, offset), 1)
	if len(captured.vars) < 2 {
		t.Fatalf("%s：绑定变量应含页大小与偏移两项，实际 %d 个", label, len(captured.vars))
	}
	legacyVars := captured.vars[:len(captured.vars)-2]

	rows, err := db.Raw(legacySQL, legacyVars...).Rows()
	if err != nil {
		t.Fatalf("%s：legacy 参照执行失败: %v", label, err)
	}
	defer rows.Close()
	var want []string
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("%s：legacy 参照取列失败: %v", label, err)
	}
	dests := make([]any, len(cols))
	cell := make([]any, len(cols))
	for i := range dests {
		dests[i] = &cell[i]
	}
	for rows.Next() {
		if err := rows.Scan(dests...); err != nil {
			t.Fatalf("%s：legacy 参照首列扫描失败: %v", label, err)
		}
		want = append(want, firstColumnString(cell[0]))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s：legacy 参照迭代失败: %v", label, err)
	}
	if len(want) != len(got) {
		t.Fatalf("%s：等价差分失败——新形态 %d 行，legacy 参照 %d 行\nnew:    %v\nlegacy: %v", label, len(got), len(want), got, want)
	}
	for i := range want {
		if want[i] != got[i] {
			t.Fatalf("%s：第 %d 项不等价——新形态 %s，legacy 参照 %s\nnew:    %v\nlegacy: %v", label, i, got[i], want[i], got, want)
		}
	}
}

// paginationProbe 单个分页查询的探测面：page/size → 首列投影序列 + total
type paginationProbe struct {
	name   string
	marker string
	probe  func(page, size int) ([]string, int64, error)
	total  int64
}

// paginationProbes 六分页查询的探测面组装（基线与统一入口两态共用同判据）
func paginationProbes(repo *SearchRepository, ctx context.Context, f *pageFixture) []paginationProbe {
	return []paginationProbe{
		{"QuerySearchConditionPage", "value, label, extraData", func(p, s int) ([]string, int64, error) {
			items, total, err := repo.QuerySearchConditionPage(ctx, p, s, "", nil)
			if err != nil {
				return nil, 0, err
			}
			vals := make([]string, 0, len(items))
			for _, it := range items {
				vals = append(vals, firstColumnString(it.Value))
			}
			return vals, total, nil
		}, 8},
		{"QueryWorkIdPage", "ORDER BY t1.update_time DESC", func(p, s int) ([]string, int64, error) {
			ids, total, err := repo.QueryWorkIdPage(ctx, p, s, nil)
			if err != nil {
				return nil, 0, err
			}
			vals := make([]string, 0, len(ids))
			for _, id := range ids {
				vals = append(vals, strconv.FormatInt(id, 10))
			}
			return vals, total, nil
		}, int64(len(f.workIds))},
		{"QueryWorkSetPageByConditions", "work_set.update_time DESC", func(p, s int) ([]string, int64, error) {
			rows, total, err := repo.QueryWorkSetPageByConditions(ctx, p, s, nil)
			if err != nil {
				return nil, 0, err
			}
			vals := make([]string, 0, len(rows))
			for _, ws := range rows {
				vals = append(vals, strconv.FormatInt(ws.GetID(), 10))
			}
			return vals, total, nil
		}, int64(len(f.workSetIds))},
		{"QueryRecycleStorePage", "ps.file_name", func(p, s int) ([]string, int64, error) {
			rows, total, err := repo.QueryRecycleStorePage(ctx, p, s, nil)
			if err != nil {
				return nil, 0, err
			}
			vals := make([]string, 0, len(rows))
			for _, it := range rows {
				vals = append(vals, strconv.FormatInt(it.ID, 10))
			}
			return vals, total, nil
		}, int64(len(f.deletedStores))},
		{"QueryRecycleWorkSetPage", "alive_member_count", func(p, s int) ([]string, int64, error) {
			rows, total, err := repo.QueryRecycleWorkSetPage(ctx, p, s, nil)
			if err != nil {
				return nil, 0, err
			}
			vals := make([]string, 0, len(rows))
			for _, it := range rows {
				vals = append(vals, strconv.FormatInt(it.ID, 10))
			}
			return vals, total, nil
		}, 2},
		{"QueryRecycleWorkPage", "preview_path", func(p, s int) ([]string, int64, error) {
			rows, total, err := repo.QueryRecycleWorkPage(ctx, p, s, nil, "", true)
			if err != nil {
				return nil, 0, err
			}
			vals := make([]string, 0, len(rows))
			for _, it := range rows {
				vals = append(vals, strconv.FormatInt(it.ID, 10))
			}
			return vals, total, nil
		}, 2},
	}
}

// runPaginationProbes 全探测：首页/中页/末页/越界页/页大小超总量 × 等价差分 + total 断言
func runPaginationProbes(t *testing.T, db *gorm.DB, cap *pageSQLCapture, repo *SearchRepository, ctx context.Context, f *pageFixture, label string) {
	t.Helper()
	for _, pr := range paginationProbes(repo, ctx, f) {
		for _, tc := range []struct{ page, size int }{{1, 3}, {2, 3}, {3, 3}, {4, 3}, {1, 20}, {3, 2}} {
			got, total, err := pr.probe(tc.page, tc.size)
			if err != nil {
				t.Fatalf("%s %s (page=%d,size=%d) 查询失败: %v", label, pr.name, tc.page, tc.size, err)
			}
			if total != pr.total {
				t.Fatalf("%s %s total 应为 %d，实际 %d", label, pr.name, pr.total, total)
			}
			offset := (tc.page - 1) * tc.size
			wantRows := 0
			if offset < int(pr.total) {
				wantRows = min(tc.size, int(pr.total)-offset)
			}
			if len(got) != wantRows {
				t.Fatalf("%s %s (page=%d,size=%d) 应 %d 行，实际 %d 行: %v", label, pr.name, tc.page, tc.size, wantRows, len(got), got)
			}
			assertPageEquivalence(t, db, cap, pr.marker, got, tc.size, offset, fmt.Sprintf("%s %s (page=%d,size=%d)", label, pr.name, tc.page, tc.size))
		}
	}
}

// TestSearchPaginationTemplateReuse 同结构不同页码/页大小 → 同一 SQL 模板（决策5）；
// 模板含 LIMIT ? OFFSET ? 绑定占位；排序白名单两态（ORDER BY 不可绑定）各自同模板
func TestSearchPaginationTemplateReuse(t *testing.T) {
	db, repo, cap := newPaginationEnv(t)
	ctx := context.Background()
	seedPaginationFixture(t, db)

	type tplCase struct {
		name   string
		marker string
		call   func(page, size int)
	}
	defaultCases := []tplCase{
		{"QuerySearchConditionPage", "value, label, extraData", func(p, s int) { _, _, _ = repo.QuerySearchConditionPage(ctx, p, s, "", nil) }},
		{"QueryWorkIdPage", "ORDER BY t1.update_time DESC", func(p, s int) { _, _, _ = repo.QueryWorkIdPage(ctx, p, s, nil) }},
		{"QueryWorkSetPageByConditions", "work_set.update_time DESC", func(p, s int) { _, _, _ = repo.QueryWorkSetPageByConditions(ctx, p, s, nil) }},
		{"QueryRecycleStorePage 降序", "ps.file_name", func(p, s int) { _, _, _ = repo.QueryRecycleStorePage(ctx, p, s, nil) }},
		{"QueryRecycleWorkSetPage 降序", "alive_member_count", func(p, s int) { _, _, _ = repo.QueryRecycleWorkSetPage(ctx, p, s, nil) }},
		{"QueryRecycleWorkPage 默认序", "preview_path", func(p, s int) { _, _, _ = repo.QueryRecycleWorkPage(ctx, p, s, nil, "", true) }},
	}
	for _, tc := range defaultCases {
		before := len(cap.matching(tc.marker))
		tc.call(1, 7)
		tc.call(2, 5)
		got := cap.matching(tc.marker)[before:]
		if len(got) != 2 {
			t.Fatalf("%s：两次调用应捕获 2 条模板，实际 %d 条", tc.name, len(got))
		}
		if got[0].sql != got[1].sql {
			t.Fatalf("%s：不同页码/页大小应共享同一模板（决策5）\nfirst: %s\nother: %s", tc.name, got[0].sql, got[1].sql)
		}
		if !strings.Contains(got[0].sql, "LIMIT ? OFFSET ?") {
			t.Fatalf("%s：模板应为 LIMIT ? OFFSET ? 绑定形态: %s", tc.name, got[0].sql)
		}
	}

	// 排序白名单两态：升序变体两次调用同模板；与降序模板互异（动态 ORDER BY 按白名单分模板）
	ascQuery := &dto.RecycleStorePageQuery{SortOrder: "asc"}
	before := len(cap.matching("ps.file_name"))
	_, _, _ = repo.QueryRecycleStorePage(ctx, 1, 4, ascQuery)
	_, _, _ = repo.QueryRecycleStorePage(ctx, 2, 5, ascQuery)
	all := cap.matching("ps.file_name")[before:]
	if len(all) != 2 {
		t.Fatalf("QueryRecycleStorePage 升序变体：应捕获 2 条模板，实际 %d 条", len(all))
	}
	if all[0].sql != all[1].sql {
		t.Fatalf("QueryRecycleStorePage 升序变体：同变体应共享同一模板\nfirst: %s\nother: %s", all[0].sql, all[1].sql)
	}
	distinct := map[string]int{}
	for _, item := range cap.matching("ps.file_name") {
		distinct[item.sql]++
	}
	if len(distinct) != 2 {
		t.Fatalf("QueryRecycleStorePage：升/降序白名单应各一模板（共 2 种），实际 %d 种", len(distinct))
	}
	for sqlText, n := range distinct {
		if n != 2 {
			t.Fatalf("QueryRecycleStorePage：每变体应恰好捕获 2 次（两页码），实际 %d 次: %s", n, sqlText)
		}
	}

	// QueryRecycleWorkPage create_time 变体：同变体同模板、与默认序互异
	before = len(cap.matching("preview_path"))
	_, _, _ = repo.QueryRecycleWorkPage(ctx, 1, 4, nil, "create_time", false)
	_, _, _ = repo.QueryRecycleWorkPage(ctx, 2, 5, nil, "create_time", false)
	all = cap.matching("preview_path")[before:]
	if len(all) != 2 || all[0].sql != all[1].sql {
		t.Fatalf("QueryRecycleWorkPage create_time 变体：两次调用应共享同一模板")
	}
	distinct = map[string]int{}
	for _, item := range cap.matching("preview_path") {
		distinct[item.sql]++
	}
	if len(distinct) != 2 {
		t.Fatalf("QueryRecycleWorkPage：默认序/create_time 白名单应各一模板，实际 %d 种", len(distinct))
	}
}

// TestSearchPaginationEquivalenceAndBoundaries 六分页查询等价差分与页边界回归
// （基线=路由关闭旧路径）：首页/中页/末页/越界页/超总量页 × legacy 内嵌参照逐项一致；
// total 恒等；排序语义（update_time DESC, id DESC）硬锚
func TestSearchPaginationEquivalenceAndBoundaries(t *testing.T) {
	db, repo, cap := newPaginationEnv(t)
	ctx := context.Background()
	f := seedPaginationFixture(t, db)

	runPaginationProbes(t, db, cap, repo, ctx, f, "基线")

	// 排序语义硬锚：活作品 update_time 升序播种 → update_time DESC, id DESC 页序 = id 降序
	ids, total, err := repo.QueryWorkIdPage(ctx, 1, 20, nil)
	if err != nil {
		t.Fatalf("排序硬锚查询失败: %v", err)
	}
	wantDesc := make([]int64, 0, len(f.workIds))
	for i := len(f.workIds) - 1; i >= 0; i-- {
		wantDesc = append(wantDesc, f.workIds[i])
	}
	if total != int64(len(f.workIds)) || len(ids) != len(wantDesc) {
		t.Fatalf("排序硬锚行数不符: total=%d ids=%d want=%d", total, len(ids), len(wantDesc))
	}
	for i := range ids {
		if ids[i] != wantDesc[i] {
			t.Fatalf("排序语义不等价：第 %d 位应 %d，实际 %d", i, wantDesc[i], ids[i])
		}
	}

	// 条件过滤形态等价：名称条件（LIKE 占位符注入在 LIMIT 之前）下同判据差分——
	// 捕获模板含条件占位符，legacy 参照剥离分页绑定后其余绑定照传
	nameQuery := &dto.RecycleWorkSetPageQuery{Name: "已删作品集01"}
	filtered, filteredTotal, err := repo.QueryRecycleWorkSetPage(ctx, 1, 10, nameQuery)
	if err != nil {
		t.Fatalf("条件分页查询失败: %v", err)
	}
	if filteredTotal != 1 || len(filtered) != 1 {
		t.Fatalf("名称条件应命中 1 行，实际 (rows=%d,total=%d)", len(filtered), filteredTotal)
	}
	got := make([]string, 0, len(filtered))
	for _, it := range filtered {
		got = append(got, strconv.FormatInt(it.ID, 10))
	}
	assertPageEquivalence(t, db, cap, "alive_member_count", got, 10, 0, "基线 QueryRecycleWorkSetPage 名称条件")
}

// TestSearchPaginationEmptySet 空库六查询合法零行（不报错、total=0）
func TestSearchPaginationEmptySet(t *testing.T) {
	_, repo, _ := newPaginationEnv(t)
	ctx := context.Background()

	if ids, total, err := repo.QueryWorkIdPage(ctx, 1, 10, nil); err != nil || total != 0 || len(ids) != 0 {
		t.Fatalf("空库作品分页应 (空,0,nil)，实际 (%v,%d,%v)", ids, total, err)
	}
	if items, total, err := repo.QuerySearchConditionPage(ctx, 1, 10, "", nil); err != nil || total != 0 || len(items) != 0 {
		t.Fatalf("空库输入搜索应 (空,0,nil)，实际 (%v,%d,%v)", items, total, err)
	}
	if rows, total, err := repo.QueryWorkSetPageByConditions(ctx, 1, 10, nil); err != nil || total != 0 || len(rows) != 0 {
		t.Fatalf("空库作品集分页应 (空,0,nil)，实际 (%v,%d,%v)", rows, total, err)
	}
	if rows, total, err := repo.QueryRecycleStorePage(ctx, 1, 10, nil); err != nil || total != 0 || len(rows) != 0 {
		t.Fatalf("空库回收站文件页应 (空,0,nil)，实际 (%v,%d,%v)", rows, total, err)
	}
	if rows, total, err := repo.QueryRecycleWorkSetPage(ctx, 1, 10, nil); err != nil || total != 0 || len(rows) != 0 {
		t.Fatalf("空库回收站作品集页应 (空,0,nil)，实际 (%v,%d,%v)", rows, total, err)
	}
	if rows, total, err := repo.QueryRecycleWorkPage(ctx, 1, 10, nil, "", true); err != nil || total != 0 || len(rows) != 0 {
		t.Fatalf("空库回收站作品页应 (空,0,nil)，实际 (%v,%d,%v)", rows, total, err)
	}
}

// seedMountFixture 单挂载链：活作品 → image 资源 → image store（复原置换链读态）
func seedMountFixture(t *testing.T, db *gorm.DB) (storeId, resourceId, workId int64) {
	t.Helper()
	w := domain.NewWork()
	w.SiteWorkName = sql.NullString{String: "挂载作品", Valid: true}
	if err := db.Create(w).Error; err != nil {
		t.Fatalf("插作品失败: %v", err)
	}
	r := domain.NewResource()
	r.WorkID = w.GetID()
	r.ResourceType = domain.ResourceTypeImage
	if err := db.Create(r).Error; err != nil {
		t.Fatalf("插资源失败: %v", err)
	}
	ps := domain.NewPersistentStore()
	ps.FileName = sql.NullString{String: "挂载主图.jpg", Valid: true}
	ps.FilePath = sql.NullString{String: "store/work/桶/挂载主图.jpg", Valid: true}
	ps.FilenameExtension = sql.NullString{String: ".jpg", Valid: true}
	ps.CompletedAt = 1
	if err := db.Create(ps).Error; err != nil {
		t.Fatalf("插 store 失败: %v", err)
	}
	rs := domain.NewResourceStore()
	rs.ResourceID = r.GetID()
	rs.StoreType = domain.StoreTypeImage
	rs.Generation = domain.GenerationDownloaded
	rs.StoreID = ps.GetID()
	rs.StoreSeq = 0
	if err := db.Create(rs).Error; err != nil {
		t.Fatalf("插挂载关联失败: %v", err)
	}
	return ps.GetID(), r.GetID(), w.GetID()
}

// TestGetRecycleStoreMountContract 基线（路由关闭）业务契约：无关联行 → 零值挂载
// （ResourceId=0，nil 错误）；有关联行 → 四字段保真（含活作品 EXISTS 判真）
func TestGetRecycleStoreMountContract(t *testing.T) {
	db, repo, _ := newPaginationEnv(t)
	ctx := context.Background()

	mount, err := repo.GetRecycleStoreMount(ctx, 424242)
	if err != nil || mount == nil || mount.ResourceId != 0 {
		t.Fatalf("无关联行应返回 (零值挂载,nil)，实际 (%+v,%v)", mount, err)
	}

	storeId, resourceId, _ := seedMountFixture(t, db)
	mount, err = repo.GetRecycleStoreMount(ctx, storeId)
	if err != nil {
		t.Fatalf("挂载读失败: %v", err)
	}
	if mount.ResourceId != resourceId || mount.Role != domain.StoreTypeImage || mount.Seq != 0 || !mount.WorkAlive {
		t.Fatalf("挂载四字段应保真 (rid=%d role=image seq=0 alive=true)，实际 (%+v)", resourceId, mount)
	}
}

// TestSearchPaginationRouterOn 统一入口开启两态取证（LIBSQ_ACCESS_ROUTER=1）：同判据
// 等价断言经统一入口自动选池通过；GetRecycleStoreMount 错误保真差分——分类器关闭态
// 的执行面失败经 Rows 错误面保真上抛（旧 Row() 形态会经代理空行句柄误判「无挂载」）
func TestSearchPaginationRouterOn(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	t.Setenv(database.EnvAccessRouter, "1")

	dbPath := filepath.Join(t.TempDir(), "search-sql-params-router-on.db")
	if err := database.Init(dbPath); err != nil {
		t.Fatalf("初始化统一入口底层库失败: %v", err)
	}
	if err := migration.AutoMigrate(database.GetDB()); err != nil {
		t.Fatalf("测试库迁移失败: %v", err)
	}
	if err := database.ActivateAccessRouter(); err != nil {
		t.Fatalf("激活统一访问代理失败: %v", err)
	}
	defer func() { _ = database.Close() }()

	entry := database.GetDB()
	repo := NewRepository(entry)
	cap := &pageSQLCapture{}
	cap.register(t, entry)
	ctx := context.Background()
	f := seedPaginationFixture(t, entry)

	// 统一入口接管断言：readDb 兼容入口返回统一实例（ConnPool 非直接物理池）
	got := database.ReadDBFromContext(ctx, nil)
	if got == nil {
		t.Fatal("代理开启时兼容入口应返回统一入口实例")
	}
	if _, isPhysical := got.Statement.ConnPool.(*sql.DB); isPhysical {
		t.Fatal("代理开启后统一入口 ConnPool 应为代理（非直接物理池）")
	}

	// 参数化单项变化等价（与基线同判据，经统一入口读派发）
	runPaginationProbes(t, entry, cap, repo, ctx, f, "RouterOn")

	// GetRecycleStoreMount 正常路径：统一入口下无关联行零值挂载、有关联行保真
	mount, err := repo.GetRecycleStoreMount(ctx, 424242)
	if err != nil || mount == nil || mount.ResourceId != 0 {
		t.Fatalf("RouterOn 无关联行应 (零值挂载,nil)，实际 (%+v,%v)", mount, err)
	}
	storeId, resourceId, _ := seedMountFixture(t, entry)
	mount, err = repo.GetRecycleStoreMount(ctx, storeId)
	if err != nil || mount.ResourceId != resourceId || !mount.WorkAlive {
		t.Fatalf("RouterOn 挂载读应保真，实际 (%+v,%v)", mount, err)
	}

	// 错误保真差分：分类器关闭后未知语句即时安全失败（access_router.go 关闭序）——
	// 失败必须以真实错误上抛，不得落 (零值挂载,nil) 的「无挂载」误判
	if err := database.Close(); err != nil {
		t.Fatalf("关闭统一入口失败: %v", err)
	}
	mount, err = repo.GetRecycleStoreMount(ctx, storeId)
	if err == nil {
		t.Fatalf("统一入口关闭后查询应保真报错，实际误判成功: %+v", mount)
	}
	if errorsIsNoRows(err) {
		t.Fatalf("错误保真失败：真实执行面错误被伪装成 ErrNoRows: %v", err)
	}
}

// errorsIsNoRows 判别错误是否为无行哨兵（错误保真差分：执行面失败不得伪装成它）
func errorsIsNoRows(err error) bool {
	return err != nil && (err == sql.ErrNoRows || strings.Contains(err.Error(), "sql: no rows in result set"))
}
