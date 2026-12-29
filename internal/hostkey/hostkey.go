package hostkey

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/crypto/ssh"
)

const (
	hostKeyDirectory = "cmd/nite-chat/.ssh"
	hostKeyFilename  = "host_ed25519"
)

func DefaultPath() (string, error) {
	if configuredPath := os.Getenv("HOST_KEY_PATH"); configuredPath != "" {
		return configuredPath, nil
	}

	_, sourcePath, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("find hostkey package path")
	}

	projectRoot := filepath.Clean(filepath.Join(filepath.Dir(sourcePath), "..", ".."))
	return filepath.Join(projectRoot, hostKeyDirectory, hostKeyFilename), nil
}

func LoadSigner(path string) (ssh.Signer, error) {
	privateKeyBytes, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no host key at %s, create one with: ssh-keygen -t ed25519 -f %q", path, filepath.ToSlash(path))
	}
	if err != nil {
		return nil, fmt.Errorf("read host key: %w", err)
	}

	signer, err := ssh.ParsePrivateKey(privateKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("parse host key %s: %w", path, err)
	}
	return signer, nil
}
