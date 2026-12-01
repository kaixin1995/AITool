package kernel

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

// PersistedPluginState 插件持久化启停状态与配置（对应 SQLite PluginStates 表）。
type PersistedPluginState struct {
	ID         string
	Enabled    bool
	ConfigJSON json.RawMessage
}

// PluginStateStore 控制面状态持久化端口（G9.5 重启保持）。
type PluginStateStore interface {
	LoadAll(ctx context.Context) (map[string]PersistedPluginState, error)
	Save(ctx context.Context, id string, enabled bool, cfg json.RawMessage) error
}

// SQLitePluginStateStore 基于 SQLite PluginStates 表的持久化实现。
type SQLitePluginStateStore struct {
	Writer *sql.DB
	Reader *sql.DB
}

func NewSQLitePluginStateStore(writer, reader *sql.DB) *SQLitePluginStateStore {
	if reader == nil {
		reader = writer
	}
	return &SQLitePluginStateStore{Writer: writer, Reader: reader}
}

func (s *SQLitePluginStateStore) LoadAll(ctx context.Context) (map[string]PersistedPluginState, error) {
	if s == nil || s.Reader == nil {
		return nil, nil
	}
	rows, err := s.Reader.QueryContext(ctx, `SELECT Id, Enabled, ConfigJson FROM PluginStates`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]PersistedPluginState)
	for rows.Next() {
		var id string
		var enabled bool
		var cfgNull sql.NullString
		if scanErr := rows.Scan(&id, &enabled, &cfgNull); scanErr != nil {
			return nil, scanErr
		}
		var raw json.RawMessage
		if cfgNull.Valid && strings.TrimSpace(cfgNull.String) != "" && json.Valid([]byte(cfgNull.String)) {
			raw = json.RawMessage(cfgNull.String)
		}
		out[id] = PersistedPluginState{
			ID:         id,
			Enabled:    enabled,
			ConfigJSON: raw,
		}
	}
	return out, rows.Err()
}

func (s *SQLitePluginStateStore) Save(ctx context.Context, id string, enabled bool, cfg json.RawMessage) error {
	if s == nil || s.Writer == nil || strings.TrimSpace(id) == "" {
		return nil
	}
	var cfgPtr *string
	if len(cfg) > 0 && string(cfg) != "null" {
		str := string(cfg)
		cfgPtr = &str
	}
	now := time.Now().Local().Format("2006-01-02 15:04:05.0000000")
	_, err := s.Writer.ExecContext(ctx,
		`INSERT INTO PluginStates(Id, Enabled, ConfigJson, UpdatedAt)
		 VALUES(?, ?, ?, ?)
		 ON CONFLICT(Id) DO UPDATE SET Enabled=excluded.Enabled, ConfigJson=excluded.ConfigJson, UpdatedAt=excluded.UpdatedAt`,
		id, enabled, cfgPtr, now)
	return err
}
