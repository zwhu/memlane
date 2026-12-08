package hooks

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zwhu/memlane/kit/agents"
)

func AgentKeyPath(storeRoot, kind, profile string) string {
	sum := sha256.Sum256([]byte(profile))
	return filepath.Join(storeRoot, "agent-keys", fmt.Sprintf("%s-%x.token", kind, sum[:12]))
}

func ValidateAgentKeyProvision(storeRoot, keyFile, legacyFile string) error {
	_, _, err := agentKeyProvision(storeRoot, keyFile, legacyFile)
	return err
}

func agentKeyProvision(storeRoot, keyFile, legacyFile string) (token string, missing bool, err error) {
	if legacyFile != "" {
		token, err = ReadPrivateKeyFile(legacyFile)
		if err != nil {
			return "", false, err
		}
	}
	current, err := ValidateBoundKeyFile(storeRoot, keyFile)
	if errors.Is(err, os.ErrNotExist) {
		return token, true, nil
	}
	if err == nil && token != "" && current != token {
		err = errors.New("bound key differs from legacy token")
	}
	return token, false, err
}

func BoundAgentKeyPath(storeRoot, kind, profile, keyFile string) (target, legacy string) {
	if _, err := boundKeyPath(storeRoot, keyFile); err == nil {
		return keyFile, ""
	}
	return AgentKeyPath(storeRoot, kind, profile), keyFile
}

func EnsureBoundAgentKey(storeRoot, keyFile, legacyFile string) (created bool, err error) {
	token, missing, err := agentKeyProvision(storeRoot, keyFile, legacyFile)
	if err != nil || !missing {
		return false, err
	}
	if token == "" {
		var secret [32]byte
		rand.Read(secret[:])
		token = fmt.Sprintf("%x", secret)
	}
	path, err := boundKeyPath(storeRoot, keyFile)
	if err != nil {
		return false, err
	}
	err = agents.ApplyEditPreview(agents.NewEditPreview(path, nil, []byte(token), "provision agent key"), 0o600)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return false, err
	}
	return err == nil, ValidateAgentKeyProvision(storeRoot, keyFile, legacyFile)
}
