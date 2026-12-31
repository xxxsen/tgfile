package gdrive

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/xxxsen/tgfile/blockio"
)

const (
	AuthTypeOAuth2         = "oauth2"
	AuthTypeServiceAccount = "service_account"

	DefaultDriveFileScope = "https://www.googleapis.com/auth/drive.file"
	serviceAccountScope   = "https://www.googleapis.com/auth/drive"
	folderMIMEType        = "application/vnd.google-apps.folder"

	defaultOAuthEndpoint = "https://oauth2.googleapis.com/token"
	defaultAPIBaseURL    = "https://www.googleapis.com/drive/v3"
	defaultUploadBaseURL = "https://www.googleapis.com/upload/drive/v3"

	DefaultBlockSize         int64 = 512 * 1024 * 1024
	maxBlockSize             int64 = 5 * 1024 * 1024 * 1024
	chunkSizeGranularity     int64 = 256 * 1024
	defaultChunkSize         int64 = 8 * 1024 * 1024
	maxChunkSize             int64 = 256 * 1024 * 1024
	defaultUploadConcurrency       = 4
	maxUploadConcurrency           = 32
	defaultDeleteConcurrency       = 4
	maxDeleteConcurrency           = 16
	defaultDeleteBatchSize         = 20
	maxDeleteBatchSize             = 100
	defaultDeleteTimeout           = 60 * time.Second
	maxDeleteReferenceSize         = 1024
	maxDriveIDLength               = 256
	maxRootFolderNameLength        = 255
	maxServiceAccountBytes         = 1024 * 1024
)

var (
	errInvalidAuthType       = errors.New("gdrive auth_type must be oauth2 or service_account")
	errMissingOAuth2Field    = errors.New("gdrive oauth2 requires client_id, client_secret, and refresh_token")
	errUnexpectedAuthField   = errors.New("gdrive config contains fields from another auth_type")
	errMissingServiceAccount = errors.New(
		"gdrive service_account requires exactly one of service_account_file or service_account_json",
	)
	errInvalidServiceAccount = errors.New("invalid gdrive service account credentials")
	errInvalidRootFolderName = errors.New("gdrive root_folder_name is invalid")
	errInvalidDriveID        = errors.New("gdrive drive_id is invalid")
	errInvalidBlockSize      = errors.New("gdrive block_size is out of range")
	errInvalidChunkSize      = errors.New("gdrive chunk_size must be a positive multiple of 256 KiB")
	errInvalidConcurrency    = errors.New("gdrive concurrency setting is out of range")
	errInvalidDeleteBatch    = errors.New("gdrive delete_batch_size is out of range")
	errTrailingConfigJSON    = errors.New("gdrive config contains trailing JSON")
)

type config struct {
	AuthType           string `json:"auth_type"`
	ClientID           string `json:"client_id"`
	ClientSecret       string `json:"client_secret"`
	RefreshToken       string `json:"refresh_token"`
	ServiceAccountFile string `json:"service_account_file"`
	ServiceAccountJSON string `json:"service_account_json"`
	Subject            string `json:"subject"`
	RootFolderName     string `json:"root_folder_name"`
	DriveID            string `json:"drive_id"`
	BlockSize          int64  `json:"block_size"`
	ChunkSize          int64  `json:"chunk_size"`
	UploadConcurrency  int    `json:"upload_concurrency"`
	DeleteConcurrency  int    `json:"delete_concurrency"`
	DeleteBatchSize    int    `json:"delete_batch_size"`
}

type serviceAccountKey struct {
	Type        string `json:"type"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
}

type parsedConfig struct {
	authType          string
	clientID          string
	clientSecret      string
	refreshToken      string
	saEmail           string
	saPrivateKey      *rsa.PrivateKey
	saSubject         string
	rootFolderName    string
	driveID           string
	blockSize         int64
	chunkSize         int64
	uploadConcurrency int
	deleteConcurrency int
	deletePolicy      blockio.DeletePolicy
}

func decodeConfig(args any) (*config, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("encode gdrive config: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	cfg := &config{}
	if err := decoder.Decode(cfg); err != nil {
		return nil, fmt.Errorf("decode gdrive config: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errTrailingConfigJSON
	}
	return cfg, nil
}

func parseAndValidateConfig(args any) (*parsedConfig, error) {
	cfg, err := decodeConfig(args)
	if err != nil {
		return nil, err
	}
	result := &parsedConfig{
		authType:       strings.TrimSpace(cfg.AuthType),
		rootFolderName: strings.TrimSpace(cfg.RootFolderName),
		driveID:        strings.TrimSpace(cfg.DriveID),
	}
	if !IsValidFolderName(result.rootFolderName) {
		return nil, errInvalidRootFolderName
	}
	if result.driveID != "" && !isValidDriveID(result.driveID) {
		return nil, errInvalidDriveID
	}
	if err := applySizeAndConcurrencyLimits(cfg, result); err != nil {
		return nil, err
	}
	if err := applyAuthConfig(cfg, result); err != nil {
		return nil, err
	}
	return result, nil
}

func applySizeAndConcurrencyLimits(cfg *config, out *parsedConfig) error {
	if err := applyBlockAndChunkSizes(cfg, out); err != nil {
		return err
	}
	return applyConcurrencyAndBatchLimits(cfg, out)
}

func applyBlockAndChunkSizes(cfg *config, out *parsedConfig) error {
	blockSize := cfg.BlockSize
	if blockSize == 0 {
		blockSize = DefaultBlockSize
	}
	if blockSize < 1 || blockSize > maxBlockSize {
		return fmt.Errorf("%w: must be between 1 and %d", errInvalidBlockSize, maxBlockSize)
	}
	chunkSize := cfg.ChunkSize
	if chunkSize == 0 {
		chunkSize = defaultChunkSize
	}
	if chunkSize < chunkSizeGranularity || chunkSize > maxChunkSize || chunkSize%chunkSizeGranularity != 0 {
		return fmt.Errorf(
			"%w: must be between %d and %d",
			errInvalidChunkSize,
			chunkSizeGranularity,
			maxChunkSize,
		)
	}
	out.blockSize = blockSize
	out.chunkSize = chunkSize
	return nil
}

func applyConcurrencyAndBatchLimits(cfg *config, out *parsedConfig) error {
	uploadConc := cfg.UploadConcurrency
	if uploadConc == 0 {
		uploadConc = defaultUploadConcurrency
	}
	if uploadConc < 1 || uploadConc > maxUploadConcurrency {
		return fmt.Errorf("%w: upload_concurrency must be 1-%d", errInvalidConcurrency, maxUploadConcurrency)
	}
	deleteConc := cfg.DeleteConcurrency
	if deleteConc == 0 {
		deleteConc = defaultDeleteConcurrency
	}
	if deleteConc < 1 || deleteConc > maxDeleteConcurrency {
		return fmt.Errorf("%w: delete_concurrency must be 1-%d", errInvalidConcurrency, maxDeleteConcurrency)
	}
	batchSize := cfg.DeleteBatchSize
	if batchSize == 0 {
		batchSize = defaultDeleteBatchSize
	}
	if batchSize < 1 || batchSize > maxDeleteBatchSize {
		return fmt.Errorf("%w: must be 1-%d", errInvalidDeleteBatch, maxDeleteBatchSize)
	}
	out.uploadConcurrency = uploadConc
	out.deleteConcurrency = deleteConc
	out.deletePolicy = blockio.DeletePolicy{
		Deadline:  0,
		BatchSize: batchSize,
		Timeout:   defaultDeleteTimeout,
	}
	return nil
}

func applyAuthConfig(cfg *config, out *parsedConfig) error {
	switch out.authType {
	case AuthTypeOAuth2:
		return applyOAuth2Config(cfg, out)
	case AuthTypeServiceAccount:
		return applyServiceAccountConfig(cfg, out)
	default:
		return errInvalidAuthType
	}
}

func applyOAuth2Config(cfg *config, out *parsedConfig) error {
	if strings.TrimSpace(cfg.ServiceAccountFile) != "" ||
		strings.TrimSpace(cfg.ServiceAccountJSON) != "" ||
		strings.TrimSpace(cfg.Subject) != "" {
		return errUnexpectedAuthField
	}
	out.clientID = strings.TrimSpace(cfg.ClientID)
	out.clientSecret = strings.TrimSpace(cfg.ClientSecret)
	out.refreshToken = strings.TrimSpace(cfg.RefreshToken)
	if out.clientID == "" || out.clientSecret == "" || out.refreshToken == "" {
		return errMissingOAuth2Field
	}
	return nil
}

func applyServiceAccountConfig(cfg *config, out *parsedConfig) error {
	if strings.TrimSpace(cfg.ClientID) != "" ||
		strings.TrimSpace(cfg.ClientSecret) != "" ||
		strings.TrimSpace(cfg.RefreshToken) != "" {
		return errUnexpectedAuthField
	}
	saFile := strings.TrimSpace(cfg.ServiceAccountFile)
	saInline := strings.TrimSpace(cfg.ServiceAccountJSON)
	if (saFile == "") == (saInline == "") {
		return errMissingServiceAccount
	}
	var raw []byte
	if saFile != "" {
		var err error
		raw, err = readBoundedFile(saFile, maxServiceAccountBytes)
		if err != nil {
			return fmt.Errorf("read gdrive service_account_file: %w", err)
		}
	} else {
		if len(saInline) > maxServiceAccountBytes {
			return errInvalidServiceAccount
		}
		raw = []byte(saInline)
	}
	email, key, err := parseServiceAccountJSON(raw)
	if err != nil {
		return err
	}
	out.saEmail = email
	out.saPrivateKey = key
	out.saSubject = strings.TrimSpace(cfg.Subject)
	return nil
}

func readBoundedFile(filename string, limit int64) ([]byte, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("open file: %w", err)
	}
	defer func() {
		_ = file.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	if int64(len(raw)) > limit {
		return nil, errInvalidServiceAccount
	}
	return raw, nil
}

func parseServiceAccountJSON(raw []byte) (string, *rsa.PrivateKey, error) {
	var key serviceAccountKey
	if err := json.Unmarshal(raw, &key); err != nil {
		return "", nil, errInvalidServiceAccount
	}
	if key.Type != AuthTypeServiceAccount || strings.TrimSpace(key.ClientEmail) == "" {
		return "", nil, errInvalidServiceAccount
	}
	privateKey, err := parseRSAPrivateKeyPEM([]byte(key.PrivateKey))
	if err != nil {
		return "", nil, errInvalidServiceAccount
	}
	return strings.TrimSpace(key.ClientEmail), privateKey, nil
}

func parseRSAPrivateKeyPEM(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errInvalidServiceAccount
	}
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errInvalidServiceAccount
		}
		return rsaKey, nil
	}
	rsaKey, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, errInvalidServiceAccount
	}
	return rsaKey, nil
}

// IsValidFolderName reports whether name is a safe Google Drive root folder name.
func IsValidFolderName(name string) bool {
	if name == "" || len(name) > maxRootFolderNameLength || strings.TrimSpace(name) != name {
		return false
	}
	if name == "." || name == ".." {
		return false
	}
	for index := range len(name) {
		ch := name[index]
		if ch < 0x20 || ch == 0x7f || ch == '/' || ch == '\\' || ch == '\'' || ch == '"' {
			return false
		}
	}
	return true
}

// IsValidID reports whether id matches the allowed Google Drive identifier alphabet.
func IsValidID(id string) bool {
	return isValidDriveID(id)
}

func isValidDriveID(id string) bool {
	if id == "" || len(id) > maxDriveIDLength {
		return false
	}
	for index := range len(id) {
		ch := id[index]
		isLetter := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if !isLetter && !isDigit && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}
