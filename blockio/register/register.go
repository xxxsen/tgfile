package register

import (
	"sync"

	"github.com/xxxsen/tgfile/blockio/gdrive"

	// Register legacy built-in BlockIO implementations through their init functions.
	_ "github.com/xxxsen/tgfile/blockio/localfile"
	_ "github.com/xxxsen/tgfile/blockio/mem"
	_ "github.com/xxxsen/tgfile/blockio/telegram"
)

var registerOnce sync.Once

// Register explicitly registers built-in BlockIO implementations that avoid init().
func Register() {
	registerOnce.Do(func() {
		gdrive.Register()
	})
}
