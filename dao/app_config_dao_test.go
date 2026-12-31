package dao

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xxxsen/tgfile/db"
	"github.com/xxxsen/tgfile/entity"
)

func TestAppConfigDaoTypedStructRoundTripAndMapRejection(t *testing.T) {
	dbFile := filepath.Join(t.TempDir(), "app-config.db")
	client, err := db.OpenContext(t.Context(), dbFile)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, client.Close())
	})

	store := NewAppConfigDao(client)

	var missing entity.GDriveRootAppConfig
	exists, err := store.Get(t.Context(), entity.AppConfigKeyGDriveRoot, &missing)
	require.NoError(t, err)
	require.False(t, exists)

	// Maps, pointers-to-maps, nil pointers, and primitives are strictly rejected.
	badMap := map[string]any{"k": "v"}
	var nilCfg *entity.GDriveRootAppConfig
	require.ErrorIs(t, store.Set(t.Context(), "bad.map", badMap), errAppConfigStructNeeded)
	require.ErrorIs(t, store.Set(t.Context(), "bad.mapptr", &badMap), errAppConfigStructNeeded)
	require.ErrorIs(t, store.Set(t.Context(), "bad.nilptr", nilCfg), errAppConfigStructNeeded)
	require.ErrorIs(t, store.Set(t.Context(), "bad.str", "raw"), errAppConfigStructNeeded)
	require.ErrorIs(t, store.Set(t.Context(), "", entity.GDriveRootAppConfig{}), errInvalidAppConfigKey)

	first := entity.GDriveRootAppConfig{
		RootFolderID:   "folder_id_1",
		RootFolderName: "tgfile-blocks",
		DriveID:        "drive_1",
	}
	require.NoError(t, store.Set(t.Context(), entity.AppConfigKeyGDriveRoot, first))

	var outMap map[string]any
	_, err = store.Get(t.Context(), entity.AppConfigKeyGDriveRoot, &outMap)
	require.ErrorIs(t, err, errAppConfigStructNeeded)

	var loaded entity.GDriveRootAppConfig
	exists, err = store.Get(t.Context(), entity.AppConfigKeyGDriveRoot, &loaded)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, first, loaded)

	// Upsert preserves the same row via unique index uk_app_config_key and updates value.
	updated := entity.GDriveRootAppConfig{
		RootFolderID:   "folder_id_2",
		RootFolderName: "tgfile-blocks-v2",
	}
	require.NoError(t, store.Set(t.Context(), entity.AppConfigKeyGDriveRoot, &updated))

	var reloaded entity.GDriveRootAppConfig
	exists, err = store.Get(t.Context(), entity.AppConfigKeyGDriveRoot, &reloaded)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, updated, reloaded)

	rows, err := client.QueryContext(t.Context(), `SELECT COUNT(*) FROM app_config_tab`)
	require.NoError(t, err)
	require.True(t, rows.Next())
	var rowCount int
	require.NoError(t, rows.Scan(&rowCount))
	require.NoError(t, rows.Close())
	require.Equal(t, 1, rowCount)

	// Unknown JSON fields in DB are rejected on struct decode.
	_, err = client.ExecContext(
		t.Context(),
		`UPDATE app_config_tab SET config_value = '{"root_folder_id":"x","unknown":1}' WHERE config_key = ?`,
		entity.AppConfigKeyGDriveRoot,
	)
	require.NoError(t, err)
	var strict entity.GDriveRootAppConfig
	_, err = store.Get(t.Context(), entity.AppConfigKeyGDriveRoot, &strict)
	require.Error(t, err)

	// SQLite CHECK rejects both non-JSON values and non-object JSON (arrays/primitives) at DB layer.
	for _, invalidPayload := range []string{"not-json", "123", "[]"} {
		_, err = client.ExecContext(
			t.Context(),
			`INSERT INTO app_config_tab (config_key, config_value, ctime, mtime) VALUES ('invalid.json', ?, 1, 1)`,
			invalidPayload,
		)
		require.Error(t, err)
	}
}
