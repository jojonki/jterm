// node --test frontend/src/reconnect.test.js
import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  RECONNECT_KEY, CLICK_DELAY, createReconnectSetting, newReconnectState, noteStarted, noteClosed,
  ineligibility, tryConsume, closedMessage, createPendingSelection, isPlainClick, exceededSlop, targetOf,
} from './reconnect.js';

function memoryStorage(initial = {}) {
  const data = { ...initial };
  return {
    data,
    getItem: (k) => (k in data ? data[k] : null),
    setItem: (k, v) => { data[k] = String(v); },
    removeItem: (k) => { delete data[k]; },
  };
}

// ---------------------------------------------------------------------------
// 設定

test('setting defaults to off and only "true" enables it', () => {
  assert.equal(createReconnectSetting(memoryStorage()).get(), false);
  for (const v of ['1', 'yes', 'TRUE', 'false', '']) {
    assert.equal(createReconnectSetting(memoryStorage({ [RECONNECT_KEY]: v })).get(), false, v);
  }
  assert.equal(createReconnectSetting(memoryStorage({ [RECONNECT_KEY]: 'true' })).get(), true);
});

test('setting persists to storage', () => {
  const st = memoryStorage();
  const s = createReconnectSetting(st);
  s.set(true);
  assert.equal(st.data[RECONNECT_KEY], 'true');
  assert.equal(createReconnectSetting(st).get(), true);
  s.set(false);
  assert.equal(RECONNECT_KEY in st.data, false);
  assert.equal(s.get(), false);
});

test('setting works in memory when storage is unavailable', () => {
  const throwing = {
    getItem() { throw new Error('denied'); },
    setItem() { throw new Error('denied'); },
    removeItem() { throw new Error('denied'); },
  };
  for (const storage of [null, throwing]) {
    const s = createReconnectSetting(storage);
    assert.equal(s.get(), false);
    s.set(true);
    assert.equal(s.get(), true);
    s.set(false);
    assert.equal(s.get(), false);
  }
});

// ---------------------------------------------------------------------------
// 適格性と1回の上限

const session = { id: 's1', host: 'example.com', port: 22, user: 'alice', local: false };

function droppedPane(connId = 'c1') {
  const rs = newReconnectState();
  noteStarted(rs, session);
  noteClosed(rs, connId, 'transport_lost');
  return rs;
}

const ok = (over = {}) => ({ enabled: true, state: 'closed', latest: session, ...over });

test('eligible only for a transport_lost SSH pane with the setting on', () => {
  assert.equal(ineligibility(droppedPane(), ok()), null);
  assert.equal(ineligibility(droppedPane(), ok({ enabled: false })), 'disabled');
  assert.equal(ineligibility(droppedPane(), ok({ state: 'connected' })), 'not-closed');
  assert.equal(ineligibility(droppedPane(), ok({ state: 'connecting' })), 'not-closed');
  for (const reason of ['remote_exit', 'user_closed', 'local', 'interaction_required', 'connect_failed', 'unknown', undefined]) {
    const rs = newReconnectState();
    noteStarted(rs, session);
    noteClosed(rs, 'c1', reason);
    assert.equal(ineligibility(rs, ok()), 'not-transport-lost', String(reason));
  }
});

test('not eligible when the session was deleted, became local, or its target changed', () => {
  assert.equal(ineligibility(droppedPane(), ok({ latest: null })), 'session-deleted');
  assert.equal(ineligibility(droppedPane(), ok({ latest: { ...session, local: true } })), 'local');
  for (const change of [{ host: 'other.com' }, { port: 2222 }, { user: 'bob' }]) {
    assert.equal(ineligibility(droppedPane(), ok({ latest: { ...session, ...change } })), 'target-changed');
  }
  // 名前や見た目の変更は対象外にしない。ポート 0 と 22 は同じ
  assert.equal(ineligibility(droppedPane(), ok({ latest: { ...session, name: 'renamed', look: { theme: 'x' } } })), null);
  assert.deepEqual(targetOf({ host: 'h', port: 0, user: '' }), targetOf({ host: 'h', port: 22 }));
});

test('at most one attempt per disconnect, reset by a new transport_lost', () => {
  const rs = droppedPane('c1');
  assert.equal(tryConsume(rs, ok()), true);
  assert.equal(tryConsume(rs, ok()), false, 'second selection of the same disconnect');
  assert.equal(ineligibility(rs, ok()), 'already-tried');

  // 自動再接続が失敗した(入力が必要)→ 対象外のまま
  noteStarted(rs, session);
  noteClosed(rs, 'c2', 'interaction_required');
  assert.equal(tryConsume(rs, ok()), false);

  // 手動で繋ぎ直して成功し、また通信が切れた → もう一度試せる
  noteStarted(rs, session);
  noteClosed(rs, 'c3', 'transport_lost');
  assert.equal(tryConsume(rs, ok()), true);
  assert.equal(tryConsume(rs, ok()), false);
});

test('a disabled or ineligible selection does not consume the attempt', () => {
  const rs = droppedPane();
  assert.equal(tryConsume(rs, ok({ enabled: false })), false);
  assert.equal(tryConsume(rs, ok({ latest: { ...session, host: 'x' } })), false);
  assert.equal(tryConsume(rs, ok()), true);
});

// ---------------------------------------------------------------------------
// メッセージ

test('closed messages reflect the reason and on-demand attempts', () => {
  assert.deepEqual(closedMessage({ reason: 'remote_exit', message: '' }), { term: 'Disconnected', bar: 'Disconnected' });
  assert.deepEqual(closedMessage({ reason: 'transport_lost', message: 'connection lost' }),
    { term: 'Disconnected: connection lost', bar: 'Disconnected: connection lost' });
  assert.equal(closedMessage({ reason: 'interaction_required', message: 'Sign in required' }).bar,
    'Sign in required — click Reconnect');
  assert.match(closedMessage({ reason: 'interaction_required', message: '', onDemand: true }).term,
    /^Auto-reconnect stopped: Sign in required — click Reconnect$/);
  assert.deepEqual(closedMessage({ reason: 'connect_failed', message: 'dial tcp: refused\nmore', onDemand: true }),
    { term: 'Auto-reconnect failed: dial tcp: refused\nmore', bar: 'Auto-reconnect failed: dial tcp: refused' });
  assert.equal(closedMessage({ reason: 'user_closed', message: '', onDemand: true }).bar, 'Disconnected');
});

// ---------------------------------------------------------------------------
// 保留中の選択

function fakeTimers() {
  let seq = 0;
  const timers = new Map();
  return {
    setTimer: (fn, ms) => { timers.set(++seq, { fn, ms }); return seq; },
    clearTimer: (id) => { timers.delete(id); },
    runAll() { for (const [id, t] of [...timers]) { timers.delete(id); t.fn(); } },
    get size() { return timers.size; },
    get delays() { return [...timers.values()].map((t) => t.ms); },
  };
}

test('ctrl-tab candidate fires only when Control is released', () => {
  const timers = fakeTimers();
  const ps = createPendingSelection(timers);
  const fired = [];
  ps.set({ paneId: 'p1', disconnectedConnId: 'c1', kind: 'ctrl-tab' }, (c) => fired.push(c));
  assert.equal(timers.size, 0);
  assert.equal(ps.confirm('click'), false);
  assert.deepEqual(fired, []);
  // Ctrl を押したまま次のタブへ → 候補が置き換わる
  ps.set({ paneId: 'p2', disconnectedConnId: 'c2', kind: 'ctrl-tab' }, (c) => fired.push(c));
  assert.equal(ps.confirm('ctrl-tab'), true);
  assert.deepEqual(fired, [{ paneId: 'p2', disconnectedConnId: 'c2', kind: 'ctrl-tab' }]);
  assert.equal(ps.current, null);
  assert.equal(ps.confirm('ctrl-tab'), false, 'fires once');
});

test('ctrl-tab candidate is cancelled by blur or other input', () => {
  const ps = createPendingSelection(fakeTimers());
  let fired = 0;
  ps.set({ paneId: 'p1', disconnectedConnId: 'c1', kind: 'ctrl-tab' }, () => fired++);
  ps.cancel();
  assert.equal(ps.confirm('ctrl-tab'), false);
  assert.equal(fired, 0);
});

test('click candidate fires after the delay', () => {
  const timers = fakeTimers();
  const ps = createPendingSelection(timers);
  const fired = [];
  ps.set({ paneId: 'p1', disconnectedConnId: 'c1', kind: 'click' }, (c) => fired.push(c));
  assert.deepEqual(timers.delays, [CLICK_DELAY]);
  assert.equal(CLICK_DELAY, 350);
  assert.deepEqual(ps.current, { paneId: 'p1', disconnectedConnId: 'c1', kind: 'click' });
  timers.runAll();
  assert.deepEqual(fired, [{ paneId: 'p1', disconnectedConnId: 'c1', kind: 'click' }]);
  assert.equal(ps.current, null);
});

test('click candidate is cancelled by a second press or another action', () => {
  const timers = fakeTimers();
  const ps = createPendingSelection(timers);
  let fired = 0;
  ps.set({ paneId: 'p1', disconnectedConnId: 'c1', kind: 'click' }, () => fired++);
  ps.cancelIf((c) => c.paneId === 'p2');
  assert.notEqual(ps.current, null, 'other pane does not cancel');
  ps.cancelIf((c) => c.paneId === 'p1');
  assert.equal(timers.size, 0, 'timer cleared');
  timers.runAll();
  assert.equal(fired, 0);
});

test('a new candidate replaces the old one (one app-wide)', () => {
  const timers = fakeTimers();
  const ps = createPendingSelection(timers);
  const fired = [];
  ps.set({ paneId: 'p1', disconnectedConnId: 'c1', kind: 'click' }, (c) => fired.push(c.paneId));
  ps.set({ paneId: 'p2', disconnectedConnId: 'c2', kind: 'ctrl-tab' }, (c) => fired.push(c.paneId));
  assert.equal(timers.size, 0, 'old click timer cleared');
  assert.equal(ps.confirm('ctrl-tab'), true);
  assert.deepEqual(fired, ['p2']);
});

test('a stale click timer does not fire a newer candidate', () => {
  // clearTimer が効かない環境でも、古いタイマーが新しい候補を確定しない
  const timers = fakeTimers();
  const ps = createPendingSelection({ ...timers, setTimer: timers.setTimer, clearTimer: () => {} });
  const fired = [];
  ps.set({ paneId: 'p1', disconnectedConnId: 'c1', kind: 'click' }, (c) => fired.push(c.paneId));
  ps.set({ paneId: 'p2', disconnectedConnId: 'c2', kind: 'ctrl-tab' }, (c) => fired.push(c.paneId));
  timers.runAll();
  assert.deepEqual(fired, []);
  assert.equal(ps.current?.paneId, 'p2');
});

// ---------------------------------------------------------------------------
// 単クリック判定

const press = (over = {}) => ({ x: 10, y: 10, button: 0, shiftKey: false, ctrlKey: false, metaKey: false, altKey: false, ...over });

test('plain left click is accepted', () => {
  assert.equal(isPlainClick(press(), press()), true);
  assert.equal(isPlainClick(press(), press({ x: 13, y: 14 })), true, 'within 5px');
});

test('drags, out-and-back drags, double-clicks, selections, modifiers and other buttons are rejected', () => {
  assert.equal(isPlainClick(press(), press({ x: 16 })), false, 'moved more than 5px');
  assert.equal(exceededSlop(press(), { x: 13, y: 14 }), false, '5px diagonal is within slop');
  assert.equal(exceededSlop(press(), { x: 16, y: 10 }), true, '6px exceeds slop');
  assert.equal(isPlainClick(press(), press(), { moved: true }), false, 'out-and-back drag');
  assert.equal(isPlainClick(press(), press(), { detail: 2 }), false, 'double-click');
  assert.equal(isPlainClick(press(), press(), { detail: 3 }), false, 'triple-click');
  assert.equal(isPlainClick(press(), press(), { hadSelection: true }), false);
  for (const k of ['shiftKey', 'ctrlKey', 'metaKey', 'altKey']) {
    assert.equal(isPlainClick(press({ [k]: true }), press()), false, k);
    assert.equal(isPlainClick(press(), press({ [k]: true })), false, k);
  }
  assert.equal(isPlainClick(press({ button: 1 }), press({ button: 1 })), false);
  assert.equal(isPlainClick(press({ button: 2 }), press({ button: 2 })), false);
  assert.equal(isPlainClick(null, press()), false);
});
