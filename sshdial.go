package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zalando/go-keyring"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

var errCanceled = errors.New("canceled")

// errInteractionRequired は、非対話の接続(ConnectOnDemand)でユーザーの入力や承認が必要になったため
// 中断したことを表す。errors.Is で判定する。表示用のメッセージは interactionError が持つ。
var errInteractionRequired = errors.New("interaction required")

// errPassphraseRequired は、パスフレーズを聞かずには開けない秘密鍵があったことを表す。
var errPassphraseRequired = errors.New("passphrase required")

// errSetupTimeout は、非対話の接続でシェル起動までに応答がなかったことを表す。
var errSetupTimeout = errors.New("connection setup timed out (no response from the server)")

// errPasswordAlreadyTried は、非対話の接続で保存済みパスワードの2回目の送信を止めるための内部エラー。
var errPasswordAlreadyTried = errors.New("saved password already tried")

const (
	msgSignInRequired   = "Sign in required"
	msgUnknownHostKey   = "Unknown host key (manual reconnect required)"
	msgHostKeyCheckBusy = "Host key confirmation is in progress (manual reconnect required)"
)

type interactionError struct{ msg string }

func (e *interactionError) Error() string        { return e.msg }
func (e *interactionError) Is(target error) bool { return target == errInteractionRequired }

func interactionRequired(msg string) error { return &interactionError{msg: msg} }

// interactionMessage は ssh パッケージが付けた前置きを除いた、表示用のメッセージを返す。
func interactionMessage(err error) string {
	var ie *interactionError
	if errors.As(err, &ie) {
		return ie.msg
	}
	return err.Error()
}

type promptKind string

const (
	promptText     promptKind = "text"
	promptSecret   promptKind = "secret"
	promptPassword promptKind = "password" // secret に「保存する」の選択肢が付いたもの
	promptConfirm  promptKind = "confirm"
)

type promptRequest struct {
	Kind    promptKind
	Title   string
	Message string
}

type promptReply struct {
	value    string
	ok       bool
	remember bool
}

// prompter は接続中にユーザーへ問い合わせる手段。
// キャンセルされた場合は errCanceled を返す。
type prompter interface {
	prompt(req promptRequest) (promptReply, error)
	info(message string)
}

// noPrompter は非対話の接続で使う。問い合わせは一切出さずに errInteractionRequired を返す。
type noPrompter struct{ inner prompter }

func (noPrompter) prompt(promptRequest) (promptReply, error) {
	return promptReply{}, interactionRequired(msgSignInRequired)
}

func (p noPrompter) info(message string) {
	if p.inner != nil {
		p.inner.info(message)
	}
}

// dialResult は認証に使ったパスワードを保存すべきかどうかを含む。
type dialResult struct {
	client             *ssh.Client
	passwordToRemember string
	// setupDeadline は非対話の接続でシェル起動までに許す期限。対話の接続ではゼロ値。
	setupDeadline time.Time
	// release はシェルの起動が済んだら呼ぶ。生ソケットの期限を外し、キャンセル監視を止める。
	release func()
}

// knownHostsMu は known_hosts の確認と追記を直列化する。
// 同じホストへ同時に接続したときに確認ダイアログが重複しないようにするため。
var knownHostsMu sync.Mutex

// knownHostsPath は jterm 専用の known_hosts の場所。テストでは差し替える。
var knownHostsPath = func() (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "known_hosts"), nil
}

// authState は非対話の認証で何を試したかを記録し、失敗の理由を判定するのに使う。
type authState struct {
	started        bool     // none 認証の後、サーバーの認証方式が分かった
	lastAllowed    []string // サーバーが直近で要求した認証方式
	partialMethods []string // 部分成功(partial success)済みの認証方式
	keysOffered    bool     // 公開鍵を提示した
	passwordSent   bool     // 保存済みパスワードを送った
	lockedKey      bool     // 明示指定の鍵がパスフレーズなしでは開けなかった
	secretTimedOut bool     // 資格情報ストアの読み出しが期限切れになった
	secretErr      error    // 資格情報ストアの読み出しエラー(NotFound / interaction 以外)
}

// dialSession は認証まで済ませた SSH クライアントを返す。
// interactive が false のときは問い合わせを一切行わず、資格情報や known_hosts も変更しない。
// 成功したら、シェルの起動後に dialResult.release を呼ぶこと。
func dialSession(ctx context.Context, s Session, p prompter, interactive bool) (dialResult, error) {
	if !interactive {
		p = noPrompter{inner: p}
	}
	user := s.User
	if user == "" {
		if !interactive {
			return dialResult{}, interactionRequired(msgSignInRequired + ": no username is set")
		}
		r, err := p.prompt(promptRequest{Kind: promptText, Title: "Username", Message: "Username for " + s.Host})
		if err != nil {
			return dialResult{}, err
		}
		user = strings.TrimSpace(r.value)
	}
	port := s.Port
	if port == 0 {
		port = 22
	}
	addr := net.JoinHostPort(s.Host, strconv.Itoa(port))

	khPath, err := knownHostsPath()
	if err != nil {
		return dialResult{}, err
	}

	// 非対話の接続は、TCP 接続からシェル起動までを1つの期限で覆う
	setupCtx := ctx
	var deadline time.Time
	secret := getSecret
	if !interactive {
		var cancel context.CancelFunc
		setupCtx, cancel = context.WithTimeout(ctx, nonInteractiveSetupTimeout)
		defer cancel()
		deadline, _ = setupCtx.Deadline()
		secret = func(id string) (string, error) { return getSecretNonInteractive(setupCtx, id) }
	}

	signers, lockedKey, keySecretErr := loadSigners(p, s.KeyFile, interactive, secret)
	if !interactive && keySecretErr != nil {
		if ctx.Err() != nil {
			return dialResult{}, errCanceled
		}
		if isTimeout(keySecretErr) {
			return dialResult{}, errSetupTimeout
		}
	}
	st := &authState{lockedKey: lockedKey}

	var auths []ssh.AuthMethod
	remember := ""
	if interactive {
		// パスワードは「保存済み → 入力」の順に使う。
		triedSaved, usedSaved := false, false
		getPassword := func(message string) (string, error) {
			if !triedSaved && s.HasPassword {
				triedSaved = true
				if pw, err := secret(s.ID); err == nil {
					usedSaved = true
					return pw, nil
				}
			}
			if usedSaved {
				usedSaved = false
				message = "The saved password was rejected.\n" + message
			}
			r, err := p.prompt(promptRequest{Kind: promptPassword, Title: "Password", Message: message})
			if err != nil {
				return "", err
			}
			remember = ""
			if r.remember {
				remember = r.value
			}
			return r.value, nil
		}
		if len(signers) > 0 {
			auths = append(auths, ssh.PublicKeys(signers...))
		}
		auths = append(auths,
			ssh.RetryableAuthMethod(ssh.PasswordCallback(func() (string, error) {
				return getPassword(fmt.Sprintf("Password for %s@%s", user, s.Host))
			}), 3),
			ssh.RetryableAuthMethod(ssh.KeyboardInteractive(func(name, instruction string, questions []string, echos []bool) ([]string, error) {
				header := strings.TrimSpace(name + "\n" + instruction)
				answers := make([]string, len(questions))
				for i, q := range questions {
					msg := strings.TrimSpace(header + "\n" + q)
					if echos[i] {
						r, err := p.prompt(promptRequest{Kind: promptText, Title: "Authentication", Message: msg})
						if err != nil {
							return nil, err
						}
						answers[i] = r.value
						continue
					}
					pw, err := getPassword(msg)
					if err != nil {
						return nil, err
					}
					answers[i] = pw
				}
				return answers, nil
			}), 3),
		)
	} else {
		// 非対話: 鍵と保存済みパスワード(1回だけ)のみ。keyboard-interactive は 2FA などに
		// 自動で答えないよう登録しない。
		if len(signers) > 0 {
			auths = append(auths, ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
				st.keysOffered = true
				return signers, nil
			}))
		}
		if s.HasPassword {
			triedSavedPassword := false
			auths = append(auths, ssh.PasswordCallback(func() (string, error) {
				if triedSavedPassword {
					// 部分成功後にサーバーが再び password を要求しても2回目は送らない
					return "", errPasswordAlreadyTried
				}
				triedSavedPassword = true
				pw, err := secret(s.ID)
				if err != nil {
					switch {
					case ctx.Err() != nil:
						return "", errCanceled
					case isTimeout(err):
						st.secretTimedOut = true
						return "", errSetupTimeout
					case errors.Is(err, errSecretInteractionRequired), errors.Is(err, keyring.ErrNotFound):
						return "", interactionRequired(msgSignInRequired)
					default:
						st.secretErr = err
						return "", err
					}
				}
				st.passwordSent = true
				return pw, nil
			}))
		}
	}

	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            auths,
		HostKeyCallback: hostKeyCallback(p, khPath, interactive),
		Timeout:         15 * time.Second,
	}
	if !interactive {
		// サーバーが直近で要求した認証方式と部分成功の履歴を記録し、選択は Auth の順に任せる
		cfg.AuthCallback = func(ac *ssh.ClientAuthContext) (ssh.AuthMethod, error) {
			st.started = true
			st.lastAllowed = slices.Clone(ac.AllowedMethods)
			st.partialMethods = slices.Clone(ac.PartialSuccessMethods)
			return nil, nil
		}
	}

	p.info(fmt.Sprintf("Connecting to %s ...", addr))
	d := net.Dialer{Timeout: cfg.Timeout}
	nc, err := d.DialContext(setupCtx, "tcp", addr)
	if err != nil {
		if ctx.Err() != nil {
			return dialResult{}, errCanceled
		}
		if !interactive && isTimeout(err) {
			return dialResult{}, errSetupTimeout
		}
		return dialResult{}, err
	}
	if !deadline.IsZero() {
		// 鍵交換・認証・セッション・PTY・シェル起動までを覆う。release で外す
		nc.SetDeadline(deadline)
	}
	// 認証待ち(プロンプト表示中など)やシェルの起動中にキャンセルされたら接続を切る
	stop := context.AfterFunc(ctx, func() { nc.Close() })

	cc, chans, reqs, err := ssh.NewClientConn(nc, addr, cfg)
	if err != nil {
		stop()
		nc.Close()
		if ctx.Err() != nil {
			return dialResult{}, errCanceled
		}
		if !interactive {
			err = classifyNonInteractive(err, st)
		}
		return dialResult{}, err
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			stop()
			if !deadline.IsZero() {
				nc.SetDeadline(time.Time{})
			}
		})
	}
	return dialResult{
		client:             ssh.NewClient(cc, chans, reqs),
		passwordToRemember: remember,
		setupDeadline:      deadline,
		release:            release,
	}, nil
}

// classifyNonInteractive は非対話の接続の失敗を、ユーザーの入力で解決できるもの
// (errInteractionRequired)と、そうでないものに分ける。
func classifyNonInteractive(err error, st *authState) error {
	if isTimeout(err) || st.secretTimedOut {
		return errSetupTimeout
	}
	if !st.started {
		// 鍵交換・ホスト鍵の確認で失敗した(未知のホスト鍵なら errInteractionRequired のまま)
		return err
	}
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, io.EOF) {
		return err // 認証中に接続が切れた
	}
	if st.secretErr != nil {
		return fmt.Errorf("failed to read saved password: %w", st.secretErr)
	}
	// 保存済みパスワードが受け入れられた(部分成功)後、2FA など別の入力を求められた場合
	passwordAccepted := slices.Contains(st.partialMethods, "password")
	if st.passwordSent && !passwordAccepted {
		return errors.New("authentication failed: the saved password was rejected")
	}
	if errors.Is(err, errInteractionRequired) || st.lockedKey ||
		slices.Contains(st.lastAllowed, "password") || slices.Contains(st.lastAllowed, "keyboard-interactive") {
		return interactionRequired(msgSignInRequired)
	}
	if st.keysOffered {
		return errors.New("authentication failed: the server rejected the key")
	}
	return interactionRequired(msgSignInRequired)
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &ne) && ne.Timeout())
}

func defaultKeyPaths() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var paths []string
	for _, n := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
		paths = append(paths, filepath.Join(home, ".ssh", n))
	}
	return paths
}

// findKeyFiles は ~/.ssh にある秘密鍵らしきファイルを返す。
func findKeyFiles() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(home, ".ssh"))
	if err != nil {
		return nil
	}
	var keys []string
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".pub") {
			continue
		}
		path := filepath.Join(home, ".ssh", e.Name())
		if info, err := e.Info(); err != nil || info.Size() > 64<<10 {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if bytes.Contains(data, []byte("PRIVATE KEY-----")) || bytes.HasPrefix(data, []byte("PuTTY-User-Key-File")) {
			keys = append(keys, path)
		}
	}
	sort.Strings(keys)
	return keys
}

// loadSigners は使える秘密鍵を読み込む。lockedKey は、明示指定の鍵がパスフレーズを
// 聞かないと開けなかったこと(非対話の接続のみ)を表す。
// 非対話で資格情報ストアの読み出しが期限切れ・キャンセルされた場合は secretErr に返す。
func loadSigners(p prompter, keyFile string, interactive bool, secret func(string) (string, error)) (signers []ssh.Signer, lockedKey bool, secretErr error) {
	paths := defaultKeyPaths()
	explicit := keyFile != ""
	if explicit {
		paths = []string{expandHome(keyFile)}
	}

	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			if explicit {
				p.info(fmt.Sprintf("Warning: cannot read private key: %v", err))
			}
			continue
		}
		if bytes.HasPrefix(data, []byte("PuTTY-User-Key-File")) {
			p.info(fmt.Sprintf("Warning: %s is a PuTTY (.ppk) key, which is not supported. "+
				"Convert it to OpenSSH format with PuTTYgen (Conversions > Export OpenSSH key).", filepath.Base(path)))
			continue
		}
		signer, err := ssh.ParsePrivateKey(data)
		var ppErr *ssh.PassphraseMissingError
		if errors.As(err, &ppErr) {
			signer, err = unlockKey(p, path, data, explicit, interactive, secret)
			if !interactive && (errors.Is(err, context.Canceled) || isTimeout(err)) {
				return nil, false, err
			}
			if explicit && !interactive && errors.Is(err, errPassphraseRequired) {
				lockedKey = true
			}
		}
		if err != nil {
			if explicit {
				p.info(fmt.Sprintf("Warning: cannot use private key %s: %v", path, err))
			}
			continue
		}
		signers = append(signers, signer)
	}
	return signers, lockedKey, nil
}

// passphraseSecretID は鍵ファイルごとのパスフレーズを OS の資格情報ストアに保存するときの名前。
func passphraseSecretID(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return "passphrase:" + path
}

// unlockKey はパスフレーズ付きの秘密鍵を開く。保存済みのパスフレーズ → 入力の順に使う。
// 自動検出した鍵(explicit=false)は、保存済みのパスフレーズで開けなければ聞かずにスキップする。
// 非対話(interactive=false)では入力を求めず、合わない保存済みパスフレーズも削除しない。
func unlockKey(p prompter, path string, data []byte, explicit, interactive bool, secret func(string) (string, error)) (ssh.Signer, error) {
	id := passphraseSecretID(path)
	msg := "Passphrase for " + filepath.Base(path)
	if saved, err := secret(id); err == nil {
		signer, err := ssh.ParsePrivateKeyWithPassphrase(data, []byte(saved))
		if err == nil {
			return signer, nil
		}
		if !interactive {
			return nil, errPassphraseRequired
		}
		deleteSecret(id)
		msg = "The saved passphrase was rejected.\n" + msg
	} else if !interactive && (errors.Is(err, context.Canceled) || isTimeout(err)) {
		return nil, err
	}
	if !explicit || !interactive {
		// 自動検出した鍵のためにパスワード認証より先にパスフレーズを聞かない
		return nil, errPassphraseRequired
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		r, perr := p.prompt(promptRequest{Kind: promptPassword, Title: "Passphrase", Message: msg})
		if perr != nil {
			return nil, perr
		}
		var signer ssh.Signer
		signer, err = ssh.ParsePrivateKeyWithPassphrase(data, []byte(r.value))
		if err == nil {
			if r.remember {
				if serr := setSecret(id, r.value); serr != nil {
					p.info(fmt.Sprintf("Warning: failed to save passphrase: %v", serr))
				}
			}
			return signer, nil
		}
		msg = "Wrong passphrase. Passphrase for " + filepath.Base(path)
	}
	return nil, err
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}

// hostKeyCallback は known_hosts でホスト鍵を確かめる。未知の鍵は確認のうえ追記する。
// 非対話(interactive=false)では確認も追記もせず errInteractionRequired を返し、
// 手動の確認中(knownHostsMu が使用中)なら待たずに errInteractionRequired を返す。
func hostKeyCallback(p prompter, path string, interactive bool) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if interactive {
			knownHostsMu.Lock()
		} else if !knownHostsMu.TryLock() {
			return interactionRequired(msgHostKeyCheckBusy)
		}
		defer knownHostsMu.Unlock()

		if interactive {
			if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600); err == nil {
				f.Close()
			}
		} else if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return interactionRequired(msgUnknownHostKey)
		}
		check, err := knownhosts.New(path)
		if err != nil {
			return err
		}
		err = check(hostname, remote, key)
		if err == nil {
			return nil
		}
		var ke *knownhosts.KeyError
		if !errors.As(err, &ke) {
			return err
		}
		fp := ssh.FingerprintSHA256(key)
		for _, want := range ke.Want {
			if want.Key.Type() == key.Type() {
				return fmt.Errorf("HOST KEY HAS CHANGED. Connection aborted: someone could be eavesdropping on you (man-in-the-middle attack).\r\n"+
					"Received key: %s %s\r\nSaved key: %s line %d\r\n"+
					"If this change is expected, remove that line and reconnect.",
					key.Type(), fp, want.Filename, want.Line)
			}
		}
		if !interactive {
			return interactionRequired(msgUnknownHostKey)
		}

		msg := fmt.Sprintf("The authenticity of host %s can't be established.\n\nKey fingerprint:\n%s %s\n\nContinue connecting and save this key?",
			hostname, key.Type(), fp)
		if _, err := p.prompt(promptRequest{Kind: promptConfirm, Title: "Unknown host key", Message: msg}); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = fmt.Fprintln(f, knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key))
		return err
	}
}
