package cursor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/router-for-me/CLIProxyAPI/v6/internal/misc"
)

// CursorTokenStorage persists Cursor session credentials alongside the machine ID.
type CursorTokenStorage struct {
	AccessToken string `json:"access_token"`
	MachineID   string `json:"machine_id"`
	Email       string `json:"email,omitempty"`
	Type        string `json:"type"`
	LastRefresh string `json:"last_refresh"`
}

// SaveTokenToFile serialises the token storage to disk.
func (ts *CursorTokenStorage) SaveTokenToFile(authFilePath string) error {
	misc.LogSavingCredentials(authFilePath)
	ts.Type = "cursor"
	if err := os.MkdirAll(filepath.Dir(authFilePath), 0o700); err != nil {
		return fmt.Errorf("cursor token: create directory failed: %w", err)
	}

	f, err := os.Create(authFilePath)
	if err != nil {
		return fmt.Errorf("cursor token: create file failed: %w", err)
	}
	defer func() { _ = f.Close() }()

	if err = json.NewEncoder(f).Encode(ts); err != nil {
		return fmt.Errorf("cursor token: encode token failed: %w", err)
	}
	return nil
}
