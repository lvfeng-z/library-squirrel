package migration

import (
	"database/sql"
	"runtime"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"

	"gorm.io/gorm"
)

// 备份保管路径唯一索引迁移测试：干净库直接安装并实际生效；重复旧库阻塞安装且行与
// 键列保全，核对（删重复行）后重启触发同一幂等迁移补装；无效路径行只报告不阻塞；
// Windows 大小写/分隔符等价路径判重、不同工作目录同名文件独立登记。
// 测试一律用内存隔离库（OpenTestDB / 摘索引模拟旧库形态），不触碰真实数据。

// seedBackupRow 直插一条清单行（模拟旧库原始行：键列 NULL 由迁移回填收敛）。
// 返回清单行 ID
func seedBackupRow(t *testing.T, db *gorm.DB, workdir, filePath string) int64 {
	t.Helper()
	res := db.Exec(
		"INSERT INTO backup (workdir, file_path, create_time, update_time) VALUES (?, ?, 0, 0)",
		workdir, filePath,
	)
	if res.Error != nil {
		t.Fatalf("种备份清单行失败: %v", res.Error)
	}
	var id int64
	if err := db.Raw("SELECT id FROM backup WHERE workdir = ? AND file_path = ? ORDER BY id DESC LIMIT 1", workdir, filePath).Scan(&id).Error; err != nil {
		t.Fatalf("读回备份清单行 ID 失败: %v", err)
	}
	return id
}

// backupRowCount 全表行数
func backupRowCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var cnt int64
	if err := db.Raw("SELECT COUNT(*) FROM backup").Scan(&cnt).Error; err != nil {
		t.Fatalf("读 backup 行数失败: %v", err)
	}
	return cnt
}

// assertIndexInstalled 断言唯一索引在册生效
func assertIndexInstalled(t *testing.T, db *gorm.DB) {
	t.Helper()
	installed, err := backupPathIndexInstalled(db)
	if err != nil {
		t.Fatalf("校验唯一索引失败: %v", err)
	}
	if !installed {
		t.Fatalf("唯一索引 %s 应在册生效", backupPathUniqueIndexName)
	}
}

// assertIndexMissing 断言唯一索引不在册
func assertIndexMissing(t *testing.T, db *gorm.DB) {
	t.Helper()
	installed, err := backupPathIndexInstalled(db)
	if err != nil {
		t.Fatalf("校验唯一索引失败: %v", err)
	}
	if installed {
		t.Fatalf("唯一索引 %s 不应在册（阻塞安装场景）", backupPathUniqueIndexName)
	}
}

// newLegacyBackupDB 模拟旧库形态的测试库：完整迁移后摘除唯一索引、键列 NULL 化——
// 升级前数据库的原始形态（表结构就绪、无唯一约束、无规范化键）
func newLegacyBackupDB(t *testing.T) *gorm.DB {
	t.Helper()
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	if err := db.Exec("DROP INDEX " + backupPathUniqueIndexName).Error; err != nil {
		t.Fatalf("摘除唯一索引失败: %v", err)
	}
	if err := db.Exec("UPDATE backup SET workdir_key = NULL, file_path_key = NULL").Error; err != nil {
		t.Fatalf("键列 NULL 化失败: %v", err)
	}
	return db
}

// TestCleanDBInstallsUniqueIndex 干净库：完整迁移管线后唯一索引在册生效——同键重复插入
// 被数据库拒绝（含 Windows 大小写/分隔符等价形态），不同工作目录的同名文件独立登记
func TestCleanDBInstallsUniqueIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	assertIndexInstalled(t, db)

	// 首行带键登记（生产写入侧形态）；本测试验证索引生效后数据库的拒绝能力
	if err := db.Exec("INSERT INTO backup (workdir, file_path, workdir_key, file_path_key, create_time, update_time) VALUES (?, ?, ?, ?, 0, 0)",
		`D:\LS`, "backup/2026/06/08/a.mp4", entity.NormalizeBackupWorkdirKey(`D:\LS`), entity.NormalizeBackupRelPathKey("backup/2026/06/08/a.mp4")).Error; err != nil {
		t.Fatalf("首行带键登记应成功: %v", err)
	}
	// 同工作目录同路径重复：拒绝
	if err := db.Exec("INSERT INTO backup (workdir, file_path, workdir_key, file_path_key, create_time, update_time) VALUES (?, ?, ?, ?, 0, 0)",
		`D:\LS`, "backup/2026/06/08/a.mp4", entity.NormalizeBackupWorkdirKey(`D:\LS`), entity.NormalizeBackupRelPathKey("backup/2026/06/08/a.mp4")).Error; err == nil {
		t.Fatalf("同键重复行应被唯一索引拒绝")
	}
	// 同工作目录等价路径（分隔符+大小写变体，Windows 上同指一物）：键折叠后同键，拒绝；
	// 大小写敏感平台两键互异，不适用该断言
	if runtime.GOOS == "windows" {
		if err := db.Exec("INSERT INTO backup (workdir, file_path, workdir_key, file_path_key, create_time, update_time) VALUES (?, ?, ?, ?, 0, 0)",
			`D:\LS`, `backup\2026\06\08\A.MP4`, "d:/ls", "backup/2026/06/08/a.mp4").Error; err == nil {
			t.Fatalf("同工作目录等价路径应被唯一索引拒绝")
		}
	}
	// 不同工作目录同名文件：独立登记
	if err := db.Exec("INSERT INTO backup (workdir, file_path, workdir_key, file_path_key, create_time, update_time) VALUES (?, ?, ?, ?, 0, 0)",
		`E:\LS2`, "backup/2026/06/08/a.mp4", "e:/ls2", "backup/2026/06/08/a.mp4").Error; err != nil {
		t.Fatalf("不同工作目录的同名文件应可独立登记: %v", err)
	}
	// 空路径行（键 NULL）：不参与唯一性，可插入多行
	if err := db.Exec("INSERT INTO backup (workdir, file_path, create_time, update_time) VALUES ('', '', 0, 0)").Error; err != nil {
		t.Fatalf("空路径行应可保留: %v", err)
	}
	if err := db.Exec("INSERT INTO backup (workdir, file_path, create_time, update_time) VALUES ('', '', 0, 0)").Error; err != nil {
		t.Fatalf("第二条空路径行应可保留（键 NULL 不参与唯一性）: %v", err)
	}
}

// TestLegacyDuplicateDBBlocksIndexAndRerunInstalls 重复旧库升级：首轮迁移报重复阻塞组、
// 不装索引、行与文件保全；核对（移除组内多余行）后重启触发同一幂等迁移——键回填、
// 索引补装、再次重跑幂等
func TestLegacyDuplicateDBBlocksIndexAndRerunInstalls(t *testing.T) {
	db := newLegacyBackupDB(t)

	id1 := seedBackupRow(t, db, `D:\LS`, "backup/2026/01/01/x.mp4")
	id2 := seedBackupRow(t, db, `D:\LS`, `backup\2026\01\01\X.mp4`) // 同物理路径的历史重复组

	// 首轮启动迁移：报 duplicate 阻塞组（含两个清单 ID），不装索引
	blocks, err := MigrateBackupPathUnique(db)
	if err != nil {
		t.Fatalf("重复库迁移应可完成盘点（不阻塞启动），实际报错: %v", err)
	}
	assertIndexMissing(t, db)
	found := false
	for _, b := range blocks {
		if b.Kind == "duplicate" {
			found = true
			if len(b.ManifestIDs) != 2 || b.ManifestIDs[0] != id1 || b.ManifestIDs[1] != id2 {
				t.Fatalf("阻塞组应含清单 ID [%d %d]，实际 %v", id1, id2, b.ManifestIDs)
			}
		} else {
			t.Fatalf("重复库不应报非 duplicate 阻塞项，实际 %+v", b)
		}
	}
	if !found {
		t.Fatalf("应报 duplicate 阻塞组")
	}
	// 行保全：升级不动任何清单行
	if got := backupRowCount(t, db); got != 2 {
		t.Fatalf("迁移盘点应保全全部清单行，实际 %d 行", got)
	}

	// 模拟核对完成：归属确认后移除组内多余行（仅删记录的处置由确认链执行，此处模拟其结果）
	if err := db.Exec("DELETE FROM backup WHERE id = ?", id2).Error; err != nil {
		t.Fatalf("核对后移除多余行失败: %v", err)
	}

	// 重启触发同一幂等迁移：键回填 + 索引补装
	blocks, err = MigrateBackupPathUnique(db)
	if err != nil {
		t.Fatalf("核对后迁移应成功: %v", err)
	}
	if len(blocks) != 0 {
		t.Fatalf("核对后应无阻塞项，实际 %+v", blocks)
	}
	assertIndexInstalled(t, db)
	var workdirKey, filePathKey sql.NullString
	if err := db.Raw("SELECT workdir_key, file_path_key FROM backup WHERE id = ?", id1).Row().Scan(&workdirKey, &filePathKey); err != nil {
		t.Fatalf("读回填键失败: %v", err)
	}
	if !workdirKey.Valid || !filePathKey.Valid {
		t.Fatalf("存量行键应已回填，实际 workdir_key=%+v file_path_key=%+v", workdirKey, filePathKey)
	}

	// 再次重启：幂等，无阻塞无错
	blocks, err = MigrateBackupPathUnique(db)
	if err != nil {
		t.Fatalf("二次迁移应幂等: %v", err)
	}
	if len(blocks) != 0 {
		t.Fatalf("二次迁移应无阻塞项，实际 %+v", blocks)
	}
	assertIndexInstalled(t, db)
}

// TestInvalidPathRowsReportedNotBlocking 无效路径行（空路径/绝对形态/../上溯）：
// 只报告为阻塞项、行保全、不阻塞索引安装（键 NULL 或单键不撞唯一性）
func TestInvalidPathRowsReportedNotBlocking(t *testing.T) {
	db := newLegacyBackupDB(t)

	idEmpty := seedBackupRow(t, db, "", "")
	idEscape := seedBackupRow(t, db, `D:\LS`, "backup/../../outside.mp4")
	idAbs := seedBackupRow(t, db, `D:\LS`, "/abs/x.mp4")
	idNormal := seedBackupRow(t, db, `D:\LS`, "backup/2026/02/03/ok.mp4")

	blocks, err := MigrateBackupPathUnique(db)
	if err != nil {
		t.Fatalf("迁移应成功（无效行不阻塞索引）: %v", err)
	}
	assertIndexInstalled(t, db)

	kinds := map[int64]string{}
	for _, b := range blocks {
		if len(b.ManifestIDs) == 1 {
			kinds[b.ManifestIDs[0]] = b.Kind
		}
	}
	if kinds[idEmpty] != "empty_path" {
		t.Fatalf("空路径行应报 empty_path，实际 %q", kinds[idEmpty])
	}
	if kinds[idEscape] != "invalid_path" || kinds[idAbs] != "invalid_path" {
		t.Fatalf("逃逸/绝对路径行应报 invalid_path，实际 escape=%q abs=%q", kinds[idEscape], kinds[idAbs])
	}
	if _, hit := kinds[idNormal]; hit {
		t.Fatalf("正常路径行不应入阻塞报告")
	}
	// 行保全（只读报告，不改写不删除）
	if got := backupRowCount(t, db); got != 4 {
		t.Fatalf("无效路径行应保全，实际 %d 行", got)
	}
}

// TestKeyBackfillSharesNormalizeLogic 键列回填共用 backup 模块规范化口径：
// 反斜杠、尾部斜杠与大小写形态的存量行回填后与 Normalize 函数输出一致
// （迁移与模块判重同口径的基础）
func TestKeyBackfillSharesNormalizeLogic(t *testing.T) {
	db := newLegacyBackupDB(t)

	seedBackupRow(t, db, `D:\LS\`, `backup\2026\03\04\док.MP4`)
	if _, err := MigrateBackupPathUnique(db); err != nil {
		t.Fatalf("迁移应成功: %v", err)
	}
	var workdirKey, filePathKey sql.NullString
	if err := db.Raw("SELECT workdir_key, file_path_key FROM backup LIMIT 1").Row().Scan(&workdirKey, &filePathKey); err != nil {
		t.Fatalf("读键失败: %v", err)
	}
	if !workdirKey.Valid || !filePathKey.Valid {
		t.Fatalf("存量行键应已回填，实际 workdir_key=%+v file_path_key=%+v", workdirKey, filePathKey)
	}
	wantWorkdir := entity.NormalizeBackupWorkdirKey(`D:\LS\`)
	wantFile := entity.NormalizeBackupRelPathKey(`backup\2026\03\04\док.MP4`)
	if workdirKey.String != wantWorkdir || filePathKey.String != wantFile {
		t.Fatalf("回填键应与 NormalizeBackup 输出一致，实际 (%q, %q) 期望 (%q, %q)",
			workdirKey.String, filePathKey.String, wantWorkdir, wantFile)
	}
}
