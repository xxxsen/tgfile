package dao

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/xxxsen/common/database"
)

var (
	errInvalidAppConfigKey   = errors.New("app config key must not be empty")
	errAppConfigStructNeeded = errors.New("app config value must be a Go struct, not a map or primitive")
	errAppConfigTrailingJSON = errors.New("app config JSON contains trailing data")
)

// IAppConfigDao manages typed JSON configuration entries in app_config_tab.
type IAppConfigDao interface {
	Get(ctx context.Context, key string, out any) (bool, error)
	Set(ctx context.Context, key string, value any) error
}

type appConfigDaoImpl struct {
	dbc database.IDatabase
}

func NewAppConfigDao(dbc database.IDatabase) IAppConfigDao {
	return &appConfigDaoImpl{dbc: dbc}
}

func (d *appConfigDaoImpl) Get(ctx context.Context, key string, out any) (bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return false, errInvalidAppConfigKey
	}
	if err := validateStructPointer(out); err != nil {
		return false, err
	}
	rows, err := d.dbc.QueryContext(
		ctx,
		`SELECT config_value FROM app_config_tab WHERE config_key = ?`,
		key,
	)
	if err != nil {
		return false, fmt.Errorf("query app config %q: %w", key, err)
	}
	defer func() {
		_ = rows.Close()
	}()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return false, fmt.Errorf("iterate app config %q: %w", key, err)
		}
		return false, nil
	}
	var raw string
	if err := rows.Scan(&raw); err != nil {
		return false, fmt.Errorf("scan app config %q: %w", key, err)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("read app config %q: %w", key, err)
	}
	if err := decodeAppConfigStruct(raw, out); err != nil {
		return false, fmt.Errorf("decode app config %q: %w", key, err)
	}
	return true, nil
}

func (d *appConfigDaoImpl) Set(ctx context.Context, key string, value any) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errInvalidAppConfigKey
	}
	if err := validateStructValue(value); err != nil {
		return err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode app config %q: %w", key, err)
	}
	now := time.Now().UnixMilli()
	_, err = d.dbc.ExecContext(
		ctx,
		`INSERT INTO app_config_tab (config_key, config_value, ctime, mtime)
VALUES (?, ?, ?, ?)
ON CONFLICT(config_key) DO UPDATE SET
    config_value = excluded.config_value,
    mtime = excluded.mtime`,
		key,
		string(encoded),
		now,
		now,
	)
	if err != nil {
		return fmt.Errorf("upsert app config %q: %w", key, err)
	}
	return nil
}

func decodeAppConfigStruct(raw string, out any) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("unmarshal struct: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errAppConfigTrailingJSON
	}
	return nil
}

func validateStructPointer(target any) error {
	if target == nil {
		return errAppConfigStructNeeded
	}
	rv := reflect.ValueOf(target)
	if rv.Kind() != reflect.Pointer || rv.IsNil() || rv.Elem().Kind() != reflect.Struct {
		return errAppConfigStructNeeded
	}
	return nil
}

func validateStructValue(value any) error {
	if value == nil {
		return errAppConfigStructNeeded
	}
	rv := reflect.ValueOf(value)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() || rv.Elem().Kind() != reflect.Struct {
			return errAppConfigStructNeeded
		}
		return nil
	}
	if rv.Kind() != reflect.Struct {
		return errAppConfigStructNeeded
	}
	return nil
}
