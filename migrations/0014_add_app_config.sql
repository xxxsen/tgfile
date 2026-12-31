CREATE TABLE app_config_tab (
    id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    config_key TEXT NOT NULL CHECK (config_key != ''),
    config_value TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(config_value) AND json_type(config_value) = 'object'),
    ctime INTEGER NOT NULL,
    mtime INTEGER NOT NULL
);

CREATE UNIQUE INDEX uk_app_config_key
ON app_config_tab (config_key);
