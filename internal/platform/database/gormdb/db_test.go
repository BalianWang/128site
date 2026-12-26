package gormdb

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

type gormLogRecorder struct {
	bytes.Buffer
}

func (recorder *gormLogRecorder) Printf(format string, args ...interface{}) {
	_, _ = fmt.Fprintf(&recorder.Buffer, format, args...)
}

func TestReleaseGORMLoggerDoesNotExposeQueryParameters(t *testing.T) {
	recorder := &gormLogRecorder{}
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: newGORMLogger(" release ", recorder),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}

	secret := "must-not-appear-in-production-database-logs"
	if err := db.Exec("INSERT INTO missing_table (secret) VALUES (?)", secret).Error; err == nil {
		t.Fatal("expected missing-table error")
	}

	output := recorder.String()
	if output == "" {
		t.Fatal("expected database error to be logged")
	}
	if strings.Contains(output, secret) {
		t.Fatalf("release database log exposed a query parameter: %s", output)
	}
	if !strings.Contains(output, "missing_table") {
		t.Fatalf("release database log should retain useful query context: %s", output)
	}
}

func TestSQLiteReadPoolDoesNotBlockOnOpenWriteTransaction(t *testing.T) {
	previous := DB
	previousReadDB := sqliteReadDB
	t.Cleanup(func() {
		DB = previous
		sqliteReadDB = previousReadDB
	})

	dsn := filepath.Join(t.TempDir(), "readpool.db")
	if err := InitDB("sqlite", dsn, DBPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}, "release"); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	openedDB := DB
	openedReadDB := sqliteReadDB
	t.Cleanup(func() {
		closeDBForTest(openedDB, openedReadDB)
	})
	if err := DB.Exec("CREATE TABLE items (id INTEGER PRIMARY KEY)").Error; err != nil {
		t.Fatalf("create table: %v", err)
	}
	if err := DB.Exec("INSERT INTO items (id) VALUES (1)").Error; err != nil {
		t.Fatalf("insert: %v", err)
	}

	count := func() int64 {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var n int64
		if err := DB.WithContext(ctx).Table("items").Count(&n).Error; err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}

	// 事务占住唯一的写连接；读必须走读池立即返回，且看不到未提交的行
	tx := DB.Begin()
	if err := tx.Exec("INSERT INTO items (id) VALUES (2)").Error; err != nil {
		t.Fatalf("insert in tx: %v", err)
	}
	if got := count(); got != 1 {
		t.Fatalf("read during open tx = %d, want 1", got)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("commit: %v", err)
	}
	if got := count(); got != 2 {
		t.Fatalf("read after commit = %d, want 2", got)
	}

	if err := DB.Clauses(dbresolver.Read).Exec("INSERT INTO items (id) VALUES (3)").Error; err == nil {
		t.Fatal("write through read pool succeeded, want query_only error")
	}
}

func closeDBForTest(db *gorm.DB, readDB *sql.DB) {
	if readDB != nil {
		_ = readDB.Close()
	}
	if db != nil {
		if sqlDB, err := db.DB(); err == nil && sqlDB != nil {
			_ = sqlDB.Close()
		}
	}
}

// TestProbeConnUsesReadOnlyPoolForFileSQLite 锁住 /ready 的探测连接选择：
// 文件库必须走独立只读池（WAL 读不阻塞唯一的写连接），否则长事务会把探针拖成假 503。
func TestProbeConnUsesReadOnlyPoolForFileSQLite(t *testing.T) {
	previousDB, previousReadDB := DB, sqliteReadDB
	t.Cleanup(func() {
		if DB != nil {
			if sqlDB, err := DB.DB(); err == nil && sqlDB != nil {
				_ = sqlDB.Close()
			}
		}
		if sqliteReadDB != nil {
			_ = sqliteReadDB.Close()
		}
		DB, sqliteReadDB = previousDB, previousReadDB
	})

	if err := InitDB("sqlite", filepath.Join(t.TempDir(), "probe.db"), DBPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}, "release"); err != nil {
		t.Fatalf("init file sqlite: %v", err)
	}
	mainConn, err := DB.DB()
	if err != nil {
		t.Fatalf("main conn: %v", err)
	}
	probeConn, err := ProbeConn()
	if err != nil {
		t.Fatalf("probe conn: %v", err)
	}
	if probeConn == mainConn {
		t.Fatal("文件库应使用独立只读池作为探测连接")
	}
	if err := probeConn.PingContext(context.Background()); err != nil {
		t.Fatalf("ping read pool: %v", err)
	}
}

// TestProbeConnFallsBackToPrimaryPoolForMemorySQLite 内存库没有只读池（每条连接是独立库），
// 探测必须回落到主连接池，而不是报错。
func TestProbeConnFallsBackToPrimaryPoolForMemorySQLite(t *testing.T) {
	previousDB, previousReadDB := DB, sqliteReadDB
	t.Cleanup(func() {
		if DB != nil {
			if sqlDB, err := DB.DB(); err == nil && sqlDB != nil {
				_ = sqlDB.Close()
			}
		}
		if sqliteReadDB != nil {
			_ = sqliteReadDB.Close()
		}
		DB, sqliteReadDB = previousDB, previousReadDB
	})

	if err := InitDB("sqlite", ":memory:", DBPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}, "release"); err != nil {
		t.Fatalf("init memory sqlite: %v", err)
	}
	mainConn, err := DB.DB()
	if err != nil {
		t.Fatalf("main conn: %v", err)
	}
	probeConn, err := ProbeConn()
	if err != nil {
		t.Fatalf("probe conn: %v", err)
	}
	if probeConn != mainConn {
		t.Fatal("内存库没有独立只读池，探测应回落主连接池")
	}
}

// TestProbeConnFailsBeforeInit 未初始化数据库时必须返回错误，让探针 fail-closed。
func TestProbeConnFailsBeforeInit(t *testing.T) {
	previousDB, previousReadDB := DB, sqliteReadDB
	DB, sqliteReadDB = nil, nil
	t.Cleanup(func() { DB, sqliteReadDB = previousDB, previousReadDB })

	if _, err := ProbeConn(); err == nil {
		t.Fatal("数据库未初始化时 ProbeConn 必须报错")
	}
}
