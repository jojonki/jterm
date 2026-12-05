package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// SessionInfo はフロントエンドに渡すセッション情報。暗号化済みパスワードは渡さない。
type SessionInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	User        string `json:"user"`
	KeyFile     string `json:"keyFile"`
	HasPassword bool   `json:"hasPassword"`
	Local       bool   `json:"local"`    // SSH ではなくローカルのシェルを起動する
	Shell       string `json:"shell"`    // ローカルで起動するコマンド。空なら $SHELL
	LastUsed    int64  `json:"lastUsed"` // UNIX ミリ秒。未使用なら 0
	Look        *Look  `json:"look"`

	// 保存時のみ使う入力用フィールド
	Password      string `json:"password"`      // 空なら変更しない
	ClearPassword bool   `json:"clearPassword"` // 保存済みパスワードを削除する
}

func toInfo(s *Session) SessionInfo {
	info := SessionInfo{
		ID: s.ID, Name: s.Name, Host: s.Host, Port: s.Port, User: s.User,
		KeyFile: s.KeyFile, HasPassword: s.HasPassword, Local: s.Local, Shell: s.Shell, Look: s.Look,
	}
	if !s.LastUsed.IsZero() {
		info.LastUsed = s.LastUsed.UnixMilli()
	}
	return info
}

// App はフロントエンドにバインドされる。
type App struct {
	ctx context.Context

	mu      sync.Mutex
	store   *Store
	conns   map[string]*conn
	prompts map[string]chan promptReply

	// emit はフロントエンドへのイベント送信。nil なら Wails のランタイムを使う(テストで差し替える)
	emit func(name string, data ...any)
}

// conn は1つのペインに対応する SSH 接続。
type conn struct {
	id     string
	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.Mutex
	client     *ssh.Client
	stdin      io.WriteCloser
	resize     func(cols, rows int)
	cols, rows int
}

func NewApp() *App {
	return &App{
		conns:   map[string]*conn{},
		prompts: map[string]chan promptReply{},
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	st, err := loadStore()
	if err != nil {
		runtime.MessageDialog(ctx, runtime.MessageDialogOptions{
			Type: runtime.ErrorDialog, Title: "jterm",
			Message: "Failed to load sessions: " + err.Error(),
		})
		st = &Store{}
		if dir, derr := configDir(); derr == nil {
			// 壊れたファイルを上書きしないよう別名で保存する
			st.path = filepath.Join(dir, "sessions.recovered.json")
		}
	}
	a.store = st
	cleanupOldUpdate()
	applyWindowIcon()
}

func (a *App) shutdown(context.Context) {
	a.DisconnectAll()
}

// DisconnectAll はすべての接続を閉じる。
func (a *App) DisconnectAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, c := range a.conns {
		c.close()
	}
}

// ---- セッション管理 ----

func (a *App) ListSessions() []SessionInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := make([]SessionInfo, 0, len(a.store.Sessions))
	for _, s := range a.store.Sessions {
		list = append(list, toInfo(s))
	}
	return list
}

// SaveSession は新規作成(ID が空)または更新を行う。
func (a *App) SaveSession(in SessionInfo) (SessionInfo, error) {
	in.Host = strings.TrimSpace(in.Host)
	in.User = strings.TrimSpace(in.User)
	in.Name = strings.TrimSpace(in.Name)
	in.KeyFile = strings.TrimSpace(in.KeyFile)
	in.Shell = strings.TrimSpace(in.Shell)
	if in.Local {
		in.Host, in.User, in.KeyFile, in.Port = "", "", "", 0
		in.Password, in.ClearPassword = "", false
		if in.Name == "" {
			in.Name = "Local shell"
		}
	} else {
		in.Shell = ""
		if in.Host == "" {
			return SessionInfo{}, errors.New("Host is required")
		}
		if in.Port == 0 {
			in.Port = 22
		}
		if in.Port < 1 || in.Port > 65535 {
			return SessionInfo{}, errors.New("Port must be between 1 and 65535")
		}
		if in.Name == "" {
			in.Name = in.Host
			if in.User != "" {
				in.Name = in.User + "@" + in.Host
			}
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.store.get(in.ID)
	if s == nil {
		s = &Session{ID: newID()}
		a.store.Sessions = append(a.store.Sessions, s)
	}
	s.Name, s.Host, s.Port, s.User, s.KeyFile = in.Name, in.Host, in.Port, in.User, in.KeyFile
	s.Local, s.Shell = in.Local, in.Shell
	if in.Look.empty() {
		s.Look = nil
	} else {
		s.Look = in.Look
	}
	switch {
	case in.Password != "":
		if err := setSecret(s.ID, in.Password); err != nil {
			return SessionInfo{}, fmt.Errorf("failed to save password: %w", err)
		}
		s.HasPassword = true
	case in.ClearPassword:
		if err := deleteSecret(s.ID); err != nil {
			return SessionInfo{}, fmt.Errorf("failed to delete password: %w", err)
		}
		s.HasPassword = false
	}
	if err := a.store.save(); err != nil {
		return SessionInfo{}, err
	}
	a.notifySessions()
	return toInfo(s), nil
}

func (a *App) DeleteSession(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	deleteSecret(id)
	a.store.remove(id)
	if err := a.store.save(); err != nil {
		return err
	}
	a.notifySessions()
	return nil
}

// ForgetPassphrase はセッションの鍵ファイルに保存済みのパスフレーズを削除する。
func (a *App) ForgetPassphrase(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.store.get(id)
	if s == nil {
		return errors.New("session not found")
	}
	paths := defaultKeyPaths()
	if s.KeyFile != "" {
		paths = []string{expandHome(s.KeyFile)}
	}
	for _, path := range paths {
		if err := deleteSecret(passphraseSecretID(path)); err != nil {
			return err
		}
	}
	return nil
}

// ForgetPassword は保存済みのパスワードだけを削除する。
func (a *App) ForgetPassword(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := deleteSecret(id); err != nil {
		return err
	}
	if s := a.store.get(id); s != nil {
		s.HasPassword = false
	}
	if err := a.store.save(); err != nil {
		return err
	}
	a.notifySessions()
	return nil
}

// ListKeyFiles は ~/.ssh にある秘密鍵の一覧を返す。
func (a *App) ListKeyFiles() []string {
	return findKeyFiles()
}

func (a *App) PickKeyFile() (string, error) {
	opts := runtime.OpenDialogOptions{Title: "Select private key", ShowHiddenFiles: true}
	if home, err := os.UserHomeDir(); err == nil {
		dir := filepath.Join(home, ".ssh")
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			opts.DefaultDirectory = dir
		}
	}
	return runtime.OpenFileDialog(a.ctx, opts)
}

// PickSSHConfig は取り込む ssh_config ファイルを選ぶダイアログを開く。キャンセルなら空文字を返す。
func (a *App) PickSSHConfig() (string, error) {
	opts := runtime.OpenDialogOptions{Title: "Select ssh config file", ShowHiddenFiles: true}
	if home, err := os.UserHomeDir(); err == nil {
		dir := filepath.Join(home, ".ssh")
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			opts.DefaultDirectory = dir
		}
	}
	return runtime.OpenFileDialog(a.ctx, opts)
}

// PickImage は背景画像を選ぶダイアログを開く。キャンセルなら空文字を返す。
func (a *App) PickImage() (string, error) {
	return runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Select background image",
		Filters: []runtime.FileFilter{
			{DisplayName: "Images", Pattern: "*.png;*.jpg;*.jpeg;*.gif;*.webp;*.svg"},
		},
	})
}

// LoadImage は画像ファイルを data URL にして返す(WebView からローカルファイルを直接読めないため)。
func (a *App) LoadImage(path string) (string, error) {
	const maxSize = 20 << 20
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Size() > maxSize {
		return "", errors.New("Image is too large (max 20MB)")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	mime := map[string]string{
		".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
		".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml",
	}[strings.ToLower(filepath.Ext(path))]
	if mime == "" {
		return "", errors.New("Unsupported image type")
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

// notifySessions は a.mu を保持した状態で呼ぶ。
func (a *App) notifySessions() {
	a.emitEvent("sessions:changed")
}

// ---- 接続 ----

// closed イベントの reason。フロントエンドは transport_lost のときだけ、選択時の自動再接続の対象にする。
const (
	// シェルの起動後、正常終了の通知がないまま SSH の接続自体が切れた(EOF・切断・キープアライブ無応答)
	reasonTransportLost = "transport_lost"
	// リモートのシェルが終了した(exit 0 / exit 1 / シグナルなど)
	reasonRemoteExit = "remote_exit"
	// Disconnect / DisconnectAll / アプリ終了などで閉じた。通信エラーと重なってもこれを優先する
	reasonUserClosed = "user_closed"
	// ローカルシェルの終了・起動失敗
	reasonLocal = "local"
	// 非対話の接続で、ユーザーの入力や承認が必要なため中断した
	reasonInteractionRequired = "interaction_required"
	// シェルの起動前に失敗した(TCP・認証・ホスト鍵の変更・セッション/PTY/シェルの要求など)
	reasonConnectFailed = "connect_failed"
	// 接続は生きているのにチャネルだけ閉じたなど、通信断の根拠がない
	reasonUnknown = "unknown"
)

// テストで短くできるよう変数にしている。
var (
	keepaliveInterval          = 30 * time.Second       // キープアライブを送る間隔
	keepaliveTimeout           = 15 * time.Second       // キープアライブの応答期限
	transportWaitGrace         = 250 * time.Millisecond // チャネルが閉じてから接続の終了を待つ時間
	nonInteractiveSetupTimeout = 15 * time.Second       // 非対話の接続でシェル起動までに許す時間
)

type statusEvent struct {
	Conn    string `json:"conn"`
	State   string `json:"state"` // connecting / connected / closed
	Message string `json:"message"`
	Reason  string `json:"reason,omitempty"` // closed のときだけ設定する
}

// emitEvent はフロントエンドへイベントを送る。
func (a *App) emitEvent(name string, data ...any) {
	if a.emit != nil {
		a.emit(name, data...)
		return
	}
	runtime.EventsEmit(a.ctx, name, data...)
}

func (a *App) emitStatus(id, state, msg string) {
	a.emitEvent("ssh:status", statusEvent{Conn: id, State: state, Message: msg})
}

// emitClosed は接続ごとに1回だけ、run の最後で呼ぶ。
func (a *App) emitClosed(id, reason, msg string) {
	a.emitEvent("ssh:status", statusEvent{Conn: id, State: "closed", Message: msg, Reason: reason})
}

func (a *App) emitText(id, text string) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\n", "\r\n")
	a.emitEvent("data:"+id, base64.StdEncoding.EncodeToString([]byte(text)))
}

// Connect は connID で識別される接続を開始する。結果はイベントで通知する。
//   - data:<connID>  端末への出力(base64)
//   - ssh:status     状態の変化
//   - ssh:prompt     パスワードなどの問い合わせ
func (a *App) Connect(connID, sessionID string, cols, rows int) error {
	return a.connect(connID, sessionID, cols, rows, true, "", 0, "")
}

// ConnectOnDemand は、選択された切断済みペインを自動で繋ぎ直すための非対話の接続を開始する。
// 問い合わせ(ssh:prompt)を一切出さず、保存済みの資格情報や known_hosts も変更しない。
// 切断元と接続先(expectedHost / expectedPort / expectedUser)が食い違っていれば拒否する。
// 入力や承認が必要なら reason "interaction_required" で閉じる。ローカルシェルには使えない。
func (a *App) ConnectOnDemand(connID, sessionID string, cols, rows int, expectedHost string, expectedPort int, expectedUser string) error {
	return a.connect(connID, sessionID, cols, rows, false, expectedHost, expectedPort, expectedUser)
}

func normalizePort(port int) int {
	if port == 0 {
		return 22
	}
	return port
}

func (a *App) connect(connID, sessionID string, cols, rows int, interactive bool, expectedHost string, expectedPort int, expectedUser string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.store.get(sessionID)
	if s == nil {
		return errors.New("session not found")
	}
	if !interactive {
		if s.Local {
			return errors.New("auto-reconnect is not available for local sessions")
		}
		if s.Host != expectedHost || normalizePort(s.Port) != normalizePort(expectedPort) || s.User != expectedUser {
			return errors.New("session target changed")
		}
	}
	if _, dup := a.conns[connID]; dup {
		return errors.New("duplicate connection ID")
	}
	ctx, cancel := context.WithCancel(a.ctx)
	c := &conn{id: connID, ctx: ctx, cancel: cancel, cols: cols, rows: rows}
	a.conns[connID] = c
	go a.run(c, *s, interactive)
	return nil
}

// run は接続を最後まで面倒を見て、closed イベントをちょうど1回送る。
func (a *App) run(c *conn, s Session, interactive bool) {
	reason, msg := a.runConn(c, s, interactive)
	// Disconnect / DisconnectAll と同じ a.mu の中で登録解除とキャンセル確認を行う。
	// shell() が終了理由を確定した直後に手動切断された場合でも user_closed を優先する。
	a.mu.Lock()
	delete(a.conns, c.id)
	canceled := c.ctx.Err() != nil
	a.mu.Unlock()
	if canceled && reason != reasonUserClosed {
		reason, msg = reasonUserClosed, ""
	}
	c.close()
	a.emitClosed(c.id, reason, msg)
}

func (a *App) runConn(c *conn, s Session, interactive bool) (reason, msg string) {
	a.emitStatus(c.id, "connecting", "")
	var res dialResult
	if !s.Local {
		var err error
		res, err = dialSession(c.ctx, s, &connPrompter{a: a, c: c, title: s.Name}, interactive)
		if err != nil {
			switch {
			case c.ctx.Err() != nil:
				return reasonUserClosed, errCanceled.Error()
			case errors.Is(err, errInteractionRequired):
				return reasonInteractionRequired, interactionMessage(err)
			default:
				return reasonConnectFailed, err.Error()
			}
		}
		defer res.release()
	}

	a.mu.Lock()
	if st := a.store.get(s.ID); st != nil {
		st.LastUsed = time.Now()
		if remember := res.passwordToRemember; remember != "" && interactive {
			if err := setSecret(st.ID, remember); err == nil {
				st.HasPassword = true
			} else {
				a.emitText(c.id, "\x1b[33mWarning: failed to save password: "+err.Error()+"\x1b[0m\n")
			}
		}
		a.store.save()
		a.notifySessions()
	}
	a.mu.Unlock()

	if s.Local {
		err := a.localShell(c, s.Shell)
		if c.ctx.Err() != nil {
			return reasonUserClosed, ""
		}
		if err != nil {
			return reasonLocal, err.Error()
		}
		return reasonLocal, ""
	}
	return a.shell(c, res)
}

// shell はリモートのシェルを起動し、終了するまで待って終了理由を返す。
func (a *App) shell(c *conn, res dialResult) (reason, msg string) {
	client := res.client
	// シェルの起動前の失敗
	fail := func(err error) (string, string) {
		client.Close()
		if c.ctx.Err() != nil {
			return reasonUserClosed, ""
		}
		if !res.setupDeadline.IsZero() && (isTimeout(err) || !time.Now().Before(res.setupDeadline)) {
			err = errSetupTimeout
		}
		return reasonConnectFailed, err.Error()
	}

	sess, err := client.NewSession()
	if err != nil {
		return fail(err)
	}
	out := &eventWriter{a: a, id: c.id}
	sess.Stdout = out
	sess.Stderr = out
	stdin, err := sess.StdinPipe()
	if err != nil {
		return fail(err)
	}

	c.mu.Lock()
	c.client, c.stdin = client, stdin
	c.resize = func(cols, rows int) { sess.WindowChange(rows, cols) }
	cols, rows := c.cols, c.rows
	c.mu.Unlock()
	if c.ctx.Err() != nil {
		client.Close()
		return reasonUserClosed, ""
	}
	if cols <= 0 || rows <= 0 {
		cols, rows = 80, 24
	}

	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := sess.RequestPty("xterm-256color", rows, cols, modes); err != nil {
		return fail(err)
	}
	if err := sess.Shell(); err != nil {
		return fail(err)
	}
	// 非対話の接続の期限を外してから接続済みを知らせる
	res.release()
	a.emitStatus(c.id, "connected", "")

	// 接続自体の終了を見張る。チャネルの終了より少し遅れて届くことがある
	waitCh := make(chan error, 1)
	go func() { waitCh <- client.Wait() }()

	done := make(chan struct{})
	kaExited := make(chan struct{})
	var kaTimedOut atomic.Bool
	go func() {
		defer close(kaExited)
		keepalive(client, done, keepaliveInterval, keepaliveTimeout, &kaTimedOut)
	}()

	err = sess.Wait()
	reason, msg = classifyShellExit(c.ctx, err, &kaTimedOut, waitCh)

	close(done)
	client.Close()
	<-kaExited
	return reason, msg
}

// classifyShellExit は起動済みのシェルが終わった理由を判定する。client.Close() より前に呼ぶこと。
func classifyShellExit(ctx context.Context, err error, kaTimedOut *atomic.Bool, waitCh <-chan error) (string, string) {
	var exitErr *ssh.ExitError
	switch {
	case ctx.Err() != nil:
		return reasonUserClosed, ""
	case err == nil, errors.As(err, &exitErr):
		return reasonRemoteExit, "" // リモートシェルの終了
	case kaTimedOut.Load():
		return reasonTransportLost, "connection lost (no response to keepalive)"
	}

	t := time.NewTimer(transportWaitGrace)
	defer t.Stop()
	select {
	case <-waitCh:
		switch {
		case ctx.Err() != nil:
			return reasonUserClosed, ""
		case kaTimedOut.Load():
			return reasonTransportLost, "connection lost (no response to keepalive)"
		}
		return reasonTransportLost, "connection lost"
	case <-t.C:
	}
	switch {
	case ctx.Err() != nil:
		return reasonUserClosed, ""
	case kaTimedOut.Load():
		return reasonTransportLost, "connection lost (no response to keepalive)"
	}
	var missing *ssh.ExitMissingError
	if errors.As(err, &missing) {
		return reasonUnknown, "session closed without an exit status"
	}
	return reasonUnknown, err.Error()
}

// keepalive は interval ごとにキープアライブを送り、timeout 以内に応答がなければ
// timedOut を立てて接続を閉じる(ブロック中の SendRequest と sess.Wait を解除する)。
// 送るのは常に1本だけ。done が閉じたら、送信中の要求の終了を待ってから戻る
// (呼び出し側は done を閉じた後に client.Close() すること)。
func keepalive(client *ssh.Client, done <-chan struct{}, interval, timeout time.Duration, timedOut *atomic.Bool) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		reply := make(chan error, 1)
		go func() {
			// ok == false (err == nil) でもサーバーが応答したので生きているとみなす
			_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
			reply <- err
		}()
		timer := time.NewTimer(timeout)
		select {
		case err := <-reply:
			timer.Stop()
			if err != nil {
				client.Close()
				return
			}
		case <-timer.C:
			timedOut.Store(true)
			client.Close()
			<-reply
			return
		case <-done:
			timer.Stop()
			<-reply
			return
		}
	}
}

func (c *conn) close() {
	c.cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil {
		c.client.Close()
	}
}

func (a *App) conn(id string) *conn {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.conns[id]
}

// Write は端末への入力をリモートへ送る。
func (a *App) Write(connID, data string) {
	c := a.conn(connID)
	if c == nil {
		return
	}
	c.mu.Lock()
	stdin := c.stdin
	c.mu.Unlock()
	if stdin != nil {
		stdin.Write([]byte(data))
	}
}

func (a *App) Resize(connID string, cols, rows int) {
	c := a.conn(connID)
	if c == nil || cols <= 0 || rows <= 0 {
		return
	}
	c.mu.Lock()
	c.cols, c.rows = cols, rows
	resize := c.resize
	c.mu.Unlock()
	if resize != nil {
		resize(cols, rows)
	}
}

func (a *App) Disconnect(connID string) {
	a.mu.Lock()
	c := a.conns[connID]
	if c != nil {
		// run() の登録解除と同じロック内でキャンセルを確定させる
		c.cancel()
	}
	a.mu.Unlock()
	if c != nil {
		c.close()
	}
}

// AnswerPrompt はフロントエンドからの問い合わせへの回答を受け取る。
func (a *App) AnswerPrompt(id, value string, ok, remember bool) {
	a.mu.Lock()
	ch := a.prompts[id]
	delete(a.prompts, id)
	a.mu.Unlock()
	if ch != nil {
		ch <- promptReply{value: value, ok: ok, remember: remember}
	}
}

type eventWriter struct {
	a  *App
	id string
}

func (w *eventWriter) Write(p []byte) (int, error) {
	w.a.emitEvent("data:"+w.id, base64.StdEncoding.EncodeToString(p))
	return len(p), nil
}

type promptEvent struct {
	ID      string `json:"id"`
	Conn    string `json:"conn"`
	Kind    string `json:"kind"`
	Title   string `json:"title"`
	Message string `json:"message"`
}

type connPrompter struct {
	a     *App
	c     *conn
	title string
}

func (p *connPrompter) prompt(req promptRequest) (promptReply, error) {
	id := newID()
	ch := make(chan promptReply, 1)
	p.a.mu.Lock()
	p.a.prompts[id] = ch
	p.a.mu.Unlock()

	p.a.emitEvent("ssh:prompt", promptEvent{
		ID: id, Conn: p.c.id, Kind: string(req.Kind),
		Title: fmt.Sprintf("%s - %s", p.title, req.Title), Message: req.Message,
	})
	select {
	case r := <-ch:
		if !r.ok {
			return promptReply{}, errCanceled
		}
		return r, nil
	case <-p.c.ctx.Done():
		p.a.mu.Lock()
		delete(p.a.prompts, id)
		p.a.mu.Unlock()
		p.a.emitEvent("ssh:prompt-cancel", id)
		return promptReply{}, errCanceled
	}
}

func (p *connPrompter) info(message string) {
	p.a.emitText(p.c.id, "\x1b[90m"+message+"\x1b[0m\n")
}
