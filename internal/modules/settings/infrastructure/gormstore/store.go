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
func (store *Store) Mutate(key string, fn func(current jsonmap.JSON, found bool) (jsonmap.JSON, error)) (jsonmap.JSON, error) {
	var result jsonmap.JSON
	err := store.db.Transaction(func(tx *gorm.DB) error {
		var record SettingRecord
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("key = ?", key).First(&record).Error
		found := true
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			found = false
			record = SettingRecord{Key: key, ValueJSON: jsonmap.JSON{}}
		case err != nil:
			return err
		}
		// 传给 fn 的 current 必须是快照副本：fn 就地改 map 不能碰到待落库的行，
		// 保证 fn 返回 error 回滚时原行不被改动（与内存 fake 的快照口径一致）。
		current := snapshotJSON(record.ValueJSON)
		next, err := fn(current, found)
		if err != nil {
			return err
		}
		record.ValueJSON = next
		if found {
			if err := tx.Save(&record).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Create(&record).Error; err != nil {
				return err
			}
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
