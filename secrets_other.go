//go:build !darwin

package main

import (
	"context"

	"github.com/zalando/go-keyring"
)

// getSecretNonInteractiveOS reads from the OS credential store on non-macOS
// platforms. On Windows, go-keyring calls wincred (CredReadW) synchronously in
// process without UI prompts or subprocesses.
func getSecretNonInteractiveOS(ctx context.Context, service, account string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return keyring.Get(service, account)
}
