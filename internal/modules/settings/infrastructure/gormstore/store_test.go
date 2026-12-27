package settingsstore_test

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	settingsstore "github.com/dujiao-next/internal/modules/settings/infrastructure/gormstore"
	"github.com/dujiao-next/internal/shared/jsonmap"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// setupSettingsMutateDB 打开一个带 settings 表的数据库：注入 GPT_RECHARGE_TEST_PG_DSN
// 时走隔离 PostgreSQL，否则走 SQLite 内存单写连接。两条路径都必须通过并发累加用例。
func setupSettingsMutateDB(t *testing.T) *gorm.DB {
	t.Helper()
	var dialector gorm.Dialector
	if pgDSN := strings.TrimSpace(os.Getenv("GPT_RECHARGE_TEST_PG_DSN")); pgDSN != "" {
		dialector = postgres.Open(pgDSN)
	} else {
		dialector = sqlite.Open(fmt.Sprintf(
			"file:settings_mutate_%d?mode=memory&cache=shared&_pragma=busy_timeout(5000)",
			time.Now().UnixNano(),
		))
	}
	db, err := gorm.Open(dialector, &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&settingsstore.SettingRecord{}))
	return db
}

// TestMutateConcurrentIncrementNoPreWarm 锁定 I-1 根因：无预热（行此前不存在）时，
// N 个并发 Mutate 在同一计数键上累加，最终值必须恰好等于 N，不得因首写主键冲突丢计数。
func TestMutateConcurrentIncrementNoPreWarm(t *testing.T) {
	db := setupSettingsMutateDB(t)
	store := settingsstore.New(db)

	const callers = 20
	const key = "acceptance:mutate-concurrent"

	var wg sync.WaitGroup
	barrier := make(chan struct{})
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-barrier
			_, err := store.Mutate(key, func(current jsonmap.JSON, _ bool) (jsonmap.JSON, error) {
				n := 0
				if v, ok := current["counter"].(float64); ok {
					n = int(v)
				}
				return jsonmap.JSON{"counter": n + 1}, nil
			})
			errs <- err
		}()
	}
	close(barrier)
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}

	value, found, err := store.GetByKey(key)
	require.NoError(t, err)
	require.True(t, found, "row must exist after concurrent Mutate")
	require.Equal(t, float64(callers), value["counter"],
		"concurrent Mutate must lose no increment (no pre-warm)")
}

// TestMutateRollbackKeepsOriginal 锁定 fn 报错整体回滚：原行不被就地改动。
func TestMutateRollbackKeepsOriginal(t *testing.T) {
	db := setupSettingsMutateDB(t)
	store := settingsstore.New(db)

	const key = "acceptance:mutate-rollback"
	_, err := store.Upsert(key, jsonmap.JSON{"counter": 1})
	require.NoError(t, err)

	_, err = store.Mutate(key, func(current jsonmap.JSON, _ bool) (jsonmap.JSON, error) {
		current["counter"] = 2
		return nil, errors.New("rollback requested")
	})
	require.Error(t, err)

	value, found, err := store.GetByKey(key)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, float64(1), value["counter"], "fn error must roll back the row")
}
