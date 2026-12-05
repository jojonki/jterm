package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestMain(m *testing.M) {
	// OS の資格情報ストアには決して触れない
	initMockKeyring()
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// イベントの記録

type recorder struct {
	mu       sync.Mutex
	statuses []statusEvent
	prompts  []promptEvent
}

func (r *recorder) emit(name string, data ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch name {
	case "ssh:status":
		r.statuses = append(r.statuses, data[0].(statusEvent))
	case "ssh:prompt":
		r.prompts = append(r.prompts, data[0].(promptEvent))
	}
}

func (r *recorder) events(conn string) []statusEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []statusEvent
	for _, ev := range r.statuses {
		if ev.Conn == conn {
			out = append(out, ev)
		}
	}
	return out
}

func (r *recorder) promptCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.prompts)
}

func (r *recorder) connIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, ev := range r.statuses {
		if !seen[ev.Conn] {
			seen[ev.Conn] = true
			out = append(out, ev.Conn)
		}
	}
	return out
}

func countState(evs []statusEvent, state string) int {
	n := 0
	for _, ev := range evs {
		if ev.State == state {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// テスト環境

type testEnv struct {
	t        *testing.T
	app      *App
	rec      *recorder
	home     string
	khPath   string
	restores []func()
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	home := t.TempDir()
	// 実際の ~/.ssh の鍵を読まないようにする
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	e := &testEnv{t: t, rec: &recorder{}, home: home, khPath: filepath.Join(home, "known_hosts")}
	e.app = NewApp()
	e.app.ctx = context.Background()
	e.app.emit = e.rec.emit
	e.app.store = &Store{path: filepath.Join(home, "sessions.json")}
	setVar(e, &knownHostsPath, func() (string, error) { return e.khPath, nil })
	t.Cleanup(e.cleanup)
	return e
}

// setVar はパッケージ変数を差し替え、すべての接続が終わった後で元に戻す。
func setVar[T any](e *testEnv, p *T, v T) {
	old := *p
	*p = v
	e.restores = append(e.restores, func() { *p = old })
}

func (e *testEnv) cleanup() {
	e.app.DisconnectAll()
	deadline := time.Now().Add(10 * time.Second)
	for {
		e.app.mu.Lock()
		n := len(e.app.conns)
		e.app.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			e.t.Errorf("%d connections did not finish", n)
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 1つの接続につき closed はちょうど1回
	for _, id := range e.rec.connIDs() {
		if n := countState(e.rec.events(id), "closed"); n != 1 {
			e.t.Errorf("conn %s: %d closed events, want exactly 1", id, n)
		}
	}
	for i := len(e.restores) - 1; i >= 0; i-- {
		e.restores[i]()
	}
}

func (e *testEnv) addSession(s Session) Session {
	s.ID = newID()
	e.app.mu.Lock()
	e.app.store.Sessions = append(e.app.store.Sessions, &s)
	e.app.mu.Unlock()
	return s
}

func (e *testEnv) savePassword(s Session, pw string) {
	e.t.Helper()
	if err := setSecret(s.ID, pw); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) trustHost(addr string, key ssh.PublicKey) {
	e.t.Helper()
	line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, key) + "\n"
	f, err := os.OpenFile(e.khPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		e.t.Fatal(err)
	}
	defer f.Close()
	f.WriteString(line)
}

var connSeq atomic.Int64

func (e *testEnv) start(s Session, interactive bool) string {
	e.t.Helper()
	id := fmt.Sprintf("c%d", connSeq.Add(1))
	var err error
	if interactive {
		err = e.app.Connect(id, s.ID, 80, 24)
	} else {
		err = e.app.ConnectOnDemand(id, s.ID, 80, 24, s.Host, s.Port, s.User)
	}
	if err != nil {
		e.t.Fatalf("connect: %v", err)
	}
	return id
}

func (e *testEnv) waitState(conn, state string, timeout time.Duration) statusEvent {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		for _, ev := range e.rec.events(conn) {
			if ev.State == state {
				return ev
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("conn %s: no %q event; got %+v", conn, state, e.rec.events(conn))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitClosed は closed を待ち、その後に余計な closed が来ないことを確かめる。
func (e *testEnv) waitClosed(conn string) statusEvent {
	e.t.Helper()
	ev := e.waitState(conn, "closed", 10*time.Second)
	time.Sleep(30 * time.Millisecond)
	if n := countState(e.rec.events(conn), "closed"); n != 1 {
		e.t.Fatalf("conn %s: %d closed events, want 1", conn, n)
	}
	return ev
}

func (e *testEnv) wantReason(ev statusEvent, reason string) {
	e.t.Helper()
	if ev.Reason != reason {
		e.t.Fatalf("reason = %q (message %q), want %q", ev.Reason, ev.Message, reason)
	}
}

// ---------------------------------------------------------------------------
// 偽の SSH サーバー

type mockConfig struct {
	password            string        // 空ならパスワード認証なし
	passwordNext        *ssh.ServerAuthCallbacks
	authorizedKey       ssh.PublicKey // nil なら公開鍵認証なし
	keyboardInteractive bool          // 2FA 風の keyboard-interactive
	ptyFail             bool
	shellFail           bool
	shellHang           bool   // shell 要求に応答しない
	keepalive           string // "" = 応答する / "deny" = 否定応答 / "ignore" = 応答しない
	onShell             func(ch ssh.Channel, nc net.Conn)
}

type mockServer struct {
	cfg     mockConfig
	ln      net.Listener
	addr    string
	port    int
	hostKey ssh.Signer

	pwAttempts atomic.Int32
	kiAttempts atomic.Int32
	keepalives atomic.Int32
	accepted   atomic.Int32

	mu    sync.Mutex
	conns []net.Conn
	wg    sync.WaitGroup
}

func newSigner(t *testing.T) (ssh.Signer, ed25519.PrivateKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s, priv
}

func startMockServer(t *testing.T, cfg mockConfig) *mockServer {
	t.Helper()
	hostKey, _ := newSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &mockServer{cfg: cfg, ln: ln, addr: ln.Addr().String(), port: ln.Addr().(*net.TCPAddr).Port, hostKey: hostKey}

	sc := &ssh.ServerConfig{}
	if cfg.password != "" {
		sc.PasswordCallback = func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			m.pwAttempts.Add(1)
			if string(pw) == cfg.password {
				if cfg.passwordNext != nil {
					return nil, &ssh.PartialSuccessError{Next: *cfg.passwordNext}
				}
				return nil, nil
			}
			return nil, errors.New("wrong password")
		}
	}
	if cfg.authorizedKey != nil {
		sc.PublicKeyCallback = func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), cfg.authorizedKey.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		}
	}
	if cfg.keyboardInteractive {
		sc.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, client ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			m.kiAttempts.Add(1)
			client("", "", []string{"Verification code: "}, []bool{false})
			return nil, errors.New("denied")
		}
	}
	sc.AddHostKey(hostKey)

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			m.accepted.Add(1)
			m.mu.Lock()
			m.conns = append(m.conns, nc)
			m.mu.Unlock()
			m.wg.Add(1)
			go func() {
				defer m.wg.Done()
				m.serve(nc, sc)
			}()
		}
	}()
	t.Cleanup(m.close)
	return m
}

func (m *mockServer) close() {
	m.ln.Close()
	m.mu.Lock()
	for _, c := range m.conns {
		c.Close()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *mockServer) serve(nc net.Conn, sc *ssh.ServerConfig) {
	defer nc.Close()
	conn, chans, reqs, err := ssh.NewServerConn(nc, sc)
	if err != nil {
		return
	}
	defer conn.Close()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for req := range reqs {
			if req.Type != "keepalive@openssh.com" {
				if req.WantReply {
					req.Reply(false, nil)
				}
				continue
			}
			m.keepalives.Add(1)
			switch m.cfg.keepalive {
			case "ignore":
			case "deny":
				req.Reply(false, nil)
			default:
				req.Reply(true, nil)
			}
		}
	}()
	for nch := range chans {
		if nch.ChannelType() != "session" {
			nch.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		ch, creqs, err := nch.Accept()
		if err != nil {
			continue
		}
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			for req := range creqs {
				switch req.Type {
				case "pty-req":
					req.Reply(!m.cfg.ptyFail, nil)
				case "shell":
					if m.cfg.shellHang {
						continue
					}
					req.Reply(!m.cfg.shellFail, nil)
					if !m.cfg.shellFail && m.cfg.onShell != nil {
						m.wg.Add(1)
						go func() {
							defer m.wg.Done()
							m.cfg.onShell(ch, nc)
						}()
					}
				default:
					if req.WantReply {
						req.Reply(false, nil)
					}
				}
			}
		}()
	}
}

func exitWith(code uint32) func(ssh.Channel, net.Conn) {
	return func(ch ssh.Channel, _ net.Conn) {
		ch.SendRequest("exit-status", false, ssh.Marshal(struct{ C uint32 }{code}))
		ch.Close()
	}
}

// passwordServer は保存済みパスワードで入れるサーバーと、それに繋ぐセッションを用意する。
func passwordServer(t *testing.T, e *testEnv, cfg mockConfig) (*mockServer, Session) {
	t.Helper()
	cfg.password = "secret"
	m := startMockServer(t, cfg)
	s := e.addSession(Session{Name: "test", Host: "127.0.0.1", Port: m.port, User: "alice", HasPassword: true})
	e.savePassword(s, "secret")
	e.trustHost(m.addr, m.hostKey.PublicKey())
	return m, s
}

// ---------------------------------------------------------------------------
// 終了理由

func TestCloseReasonRemoteExit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interactive bool
		onShell     func(ssh.Channel, net.Conn)
	}{
		{"exit0", true, exitWith(0)},
		{"exit0-ondemand", false, exitWith(0)},
		{"exit1", false, exitWith(1)},
		{"signal", false, func(ch ssh.Channel, _ net.Conn) {
			ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
				Signal     string
				CoreDumped bool
				Error      string
				Lang       string
			}{"TERM", false, "", ""}))
			ch.Close()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			_, s := passwordServer(t, e, mockConfig{onShell: tc.onShell})
			id := e.start(s, tc.interactive)
			e.waitState(id, "connected", 10*time.Second)
			e.wantReason(e.waitClosed(id), reasonRemoteExit)
			if n := e.rec.promptCount(); n != 0 {
				t.Fatalf("prompts = %d", n)
			}
		})
	}
}

func TestCloseReasonChannelClosedWithoutStatus(t *testing.T) {
	e := newTestEnv(t)
	_, s := passwordServer(t, e, mockConfig{onShell: func(ch ssh.Channel, _ net.Conn) { ch.Close() }})
	id := e.start(s, false)
	e.waitState(id, "connected", 10*time.Second)
	e.wantReason(e.waitClosed(id), reasonUnknown)
}

func TestCloseReasonTCPDrop(t *testing.T) {
	e := newTestEnv(t)
	_, s := passwordServer(t, e, mockConfig{onShell: func(_ ssh.Channel, nc net.Conn) { nc.Close() }})
	id := e.start(s, false)
	e.waitState(id, "connected", 10*time.Second)
	e.wantReason(e.waitClosed(id), reasonTransportLost)
}

func TestCloseReasonKeepaliveTimeout(t *testing.T) {
	e := newTestEnv(t)
	setVar(e, &keepaliveInterval, 50*time.Millisecond)
	setVar(e, &keepaliveTimeout, 100*time.Millisecond)
	m, s := passwordServer(t, e, mockConfig{keepalive: "ignore"})
	id := e.start(s, false)
	e.waitState(id, "connected", 10*time.Second)
	ev := e.waitClosed(id)
	e.wantReason(ev, reasonTransportLost)
	if !strings.Contains(ev.Message, "keepalive") {
		t.Fatalf("message = %q", ev.Message)
	}
	if m.keepalives.Load() < 1 {
		t.Fatal("no keepalive was sent")
	}
}

func TestKeepaliveNegativeReplyKeepsAlive(t *testing.T) {
	e := newTestEnv(t)
	setVar(e, &keepaliveInterval, 30*time.Millisecond)
	setVar(e, &keepaliveTimeout, 100*time.Millisecond)
	finish := make(chan struct{})
	var finishOnce sync.Once
	closeFinish := func() { finishOnce.Do(func() { close(finish) }) }
	m, s := passwordServer(t, e, mockConfig{keepalive: "deny", onShell: func(ch ssh.Channel, nc net.Conn) {
		<-finish
		exitWith(0)(ch, nc)
	}})
	// m.close より先に finish を閉じて、途中で Fatal になってもサーバー終了が詰まらないようにする
	t.Cleanup(closeFinish)
	id := e.start(s, false)
	e.waitState(id, "connected", 10*time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for m.keepalives.Load() < 4 {
		if time.Now().After(deadline) {
			t.Fatal("keepalives were not sent")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := countState(e.rec.events(id), "closed"); n != 0 {
		t.Fatalf("closed after negative keepalive replies: %+v", e.rec.events(id))
	}
	closeFinish()
	e.wantReason(e.waitClosed(id), reasonRemoteExit)
}

func TestCloseReasonUserDisconnectWins(t *testing.T) {
	e := newTestEnv(t)
	drop := make(chan struct{})
	_, s := passwordServer(t, e, mockConfig{onShell: func(_ ssh.Channel, nc net.Conn) {
		<-drop
		nc.Close()
	}})
	id := e.start(s, false)
	e.waitState(id, "connected", 10*time.Second)
	e.app.Disconnect(id)
	close(drop) // 通信の切断と重なっても user_closed
	e.wantReason(e.waitClosed(id), reasonUserClosed)
}

func TestCloseReasonPtyOrShellFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  mockConfig
	}{
		{"pty", mockConfig{ptyFail: true}},
		{"shell", mockConfig{shellFail: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			_, s := passwordServer(t, e, tc.cfg)
			id := e.start(s, false)
			ev := e.waitClosed(id)
			e.wantReason(ev, reasonConnectFailed)
			if countState(e.rec.events(id), "connected") != 0 {
				t.Fatal("connected was emitted")
			}
		})
	}
}

func TestCloseReasonLocal(t *testing.T) {
	e := newTestEnv(t)
	s := e.addSession(Session{Name: "local", Local: true, Shell: "/bin/sh -c exit"})
	id := e.start(s, true)
	e.wantReason(e.waitClosed(id), reasonLocal)

	// ローカルシェルは自動再接続の対象外
	if err := e.app.ConnectOnDemand("local-ondemand", s.ID, 80, 24, "", 0, ""); err == nil {
		t.Fatal("ConnectOnDemand accepted a local session")
	}
	if evs := e.rec.events("local-ondemand"); len(evs) != 0 {
		t.Fatalf("events for rejected connection: %+v", evs)
	}
}

// ---------------------------------------------------------------------------
// 非対話の接続と認証のガード

func TestOnDemandUnknownHostKey(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("known_hosts_exists=%v", existing), func(t *testing.T) {
			e := newTestEnv(t)
			m := startMockServer(t, mockConfig{password: "secret", onShell: exitWith(0)})
			s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice", HasPassword: true})
			e.savePassword(s, "secret")
			if existing {
				other, _ := newSigner(t)
				e.trustHost("example.com:22", other.PublicKey())
			}
			before, _ := os.ReadFile(e.khPath)

			id := e.start(s, false)
			ev := e.waitClosed(id)
			e.wantReason(ev, reasonInteractionRequired)
			if ev.Message != msgUnknownHostKey {
				t.Fatalf("message = %q", ev.Message)
			}
			after, err := os.ReadFile(e.khPath)
			if !existing && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("known_hosts was created: %q", after)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("known_hosts changed:\n%s\n->\n%s", before, after)
			}
			if n := e.rec.promptCount(); n != 0 {
				t.Fatalf("prompts = %d", n)
			}
			if n := m.pwAttempts.Load(); n != 0 {
				t.Fatalf("password sent to an unverified host (%d)", n)
			}
		})
	}
}

func TestOnDemandChangedHostKey(t *testing.T) {
	e := newTestEnv(t)
	m := startMockServer(t, mockConfig{password: "secret", onShell: exitWith(0)})
	s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice", HasPassword: true})
	e.savePassword(s, "secret")
	other, _ := newSigner(t)
	e.trustHost(m.addr, other.PublicKey())
	before, _ := os.ReadFile(e.khPath)

	ev := e.waitClosed(e.start(s, false))
	e.wantReason(ev, reasonConnectFailed)
	if !strings.Contains(ev.Message, "HOST KEY HAS CHANGED") {
		t.Fatalf("message = %q", ev.Message)
	}
	after, _ := os.ReadFile(e.khPath)
	if !bytes.Equal(before, after) {
		t.Fatal("known_hosts changed")
	}
}

func TestOnDemandKnownHostsBusy(t *testing.T) {
	e := newTestEnv(t)
	_, s := passwordServer(t, e, mockConfig{onShell: exitWith(0)})
	knownHostsMu.Lock() // 手動の接続でホスト鍵を確認中
	id := e.start(s, false)
	ev := e.waitClosed(id)
	knownHostsMu.Unlock()
	e.wantReason(ev, reasonInteractionRequired)
}

func TestOnDemandSavedPasswordTriedOnce(t *testing.T) {
	e := newTestEnv(t)
	m, s := passwordServer(t, e, mockConfig{onShell: exitWith(0)})
	id := e.start(s, false)
	e.waitState(id, "connected", 10*time.Second)
	e.wantReason(e.waitClosed(id), reasonRemoteExit)
	if n := m.pwAttempts.Load(); n != 1 {
		t.Fatalf("password attempts = %d, want 1", n)
	}
}

func TestOnDemandSavedPasswordRejected(t *testing.T) {
	e := newTestEnv(t)
	m := startMockServer(t, mockConfig{password: "right", onShell: exitWith(0)})
	s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice", HasPassword: true})
	e.savePassword(s, "wrong")
	e.trustHost(m.addr, m.hostKey.PublicKey())

	ev := e.waitClosed(e.start(s, false))
	e.wantReason(ev, reasonConnectFailed)
	if !strings.Contains(ev.Message, "password was rejected") {
		t.Fatalf("message = %q", ev.Message)
	}
	if n := m.pwAttempts.Load(); n != 1 {
		t.Fatalf("password attempts = %d, want 1", n)
	}
	if n := e.rec.promptCount(); n != 0 {
		t.Fatalf("prompts = %d", n)
	}
	// 拒否されても保存済みパスワードは消さない・変えない
	if pw, err := getSecret(s.ID); err != nil || pw != "wrong" {
		t.Fatalf("saved password = %q, %v", pw, err)
	}
	if !e.app.store.get(s.ID).HasPassword {
		t.Fatal("HasPassword was cleared")
	}
}

func TestOnDemandNoSavedPassword(t *testing.T) {
	e := newTestEnv(t)
	m := startMockServer(t, mockConfig{password: "secret", onShell: exitWith(0)})
	s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice"})
	e.trustHost(m.addr, m.hostKey.PublicKey())

	ev := e.waitClosed(e.start(s, false))
	e.wantReason(ev, reasonInteractionRequired)
	if ev.Message != msgSignInRequired {
		t.Fatalf("message = %q", ev.Message)
	}
	if n := m.pwAttempts.Load(); n != 0 {
		t.Fatalf("password attempts = %d", n)
	}
	if n := e.rec.promptCount(); n != 0 {
		t.Fatalf("prompts = %d", n)
	}
}

func TestOnDemandKeyboardInteractiveOnly(t *testing.T) {
	for _, hasPassword := range []bool{false, true} {
		t.Run(fmt.Sprintf("hasPassword=%v", hasPassword), func(t *testing.T) {
			e := newTestEnv(t)
			m := startMockServer(t, mockConfig{keyboardInteractive: true, onShell: exitWith(0)})
			s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice", HasPassword: hasPassword})
			if hasPassword {
				e.savePassword(s, "secret")
			}
			e.trustHost(m.addr, m.hostKey.PublicKey())

			ev := e.waitClosed(e.start(s, false))
			e.wantReason(ev, reasonInteractionRequired)
			if n := m.kiAttempts.Load(); n != 0 {
				t.Fatalf("keyboard-interactive attempts = %d", n)
			}
			if n := e.rec.promptCount(); n != 0 {
				t.Fatalf("prompts = %d", n)
			}
		})
	}
}

func TestOnDemandNoUsername(t *testing.T) {
	e := newTestEnv(t)
	m, _ := passwordServer(t, e, mockConfig{onShell: exitWith(0)})
	s := e.addSession(Session{Name: "nouser", Host: "127.0.0.1", Port: m.port, HasPassword: true})
	e.savePassword(s, "secret")
	ev := e.waitClosed(e.start(s, false))
	e.wantReason(ev, reasonInteractionRequired)
	if n := m.accepted.Load(); n != 0 {
		t.Fatalf("dialed the server without a username (%d)", n)
	}
	if n := e.rec.promptCount(); n != 0 {
		t.Fatalf("prompts = %d", n)
	}
}

func TestOnDemandBannerTimeout(t *testing.T) {
	e := newTestEnv(t)
	setVar(e, &nonInteractiveSetupTimeout, 300*time.Millisecond)
	// TCP は受け付けるがバナーを送らないサーバー
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var held []net.Conn
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
		mu.Lock()
		for _, c := range held {
			c.Close()
		}
		mu.Unlock()
	})
	s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "alice"})
	start := time.Now()
	ev := e.waitClosed(e.start(s, false))
	e.wantReason(ev, reasonConnectFailed)
	if !strings.Contains(ev.Message, "timed out") {
		t.Fatalf("message = %q", ev.Message)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestOnDemandShellTimeout(t *testing.T) {
	e := newTestEnv(t)
	setVar(e, &nonInteractiveSetupTimeout, 500*time.Millisecond)
	_, s := passwordServer(t, e, mockConfig{shellHang: true})
	start := time.Now()
	id := e.start(s, false)
	ev := e.waitClosed(id)
	e.wantReason(ev, reasonConnectFailed)
	if !strings.Contains(ev.Message, "timed out") {
		t.Fatalf("message = %q", ev.Message)
	}
	if countState(e.rec.events(id), "connected") != 0 {
		t.Fatal("connected was emitted")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

// writeKey は秘密鍵を書き出す。passphrase が空でなければ暗号化する。
func writeKey(t *testing.T, path string, priv ed25519.PrivateKey, passphrase string) {
	t.Helper()
	var block *pem.Block
	var err error
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(priv, "")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(path), 0o700)
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOnDemandExplicitKeyPassphrase(t *testing.T) {
	for _, tc := range []struct {
		name   string
		saved  string // 保存済みのパスフレーズ(空なら保存なし)
		reason string
	}{
		{"saved-correct", "pass", reasonRemoteExit},
		{"saved-wrong", "nope", reasonInteractionRequired},
		{"not-saved", "", reasonInteractionRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			signer, priv := newSigner(t)
			keyPath := filepath.Join(e.home, "keys", "mykey")
			writeKey(t, keyPath, priv, "pass")
			m := startMockServer(t, mockConfig{authorizedKey: signer.PublicKey(), onShell: exitWith(0)})
			s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice", KeyFile: keyPath})
			e.trustHost(m.addr, m.hostKey.PublicKey())
			ppID := passphraseSecretID(keyPath)
			if tc.saved != "" {
				if err := setSecret(ppID, tc.saved); err != nil {
					t.Fatal(err)
				}
			}

			ev := e.waitClosed(e.start(s, false))
			e.wantReason(ev, tc.reason)
			if n := e.rec.promptCount(); n != 0 {
				t.Fatalf("prompts = %d", n)
			}
			// 合わない保存済みパスフレーズも消さない
			got, err := getSecret(ppID)
			if tc.saved == "" {
				if !errors.Is(err, keyring.ErrNotFound) {
					t.Fatalf("passphrase was saved: %q %v", got, err)
				}
			} else if err != nil || got != tc.saved {
				t.Fatalf("saved passphrase = %q, %v; want %q", got, err, tc.saved)
			}
		})
	}
}

func TestOnDemandDefaultKey(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authorized bool
		reason     string
	}{
		{"accepted", true, reasonRemoteExit},
		{"rejected", false, reasonConnectFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			signer, priv := newSigner(t)
			writeKey(t, filepath.Join(e.home, ".ssh", "id_ed25519"), priv, "")
			authorized := signer.PublicKey()
			if !tc.authorized {
				other, _ := newSigner(t)
				authorized = other.PublicKey()
			}
			m := startMockServer(t, mockConfig{authorizedKey: authorized, onShell: exitWith(0)})
			s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice"})
			e.trustHost(m.addr, m.hostKey.PublicKey())
			ev := e.waitClosed(e.start(s, false))
			e.wantReason(ev, tc.reason)
			if !tc.authorized && !strings.Contains(ev.Message, "rejected the key") {
				t.Fatalf("message = %q", ev.Message)
			}
		})
	}
}

// 対話の接続は従来どおり未知のホスト鍵を確認する
func TestInteractiveConnectStillPrompts(t *testing.T) {
	e := newTestEnv(t)
	m := startMockServer(t, mockConfig{password: "secret", onShell: exitWith(0)})
	s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice"})
	id := e.start(s, true)
	deadline := time.Now().Add(10 * time.Second)
	for e.rec.promptCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no prompt")
		}
		time.Sleep(2 * time.Millisecond)
	}
	e.app.Disconnect(id)
	e.wantReason(e.waitClosed(id), reasonUserClosed)
}

// fakePrompter は呼ばれた回数を数える。
type fakePrompter struct {
	prompts atomic.Int32
}

func (f *fakePrompter) prompt(promptRequest) (promptReply, error) {
	f.prompts.Add(1)
	return promptReply{ok: true, value: "x"}, nil
}
func (f *fakePrompter) info(string) {}

func TestDialSessionNonInteractiveNeverPrompts(t *testing.T) {
	e := newTestEnv(t)
	signer, priv := newSigner(t)
	keyPath := filepath.Join(e.home, "keys", "locked")
	writeKey(t, keyPath, priv, "pass")
	m := startMockServer(t, mockConfig{authorizedKey: signer.PublicKey(), password: "pw", keyboardInteractive: true})

	for _, s := range []Session{
		{Host: "127.0.0.1", Port: m.port},                                  // ユーザー名なし
		{Host: "127.0.0.1", Port: m.port, User: "alice"},                   // 未知のホスト鍵
		{Host: "127.0.0.1", Port: m.port, User: "alice", KeyFile: keyPath}, // 鍵がロック中
	} {
		s.ID = newID()
		if s.User != "" && s.KeyFile != "" {
			e.trustHost(m.addr, m.hostKey.PublicKey())
		}
		p := &fakePrompter{}
		res, err := dialSession(context.Background(), s, p, false)
		if err == nil {
			res.client.Close()
			res.release()
			t.Fatalf("%+v: connected", s)
		}
		if !errors.Is(err, errInteractionRequired) {
			t.Fatalf("%+v: err = %v, want interaction required", s, err)
		}
		if n := p.prompts.Load(); n != 0 {
			t.Fatalf("%+v: prompts = %d", s, n)
		}
	}
	if n := m.kiAttempts.Load(); n != 0 {
		t.Fatalf("keyboard-interactive attempts = %d", n)
	}
	if n := m.pwAttempts.Load(); n != 0 {
		t.Fatalf("password attempts = %d", n)
	}
}

func TestGetSecretNonInteractiveFollowsCancel(t *testing.T) {
	e := newTestEnv(t)
	release := make(chan struct{})
	finished := make(chan struct{})
	setVar(e, &keyringGet, func(service, user string) (string, error) {
		defer close(finished)
		<-release
		return "late", nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := getSecretNonInteractive(ctx, "x")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
	close(release)
	<-finished // 差し替えを戻す前に裏の読み出しを終わらせる
}

func TestOnDemandRejectsTargetMismatch(t *testing.T) {
	e := newTestEnv(t)
	m, s := passwordServer(t, e, mockConfig{onShell: exitWith(0)})

	// サーバー側でホスト・ポート・ユーザーのいずれかが書き換わっていれば接続せずに拒否する
	for _, tc := range []struct {
		name string
		host string
		port int
		user string
	}{
		{"host", "other.example.com", s.Port, s.User},
		{"port", s.Host, s.Port + 1, s.User},
		{"user", s.Host, s.Port, "bob"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := e.app.ConnectOnDemand(fmt.Sprintf("mismatch-%s", tc.name), s.ID, 80, 24, tc.host, tc.port, tc.user)
			if err == nil {
				t.Fatalf("expected error for %s mismatch", tc.name)
			}
		})
	}
	if n := m.accepted.Load(); n != 0 {
		t.Fatalf("accepted = %d, want 0", n)
	}
	// port 0 と 22 は同じとみなす
	s22 := e.addSession(Session{Name: "p22", Host: "127.0.0.1", Port: 22, User: "alice"})
	if normalizePort(s22.Port) != normalizePort(0) {
		t.Fatal("port 0 should match port 22")
	}
}

func TestOnDemandPasswordPartialSuccessThen2FA(t *testing.T) {
	e := newTestEnv(t)
	var ki2fa atomic.Int32
	m := startMockServer(t, mockConfig{
		password: "secret",
		passwordNext: &ssh.ServerAuthCallbacks{
			KeyboardInteractiveCallback: func(_ ssh.ConnMetadata, client ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
				ki2fa.Add(1)
				client("", "", []string{"OTP: "}, []bool{false})
				return nil, errors.New("denied")
			},
		},
		onShell: exitWith(0),
	})
	s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice", HasPassword: true})
	e.savePassword(s, "secret")
	e.trustHost(m.addr, m.hostKey.PublicKey())

	ev := e.waitClosed(e.start(s, false))
	e.wantReason(ev, reasonInteractionRequired)
	if ev.Message != msgSignInRequired {
		t.Fatalf("message = %q, want %q", ev.Message, msgSignInRequired)
	}
	if n := m.pwAttempts.Load(); n != 1 {
		t.Fatalf("pwAttempts = %d, want 1", n)
	}
	if n := ki2fa.Load(); n != 0 {
		t.Fatalf("2fa keyboard-interactive attempts = %d, want 0", n)
	}
	if n := e.rec.promptCount(); n != 0 {
		t.Fatalf("prompts = %d", n)
	}
}

func TestOnDemandPasswordSentAtMostOnceAfterPartialSuccess(t *testing.T) {
	e := newTestEnv(t)
	var secondPw atomic.Int32
	m := startMockServer(t, mockConfig{
		password: "secret",
		passwordNext: &ssh.ServerAuthCallbacks{
			PasswordCallback: func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
				secondPw.Add(1)
				return nil, errors.New("denied")
			},
		},
		onShell: exitWith(0),
	})
	s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice", HasPassword: true})
	e.savePassword(s, "secret")
	e.trustHost(m.addr, m.hostKey.PublicKey())

	ev := e.waitClosed(e.start(s, false))
	e.wantReason(ev, reasonInteractionRequired)
	if n := m.pwAttempts.Load(); n != 1 {
		t.Fatalf("first pwAttempts = %d, want 1", n)
	}
	if n := secondPw.Load(); n != 0 {
		t.Fatalf("second password callback attempts = %d, want 0", n)
	}
}

func TestOnDemandKeyringErrors(t *testing.T) {
	t.Run("locked_keychain_requires_interaction", func(t *testing.T) {
		e := newTestEnv(t)
		setVar(e, &keyringGetNonInteractive, func(ctx context.Context, service, account string) (string, error) {
			return "", errSecretInteractionRequired
		})
		m := startMockServer(t, mockConfig{password: "secret", onShell: exitWith(0)})
		s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice", HasPassword: true})
		e.trustHost(m.addr, m.hostKey.PublicKey())

		ev := e.waitClosed(e.start(s, false))
		e.wantReason(ev, reasonInteractionRequired)
		if n := m.pwAttempts.Load(); n != 0 {
			t.Fatalf("pwAttempts = %d, want 0", n)
		}
	})

	t.Run("keyring_timeout_is_connect_failed", func(t *testing.T) {
		e := newTestEnv(t)
		setVar(e, &nonInteractiveSetupTimeout, 150*time.Millisecond)
		setVar(e, &keyringGetNonInteractive, func(ctx context.Context, service, account string) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		})
		m := startMockServer(t, mockConfig{password: "secret", onShell: exitWith(0)})
		s := e.addSession(Session{Name: "t", Host: "127.0.0.1", Port: m.port, User: "alice", HasPassword: true})
		e.trustHost(m.addr, m.hostKey.PublicKey())

		ev := e.waitClosed(e.start(s, false))
		e.wantReason(ev, reasonConnectFailed)
		if !strings.Contains(ev.Message, "timed out") {
			t.Fatalf("message = %q, want timeout message", ev.Message)
		}
	})
}
