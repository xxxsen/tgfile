package maintenance

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xxxsen/tgfile/blockio"
	blockioreg "github.com/xxxsen/tgfile/blockio/register"
)

var errDatabaseFileMissing = errors.New("config db_file is empty")

type AuditConfig struct {
	DatabaseFile       string
	S3Buckets          []AuditBucket
	BackendKind        string
	DeleteDeadline     time.Duration
	BackupWorkDir      string
	TelegramBotID      int64
	TelegramChatID     int64
	GDriveRootFolderID string
	GDriveDriveID      string
}

func DatabaseFileFromConfig(file string) (string, error) {
	config, err := ReadAuditConfig(file)
	if err != nil {
		return "", err
	}
	return config.DatabaseFile, nil
}

func ReadAuditConfig(file string) (*AuditConfig, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var value struct {
		DatabaseFile string          `json:"db_file"`
		BotKind      string          `json:"bot_kind"`
		BotConfig    json.RawMessage `json:"bot_config"`
		S3           struct {
			Buckets []struct {
				Name string `json:"name"`
				ACL  string `json:"acl"`
			} `json:"buckets"`
		} `json:"s3"`
		Backup struct {
			WorkDir string `json:"work_dir"`
		} `json:"backup"`
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if value.DatabaseFile == "" {
		return nil, errDatabaseFileMissing
	}
	workDir := value.Backup.WorkDir
	if workDir == "" {
		workDir = filepath.Join(filepath.Dir(value.DatabaseFile), "backup-work")
	}
	if !filepath.IsAbs(workDir) {
		absolute, err := filepath.Abs(workDir)
		if err != nil {
			return nil, fmt.Errorf("resolve backup work dir: %w", err)
		}
		workDir = absolute
	}
	buckets := make([]AuditBucket, 0, len(value.S3.Buckets))
	for _, bucket := range value.S3.Buckets {
		buckets = append(buckets, AuditBucket{Name: bucket.Name, ACL: bucket.ACL})
	}
	botID, chatID := parseTelegramAuditIdentity(value.BotConfig)
	gdriveRootFolderID, gdriveDriveID := parseGDriveAuditIdentity(value.BotConfig)
	deleteDeadline := resolveAuditConfigDeleteDeadline(value.BotKind, value.BotConfig)
	return &AuditConfig{
		DatabaseFile:       value.DatabaseFile,
		S3Buckets:          buckets,
		BackendKind:        value.BotKind,
		DeleteDeadline:     deleteDeadline,
		BackupWorkDir:      workDir,
		TelegramBotID:      botID,
		TelegramChatID:     chatID,
		GDriveRootFolderID: gdriveRootFolderID,
		GDriveDriveID:      gdriveDriveID,
	}, nil
}

func parseGDriveAuditIdentity(raw json.RawMessage) (string, string) {
	if len(raw) == 0 {
		return "", ""
	}
	var gdConfig struct {
		RootFolderID string `json:"root_folder_id"`
		DriveID      string `json:"drive_id"`
	}
	if err := json.Unmarshal(raw, &gdConfig); err != nil {
		return "", ""
	}
	return strings.TrimSpace(gdConfig.RootFolderID), strings.TrimSpace(gdConfig.DriveID)
}

func parseTelegramAuditIdentity(raw json.RawMessage) (int64, int64) {
	if len(raw) == 0 {
		return 0, 0
	}
	var tgConfig struct {
		ChatID int64  `json:"chatid"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal(raw, &tgConfig); err != nil {
		return 0, 0
	}
	var botID int64
	if prefix, _, found := strings.Cut(tgConfig.Token, ":"); found {
		botID, _ = strconv.ParseInt(prefix, 10, 64)
	}
	return botID, tgConfig.ChatID
}

func resolveAuditConfigDeleteDeadline(botKind string, rawBotConfig json.RawMessage) time.Duration {
	blockioreg.Register()
	kind := botKind
	if kind == "" {
		kind = "telegram"
	}
	var decoded any
	if len(rawBotConfig) > 0 {
		if err := json.Unmarshal(rawBotConfig, &decoded); err != nil {
			return 0
		}
	}
	backend, err := blockio.Create(kind, decoded)
	if err != nil {
		return 0
	}
	return blockio.ResolveDeletePolicy(backend).Deadline
}
