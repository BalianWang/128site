package contract

import "github.com/dujiao-next/internal/shared/jsonmap"

// Store is the persistence contract shared by settings use cases and the few
// modules that own reserved settings keys. It exposes values rather than GORM
// records so callers do not depend on persistence models.
type Store interface {
	GetByKey(key string) (value jsonmap.JSON, found bool, err error)
	Upsert(key string, value jsonmap.JSON) (jsonmap.JSON, error)
	// Mutate 在事务内行锁内读改写：fn 拿到当前值与 found 标志，返回新值；
	// fn 返回 error 时整体回滚，原行不得被改动。fn 内不得发起新的持久化写。
	Mutate(key string, fn func(current jsonmap.JSON, found bool) (jsonmap.JSON, error)) (jsonmap.JSON, error)
}
