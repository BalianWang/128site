package settingsstore

import (
	"errors"

	"github.com/dujiao-next/internal/shared/jsonmap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SettingRecord is the persistence representation of a settings row.
type SettingRecord struct {
	Key       string       `gorm:"primarykey" json:"key"`
	ValueJSON jsonmap.JSON `gorm:"type:json" json:"value"`
}

// TableName preserves the existing database contract.
func (SettingRecord) TableName() string {
	return "settings"
}

// Store persists settings through GORM without exposing GORM records to the
// application layer.
type Store struct {
	db *gorm.DB
}

// New creates a settings store.
func New(db *gorm.DB) *Store {
	return &Store{db: db}
}

// GetByKey reads a setting value.
func (store *Store) GetByKey(key string) (jsonmap.JSON, bool, error) {
	var record SettingRecord
	if err := store.db.Where("key = ?", key).First(&record).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return record.ValueJSON, true, nil
}

// Upsert creates or updates a setting value.
func (store *Store) Upsert(key string, value jsonmap.JSON) (jsonmap.JSON, error) {
	var record SettingRecord
	err := store.db.Where("key = ?", key).First(&record).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		record = SettingRecord{Key: key, ValueJSON: value}
		if err := store.db.Create(&record).Error; err != nil {
			return nil, err
		}
		return record.ValueJSON, nil
	}
	if err != nil {
		return nil, err
	}

	record.ValueJSON = value
	if err := store.db.Save(&record).Error; err != nil {
		return nil, err
	}
	return record.ValueJSON, nil
}

// Mutate 在事务内行锁内读改写：fn 返回的新值落库；fn 返回 error 时整体回滚，
// 原行不被改动。SQLite（本地 / 测试）由单写连接串行化，行锁子句被驱动忽略。
//
// 首写竞态根因：早期实现先 SELECT … FOR UPDATE，未命中行后分支 Create，并发首写
// 撞主键冲突，本次读改写整体丢弃（计数丢失）。这里改为事务内先原子占位
// （INSERT … ON CONFLICT (key) DO NOTHING），再 SELECT … FOR UPDATE 锁行，
// 最后执行 fn；fn 拿到的是「已确保存在」的行，fn 报错整体回滚。
func (store *Store) Mutate(key string, fn func(current jsonmap.JSON, found bool) (jsonmap.JSON, error)) (jsonmap.JSON, error) {
	var result jsonmap.JSON
	err := store.db.Transaction(func(tx *gorm.DB) error {
		// 原子占位：行不存在则插入空行，已存在则 DO NOTHING，消除并发首写主键冲突窗口。
		placeholder := SettingRecord{Key: key, ValueJSON: jsonmap.JSON{}}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&placeholder).Error; err != nil {
			return err
		}
		// 占位后再取行锁，保证后续读改写在同一行上串行。
		var record SettingRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("key = ?", key).First(&record).Error; err != nil {
			return err
		}
		// 传给 fn 的 current 必须是快照副本：fn 就地改 map 不能碰到待落库的行，
		// 保证 fn 返回 error 回滚时原行不被改动（与内存 fake 的快照口径一致）。
		current := snapshotJSON(record.ValueJSON)
		next, err := fn(current, true)
		if err != nil {
			return err
		}
		record.ValueJSON = next
		if err := tx.Save(&record).Error; err != nil {
			return err
		}
		result = next
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// snapshotJSON 返回 jsonmap.JSON 的浅拷贝；nil 原样返回。
func snapshotJSON(value jsonmap.JSON) jsonmap.JSON {
	if value == nil {
		return nil
	}
	copy := make(jsonmap.JSON, len(value))
	for k, v := range value {
		copy[k] = v
	}
	return copy
}
