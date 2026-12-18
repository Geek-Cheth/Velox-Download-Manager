package nativehost

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const tokenFile = "api.token"

var errInvalidToken = errors.New("invalid Velox API token file")

func readAPIToken(configDir string) (string, error) {
	path := filepath.Join(configDir, tokenFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.ToLower(strings.TrimSpace(string(data)))
	if decoded, err := hex.DecodeString(token); err != nil || len(decoded) != 32 {
		return "", errInvalidToken
	}
	if err := os.Chmod(path, 0600); err != nil {
		return "", err
	}
	return token, nil
}

// LoadOrCreateAPIToken gives daemons sharing a config directory the same local credential.
func LoadOrCreateAPIToken(configDir string) (string, error) {
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return "", err
	}
	lock, err := AcquireFileLockTimeout(filepath.Join(configDir, "api-token.lock"), 15*time.Second)
	if err != nil {
		return "", err
	}
	defer lock.Unlock()
	if token, err := readAPIToken(configDir); !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errInvalidToken) {
		return token, err
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(secret[:])
	if err := writeFileAtomic(filepath.Join(configDir, tokenFile), []byte(token)); err != nil {
		return "", fmt.Errorf("save Velox API token: %w", err)
	}
	return token, nil
}
