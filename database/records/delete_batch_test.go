package records

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/wait/wait/database/models"
)

// review-2026-07-26 P0-5
//
// gorm.io/driver/sqlite 的 DeleteClauses 里没有 "LIMIT"，所以
// tx.Where(...).Limit(n).Delete(...) 的 LIMIT 会被静默丢弃，"分批删除"退化成一条
// 无界的巨型 DELETE —— 正是 deleteByTimeInBatches 上面那段注释声称要避免的东西。
//
// 这里直接断言"第一批最多只能删 recordDeletionBatchSize 行"，任何回退到
// GORM .Limit() 的改动都会让这个测试挂掉。

func newDeleteTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(&models.Record{}))
	return db
}

func seedRecords(t *testing.T, db *gorm.DB, n int, before time.Time) {
	t.Helper()
	rows := make([]models.Record, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, models.Record{
			Client: testClientUUID,
			Time:   models.FromTime(before.Add(-time.Duration(i+1) * time.Second)),
		})
	}
	assert.NoError(t, db.CreateInBatches(rows, 500).Error)
}

// captureDeleteBatches 挂一个 GORM callback，记录 deleteByTimeInBatches 每一轮
// 实际影响的行数。这是唯一能真正观察到"分批有没有生效"的方式 ——
// 直接在测试里跑一遍手写 SQL 只能证明那条 SQL 本身对，证明不了生产代码用了它。
func captureDeleteBatches(t *testing.T, db *gorm.DB) *[]int64 {
	t.Helper()
	batches := &[]int64{}
	err := db.Callback().Raw().After("gorm:raw").Register("test:capture_delete", func(tx *gorm.DB) {
		if strings.Contains(strings.ToUpper(tx.Statement.SQL.String()), "DELETE") {
			*batches = append(*batches, tx.RowsAffected)
		}
	})
	assert.NoError(t, err)
	t.Cleanup(func() { _ = db.Callback().Raw().Remove("test:capture_delete") })
	return batches
}

// 核心断言：deleteByTimeInBatches 必须真的一批一批删。
//
// 这个测试直接调用生产函数并观察每一轮的 RowsAffected。把实现换回
// GORM 的 .Limit()（sqlite driver 会静默丢弃 LIMIT）时，第一轮就会一次删光 2500 行，
// 断言随即失败 —— 也就是说这个测试确实锁住了 P0-5 的修复。
func TestDeleteByTimeInBatchesActuallyBatches(t *testing.T) {
	db := newDeleteTestDB(t)
	cutoff := time.Now()
	const total = recordDeletionBatchSize*2 + 500 // 2500
	seedRecords(t, db, total, cutoff)

	batches := captureDeleteBatches(t, db)
	assert.NoError(t, deleteByTimeInBatches(db, "records", "", &models.Record{}, cutoff))

	assert.NotEmpty(t, *batches, "no DELETE statement was observed; the capture hook is not wired up")
	for i, affected := range *batches {
		assert.LessOrEqual(t, affected, int64(recordDeletionBatchSize),
			"batch %d deleted %d rows, more than recordDeletionBatchSize=%d — LIMIT was dropped, "+
				"so this is one giant DELETE holding SQLite's single writer lock", i, affected, recordDeletionBatchSize)
	}
	// 2500 行至少要分 3 轮（1000 + 1000 + 500）。
	assert.GreaterOrEqual(t, len(*batches), 3,
		"expected at least 3 batches for %d rows, got %d", total, len(*batches))

	var remaining int64
	assert.NoError(t, db.Model(&models.Record{}).Count(&remaining).Error)
	assert.EqualValues(t, 0, remaining)
}

// 表名解析必须指向真实物理表。
func TestResolveTableName(t *testing.T) {
	db := newDeleteTestDB(t)

	table, err := resolveTableName(db, "", &models.Record{})
	assert.NoError(t, err)
	assert.Equal(t, "records", table)

	explicit, err := resolveTableName(db, "records_long_term", &models.Record{})
	assert.NoError(t, err)
	assert.Equal(t, "records_long_term", explicit)
}

// 循环整体仍然必须删干净，且不会误删 cutoff 之后的行。
func TestDeleteByTimeInBatchesDeletesEverythingOlderThanCutoff(t *testing.T) {
	db := newDeleteTestDB(t)
	cutoff := time.Now()
	const old = recordDeletionBatchSize*2 + 137
	seedRecords(t, db, old, cutoff)

	// 一批 cutoff 之后的数据，必须原样保留。
	keep := []models.Record{
		{Client: testClientUUID, Time: models.FromTime(cutoff.Add(time.Minute))},
		{Client: testClientUUID, Time: models.FromTime(cutoff.Add(2 * time.Minute))},
	}
	assert.NoError(t, db.Create(&keep).Error)

	assert.NoError(t, deleteByTimeInBatches(db, "records", "", &models.Record{}, cutoff))

	var remaining int64
	assert.NoError(t, db.Model(&models.Record{}).Count(&remaining).Error)
	assert.EqualValues(t, len(keep), remaining, "rows at or after the cutoff must survive")
}

// 空表不应报错，也不应死循环。
func TestDeleteByTimeInBatchesOnEmptyTable(t *testing.T) {
	db := newDeleteTestDB(t)
	assert.NoError(t, deleteByTimeInBatches(db, "records", "", &models.Record{}, time.Now()))
}

// 显式表名（长期表）走同一条路径。
func TestDeleteByTimeInBatchesWithExplicitTable(t *testing.T) {
	db := newDeleteTestDB(t)
	assert.NoError(t, db.Table("records_long_term").AutoMigrate(&models.Record{}))

	cutoff := time.Now()
	rows := make([]models.Record, 0, 10)
	for i := 0; i < 10; i++ {
		rows = append(rows, models.Record{Client: testClientUUID, Time: models.FromTime(cutoff.Add(-time.Duration(i+1) * time.Minute))})
	}
	assert.NoError(t, db.Table("records_long_term").Create(&rows).Error)

	assert.NoError(t, deleteByTimeInBatches(db, "records_long_term", "records_long_term", &models.Record{}, cutoff))

	var remaining int64
	assert.NoError(t, db.Table("records_long_term").Count(&remaining).Error)
	assert.EqualValues(t, 0, remaining)
}

// 固定住根因本身：GORM 的 .Limit() 在 SQLite DELETE 上确实无效。
// 如果哪天驱动开始支持 LIMIT，这个测试会失败，提醒我们可以简化实现。
func TestGormLimitIsStillIgnoredOnSQLiteDelete(t *testing.T) {
	db := newDeleteTestDB(t)
	cutoff := time.Now()
	const total = recordDeletionBatchSize + 500
	seedRecords(t, db, total, cutoff)

	r := db.Where("time < ?", cutoff).Limit(recordDeletionBatchSize).Delete(&models.Record{})
	assert.NoError(t, r.Error)
	assert.EqualValues(t, total, r.RowsAffected,
		"gorm.io/driver/sqlite still drops LIMIT on DELETE; if this now equals the batch size, deleteByTimeInBatches can go back to using .Limit()")
}
