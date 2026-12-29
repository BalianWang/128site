// Package jsonmap provides the shared JSON object value used at persistence
// and transport boundaries. It is deliberately independent from GORM models
// and business modules so bounded contexts do not need to import a global
// models package merely to exchange arbitrary JSON objects.
package jsonmap

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
)

// JSON is a JSON object with database/sql serialization support.
type JSON map[string]interface{}

// Value implements driver.Valuer.
func (value JSON) Value() (driver.Value, error) {
	if value == nil {
		return nil, nil
	}
	return json.Marshal(value)
}

// Scan implements sql.Scanner.
func (value *JSON) Scan(source interface{}) error {
	if source == nil {
		*value = make(JSON)
		return nil
	}
	var data []byte
	switch typed := source.(type) {
	case []byte:
		data = typed
	case string:
		// SQLite 的 TEXT 列（例如人工 SQL 修正过的 JSON 列）会以 string 返回；
		// 与 blob 同样按 JSON 解码，不能静默留下空 map。
		data = []byte(typed)
	default:
		return fmt.Errorf("jsonmap: unsupported JSON source type %T", source)
	}
	return json.Unmarshal(data, value)
}
