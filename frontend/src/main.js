import '@xterm/xterm/css/xterm.css';
import './style.css';
import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import { Unicode11Addon } from '@xterm/addon-unicode11';
import { WebLinksAddon } from '@xterm/addon-web-links';
import {
  applyAppearance, applyLook, xtermTheme, onAppearanceChange,
} from './appearance.js';
import { initSettings } from './settings-ui.js';
import {
  reconnectSetting, newReconnectState, noteStarted, noteClosed, ineligibility, tryConsume,
  closedMessage, createPendingSelection, isPlainClick, exceededSlop,
} from './reconnect.js';
import * as Backend from '../wailsjs/go/main/App';
import {
  EventsOn, ClipboardGetText, ClipboardSetText, BrowserOpenURL,
} from '../wailsjs/runtime/runtime';

const isMac = /Mac/i.test(navigator.platform);
const MOD_LABEL = isMac ? '⌘' : 'Ctrl+Shift+';

const TERM_FONT = '"Cascadia Mono", Consolas, "BIZ UDGothic", "MS Gothic", Menlo, "Hiragino Sans", monospace';

// ---------------------------------------------------------------------------
// 小さな DOM ヘルパ

function h(tag, props = {}, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (v == null || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k === 'text') el.textContent = v;
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v === true ? '' : v);
  }
  el.append(...children.flat().filter((c) => c != null));
  return el;
}

const $ = (sel) => document.querySelector(sel);

function b64ToBytes(b64) {
  const bin = atob(b64);
  const bytes = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
  return bytes;
}

// ---------------------------------------------------------------------------
// セッション一覧

let sessions = [];

function target(s) {
  if (s.local) return s.shell || 'local shell';
  let t = s.host;
  if (s.user) t = `${s.user}@${t}`;
  if (s.port && s.port !== 22) t += `:${s.port}`;
  return t;
}

function filterSessions(query) {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean);
  return sessions.filter((s) => {
    const hay = `${s.name} ${target(s)}`.toLowerCase();
    return words.every((w) => hay.includes(w));
  });
}

function highlight(text, query) {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean);
  if (!words.length) return [text];
  const lower = text.toLowerCase();
  const marks = new Array(text.length).fill(false);
  for (const w of words) {
    let i = lower.indexOf(w);
    while (i >= 0) {
      marks.fill(true, i, i + w.length);
      i = lower.indexOf(w, i + 1);
    }
  }
  const out = [];
  let i = 0;
  while (i < text.length) {
    let j = i;
    while (j < text.length && marks[j] === marks[i]) j++;
    const part = text.slice(i, j);
    out.push(marks[i] ? h('mark', { text: part }) : part);
    i = j;
  }
  return out;
}

// findOpenPane は同じセッションを開いている生きたペインを返す。
function findOpenPane(sessionId) {
  for (const tab of tabs) {
    for (const p of tab.panes()) if (p.session?.id === sessionId && p.state !== 'closed') return p;
  }
  return null;
}

// SessionList はサイドバーとペイン内ピッカーで共用する検索付きリスト。
class SessionList {
  constructor(input, listEl, { onOpen, singleClick = false }) {
    this.input = input;
    this.listEl = listEl;
    // 決定したら検索語をクリアして、次の検索で前のキーが残らないようにする
    this.onOpen = (s, where) => {
      if (this.input.value) {
        this.input.value = '';
        this.sel = 0;
        this.render();
      }
      onOpen(s, where);
    };
    this.singleClick = singleClick;
    this.sel = 0;
    this.items = [];
    input.addEventListener('input', () => { this.sel = 0; this.render(); });
    input.addEventListener('keydown', (e) => this.onKey(e));
  }

  render() {
    const q = this.input.value;
    this.items = filterSessions(q);
    if (this.sel >= this.items.length) this.sel = Math.max(0, this.items.length - 1);
    const children = this.items.map((s, i) => {
      return h('div', {
        class: `session-item${i === this.sel ? ' selected' : ''}`,
        title: target(s),
        onclick: () => {
          this.sel = i;
          this.render();
          if (this.singleClick) this.onOpen(s, 'tab');
        },
        ondblclick: () => this.onOpen(s, 'tab'),
        oncontextmenu: (e) => {
          e.preventDefault();
          this.sel = i;
          this.render();
          sessionMenu(s, e.clientX, e.clientY);
        },
      },
      h('div', { class: 'text' },
        h('div', { class: 'name' }, highlight(s.name, q)),
        h('div', { class: 'sub' }, highlight(target(s), q))));
    });
    if (!sessions.length) {
      children.push(h('div', { class: 'empty-note', text: 'No sessions yet. Click “＋ New session” to add one.' }));
    } else if (!this.items.length) {
      children.push(h('div', { class: 'empty-note', text: 'No matching sessions' }));
    }
    this.listEl.replaceChildren(...children);
    this.listEl.querySelector('.selected')?.scrollIntoView({ block: 'nearest' });
  }

  onKey(e) {
    if (e.isComposing) return;
    switch (e.key) {
      case 'ArrowDown':
        this.sel = Math.min(this.sel + 1, this.items.length - 1);
        this.render();
        e.preventDefault();
        break;
      case 'ArrowUp':
        this.sel = Math.max(this.sel - 1, 0);
        this.render();
        e.preventDefault();
        break;
      case 'Enter': {
        const s = this.items[this.sel];
        if (s) this.onOpen(s, e.shiftKey ? 'split-h' : 'tab');
        e.preventDefault();
        break;
      }
      case 'Escape':
        pendingSelect.cancel();
        if (this.input.value) {
          this.input.value = '';
          this.sel = 0;
          this.render();
        } else {
          activePane()?.focus();
        }
        e.preventDefault();
        break;
    }
  }

  select(id) {
    const i = this.items.findIndex((s) => s.id === id);
    if (i >= 0) { this.sel = i; this.render(); }
  }
}

let sidebarList;

async function reloadSessions() {
  const list = await Backend.ListSessions();
  sessions = list.sort((a, b) => a.name.localeCompare(b.name, 'ja', { numeric: true }));
  sidebarList.render();
  for (const tab of tabs) {
    for (const p of tab.panes()) {
      p.picker?.render();
      // 編集された見た目を、開いているペインにも反映する
      const latest = p.session && sessions.find((x) => x.id === p.session.id);
      if (latest) { p.session = latest; p.applyLook(); p.update(); }
    }
  }
}

// ---------------------------------------------------------------------------
// ペイン: 1つの端末 = 1つの SSH 接続

let paneSeq = 0;
const connPanes = new Map(); // connID -> Pane

class Pane {
  constructor(tab) {
    this.id = `p${++paneSeq}`;
    this.tab = tab;
    this.node = null;
    this.session = null;
    this.state = 'empty'; // empty / connecting / connected / closed
    this.connId = null;
    this.attempt = 0;
    this.term = null;
    this.picker = null;
    this.unsubData = null;
    this.destroyed = false;
    this.onDemand = false; // 現在の接続が選択時の自動再接続によるものか
    this.rc = newReconnectState();
    this.clickDown = null; // 端末本文の単クリック判定用

    this.titleEl = h('span', { class: 'title' });
    this.dotEl = h('span', { class: 'dot empty' });
    this.header = h('div', { class: 'pane-header' },
      this.dotEl, this.titleEl,
      h('button', { text: '×', title: 'Close pane', onclick: () => closePane(this) }));
    this.body = h('div', { class: 'term-host' });
    this.bar = null;
    this.bgEl = h('div', { class: 'pane-bg' });
    this.el = h('div', { class: 'pane' }, this.bgEl, this.header, this.body);
    this.el.addEventListener('mousedown', () => setActivePane(this, false));
    this.el.addEventListener('focusin', () => setActivePane(this, false));
    // ペイン見出し(× を除く)の左クリックは明示的な選択
    this.header.addEventListener('click', (e) => {
      if (e.button !== 0 || e.target.closest('button')) return;
      if (suppressClickReconnect) {
        suppressClickReconnect = false;
        return;
      }
      selectNow(this);
    });
  }

  get title() {
    return this.session ? this.session.name : 'New tab';
  }

  showPicker(preselectId) {
    this.picker = null;
    const input = h('input', { type: 'search', placeholder: 'Search and press Enter to connect', spellcheck: 'false' });
    const listEl = h('div', { class: 'session-list' });
    const box = h('div', { class: 'picker' }, h('div', { class: 'picker-box' },
      h('h2', { text: 'Select a session' }),
      input,
      listEl,
      h('div', {}, h('button', { text: '＋ New session', onclick: () => newSessionInto(this) }))));
    this.picker = new SessionList(input, listEl, {
      singleClick: true,
      onOpen: (s) => {
        const existing = findOpenPane(s.id);
        if (existing && existing !== this) openSession(s);
        else this.connect(s);
      },
    });
    this.picker.render();
    if (preselectId) this.picker.select(preselectId);
    this.body.replaceChildren(box);
    this.update();
    requestAnimationFrame(() => input.focus());
  }

  ensureTerm() {
    if (this.term) return;
    const term = new Terminal({
      fontFamily: TERM_FONT,
      fontSize: 14,
      cursorBlink: true,
      scrollback: 10000,
      allowProposedApi: true,
      macOptionIsMeta: true,
      cursorStyle: 'block',
      cursorInactiveStyle: 'outline',
      allowTransparency: true,
      // 右クリックはメニューを出すので、単語選択でクリップボードを上書きしない
      rightClickSelectsWord: false,
      theme: xtermTheme(this.session?.look),
    });
    this.fit = new FitAddon();
    term.loadAddon(this.fit);
    term.loadAddon(new Unicode11Addon());
    term.loadAddon(new WebLinksAddon((e, uri) => {
      if (e.ctrlKey || e.metaKey) BrowserOpenURL(uri);
    }));
    term.unicode.activeVersion = '11';

    term.onData((data) => {
      if (this.state === 'connected') Backend.Write(this.connId, data);
      else if (this.state === 'closed' && (data === 'r' || data === 'R' || data === '\r')) this.reconnect();
    });
    term.onResize(({ cols, rows }) => {
      if (this.connId) Backend.Resize(this.connId, cols, rows);
    });
    // 選択したら自動でコピーする
    term.onSelectionChange(() => {
      const text = term.getSelection();
      if (text) ClipboardSetText(text);
      // 選択が起きたらクリックによる自動再接続はしない
      if (term.hasSelection()) {
        if (this.clickDown) this.clickDown.hadSelection = true;
        pendingSelect.cancelIf((c) => c.paneId === this.id);
      }
    });

    this.termEl = h('div', { style: 'height:100%' });
    // tmux などがマウスを使っているときはクリックをそちらへ渡し、Shift を押しているときだけ端末側で扱う
    const appOwnsMouse = (e) => term.modes.mouseTrackingMode !== 'none' && !e.shiftKey;
    // Shift+右クリック/中クリックがアプリへ送られないよう、xterm より先に止める
    this.termEl.addEventListener('mousedown', (e) => {
      if (e.button === 0 || appOwnsMouse(e)) return;
      if (e.shiftKey) e.stopPropagation();
      if (e.button === 1) {
        e.preventDefault(); // Windows の自動スクロールを出さない
        setActivePane(this);
        this.paste();
      }
    }, true);
    this.termEl.addEventListener('contextmenu', (e) => {
      e.preventDefault();
      if (appOwnsMouse(e)) return;
      setActivePane(this);
      termMenu(this, e.clientX, e.clientY);
    });
    this.term = term;
    this.watchClicks();
    new ResizeObserver(() => this.refit()).observe(this.body);
  }

  // watchClicks は端末本文の左単クリックを、選択時の自動再接続のきっかけとして扱う。
  // 選択・ドラッグ(往復を含む)・ダブルクリック・修飾キー・スクロールバー・メニューを閉じるクリックは除き、
  // 確定は CLICK_DELAY 待ってから行う。
  watchClicks() {
    const ev = (e) => ({
      x: e.clientX, y: e.clientY, button: e.button,
      shiftKey: e.shiftKey, ctrlKey: e.ctrlKey, metaKey: e.metaKey, altKey: e.altKey,
    });
    const onScrollbar = (e) => !!e.target.closest?.('.scrollbar');
    const cancel = () => {
      this.clickDown = null;
      pendingSelect.cancelIf((c) => c.paneId === this.id);
    };
    this.body.addEventListener('pointerdown', (e) => {
      // 2回目の押下(ダブルクリックなど)が来たら、1回目の待ちをすぐ取り消す
      pendingSelect.cancelIf((c) => c.paneId === this.id);
      this.clickDown = null;
      if (suppressClickReconnect || !$('#ctxmenu').hidden) return;
      if (!this.term || this.picker || onScrollbar(e) || e.button !== 0) return;
      this.clickDown = { ...ev(e), pointerId: e.pointerId, hadSelection: this.term.hasSelection(), moved: false };
    }, true);
    this.body.addEventListener('pointermove', (e) => {
      if (!this.clickDown || e.pointerId !== this.clickDown.pointerId || this.clickDown.moved) return;
      if (exceededSlop(this.clickDown, { x: e.clientX, y: e.clientY })) this.clickDown.moved = true;
    }, true);
    // Chromium では pointerup.detail が 0 になるため、クリック回数の判定には click.detail を使う
    this.body.addEventListener('click', (e) => {
      const down = this.clickDown;
      this.clickDown = null;
      if (suppressClickReconnect) {
        suppressClickReconnect = false;
        return;
      }
      if (e.detail > 1) {
        pendingSelect.cancelIf((c) => c.paneId === this.id);
        return;
      }
      if (!down || !this.term) return;
      if (!isPlainClick(down, ev(e), {
        hadSelection: down.hadSelection || this.term.hasSelection(),
        moved: down.moved,
        detail: e.detail,
      })) return;
      selectLater(this);
    }, true);
    this.body.addEventListener('dblclick', cancel, true);
    this.body.addEventListener('pointercancel', cancel, true);
    this.body.addEventListener('wheel', cancel, { capture: true, passive: true });
  }

  refit() {
    if (!this.term || this.fitPending) return;
    this.fitPending = true;
    requestAnimationFrame(() => {
      this.fitPending = false;
      if (this.body.offsetWidth > 0 && this.body.offsetHeight > 0) {
        try { this.fit.fit(); } catch { /* 非表示中など */ }
      }
    });
  }

  // 接続先ごとの色・背景画像を反映する(画像の読み込みは非同期なので、新しい適用を優先する)
  applyLook() {
    const look = this.session?.look;
    const seq = (this.lookSeq = (this.lookSeq ?? 0) + 1);
    if (this.term) this.term.options.theme = xtermTheme(look);
    return applyLook(this.el, look, () => seq === this.lookSeq);
  }

  connect(session) {
    this.session = session;
    this.picker = null;
    this.applyLook();
    this.ensureTerm();
    this.body.replaceChildren(this.termEl);
    if (!this.term.element) {
      this.term.open(this.termEl);
      forceSelectionWithShift(this.term);
    }
    this.refit();
    this.start();
    this.focus();
  }

  // start は接続を始める。onDemand は選択時の自動再接続(問い合わせを出さない非対話の接続)。
  start({ onDemand = false, expectedTarget = null } = {}) {
    this.disconnect();
    this.setBar(null);
    // 古い接続のイベントや失敗が、新しい接続の表示を壊さないよう connId で見分ける
    const connId = `${this.id}-${++this.attempt}-${crypto.randomUUID()}`;
    const live = () => this.connId === connId && !this.destroyed;
    this.connId = connId;
    this.onDemand = onDemand;
    noteStarted(this.rc, this.session);
    connPanes.set(connId, this);
    this.unsubData = EventsOn(`data:${connId}`, (b64) => {
      if (live()) this.term.write(b64ToBytes(b64));
    });
    this.state = 'connecting';
    // 入力できる状態になるまでカーソルを隠す
    this.term.write('\x1b[?25l');
    this.update();
    try { this.fit.fit(); } catch { /* ignore */ }
    const req = onDemand
      ? Backend.ConnectOnDemand(
        connId, this.session.id, this.term.cols, this.term.rows,
        expectedTarget?.host ?? '', expectedTarget?.port ?? 0, expectedTarget?.user ?? '',
      )
      : Backend.Connect(connId, this.session.id, this.term.cols, this.term.rows);
    req.catch((err) => {
      if (live()) this.onStatus({ conn: connId, state: 'closed', reason: 'connect_failed', message: String(err) });
    });
  }

  reconnect() {
    // 編集で設定が変わっているかもしれないので最新を使う
    const latest = sessions.find((s) => s.id === this.session.id);
    if (!latest) {
      this.term.write('\r\n\x1b[31mThis session has been deleted.\x1b[0m\r\n');
      return;
    }
    this.session = latest;
    this.applyLook();
    this.term.write('\r\n');
    this.start();
  }

  onStatus({ conn, state, message, reason }) {
    if (conn !== this.connId || this.destroyed) return;
    if (state === 'connected') {
      this.state = 'connected';
      this.term.write('\x1b[?25h');
      // 自動再接続のときは、その間に検索欄などへ移ったフォーカスを奪わない
      const auto = this.onDemand;
      this.onDemand = false; // 繋がった後の切断は通常の切断として表示する
      if (this === activePane() && !document.querySelector('dialog[open]') && (!auto || this.focusIsHere())) this.focus();
    } else if (state === 'closed') {
      if (this.state === 'closed') return;
      this.state = 'closed';
      noteClosed(this.rc, conn, reason);
      this.term.write('\x1b[?25l');
      const { term, bar } = closedMessage({ reason, message, onDemand: this.onDemand });
      this.term.write(`\r\n\x1b[33m${term.replace(/\r?\n/g, '\r\n')}\x1b[0m\r\n`);
      this.setBar(bar);
      connPanes.delete(conn);
      this.unsubData?.();
      this.unsubData = null;
    }
    this.update();
  }

  focusIsHere() {
    const a = document.activeElement;
    return !a || a === document.body || this.el.contains(a);
  }

  setBar(msg) {
    this.bar?.remove();
    this.bar = null;
    if (msg == null) return;
    this.bar = h('div', { class: 'pane-bar' },
      h('span', { class: 'msg', text: msg, title: msg }),
      h('button', { class: 'primary', text: `Reconnect (${MOD_LABEL}R)`, onclick: () => { pendingSelect.cancel(); this.reconnect(); } }),
      h('button', { text: 'Close', onclick: () => closePane(this) }));
    this.el.append(this.bar);
  }

  disconnect() {
    if (this.connId && this.state !== 'closed') Backend.Disconnect(this.connId);
    if (this.connId) connPanes.delete(this.connId);
    this.unsubData?.();
    this.unsubData = null;
  }

  destroy() {
    this.destroyed = true;
    pendingSelect.cancelIf((c) => c.paneId === this.id);
    this.disconnect();
    this.term?.dispose();
    this.el.remove();
  }

  focus() {
    const el = this.term && !this.picker ? this.term : this.body.querySelector('input');
    if (!el) return;
    el.focus();
    requestAnimationFrame(() => el.focus());
  }

  async paste() {
    if (this.state !== 'connected') return;
    const text = await ClipboardGetText();
    if (text) this.term.paste(text);
  }

  copy() {
    const text = this.term?.getSelection();
    if (text) ClipboardSetText(text);
  }

  selectAll() {
    this.term?.selectAll();
  }

  // clear は表示とスクロールバックを消す(プロンプト行は残る)
  clear() {
    this.term?.clear();
  }

  update() {
    this.titleEl.textContent = this.session ? `${this.session.name}  (${target(this.session)})` : 'Select a session';
    this.dotEl.className = `dot ${this.state}`;
    this.tab.renderTitle();
    sidebarList?.render();
  }
}

// forceSelectionWithShift は、tmux などがマウスを使っていても Shift+ドラッグで選択できるようにする。
// xterm.js は macOS では Option でしか強制選択できないため、内部の判定を差し替える。
function forceSelectionWithShift(term) {
  const sel = term._core?._selectionService;
  if (!isMac || typeof sel?.shouldForceSelection !== 'function') return;
  const orig = sel.shouldForceSelection.bind(sel);
  sel.shouldForceSelection = (e) => e.shiftKey || orig(e);
}

// ---------------------------------------------------------------------------
// タブとレイアウト
//
// レイアウトは二分木。葉が { type: 'pane', pane }、節が
// { type: 'split', dir: 'h'|'v', ratio, a, b }。h は左右、v は上下に分割。

const tabs = [];
let currentTab = null;
let tabSeq = 0;

class Tab {
  constructor() {
    this.id = ++tabSeq;
    this.root = null;
    this.active = null;
    this.el = h('div', { class: 'tab-content' });
    this.dotEl = h('span', { class: 'dot empty' });
    this.titleEl = h('span', { class: 'title' });
    this.tabEl = h('div', {
      class: 'tab',
      draggable: 'true',
      onmousedown: (e) => {
        if (e.button === 1) { e.preventDefault(); closeTab(this); }
      },
      onclick: (e) => {
        if (e.button !== 0) return;
        activateTab(this);
        if (suppressClickReconnect) {
          suppressClickReconnect = false;
          return;
        }
        selectNow(this.active);
      },
      ondragstart: (e) => {
        e.dataTransfer.setData('text/x-tab', String(this.id));
        e.dataTransfer.effectAllowed = 'move';
      },
      ondragover: (e) => {
        if (!e.dataTransfer.types.includes('text/x-tab')) return;
        e.preventDefault();
        this.tabEl.classList.add('drag-over');
      },
      ondragleave: () => this.tabEl.classList.remove('drag-over'),
      ondrop: (e) => {
        this.tabEl.classList.remove('drag-over');
        const from = tabs.findIndex((t) => String(t.id) === e.dataTransfer.getData('text/x-tab'));
        if (from < 0) return;
        const [moved] = tabs.splice(from, 1);
        tabs.splice(tabs.indexOf(this), 0, moved);
        renderTabBar();
      },
    },
    this.dotEl, this.titleEl,
    h('button', {
      class: 'close',
      text: '×',
      title: 'Close tab',
      onclick: (e) => { e.stopPropagation(); closeTab(this); },
    }));
  }

  panes(node = this.root, out = []) {
    if (!node) return out;
    if (node.type === 'pane') out.push(node.pane);
    else { this.panes(node.a, out); this.panes(node.b, out); }
    return out;
  }

  renderTitle() {
    const p = this.active;
    const n = this.panes().length;
    const title = p ? p.title + (n > 1 ? ` (${n})` : '') : '';
    this.titleEl.textContent = title;
    this.tabEl.title = title;
    this.dotEl.className = `dot ${p ? p.state : 'empty'}`;
    if (this === currentTab) document.title = title ? `${title} - jterm` : 'jterm';
  }

  render() {
    this.el.replaceChildren(this.build(this.root));
    this.el.classList.toggle('multi', this.panes().length > 1);
    for (const p of this.panes()) p.refit();
  }

  build(node) {
    if (node.type === 'pane') return node.pane.el;
    const cellA = h('div', { class: 'cell' }, this.build(node.a));
    const cellB = h('div', { class: 'cell' }, this.build(node.b));
    const setRatio = () => {
      cellA.style.flexGrow = node.ratio;
      cellB.style.flexGrow = 1 - node.ratio;
    };
    setRatio();
    const divider = h('div', { class: 'divider' });
    const splitEl = h('div', { class: `split ${node.dir}` }, cellA, divider, cellB);
    divider.addEventListener('mousedown', (e) => {
      e.preventDefault();
      const rect = splitEl.getBoundingClientRect();
      divider.classList.add('dragging');
      document.body.classList.add(`resizing-${node.dir}`);
      const move = (ev) => {
        const r = node.dir === 'h'
          ? (ev.clientX - rect.left) / rect.width
          : (ev.clientY - rect.top) / rect.height;
        node.ratio = Math.min(0.9, Math.max(0.1, r));
        setRatio();
      };
      const up = () => {
        divider.classList.remove('dragging');
        document.body.classList.remove(`resizing-${node.dir}`);
        window.removeEventListener('mousemove', move);
        window.removeEventListener('mouseup', up);
        pendingSelect.cancel();
        this.active?.focus();
      };
      window.addEventListener('mousemove', move);
      window.addEventListener('mouseup', up);
    });
    return splitEl;
  }

  replace(oldNode, newNode) {
    newNode.parent = oldNode.parent;
    if (!oldNode.parent) this.root = newNode;
    else if (oldNode.parent.a === oldNode) oldNode.parent.a = newNode;
    else oldNode.parent.b = newNode;
  }
}

function activePane() {
  return currentTab?.active ?? null;
}

function setActivePane(pane, focus = true) {
  const tab = pane.tab;
  if (tab.active !== pane) {
    tab.active?.el.classList.remove('focused');
    tab.active = pane;
    pane.el.classList.add('focused');
    tab.renderTitle();
  }
  if (focus) pane.focus();
}

function newTab(session) {
  const tab = new Tab();
  const pane = new Pane(tab);
  tab.root = { type: 'pane', pane, parent: null };
  pane.node = tab.root;
  tabs.push(tab);
  $('#workspace').append(tab.el);
  tab.render();
  setActivePane(pane, false);
  activateTab(tab);
  if (session) pane.connect(session);
  else pane.showPicker();
  return tab;
}

function activateTab(tab) {
  if (currentTab && currentTab !== tab) currentTab.el.classList.remove('active');
  currentTab = tab;
  tab.el.classList.add('active');
  renderTabBar();
  tab.renderTitle();
  for (const p of tab.panes()) p.refit();
  tab.active?.focus();
}

function closeTab(tab) {
  pendingSelect.cancel();
  for (const p of tab.panes()) p.destroy();
  const i = tabs.indexOf(tab);
  tabs.splice(i, 1);
  tab.el.remove();
  if (currentTab === tab) {
    currentTab = null;
    const next = tabs[Math.min(i, tabs.length - 1)];
    if (next) activateTab(next);
  }
  renderTabBar();
  sidebarList.render();
  if (!tabs.length) document.title = 'jterm';
}

function renderTabBar() {
  $('#tabs').replaceChildren(...tabs.map((t) => {
    t.tabEl.classList.toggle('active', t === currentTab);
    return t.tabEl;
  }));
  currentTab?.tabEl.scrollIntoView({ block: 'nearest', inline: 'nearest' });
  $('#welcome').hidden = tabs.length > 0;
}

// splitPane はペインを分割し、新しいペインを返す。session を省略するとピッカーを表示する。
function splitPane(pane, dir, session) {
  const tab = pane.tab;
  const leaf = pane.node;
  const newPane = new Pane(tab);
  const newLeaf = { type: 'pane', pane: newPane };
  const split = { type: 'split', dir, ratio: 0.5, a: leaf, b: newLeaf };
  tab.replace(leaf, split);
  leaf.parent = split;
  newLeaf.parent = split;
  newPane.node = newLeaf;
  tab.render();
  setActivePane(newPane, false);
  if (session) newPane.connect(session);
  else newPane.showPicker(pane.session?.id);
  return newPane;
}

function closePane(pane) {
  pendingSelect.cancel();
  const tab = pane.tab;
  const leaf = pane.node;
  if (!leaf.parent) {
    closeTab(tab);
    return;
  }
  const parent = leaf.parent;
  const sibling = parent.a === leaf ? parent.b : parent.a;
  tab.replace(parent, sibling);
  pane.destroy();
  if (tab.active === pane) tab.active = null;
  tab.render();
  const next = tab.panes(sibling)[0];
  setActivePane(next, tab === currentTab);
  sidebarList.render();
}

// openSession は where に応じてセッションを開く。
// すでに開いているセッションは新規に開かず、そのペインへフォーカスする。
function openSession(session, where = 'tab') {
  const existing = findOpenPane(session.id);
  if (existing) {
    if (existing.tab !== currentTab) activateTab(existing.tab);
    setActivePane(existing);
    return;
  }
  const pane = activePane();
  if (where === 'tab' || !pane) newTab(session);
  else splitPane(pane, where === 'split-h' ? 'h' : 'v', session);
}

// focusDirection は現在のペインから指定方向にある隣のペインへフォーカスを移す。
function focusDirection(dx, dy) {
  const cur = activePane();
  if (!cur) return;
  const r = cur.el.getBoundingClientRect();
  const cx = r.left + r.width / 2;
  const cy = r.top + r.height / 2;
  let best = null;
  let bestDist = Infinity;
  for (const p of currentTab.panes()) {
    if (p === cur) continue;
    const pr = p.el.getBoundingClientRect();
    const px = pr.left + pr.width / 2;
    const py = pr.top + pr.height / 2;
    const along = (px - cx) * dx + (py - cy) * dy;
    if (along <= 0) continue;
    const across = Math.abs((px - cx) * dy) + Math.abs((py - cy) * dx);
    const dist = along + across * 2;
    if (dist < bestDist) { bestDist = dist; best = p; }
  }
  if (best) {
    setActivePane(best);
    selectNow(best);
  }
}

// ---------------------------------------------------------------------------
// 選択した切断済みペインのオンデマンド再接続
//
// 通信断(transport_lost)で閉じた SSH ペインを、ユーザーが明示的に選んだときに1回だけ
// 非対話で繋ぎ直す。タイマーや一括の再接続はしない。

const pendingSelect = createPendingSelection();

function findPane(id) {
  for (const t of tabs) for (const p of t.panes()) if (p.id === id) return p;
  return null;
}

function reconnectContext(pane) {
  const latest = pane.session ? sessions.find((s) => s.id === pane.session.id) ?? null : null;
  return { enabled: reconnectSetting().get(), state: pane.state, latest };
}

function reconnectEligible(pane) {
  return !!pane && !pane.destroyed && !!pane.term && ineligibility(pane.rc, reconnectContext(pane)) === null;
}

// maybeAutoReconnect は適格なら、その切断について1回だけ自動で繋ぎ直す。
function maybeAutoReconnect(pane) {
  if (!pane || pane.destroyed || !pane.term || document.querySelector('dialog[open]')) return false;
  const ctx = reconnectContext(pane);
  if (!tryConsume(pane.rc, ctx)) return false;
  const expectedTarget = pane.rc.target;
  pane.session = ctx.latest;
  pane.applyLook();
  pane.term.write('\r\n\x1b[90mReconnecting…\x1b[0m\r\n');
  pane.start({ onDemand: true, expectedTarget });
  return true;
}

// selectNow はタブ見出し・ペイン見出しのクリックやショートカットで選んだペインをすぐ判定する。
function selectNow(pane) {
  pendingSelect.cancel();
  maybeAutoReconnect(pane);
}

// selectLater は端末本文の単クリックを、ダブルクリックや選択でないと分かるまで保留する。
function selectLater(pane) {
  if (!reconnectEligible(pane)) return;
  pendingSelect.set({ paneId: pane.id, disconnectedConnId: pane.rc.disconnectedConnId, kind: 'click' }, firePending);
}

function firePending({ paneId, disconnectedConnId }) {
  const pane = findPane(paneId);
  // 待っている間に別のペインへ移ったり、状態が変わったりしていたら何もしない
  if (!pane || pane !== activePane() || pane.rc.disconnectedConnId !== disconnectedConnId) return;
  maybeAutoReconnect(pane);
}

// 別の場所を押したら、保留中の単クリック・Ctrl+Tab は取り消す(本文の押下は後で記録し直す)
window.addEventListener('pointerdown', () => pendingSelect.cancel(), true);
window.addEventListener('keyup', (e) => {
  if (e.key === 'Control' || e.code === 'ControlLeft' || e.code === 'ControlRight') pendingSelect.confirm('ctrl-tab');
}, true);
window.addEventListener('blur', () => pendingSelect.cancel());

// ---------------------------------------------------------------------------
// ダイアログ

// ask はモーダルで問い合わせる。同時に来た問い合わせは順番に表示する。
const askQueue = [];
let asking = null;

function ask(opts) {
  return new Promise((resolve) => {
    askQueue.push({ ...opts, resolve });
    showNextAsk();
  });
}

function cancelAsk(id) {
  const i = askQueue.findIndex((q) => q.id === id);
  if (i >= 0) askQueue.splice(i, 1)[0].resolve({ ok: false, value: '' });
  if (asking?.id === id) finishAsk(false);
}

function showNextAsk() {
  if (asking || !askQueue.length) return;
  pendingSelect.cancel();
  asking = askQueue.shift();
  const dlg = $('#prompt-dialog');
  const input = $('#pd-input');
  $('#pd-title').textContent = asking.title;
  $('#pd-message').textContent = asking.message;
  input.value = '';
  input.type = asking.kind === 'secret' || asking.kind === 'password' ? 'password' : 'text';
  input.hidden = asking.kind === 'confirm';
  $('#pd-remember').checked = false;
  $('#pd-remember-row').hidden = asking.kind !== 'password';
  $('#pd-ok').textContent = asking.okLabel ?? (asking.kind === 'confirm' ? 'Yes' : 'OK');
  $('#pd-ok').classList.toggle('danger', !!asking.danger);
  dlg.showModal();
  focusSoon(asking.kind === 'confirm' ? $('#pd-ok') : input);
}

function finishAsk(ok) {
  pendingSelect.cancel();
  if (!asking) return;
  const cur = asking;
  asking = null;
  $('#prompt-dialog').close();
  cur.resolve({ ok, value: ok ? $('#pd-input').value : '', remember: ok && $('#pd-remember').checked });
  $('#pd-input').value = '';
  if (askQueue.length) showNextAsk();
  else activePane()?.focus();
}

$('#prompt-form').addEventListener('submit', (e) => { e.preventDefault(); finishAsk(true); });
$('#pd-cancel').addEventListener('click', () => finishAsk(false));
$('#prompt-dialog').addEventListener('cancel', (e) => { e.preventDefault(); finishAsk(false); });

// editSession はセッションの作成・編集ダイアログを開く。
// 戻り値は { session, connect } または null(キャンセル)。
function editSession(session) {
  const dlg = $('#session-dialog');
  const form = $('#session-form');
  const err = $('#sd-error');
  const isNew = !session?.id;
  $('#sd-title').textContent = isNew ? 'New session' : 'Edit session';
  form.name.value = session?.name ?? '';
  form.local.checked = !!session?.local;
  form.shell.value = session?.shell ?? '';
  const syncLocal = () => {
    $('#sd-local').hidden = !form.local.checked;
    $('#sd-ssh').hidden = form.local.checked;
    form.host.required = !form.local.checked;
  };
  form.local.addEventListener('change', syncLocal);
  syncLocal();
  form.host.value = session?.host ?? '';
  form.port.value = session?.port || 22;
  form.user.value = session?.user ?? '';
  form.password.value = '';
  form.password.placeholder = session?.hasPassword ? 'Saved (leave blank to keep)' : 'Leave blank to ask when connecting';
  form.clearPassword.checked = false;
  $('#sd-clearpw-row').hidden = !session?.hasPassword;
  fillKeySelect(session?.keyFile ?? '');
  err.textContent = '';
  pendingSelect.cancel();
  dlg.showModal();
  focusSoon(isNew && !session?.host && !session?.local ? form.host : form.name);

  return new Promise((resolve) => {
    const cleanup = () => {
      form.removeEventListener('submit', onSubmit);
      form.local.removeEventListener('change', syncLocal);
      $('#sd-cancel').removeEventListener('click', onCancel);
      dlg.removeEventListener('cancel', onCancel);
    };
    const onCancel = (e) => {
      e?.preventDefault();
      cleanup();
      dlg.close();
      resolve(null);
    };
    const onSubmit = async (e) => {
      e.preventDefault();
      try {
        const saved = await Backend.SaveSession({
          id: isNew ? '' : session.id,
          name: form.name.value,
          local: form.local.checked,
          shell: form.shell.value,
          host: form.host.value,
          port: Number(form.port.value) || 22,
          user: form.user.value,
          keyFile: form.keyFile.value,
          look: session?.look ?? null, // 見た目は設定画面で編集する
          password: form.password.value,
          clearPassword: form.clearPassword.checked,
          hasPassword: false,
          lastUsed: 0,
        });
        cleanup();
        form.password.value = '';
        await reloadSessions();
        dlg.close();
        resolve({ session: saved, connect: e.submitter?.value === 'connect' });
      } catch (ex) {
        err.textContent = String(ex);
      }
    };
    form.addEventListener('submit', onSubmit);
    $('#sd-cancel').addEventListener('click', onCancel);
    dlg.addEventListener('cancel', onCancel);
  });
}

// fillKeySelect は秘密鍵の選択肢を作る。~/.ssh で見つかった鍵と、現在の設定値を並べる。
async function fillKeySelect(current) {
  const select = $('#session-form').keyFile;
  const keys = await Backend.ListKeyFiles();
  if (current && !keys.includes(current)) keys.unshift(current);
  select.replaceChildren(
    h('option', { value: '', text: 'Auto (~/.ssh/id_ed25519, id_ecdsa, id_rsa)' }),
    ...keys.map((k) => h('option', { value: k, text: k })),
  );
  select.value = current;
}

$('#sd-browse').addEventListener('click', async () => {
  const path = await Backend.PickKeyFile();
  if (!path) return;
  const select = $('#session-form').keyFile;
  if (![...select.options].some((o) => o.value === path)) select.append(h('option', { value: path, text: path }));
  select.value = path;
});

// focusSoon は描画直後にフォーカスする。WebView によっては showModal 直後の focus が効かないため。
function focusSoon(el) {
  el.focus();
  requestAnimationFrame(() => el.focus());
}

async function editAndMaybeConnect(session) {
  pendingSelect.cancel();
  const r = await editSession(session);
  if (r?.connect) openSession(r.session, 'tab');
  else activePane()?.focus();
}

async function newSessionInto(pane) {
  pendingSelect.cancel();
  const r = await editSession(null);
  if (!r) return pane?.focus();
  if (pane && pane.state === 'empty') {
    if (r.connect) pane.connect(r.session);
    else pane.picker?.select(r.session.id);
  } else if (r.connect) {
    newTab(r.session);
  }
}

// ---------------------------------------------------------------------------
// コンテキストメニュー

function showMenu(items, x, y) {
  pendingSelect.cancel();
  const menu = $('#ctxmenu');
  menu.replaceChildren(...items.map((it) => (it === '-'
    ? h('hr')
    : h('div', {
      class: `item${it.danger ? ' danger' : ''}${it.disabled ? ' disabled' : ''}`,
      onclick: () => { if (it.disabled) return; hideMenu(); it.action(); },
    }, h('span', { text: it.label }), it.key && h('span', { class: 'key', text: it.key })))));
  menu.hidden = false;
  const mw = menu.offsetWidth;
  const mh = menu.offsetHeight;
  menu.style.left = `${Math.min(x, window.innerWidth - mw - 4)}px`;
  menu.style.top = `${Math.min(y, window.innerHeight - mh - 4)}px`;
}

function hideMenu() {
  $('#ctxmenu').hidden = true;
}

// コンテキストメニューを閉じるためのクリックでは、その下のペインやタブの再接続を起こさない。
let suppressClickReconnect = false;

function dismissMenuOnOutsidePress(e) {
  const menu = $('#ctxmenu');
  if (!menu.hidden && !menu.contains(e.target)) {
    suppressClickReconnect = true;
    pendingSelect.cancel();
    hideMenu();
  } else if (menu.hidden) {
    suppressClickReconnect = false;
  }
}

window.addEventListener('pointerdown', dismissMenuOnOutsidePress, true);
window.addEventListener('mousedown', (e) => {
  const menu = $('#ctxmenu');
  if (!menu.hidden && !menu.contains(e.target)) {
    suppressClickReconnect = true;
    pendingSelect.cancel();
    hideMenu();
  }
}, true);
window.addEventListener('blur', () => {
  suppressClickReconnect = false;
  hideMenu();
});
// メニューを押しても端末からフォーカスを奪わない
$('#ctxmenu').addEventListener('mousedown', (e) => e.preventDefault());

function sessionMenu(s, x, y) {
  const hasPane = !!activePane();
  showMenu([
    { label: 'Open in new tab', action: () => openSession(s, 'tab') },
    hasPane && { label: 'Open in split right', action: () => openSession(s, 'split-h') },
    hasPane && { label: 'Open in split down', action: () => openSession(s, 'split-v') },
    '-',
    { label: 'Edit…', action: () => editAndMaybeConnect(s) },
    {
      label: 'Duplicate',
      action: () => editAndMaybeConnect({ ...s, id: '', name: `${s.name} (copy)`, hasPassword: false }),
    },
    s.hasPassword && {
      label: 'Forget saved password',
      action: async () => { await Backend.ForgetPassword(s.id); reloadSessions(); },
    },
    {
      label: 'Forget saved key passphrase',
      action: () => Backend.ForgetPassphrase(s.id),
    },
    {
      label: 'Delete…',
      danger: true,
      action: async () => {
        const r = await ask({ kind: 'confirm', title: 'Delete session', message: `Delete “${s.name}”?`, okLabel: 'Delete', danger: true });
        if (r.ok) {
          await Backend.DeleteSession(s.id);
          reloadSessions();
        }
      },
    },
  ].filter(Boolean), x, y);
}

function termMenu(pane, x, y) {
  const term = pane.term;
  const multi = pane.tab.panes().length > 1;
  showMenu([
    { label: 'Copy', key: `${MOD_LABEL}C`, disabled: !term.hasSelection(), action: () => pane.copy() },
    { label: 'Paste', key: `${MOD_LABEL}V`, disabled: pane.state !== 'connected', action: () => pane.paste() },
    { label: 'Select All', action: () => pane.selectAll() },
    { label: 'Clear Scrollback', action: () => pane.clear() },
    '-',
    { label: 'Split Right', key: `${MOD_LABEL}D`, action: () => splitPane(pane, 'h') },
    { label: 'Split Down', key: `${MOD_LABEL}E`, action: () => splitPane(pane, 'v') },
    pane.state === 'closed' && { label: 'Reconnect', key: `${MOD_LABEL}R`, action: () => pane.reconnect() },
    '-',
    { label: multi ? 'Close Pane' : 'Close Tab', key: `${MOD_LABEL}W`, danger: true, action: () => closePane(pane) },
  ].filter(Boolean), x, y);
}

// ---------------------------------------------------------------------------
// キーボードショートカット

const shortcuts = [
  ['KeyT', 'New tab', () => newTab()],
  ['KeyW', 'Close pane', () => activePane() && closePane(activePane())],
  ['KeyD', 'Split right', () => activePane() && splitPane(activePane(), 'h')],
  ['KeyE', 'Split down', () => activePane() && splitPane(activePane(), 'v')],
  ['KeyR', 'Reconnect', () => { const p = activePane(); if (p?.state === 'closed') p.reconnect(); }],
  ['KeyK', 'Search sessions', () => focusSearch()],
  ['KeyB', 'Toggle sidebar', () => toggleSidebar()],
  ['Comma', 'Appearance settings', () => ui.showSettings()],
  ['Slash', 'Shortcut help & about', () => ui.showHelp()],
  ['KeyC', 'Copy', () => activePane()?.copy()],
  ['KeyV', 'Paste', () => activePane()?.paste()],
  ['ArrowLeft', 'Focus left pane', () => focusDirection(-1, 0)],
  ['ArrowRight', 'Focus right pane', () => focusDirection(1, 0)],
  ['ArrowUp', 'Focus upper pane', () => focusDirection(0, -1)],
  ['ArrowDown', 'Focus lower pane', () => focusDirection(0, 1)],
];

const KEY_LABELS = { Comma: ',', Slash: '/' };

function isMod(e) {
  // Windows では端末のキー(Ctrl+C 等)とぶつからないよう Ctrl+Shift を使う
  if (isMac) return e.metaKey && !e.ctrlKey;
  return e.ctrlKey && e.shiftKey && !e.altKey && !e.metaKey;
}

// macOS で ⌘, が WebView に届かない環境向けに、⌥, / ⌥/ でも開けるようにする
// (そのままだと検索欄に ≤ や ÷ が入力されてしまう)
function isMacOptionAlias(e) {
  return isMac && e.altKey && !e.metaKey && !e.ctrlKey && (e.code === 'Comma' || e.code === 'Slash');
}

function cycleTab(delta) {
  if (!tabs.length) return;
  const i = tabs.indexOf(currentTab);
  activateTab(tabs[(i + delta + tabs.length) % tabs.length]);
}

const ui = initSettings({
  shortcutRows,
  // 設定画面の「このセッション」の対象は、アクティブなペインの接続先
  activeSession: () => {
    const s = activePane()?.session;
    return s ? sessions.find((x) => x.id === s.id) ?? null : null;
  },
  async saveLook(session, look) {
    await Backend.SaveSession({
      ...session, look, password: '', clearPassword: false, lastUsed: 0,
    });
    await reloadSessions();
  },
});

onAppearanceChange(() => {
  for (const t of tabs) for (const p of t.panes()) p.applyLook();
});

// キャプチャ段階で処理して、xterm にキーが渡らないようにする
document.addEventListener('keydown', (e) => {
  // 保留中の選択は、Ctrl+Tab の続き以外のキー操作で取り消す
  const pend = pendingSelect.current;
  if (pend && !(pend.kind === 'ctrl-tab' && (e.key === 'Control' || e.key === 'Shift' || (e.ctrlKey && e.code === 'Tab')))) {
    pendingSelect.cancel();
  }
  if (document.querySelector('dialog[open]')) return;
  // 検索欄などの通常の入力欄では、コピー・貼り付け等は標準の動作に任せる
  const inField = e.target.matches?.('input, textarea:not(.xterm-helper-textarea)');
  if (inField && ['KeyA', 'KeyC', 'KeyV', 'KeyX'].includes(e.code)) return;
  let action = null;
  const plain = !e.altKey && !e.metaKey;
  if (!inField && plain && e.code === 'Insert' && e.shiftKey !== e.ctrlKey) {
    // 一般的な端末と同じく Shift+Insert で貼り付け、Ctrl+Insert でコピー
    action = e.shiftKey ? () => activePane()?.paste() : () => activePane()?.copy();
  } else if (e.ctrlKey && e.code === 'Tab') {
    action = () => {
      const before = currentTab;
      cycleTab(e.shiftKey ? -1 : 1);
      // Ctrl を離したときに、そのとき選ばれているタブだけを対象にする
      const p = currentTab?.active;
      if (currentTab !== before && p && reconnectEligible(p)) {
        pendingSelect.set({ paneId: p.id, disconnectedConnId: p.rc.disconnectedConnId, kind: 'ctrl-tab' }, firePending);
      } else {
        pendingSelect.cancel();
      }
    };
  } else if (isMod(e) || isMacOptionAlias(e)) {
    const sc = shortcuts.find(([code]) => code === e.code);
    if (sc) action = sc[2];
    const m = /^Digit([1-9])$/.exec(e.code);
    if (m) {
      action = () => {
        const t = tabs[Number(m[1]) - 1];
        if (!t) return;
        activateTab(t);
        selectNow(t.active);
      };
    }
  }
  if (!action) return;
  e.preventDefault();
  e.stopPropagation();
  hideMenu();
  action();
}, true);

function focusSearch() {
  const app = $('#app');
  if (app.classList.contains('sidebar-hidden')) toggleSidebar();
  $('#search').focus();
  $('#search').select();
}

function toggleSidebar() {
  $('#app').classList.toggle('sidebar-hidden');
  for (const t of tabs) for (const p of t.panes()) p.refit();
}

function shortcutRows() {
  return [
    ['Double-click a session', 'Connect in a new tab'],
    ['Right-click a session', 'Open in split / edit / delete'],
    ...shortcuts.filter(([code]) => !code.startsWith('Arrow')).map(([code, label]) => [`${MOD_LABEL}${KEY_LABELS[code] ?? code.slice(3)}`, label]),
    [`${MOD_LABEL}←↑↓→`, 'Move between panes'],
    ['Ctrl+Tab', 'Next tab'],
    ['Select text in terminal', 'Copy'],
    ['Right-click in terminal', 'Copy / paste / split menu'],
    ['Middle-click / Shift+Insert', 'Paste'],
    ['Ctrl+Insert', 'Copy'],
    ['Shift+drag / Shift+right-click', 'Select / menu even when tmux etc. uses the mouse'],
  ];
}

function renderShortcutHelp() {
  const rows = shortcutRows();
  $('#shortcut-help').replaceChildren(...rows.map(([k, v]) => h('tr', {}, h('td', {}, h('kbd', { text: k })), h('td', { text: v }))));
}

// ---------------------------------------------------------------------------
// バックエンドからのイベント

EventsOn('ssh:status', (ev) => connPanes.get(ev.conn)?.onStatus(ev));

EventsOn('ssh:prompt', async (ev) => {
  pendingSelect.cancel();
  const pane = connPanes.get(ev.conn);
  if (pane && pane.tab !== currentTab) activateTab(pane.tab);
  if (pane) setActivePane(pane, false);
  const r = await ask(ev);
  Backend.AnswerPrompt(ev.id, r.value, r.ok, !!r.remember);
});

EventsOn('ssh:prompt-cancel', (id) => cancelAsk(id));

EventsOn('menu:appearance', () => ui.showSettings());
EventsOn('menu:shortcuts', () => ui.showHelp());
EventsOn('menu:about', () => ui.showAbout());
EventsOn('menu:update', () => ui.showUpdate());

EventsOn('sessions:changed', () => reloadSessions());

// ---------------------------------------------------------------------------
// 起動

sidebarList = new SessionList($('#search'), $('#session-list'), {
  onOpen: (s, where) => openSession(s, where),
});

$('#btn-new-session').addEventListener('click', () => newSessionInto(activePane()?.state === 'empty' ? activePane() : null));
$('#btn-new-tab').addEventListener('click', () => newTab());
$('#btn-toggle-sidebar').addEventListener('click', () => toggleSidebar());
$('#tabbar').addEventListener('dblclick', (e) => {
  if (e.target === e.currentTarget || e.target.id === 'tabs') newTab();
});
// アプリ全体で既定の右クリックメニューを出さない
document.addEventListener('contextmenu', (e) => {
  if (!e.target.closest('input')) e.preventDefault();
});

async function init() {
  applyAppearance();
  renderShortcutHelp();
  renderTabBar();
  // 画面の再読み込み時に、前の画面の接続が残らないようにする
  await Backend.DisconnectAll();
  await reloadSessions();
  $('#search').focus();
  setTimeout(checkUpdateQuietly, 5000);
}

// 起動時の更新確認。新しい版があるときだけ尋ね、失敗や最新のときは何も出さない。
async function checkUpdateQuietly() {
  try {
    const info = await Backend.CheckForUpdate();
    if (!info.available) return;
    const r = await ask({
      kind: 'confirm',
      title: 'Update available',
      message: `jterm v${info.latest} is available (you have v${info.current}).`,
      okLabel: 'Update…',
    });
    if (r.ok) ui.showUpdate();
  } catch {
    /* オフラインなどは黙って無視する */
  }
}

init();
