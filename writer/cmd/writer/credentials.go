package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const credentialPath = ".omo/writer/credentials.json"
const credentialStagePattern = ".credentials-*"

type keyCredential struct {
	Provider string `json:"provider"`
	APIKey   string `json:"api_key"`
}

func isKeyProvider(name string) bool {
	switch name {
	case "openai", "openai_responses", "glm":
		return true
	default:
		return false
	}
}

func (u providerConfig) resolveKey(name, path string) (key, source string, err error) {
	env := u.APIKeyEnv
	if env == "" {
		env = "OPENAI_API_KEY"
		if name == "glm" {
			env = "GLM_API_KEY"
		}
	}
	if value := os.Getenv(env); value != "" {
		return value, "env:" + env, nil
	}
	entries, err := loadKeys(path)
	if err != nil {
		return "", "", err
	}
	for _, entry := range entries {
		if entry.Provider == name {
			return entry.APIKey, "credentials.json", nil
		}
	}
	return "", "", fmt.Errorf("missing API key for provider %q; run writer login", name)
}

func loadKeys(path string) ([]keyCredential, error) {
	entries := []keyCredential{}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return entries, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open writer credentials: %w", err)
	}
	defer file.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read writer credentials: %w", err)
	}
	if len(data) > limit || json.Unmarshal(data, &entries) != nil || entries == nil {
		return nil, errors.New("invalid writer credentials file")
	}
	for _, entry := range entries {
		if !isKeyProvider(entry.Provider) || strings.TrimSpace(entry.APIKey) == "" {
			return nil, errors.New("invalid writer credential entry")
		}
	}
	return entries, nil
}

func saveKey(path string, entry keyCredential) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Serialize read-modify-replace so concurrent logins cannot drop a provider.
	lock := path + ".lock"
	if err := os.Mkdir(lock, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return errors.New("writer credentials are being updated by another login")
		}
		return err
	}
	defer os.Remove(lock)
	entries, err := loadKeys(path)
	if err != nil {
		return err
	}
	entries = slices.DeleteFunc(entries, func(e keyCredential) bool { return e.Provider == entry.Provider })
	entries = append(entries, entry)
	file, err := os.CreateTemp(dir, credentialStagePattern)
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := json.NewEncoder(file).Encode(entries); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
