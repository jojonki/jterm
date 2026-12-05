package main

import (
	"context"
	"errors"
	"os"

	"github.com/zalando/go-keyring"
)

// パスワードは OS の資格情報ストアに保存する。
// Windows は資格情報マネージャー、macOS はキーチェーン。
const keyringService = "jterm"

// errSecretInteractionRequired は OS の資格情報ストアがロックや承認待ちのため
// 非対話では読み出せなかったことを表す。
var errSecretInteractionRequired = errors.New("credential store requires user interaction")

func init() {
	// 自動テスト用: OS の資格情報ストアに触れず、メモリ上の偽物を使う
	if os.Getenv("JTERM_TEST_MOCK_KEYRING") == "1" {
		initMockKeyring()
	}
}

func initMockKeyring() {
	keyring.MockInit()
	keyringGetNonInteractive = getSecretCtxFallback
}

func setSecret(sessionID, password string) error {
	return keyring.Set(keyringService, sessionID, password)
}

// keyringGet / keyringGetNonInteractive は資格情報ストアからの読み出し。テストで差し替える。
var (
	keyringGet               = keyring.Get
	keyringGetNonInteractive = getSecretNonInteractiveOS
)

func getSecret(sessionID string) (string, error) {
	return keyringGet(keyringService, sessionID)
}

// getSecretNonInteractive は非対話接続向けの資格情報読み出し。
// UI を出さず、ctx のキャンセルや期限にも追従する。
func getSecretNonInteractive(ctx context.Context, sessionID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return keyringGetNonInteractive(ctx, keyringService, sessionID)
}

// getSecretCtxFallback はテストのモック資格情報ストア向けに ctx を監視して keyringGet を呼ぶ。
func getSecretCtxFallback(ctx context.Context, service, account string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	type result struct {
		value string
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := keyringGet(service, account)
		ch <- result{v, err}
	}()
	select {
	case r := <-ch:
		return r.value, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func deleteSecret(sessionID string) error {
	err := keyring.Delete(keyringService, sessionID)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}
