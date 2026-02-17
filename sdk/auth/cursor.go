package auth

import (
	"context"
	"fmt"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v6/internal/auth/cursor"
	"github.com/router-for-me/CLIProxyAPI/v6/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

// CursorAuthenticator implements the Authenticator interface for Cursor IDE sessions.
type CursorAuthenticator struct{}

// NewCursorAuthenticator constructs a new authenticator instance.
func NewCursorAuthenticator() *CursorAuthenticator { return &CursorAuthenticator{} }

// Provider returns the provider key for the authenticator.
func (a *CursorAuthenticator) Provider() string { return "cursor" }

// RefreshLead returns nil because Cursor session tokens do not support automated refresh.
func (a *CursorAuthenticator) RefreshLead() *time.Duration { return nil }

// Login extracts the Cursor session token from the local Cursor IDE installation.
func (a *CursorAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error) {
	if cfg == nil {
		return nil, fmt.Errorf("cliproxy auth: configuration is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	fmt.Println("Extracting Cursor session token from local installation...")

	token, machineID, err := cursor.ExtractToken()
	if err != nil {
		return nil, fmt.Errorf("cursor login: %w", err)
	}

	fmt.Println("Validating Cursor session token...")

	if errVal := cursor.ValidateToken(ctx, token); errVal != nil {
		return nil, fmt.Errorf("cursor login: %w", errVal)
	}

	tokenStorage := &cursor.CursorTokenStorage{
		AccessToken: token,
		MachineID:   machineID,
		Type:        "cursor",
		LastRefresh: time.Now().Format(time.RFC3339),
	}

	fileName := fmt.Sprintf("cursor-%d.json", time.Now().Unix())
	metadata := map[string]any{
		"access_token": token,
		"machine_id":   machineID,
	}

	fmt.Println("Cursor authentication successful!")

	return &coreauth.Auth{
		ID:       fileName,
		Provider: a.Provider(),
		FileName: fileName,
		Storage:  tokenStorage,
		Metadata: metadata,
		Attributes: map[string]string{
			"session_token": token,
			"machine_id":    machineID,
		},
	}, nil
}
