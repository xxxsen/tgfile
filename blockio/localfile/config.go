package localfile

type config struct {
	Dir        string `json:"dir"`
	StorageDir string `json:"storage_dir"`
	BlockSize  int64  `json:"block_size"`
}
