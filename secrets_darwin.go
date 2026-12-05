//go:build darwin

package main

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <Security/Security.h>
#include <CoreFoundation/CoreFoundation.h>

#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wdeprecated-declarations"
// isDefaultKeychainUnlocked reports whether the default login keychain is
// currently unlocked without displaying any UI prompt.
// Returns 1 if unlocked, 0 if locked, -1 if status cannot be determined.
static int isDefaultKeychainUnlocked(void) {
	SecKeychainRef kc = NULL;
	OSStatus st = SecKeychainCopyDefault(&kc);
	if (st != errSecSuccess || kc == NULL) {
		return -1;
	}
	SecKeychainStatus status = 0;
	st = SecKeychainGetStatus(kc, &status);
	CFRelease(kc);
	if (st != errSecSuccess) {
		return -1;
	}
	return (status & kSecUnlockStateStatus) != 0 ? 1 : 0;
}
#pragma clang diagnostic pop
*/
import "C"

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"os/exec"
	"strings"
	"time"

	"github.com/zalando/go-keyring"
)

const (
	darwinKeyringHexPrefix    = "go-keyring-encoded:"
	darwinKeyringBase64Prefix = "go-keyring-base64:"
)

// getSecretNonInteractiveOS reads a generic password from the macOS Keychain
// without triggering UI prompts and terminates /usr/bin/security on ctx cancel.
func getSecretNonInteractiveOS(ctx context.Context, service, account string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if C.isDefaultKeychainUnlocked() == 0 {
		return "", errSecretInteractionRequired
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/security", "find-generic-password", "-s", service, "-wa", account)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		text := string(out)
		switch {
		case strings.Contains(text, "could not be found"):
			return "", keyring.ErrNotFound
		case strings.Contains(text, "User interaction is not allowed"),
			strings.Contains(text, "User canceled"):
			return "", errSecretInteractionRequired
		}
		return "", err
	}
	return decodeDarwinKeyringValue(string(out))
}

func decodeDarwinKeyringValue(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, darwinKeyringHexPrefix) {
		dec, err := hex.DecodeString(s[len(darwinKeyringHexPrefix):])
		return string(dec), err
	}
	if strings.HasPrefix(s, darwinKeyringBase64Prefix) {
		dec, err := base64.StdEncoding.DecodeString(s[len(darwinKeyringBase64Prefix):])
		return string(dec), err
	}
	return s, nil
}
