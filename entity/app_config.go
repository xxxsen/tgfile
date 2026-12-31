package entity

const (
	AppConfigKeyGDriveRoot = "gdrive.root"
)

// AppConfigItem represents one row in app_config_tab.
type AppConfigItem struct {
	ID          int64  `json:"id"`
	ConfigKey   string `json:"config_key"`
	ConfigValue string `json:"config_value"`
	Ctime       int64  `json:"ctime"`
	Mtime       int64  `json:"mtime"`
}

// GDriveRootAppConfig is the typed JSON payload persisted under AppConfigKeyGDriveRoot.
type GDriveRootAppConfig struct {
	RootFolderID   string `json:"root_folder_id"`
	RootFolderName string `json:"root_folder_name"`
	DriveID        string `json:"drive_id,omitempty"`
}
