package cursor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ExtractToken tries to extract the Cursor session token and machine ID from
// the local Cursor IDE installation.
// It tries macOS Keychain first, then falls back to the SQLite state database
// using the system sqlite3 command.
func ExtractToken() (token string, machineID string, err error) {
	if runtime.GOOS == "darwin" {
		token, err = extractFromKeychain()
		if err == nil && token != "" {
			machineID, _ = extractValueFromStateDB("storage.serviceMachineId")
			return token, machineID, nil
		}
	}

	// Fallback: read from SQLite state database using sqlite3 CLI
	dbPath := stateDBPath()
	if dbPath == "" {
		return "", "", fmt.Errorf("cursor auth: unable to determine Cursor data directory")
	}

	if _, statErr := os.Stat(dbPath); statErr != nil {
		return "", "", fmt.Errorf("cursor auth: state database not found at %s", dbPath)
	}

	token, err = extractValueFromStateDB("cursorAuth/accessToken")
	if err != nil {
		return "", "", fmt.Errorf("cursor auth: failed to read token from database: %w", err)
	}
	if token == "" {
		return "", "", fmt.Errorf("cursor auth: no session token found in Cursor installation")
	}

	machineID, _ = extractValueFromStateDB("storage.serviceMachineId")
	return token, machineID, nil
}

// ValidateToken makes a simple API call to verify the token works.
func ValidateToken(ctx context.Context, token string) error {
	if ctx == nil {
		ctx = context.Background()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www2.cursor.sh/auth/full_stripe_profile", nil)
	if err != nil {
		return fmt.Errorf("cursor auth: failed to create validation request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cursor auth: validation request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("cursor auth: token is invalid or expired (status %d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("cursor auth: validation returned unexpected status %d", resp.StatusCode)
	}
	return nil
}

// extractFromKeychain tries to read the Cursor access token from macOS Keychain.
func extractFromKeychain() (string, error) {
	out, err := exec.Command("security", "find-generic-password", "-s", "cursor-access-token", "-w").Output()
	if err != nil {
		return "", fmt.Errorf("cursor auth: keychain lookup failed: %w", err)
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		return "", fmt.Errorf("cursor auth: keychain returned empty token")
	}
	return token, nil
}

// stateDBPath returns the path to Cursor's state database.
func stateDBPath() string {
	var base string
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage")
	case "linux":
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".config", "Cursor", "User", "globalStorage")
	case "windows":
		appData := os.Getenv("APPDATA")
		if appData == "" {
			return ""
		}
		base = filepath.Join(appData, "Cursor", "User", "globalStorage")
	default:
		return ""
	}
	return filepath.Join(base, "state.vscdb")
}

// extractValueFromStateDB reads a value from the Cursor state database using the
// sqlite3 command-line tool. This avoids needing a CGo SQLite driver dependency.
func extractValueFromStateDB(key string) (string, error) {
	dbPath := stateDBPath()
	if dbPath == "" {
		return "", fmt.Errorf("cursor auth: unable to determine state database path")
	}

	// Try using the sqlite3 command-line tool
	query := fmt.Sprintf("SELECT value FROM ItemTable WHERE key = '%s';", key)
	cmd := exec.Command("sqlite3", dbPath, query)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		// If sqlite3 is not available, try binary search as fallback
		return extractValueFromBinarySearch(dbPath, key)
	}

	return strings.TrimSpace(stdout.String()), nil
}

// extractValueFromBinarySearch does a best-effort binary search of the SQLite file
// to find a value associated with a key. This is a fallback when sqlite3 CLI is
// not available. It looks for the key string in the file, then extracts the value
// that follows it in the same database page.
func extractValueFromBinarySearch(dbPath, key string) (string, error) {
	data, err := os.ReadFile(dbPath)
	if err != nil {
		return "", fmt.Errorf("cursor auth: read database file: %w", err)
	}

	keyBytes := []byte(key)
	idx := bytes.Index(data, keyBytes)
	if idx < 0 {
		return "", fmt.Errorf("cursor auth: key %q not found in database", key)
	}

	// The value typically follows the key in SQLite B-tree pages.
	// Look for a reasonable string value after the key.
	start := idx + len(keyBytes)

	// Skip non-printable bytes that might be record headers
	for start < len(data) && (data[start] < 32 || data[start] > 126) {
		start++
		if start-idx > 256 {
			return "", fmt.Errorf("cursor auth: value not found near key %q", key)
		}
	}

	// Read until we hit non-printable or end of reasonable length
	end := start
	for end < len(data) && data[end] >= 32 && data[end] <= 126 {
		end++
		if end-start > 4096 {
			break
		}
	}

	if end <= start {
		return "", fmt.Errorf("cursor auth: empty value for key %q", key)
	}

	return string(data[start:end]), nil
}
