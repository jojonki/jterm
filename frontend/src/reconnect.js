// 選択した切断済み SSH ペインのオンデマンド再接続。
// DOM や Wails に依存しない判定・設定・保留候補の管理だけを置き、node --test で確かめられるようにする。

// ---------------------------------------------------------------------------
// 設定(Global のみ。localStorage に保存し、既定は Off)

export const RECONNECT_KEY = 'jterm.reconnectOnSelect';

function defaultStorage() {
  try {
    return globalThis.localStorage ?? null;
  } catch {
    return null; // アクセス自体が禁止されている環境
  }
}

// createReconnectSetting は設定の読み書きを返す。保存できない環境でもメモリ上で状態を保つ。
export function createReconnectSetting(storage = defaultStorage()) {
  let memory = false;
  try {
    memory = storage?.getItem(RECONNECT_KEY) === 'true';
  } catch { /* 読めなければ既定の Off */ }
  return {
    get() {
      return memory;
    },
    set(on) {
      memory = on === true;
      try {
        if (memory) storage?.setItem(RECONNECT_KEY, 'true');
        else storage?.removeItem(RECONNECT_KEY);
      } catch { /* 保存できなくてもメモリ上の値で動く */ }
    },
  };
}

// アプリ全体で共有する設定。最初に使うときに localStorage から読む。
let shared = null;
export function reconnectSetting() {
  shared ??= createReconnectSetting();
  return shared;
}

// ---------------------------------------------------------------------------
// ペインごとの再接続の状態と適格性

export function newReconnectState() {
  return {
    target: null, // 接続を始めたときの接続先 { host, port, user }
    closeReason: null, // 直近の closed の reason
    disconnectedConnId: null, // 直近に閉じた接続の connId(切断の世代)
    attemptedConnId: null, // 自動再接続を試した切断の世代
  };
}

export function targetOf(session) {
  if (!session) return null;
  return { host: session.host ?? '', port: session.port || 22, user: session.user ?? '' };
}

export function sameTarget(a, b) {
  return !!a && !!b && a.host === b.host && a.port === b.port && a.user === b.user;
}

// noteStarted は接続(手動・自動とも)を始めたときに呼ぶ。
export function noteStarted(rs, session) {
  rs.target = targetOf(session);
}

// noteClosed は closed を受け取ったときに呼ぶ。
export function noteClosed(rs, connId, reason) {
  rs.closeReason = reason || 'unknown';
  rs.disconnectedConnId = connId;
}

// ineligibility は自動再接続できない理由を返す。できるなら null。
//   enabled: 設定が On か / state: ペインの状態 / latest: 最新のセッション(削除済みなら null)
export function ineligibility(rs, { enabled, state, latest }) {
  if (!enabled) return 'disabled';
  if (state !== 'closed') return 'not-closed';
  if (rs.closeReason !== 'transport_lost') return 'not-transport-lost';
  if (!rs.disconnectedConnId) return 'no-connection';
  if (rs.attemptedConnId === rs.disconnectedConnId) return 'already-tried';
  if (!latest) return 'session-deleted';
  if (latest.local) return 'local';
  if (!sameTarget(rs.target, targetOf(latest))) return 'target-changed';
  return null;
}

// tryConsume は適格なら、その切断の世代の試行を同期的に使い切って true を返す。
// 同じ切断について2回目以降は false(新しい接続が transport_lost で閉じると、また1回試せる)。
export function tryConsume(rs, ctx) {
  if (ineligibility(rs, ctx) !== null) return false;
  rs.attemptedConnId = rs.disconnectedConnId;
  return true;
}

// ---------------------------------------------------------------------------
// 表示するメッセージ

// closedMessage は closed を受け取ったときの表示を返す。
//   term: 端末に書く文 / bar: 切断バーの1行
export function closedMessage({ reason, message, onDemand }) {
  const first = (message || '').split(/\r?\n/)[0];
  if (reason === 'interaction_required') {
    const text = `${first || 'Sign in required'} — click Reconnect`;
    const term = onDemand ? `Auto-reconnect stopped: ${text}` : text;
    return { term, bar: text };
  }
  if (onDemand && reason !== 'user_closed') {
    const term = message ? `Auto-reconnect failed: ${message}` : 'Auto-reconnect failed';
    return { term, bar: first ? `Auto-reconnect failed: ${first}` : 'Auto-reconnect failed' };
  }
  const term = message ? `Disconnected: ${message}` : 'Disconnected';
  return { term, bar: first ? `Disconnected: ${first}` : 'Disconnected' };
}

// ---------------------------------------------------------------------------
// 保留中の選択(アプリ全体で1件)
//   kind 'ctrl-tab': Ctrl を離したら確定する
//   kind 'click'   : 単クリックから delay ms 待って確定する(その間の操作で取り消す)

export const CLICK_DELAY = 350;

export function createPendingSelection({
  setTimer = (fn, ms) => setTimeout(fn, ms),
  clearTimer = (id) => clearTimeout(id),
  delay = CLICK_DELAY,
} = {}) {
  let pending = null; // { paneId, disconnectedConnId, kind, onFire, timer }

  const cancel = () => {
    if (pending?.timer != null) clearTimer(pending.timer);
    pending = null;
  };

  const fire = () => {
    const p = pending;
    if (!p) return false;
    if (p.timer != null) clearTimer(p.timer);
    pending = null;
    p.onFire({ paneId: p.paneId, disconnectedConnId: p.disconnectedConnId, kind: p.kind });
    return true;
  };

  return {
    // set は候補を記録する。前の候補は取り消す。
    set({ paneId, disconnectedConnId, kind }, onFire) {
      cancel();
      pending = { paneId, disconnectedConnId, kind, onFire, timer: null };
      if (kind === 'click') {
        const mine = pending;
        mine.timer = setTimer(() => {
          if (pending === mine) fire();
        }, delay);
      }
    },
    // confirm は kind が一致する候補を確定する(Ctrl を離したときなど)。
    confirm(kind) {
      if (pending?.kind !== kind) return false;
      return fire();
    },
    cancel,
    // cancelIf は条件に合う候補だけを取り消す。
    cancelIf(pred) {
      if (pending && pred(pending)) cancel();
    },
    get current() {
      return pending ? { paneId: pending.paneId, disconnectedConnId: pending.disconnectedConnId, kind: pending.kind } : null;
    },
  };
}

// ---------------------------------------------------------------------------
// 端末本文の単クリック判定

export const CLICK_SLOP = 5;

// exceededSlop はドラッグ開始点からの移動量が許容範囲を超えたかを返す。
export function exceededSlop(down, pos) {
  if (!down || !pos) return false;
  return Math.hypot(pos.x - down.x, pos.y - down.y) > CLICK_SLOP;
}

// isPlainClick は pointerdown / click の組が、選択・ドラッグ・ダブルクリックではない左の単クリックかを返す。
//   down / up: { x, y, button, shiftKey, ctrlKey, metaKey, altKey }
//   hadSelection: 押す前か押している間に選択があったか
//   moved: 押している間に一度でも CLICK_SLOP を超えて動いたか(始点に戻った往復ドラッグも含む)
//   detail: MouseEvent.detail (2 以上はダブル/トリプルクリック)
export function isPlainClick(down, up, { hadSelection = false, moved = false, detail = 1 } = {}) {
  if (!down || !up) return false;
  if (detail > 1) return false;
  if (down.button !== 0 || up.button !== 0) return false;
  for (const e of [down, up]) {
    if (e.shiftKey || e.ctrlKey || e.metaKey || e.altKey) return false;
  }
  if (hadSelection || moved) return false;
  return !exceededSlop(down, up);
}
