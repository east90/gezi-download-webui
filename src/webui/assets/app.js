/* GeZi-Web —— 零依赖原生 ES6 四网盘前端交互引擎（1:1 复刻上游 WPF 视觉与交互） */
(function () {
  'use strict';

  const PAN_ORDER = ['quark', 'uc', 'aliyun', 'xunlei'];
  const PAN_META = {
    quark: {
      name: '夸克网盘',
      short: '夸',
      exportLabel: '导出 Cookie',
      qrTitle: '夸克 App 扫码登录',
      qrScanPrompt: '请使用手机夸克 App 扫一扫',
      manualTitle: '粘贴夸克 Cookie 登录',
      manualBtn: '粘贴 Cookie 登录',
      manualGuide: '在浏览器打开 <code>pan.quark.cn</code> 登录，按 <code>F12</code> → Network 复制请求头里的 <code>Cookie</code>（含 <code>__puus</code> / <code>__pus</code>），或直接粘贴 Cookie-Editor JSON。',
      manualSnippet: 'copy(document.cookie)',
      manualPlaceholder: '粘贴夸克 Cookie 字符串或 Cookie-Editor JSON…',
      desc: '独立加密目录 <code>accounts/quark/</code>（AES-256-GCM · 0600），支持扫码/Cookie、多账号无感切换与 __puus 自动续期',
    },
    uc: {
      name: 'UC网盘',
      short: 'UC',
      exportLabel: '导出 Cookie',
      manualTitle: '粘贴 UC 网盘 Cookie 登录',
      manualBtn: '粘贴 UC Cookie 登录',
      manualGuide: '在浏览器打开 <code>drive.uc.cn</code> 登录，按 <code>F12</code> → Network 复制请求头里的 <code>Cookie</code>（需同时包含非空 <code>__pus</code> 与 <code>__puus</code>），也支持 Cookie-Editor JSON。',
      manualSnippet: 'copy(document.cookie)',
      manualPlaceholder: '粘贴 UC 网盘 Cookie 字符串（需含 __pus 与 __puus）或 Cookie-Editor JSON…',
      desc: '独立加密目录 <code>accounts/uc/</code>（AES-256-GCM · 0600），支持大文件免转存三入口择优直下与 __puus 自动续期',
    },
    aliyun: {
      name: '阿里云盘',
      short: '阿',
      exportLabel: '导出 Token',
      qrTitle: '阿里云盘 App 扫码登录',
      qrScanPrompt: '请使用手机阿里云盘 App 扫一扫',
      manualTitle: '粘贴阿里云盘 Token / JSON 登录',
      manualBtn: '粘贴 Token 登录',
      manualGuide: '推荐直接点击「阿里云盘 App 扫码登录」；也可在 <code>alipan.com</code> 按 <code>F12</code> → Console 执行下方命令复制完整 <code>token</code> JSON（含 <code>refresh_token</code> 可长效自动轮换）。',
      manualSnippet: "copy(localStorage.getItem('token'))",
      manualPlaceholder: '粘贴 localStorage token JSON、refresh_token 或短期 access_token…',
      desc: '独立加密目录 <code>accounts/aliyun/</code>（AES-256-GCM · 0600），内置 secp256k1 设备会话签名、OAuth 单飞令牌轮换与资源库/备份盘切换',
    },
    xunlei: {
      name: '迅雷云盘',
      short: '迅',
      exportLabel: '导出 xlrec 凭据',
      manualTitle: '粘贴迅雷云盘 Token / JSON 登录',
      manualBtn: '粘贴网页 Token 登录',
      manualGuide: '支持粘贴 <code>xlrec:</code> 导出串、裸 <code>pan_token</code>，或在 <code>pan.xunlei.com</code> 按 <code>F12</code> → Console 执行下方命令复制含 <code>credentials_*</code> 与 <code>captcha_*</code> 的 JSON。',
      manualSnippet: "copy(JSON.stringify(Object.fromEntries(Object.entries(localStorage).filter(([k])=>/credentials|captcha|device/i.test(k)))))",
      manualPlaceholder: '粘贴 xlrec: 凭据串、pan.xunlei.com localStorage JSON 或 pan_token…',
      desc: '独立加密目录 <code>accounts/xunlei/</code>（AES-256-GCM · 0600），支持短信/密码原生登录、App/Web 双通道自动续期与 10x 提速直链',
    },
  };

  function emptyPanSummary() {
    return { accounts: [], primary: null, space: { total: 0, used: 0 } };
  }

  const urlParams = new URLSearchParams(window.location.search);
  const isMiniView = urlParams.get('view') === 'mini';
  const isDesktopShell = urlParams.get('shell') === 'desktop' || !!window.__GEZI_DESKTOP__;

  const state = {
    version: '',
    platform: { vlc_available: false, can_reveal: false },
    settings: null,
    pans: [],
    maximized: false,
    accountsByPan: {
      quark: emptyPanSummary(),
      uc: emptyPanSummary(),
      aliyun: emptyPanSummary(),
      xunlei: emptyPanSummary(),
    },
    accountTab: 'quark',

    // 分享浏览状态
    share: {
      ref: null,
      capabilities: null,
      stoken: '',
      path: [], // [{ fid, name }]
      items: [],
      selected: new Set(),
      lastClickIdx: -1,
    },

    // 我的网盘浏览状态
    drive: {
      kind: 'quark',
      aliyunDriveType: 'resource',
      path: [{ fid: '0', name: '全部文件' }],
      items: [],
      selected: new Set(),
      lastClickIdx: -1,
    },

    // 任务状态与二维折叠状态
    tasks: new Map(), // id -> TaskRecord
    taskOrder: [],
    taskFilter: 'all',
    collapsedPans: new Set(),
    collapsedGroups: new Set(),

    // 收藏与历史
    favorites: [],
    shareHistory: [],
    dlHistory: [],

    // 日志
    logs: [],

    // QR 登录轮询（支持 quark / aliyun）
    qr: { kind: 'quark', sessionId: '', timer: null },

    // 迅雷短信登录会话
    xlSMS: { sessionId: '', countdownTimer: null, countdown: 0 },

    // 导出弹窗上下文
    exportCtx: { source: '', format: 'plain', redact: false },

    // 最近消费过的剪贴板预解析序号
    lastClipboardSeq: 0,
  };

  const $ = (id) => document.getElementById(id);
  const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ));

  function safeHttpUrl(u) {
    const s = String(u ?? '').trim();
    if (!s) return '';
    return /^https?:\/\//i.test(s) ? s : '';
  }

  function svgIcon(name, extraCls = '') {
    const cls = name === 'refresh' ? `ico ico-fill ${extraCls}` : `ico ${extraCls}`;
    return `<svg class="${cls.trim()}" aria-hidden="true"><use href="#icon-${name}"/></svg>`;
  }

  function panName(kind) {
    return PAN_META[kind]?.name || kind || '网盘';
  }

  function panBadgeHTML(kind) {
    const k = PAN_META[kind] ? kind : 'quark';
    return `<span class="pan-badge pan-${k}">${esc(panName(k))}</span>`;
  }

  function avatarTintClass(seed) {
    const s = String(seed || 'gezi');
    let h = 0;
    for (let i = 0; i < s.length; i++) {
      h = ((h << 5) - h + s.charCodeAt(i)) | 0;
    }
    return `avatar-tint-${Math.abs(h) % 5}`;
  }

  function renderAvatarInner(avatarUrl, label, fallbackShort) {
    const safeAv = safeHttpUrl(avatarUrl);
    const ch = esc((label || fallbackShort || '?').slice(0, 1).toUpperCase());
    if (safeAv) {
      return `<img src="${esc(safeAv)}" alt="" onerror="this.remove()">`;
    }
    return ch;
  }

  function capacityClass(used, total) {
    if (!total || total <= 0) return 'cap-low';
    const ratio = used / total;
    if (ratio >= 0.9) return 'cap-high';
    if (ratio >= 0.7) return 'cap-mid';
    return 'cap-low';
  }

  function buildShareURL(kind, shareId) {
    switch (kind) {
      case 'uc': return `https://drive.uc.cn/s/${shareId}`;
      case 'aliyun': return `https://www.alipan.com/s/${shareId}`;
      case 'xunlei': return `https://pan.xunlei.com/s/${shareId}`;
      default: return `https://pan.quark.cn/s/${shareId}`;
    }
  }

  function fmtBytes(n) {
    if (!n || n < 0) return '0 B';
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    let i = 0, v = Number(n);
    while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
    return (v >= 100 || i === 0 ? v.toFixed(0) : v.toFixed(2)) + ' ' + units[i];
  }

  function fmtSpeed(bps) {
    if (!bps || bps <= 0) return '0 B/s';
    return fmtBytes(bps) + '/s';
  }

  function isVideoName(name) {
    return /\.(mp4|m4v|mov|mkv|avi|webm|flv|ts)$/i.test(name || '');
  }

  function fileIconHTML(entry) {
    if (entry && entry.is_dir) return svgIcon('folder', 'file-ico is-dir');
    const name = String(entry?.name || '');
    if (isVideoName(name)) return svgIcon('file-video', 'file-ico is-video');
    if (/\.(png|jpe?g|gif|webp|bmp|svg|heic|avif|ico)$/i.test(name)) return svgIcon('file-image', 'file-ico is-image');
    if (/\.(mp3|flac|wav|aac|ogg|m4a|wma|ape|opus)$/i.test(name)) return svgIcon('file-audio', 'file-ico is-audio');
    if (/\.(zip|rar|7z|tar|gz|bz2|xz|tgz|iso|dmg)$/i.test(name)) return svgIcon('file-archive', 'file-ico is-archive');
    if (/\.(pdf|docx?|xlsx?|pptx?|txt|md|epub|csv)$/i.test(name)) return svgIcon('file-doc', 'file-ico');
    if (/\.(js|ts|jsx|tsx|go|py|rs|java|c|cpp|h|cs|html|css|json|ya?ml|xml|sh|sql|xaml)$/i.test(name)) return svgIcon('file-code', 'file-ico is-code');
    return svgIcon('file', 'file-ico');
  }

  // ---------------- 可选桌面壳窗口动作桥接 ----------------

  function postDesktopAction(action, payload) {
    if (window.__GEZI_DESKTOP__ && typeof window.__GEZI_DESKTOP__.windowAction === 'function') {
      window.__GEZI_DESKTOP__.windowAction(action, payload || {});
      return true;
    }
    if (window.parent && window.parent !== window) {
      window.parent.postMessage({ type: 'gezi-desktop-action', action, payload: payload || {} }, '*');
      return true;
    }
    return false;
  }

  function initShellMode() {
    if (isDesktopShell) {
      document.body.classList.add('desktop-shell');
    }
    if (isMiniView) {
      document.body.classList.add('mini-mode');
      $('mini-shell')?.classList.remove('hidden');
    }
    window.addEventListener('message', (ev) => {
      const d = ev.data;
      if (!d || typeof d !== 'object') return;
      if (d.type === 'gezi-window-state' && typeof d.maximized === 'boolean') {
        state.maximized = d.maximized;
        const useEl = $('tb-max-ico')?.querySelector('use');
        if (useEl) useEl.setAttribute('href', state.maximized ? '#icon-restore' : '#icon-maximize');
      }
    });
  }

  // ---------------- 底部居中悬浮灵动岛（1:1 复刻 MainWindow.Island.cs） ----------------

  const island = (() => {
    let timer = null;
    let hovering = false;
    let pendingDuration = 0;
    let actionHandler = null;
    let accCount = 0;
    let accBytes = 0;
    let mode = 'idle'; // idle | notice | stage | enqueue

    function clearTimer() {
      if (timer) {
        clearTimeout(timer);
        timer = null;
      }
    }

    function scheduleHide(ms) {
      clearTimer();
      pendingDuration = ms;
      if (!ms || ms <= 0 || hovering) return;
      timer = setTimeout(() => {
        hide();
      }, ms);
    }

    function render(text, kind, actionText, onAction) {
      const host = $('island');
      const pill = $('island-pill');
      const textEl = $('island-text');
      const actEl = $('island-action');
      if (!host || !pill || !textEl || !actEl) return;

      pill.className = 'island-pill' + (kind ? ` kind-${kind}` : '');
      textEl.textContent = text;
      actionHandler = typeof onAction === 'function' ? onAction : null;
      if (actionText && actionHandler) {
        actEl.textContent = actionText;
        actEl.classList.remove('hidden');
      } else {
        actEl.classList.add('hidden');
      }
      host.classList.add('visible');
    }

    function show(text, opts = {}) {
      mode = 'notice';
      accCount = 0;
      accBytes = 0;
      const kind = opts.kind || 'info';
      const duration = opts.duration !== undefined ? opts.duration : (kind === 'err' ? 2800 : 2000);
      render(text, kind, opts.actionText || '', opts.onAction || null);
      scheduleHide(duration);
    }

    function showStage(text) {
      mode = 'stage';
      accCount = 0;
      accBytes = 0;
      clearTimer();
      pendingDuration = 0;
      render(text, 'stage', '', null);
    }

    function enqueueBatch(count, bytes) {
      const c = Number(count) || 0;
      const b = Number(bytes) || 0;
      if (mode !== 'enqueue') {
        accCount = 0;
        accBytes = 0;
      }
      mode = 'enqueue';
      accCount += c;
      accBytes += b;
      const sizeStr = accBytes > 0 ? ` · ${fmtBytes(accBytes)}` : '';
      render(
        `已加入下载队列：${accCount} 个文件${sizeStr}`,
        'ok',
        '查看',
        () => {
          hide();
          switchView('tasks');
        }
      );
      scheduleHide(3600);
    }

    function showNeedLogin(kind, message) {
      const target = PAN_META[kind] ? kind : state.accountTab;
      show(message || `请先登录${panName(target)}账号`, {
        kind: 'warn',
        duration: 4200,
        actionText: '去登录',
        onAction: () => {
          hide();
          switchView('accounts');
          selectAccountTab(target);
        },
      });
    }

    function hide() {
      clearTimer();
      pendingDuration = 0;
      mode = 'idle';
      accCount = 0;
      accBytes = 0;
      $('island')?.classList.remove('visible');
    }

    function init() {
      const pill = $('island-pill');
      const actEl = $('island-action');
      if (pill) {
        pill.addEventListener('mouseenter', () => {
          hovering = true;
          clearTimer();
        });
        pill.addEventListener('mouseleave', () => {
          hovering = false;
          if (pendingDuration > 0 && mode !== 'stage' && mode !== 'idle') {
            scheduleHide(Math.min(pendingDuration, 1400));
          }
        });
      }
      if (actEl) {
        actEl.addEventListener('click', (e) => {
          e.stopPropagation();
          if (actionHandler) actionHandler();
        });
      }
    }

    return { init, show, showStage, enqueueBatch, showNeedLogin, hide };
  })();

  function notify(msg, kind = 'info') {
    island.show(msg, { kind });
  }

  async function api(method, path, body) {
    const opts = {
      method,
      headers: { 'X-GeZi-Client': 'webui' },
    };
    if (body !== undefined) {
      opts.headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(body);
    }
    const resp = await fetch(path, opts);
    const text = await resp.text();
    let data = {};
    try { data = text ? JSON.parse(text) : {}; } catch (_) { data = { error: text }; }
    if (!resp.ok) {
      const err = new Error(data.error || `请求失败 (HTTP ${resp.status})`);
      err.status = resp.status;
      err.data = data;
      throw err;
    }
    return data;
  }

  // ---------------- 滑动指示器几何同步（分段器 / 档位 / 下划线） ----------------

  function syncSlidingThumb(containerId, thumbSel, activeSel) {
    const box = $(containerId);
    if (!box) return;
    const thumb = box.querySelector(thumbSel);
    const active = box.querySelector(activeSel);
    if (!thumb || !active) return;
    if (active.offsetWidth <= 0) return;
    const leftOffset = active.offsetLeft - parseFloat(getComputedStyle(box).paddingLeft || '0');
    thumb.style.width = `${active.offsetWidth}px`;
    thumb.style.transform = `translateX(${leftOffset}px)`;
  }

  function syncAllSliders() {
    syncSlidingThumb('download-mode-switch', '.seg-thumb', '.seg-btn.active');
    syncSlidingThumb('theme-switch', '.seg-thumb', '.theme-btn.active');
    syncSlidingThumb('close-action-picker', '.seg-thumb', '.close-act-btn.active');
    syncSlidingThumb('tier-picker', '.tier-thumb', '.tier-btn.active');
    syncSlidingThumb('task-filter-bar', '.tab-underline', '.tab-btn.active');
  }

  // ---------------- 主题与 View Transition 圆形扩散动画 ----------------

  function applyTheme(theme) {
    const val = ['system', 'light', 'dark'].includes(theme) ? theme : 'system';
    document.documentElement.setAttribute('data-theme', val);
    document.querySelectorAll('.theme-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.themeOpt === val);
    });
    requestAnimationFrame(() => syncSlidingThumb('theme-switch', '.seg-thumb', '.theme-btn.active'));
  }

  function switchThemeWithTransition(theme, triggerEvent) {
    const reduced = window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    if (typeof document.startViewTransition !== 'function' || reduced) {
      applyTheme(theme);
      return;
    }
    let x = window.innerWidth / 2;
    let y = window.innerHeight / 2;
    if (triggerEvent && typeof triggerEvent.clientX === 'number' && triggerEvent.clientX > 0) {
      x = triggerEvent.clientX;
      y = triggerEvent.clientY;
    } else if (triggerEvent && triggerEvent.currentTarget) {
      const r = triggerEvent.currentTarget.getBoundingClientRect();
      x = r.left + r.width / 2;
      y = r.top + r.height / 2;
    }
    const maxRadius = Math.hypot(
      Math.max(x, window.innerWidth - x),
      Math.max(y, window.innerHeight - y)
    );
    const vt = document.startViewTransition(() => {
      applyTheme(theme);
    });
    vt.ready.then(() => {
      document.documentElement.animate(
        {
          clipPath: [
            `circle(0px at ${x}px ${y}px)`,
            `circle(${maxRadius}px at ${x}px ${y}px)`,
          ],
        },
        {
          duration: 420,
          easing: 'cubic-bezier(0.22, 1, 0.36, 1)',
          pseudoElement: '::view-transition-new(root)',
        }
      );
    }).catch(() => {});
  }

  // ---------------- 导航切换与点击 Ripple 波纹 ----------------

  function spawnNavRipple(btn, ev) {
    const rect = btn.getBoundingClientRect();
    const size = Math.max(rect.width, rect.height) * 2.1;
    const x = (ev && typeof ev.clientX === 'number' ? ev.clientX - rect.left : rect.width / 2) - size / 2;
    const y = (ev && typeof ev.clientY === 'number' ? ev.clientY - rect.top : rect.height / 2) - size / 2;
    const span = document.createElement('span');
    span.className = 'nav-ripple';
    span.style.width = `${size}px`;
    span.style.height = `${size}px`;
    span.style.left = `${x}px`;
    span.style.top = `${y}px`;
    btn.appendChild(span);
    const cleanup = () => span.remove();
    span.addEventListener('animationend', cleanup, { once: true });
    setTimeout(cleanup, 520);
  }

  function switchView(name) {
    hideContextMenu();
    document.querySelectorAll('.nav-item').forEach((b) => b.classList.toggle('active', b.dataset.view === name));
    document.querySelectorAll('.view').forEach((v) => v.classList.toggle('active', v.id === 'view-' + name));
    if (name === 'accounts') refreshAccounts(state.accountTab);
    if (name === 'settings') refreshLogs();
    requestAnimationFrame(syncAllSliders);
  }

  // ---------------- 右键上下文菜单 ----------------

  function hideContextMenu() {
    const menu = $('ctx-menu');
    if (!menu) return;
    menu.classList.add('hidden');
    menu.innerHTML = '';
  }

  function showContextMenu(x, y, items) {
    const menu = $('ctx-menu');
    if (!menu || !items.length) return;
    menu.innerHTML = items.map((it, idx) => {
      if (it.sep) return '<div class="ctx-sep"></div>';
      const cls = ['ctx-item', it.danger ? 'danger' : ''].filter(Boolean).join(' ');
      return `<button type="button" class="${cls}" data-ctx-idx="${idx}" ${it.disabled ? 'disabled' : ''} ${it.title ? `title="${esc(it.title)}"` : ''}>
        ${it.icon ? svgIcon(it.icon) : ''}<span>${esc(it.label)}</span>
      </button>`;
    }).join('');
    menu.classList.remove('hidden');

    const pad = 8;
    const mw = menu.offsetWidth || 180;
    const mh = menu.offsetHeight || 160;
    const left = Math.min(Math.max(pad, x), Math.max(pad, window.innerWidth - mw - pad));
    const top = Math.min(Math.max(pad, y), Math.max(pad, window.innerHeight - mh - pad));
    menu.style.left = `${left}px`;
    menu.style.top = `${top}px`;

    menu.onclick = (e) => {
      const btn = e.target.closest('[data-ctx-idx]');
      if (!btn || btn.disabled) return;
      const item = items[Number(btn.dataset.ctxIdx)];
      hideContextMenu();
      if (item && typeof item.onClick === 'function') item.onClick();
    };
  }

  // ---------------- 首屏加载与 SSE 实时事件 ----------------

  function applyPlatformCapabilities() {
    const osName = state.platform && state.platform.os ? state.platform.os : '';
    const isWin = osName === 'windows';
    const canReveal = !!(state.platform && state.platform.can_reveal);
    const showDesktopCard = isDesktopShell || osName === 'darwin' || isWin;
    $('btn-open-outdir')?.classList.toggle('hidden', !canReveal);
    $('btn-settings-open-dir')?.classList.toggle('hidden', !canReveal);
    $('card-window-settings')?.classList.toggle('hidden', !showDesktopCard);

    const trayLabel = isWin ? '系统托盘' : '状态栏';
    const cardSub = document.querySelector('#card-window-settings .card-head .muted');
    if (cardSub) cardSub.textContent = `${trayLabel}常驻与剪贴板联动`;
    const minTrayBtn = document.querySelector('#close-action-picker [data-close-act="minimize_to_tray"]');
    if (minTrayBtn) minTrayBtn.textContent = `最小化到${trayLabel}`;
  }

  function applyClipboardShare(payload, announce) {
    if (isMiniView || !payload || !payload.seq || payload.seq <= state.lastClipboardSeq) return;
    state.lastClipboardSeq = payload.seq;

    const urlInput = $('share-url-input');
    const pwdInput = $('share-pwd-input');
    if (urlInput) {
      urlInput.value = payload.raw_text || (payload.ref ? buildShareURL(payload.ref.kind, payload.ref.share_id) : '');
    }
    if (pwdInput) {
      pwdInput.value = payload.ref?.passcode || '';
    }

    switchView('download');
    const shareTabBtn = document.querySelector('#download-mode-switch [data-dl-tab="share"]');
    if (shareTabBtn && !shareTabBtn.classList.contains('active')) {
      shareTabBtn.click();
    }

    if (payload.error) {
      if ($('share-status-hint')) $('share-status-hint').textContent = '';
      if (announce) {
        if (/尚未登录|失效|重新登录/.test(payload.error)) {
          island.showNeedLogin(payload.ref?.kind || 'quark', payload.error);
        } else {
          notify('剪贴板自动解析失败：' + payload.error, 'err');
        }
      }
      return;
    }

    if (payload.ref) {
      state.share.ref = payload.ref;
      state.share.capabilities = payload.capabilities || null;
      state.share.stoken = payload.stoken || '';
      state.share.path = [{ fid: payload.ref.start_fid || '0', name: '分享根目录' }];
      state.share.items = payload.items || [];
      state.share.selected.clear();
      state.share.lastClickIdx = -1;
      if ($('share-status-hint')) {
        $('share-status-hint').textContent = `${payload.pan_name || panName(payload.ref.kind)}自动解析成功 · 共 ${state.share.items.length} 项`;
      }
      if ($('btn-share-fav-link')) $('btn-share-fav-link').disabled = false;
      renderShareTable();
      if (announce) {
        island.show(`已自动解析 ${payload.pan_name || panName(payload.ref.kind)} 分享 · 共 ${state.share.items.length} 项`, { kind: 'ok', duration: 2400 });
      }
    }
  }

  async function syncLatestClipboardShare() {
    if (isMiniView) return;
    try {
      const res = await api('GET', '/api/v1/desktop/clipboard/latest');
      if (res && res.share) {
        applyClipboardShare(res.share, true);
      }
    } catch (_) {}
  }

  // 供原生桌面壳在主窗口从状态栏重新显示时直接回调拉取最新状态与设置
  window.__geziOnShowMain = () => {
    syncLatestClipboardShare();
    api('GET', '/api/v1/settings').then((res) => {
      if (res && res.settings) {
        state.settings = res.settings;
        applySettingsToUI(state.settings);
      }
    }).catch(() => {});
  };

  async function bootstrap() {
    try {
      const data = await api('GET', '/api/v1/bootstrap');
      state.version = data.version || '';
      state.platform = data.platform || state.platform;
      state.settings = data.settings;
      state.pans = data.pans || [];

      const verLabel = state.version ? `v${state.version}` : 'v2.4.4';
      if ($('app-version')) $('app-version').textContent = verLabel;
      if ($('about-version')) $('about-version').textContent = verLabel;
      if ($('about-metric-version')) $('about-metric-version').textContent = verLabel;

      applyPlatformCapabilities();
      applySettingsToUI(state.settings);

      const byPan = data.accounts_by_pan || {};
      for (const k of PAN_ORDER) {
        const item = byPan[k];
        if (item) {
          state.accountsByPan[k] = {
            accounts: item.accounts || [],
            primary: item.primary || null,
            space: item.space || { total: 0, used: 0 },
          };
        } else if (k === 'quark') {
          state.accountsByPan.quark = {
            accounts: data.accounts || [],
            primary: data.primary_account || null,
            space: data.space || { total: 0, used: 0 },
          };
        }
      }
      syncAllAccountIndicators();
      renderAccountsView();

      setAllTasks(data.tasks || []);
      state.favorites = data.favorites || [];
      state.shareHistory = data.share_history || [];
      state.dlHistory = data.download_history || [];
      renderLibrary();

      if (!isMiniView) {
        const loggedPan = PAN_ORDER.find((k) => isPanOnline(k)) || 'quark';
        state.drive.kind = loggedPan;
        updateDrivePanChips();
        if (isPanOnline(loggedPan)) {
          loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
        }
        if (data.clipboard_share) {
          applyClipboardShare(data.clipboard_share, false);
        }
        refreshLogs();
        requestAnimationFrame(syncAllSliders);
      }
    } catch (err) {
      notify('初始化失败：' + err.message, 'err');
    }
  }

  let sseRetryMs = 1000;
  function connectSSE() {
    const dot = $('sse-status');
    const es = new EventSource('/api/v1/events');

    es.onopen = () => {
      sseRetryMs = 1000;
      if (dot) {
        dot.classList.remove('disconnected');
        dot.title = '实时事件通道已连接';
      }
    };
    es.onerror = () => {
      if (dot) {
        dot.classList.add('disconnected');
        dot.title = '实时事件通道重连中…';
      }
      es.close();
      setTimeout(connectSSE, sseRetryMs);
      sseRetryMs = Math.min(sseRetryMs * 2, 10000);
    };
    es.addEventListener('task', (ev) => {
      try {
        const payload = JSON.parse(ev.data);
        if (payload.type === 'cleared') {
          refreshTasks();
          return;
        }
        if (payload.type === 'removed' && payload.task) {
          state.tasks.delete(payload.task.id);
          state.taskOrder = state.taskOrder.filter((id) => id !== payload.task.id);
          renderTasks();
          return;
        }
        if (payload.task && payload.task.id) {
          upsertTask(payload.task);
        }
      } catch (_) {}
    });
    es.addEventListener('log', (ev) => {
      try {
        const entry = JSON.parse(ev.data);
        state.logs.push(entry);
        if (state.logs.length > 1000) state.logs.shift();
        if ($('view-settings')?.classList.contains('active')) renderLogs();
      } catch (_) {}
    });
    es.addEventListener('auth_expired', (ev) => {
      try {
        const d = JSON.parse(ev.data);
        island.showNeedLogin(d.pan_kind || state.accountTab, d.message || '账号登录态已失效，请重新登录');
        refreshAccounts(d.pan_kind || state.accountTab);
      } catch (_) {}
    });
    es.addEventListener('clipboard_share', (ev) => {
      try {
        const d = JSON.parse(ev.data);
        applyClipboardShare(d, true);
      } catch (_) {}
    });
  }

  // ---------------- 四网盘账号管理与状态联动 ----------------

  function isPanOnline(kind) {
    const p = state.accountsByPan[kind]?.primary;
    return !!(p && !p.credential_unreadable);
  }

  function syncAllAccountIndicators() {
    const onlinePans = PAN_ORDER.filter((k) => isPanOnline(k));
    const navDot = $('nav-account-dot');
    if (navDot) navDot.classList.toggle('online', onlinePans.length > 0);

    for (const k of PAN_ORDER) {
      const online = isPanOnline(k);
      const sum = state.accountsByPan[k];
      const count = sum.accounts.length;
      const miniDot = document.querySelector(`[data-mini-pan="${k}"]`);
      if (miniDot) {
        miniDot.classList.toggle('online', online);
        miniDot.title = `${panName(k)}：${online ? (sum.primary.remark || sum.primary.nick || sum.primary.key) : '未登录'}`;
      }
      const chipDot = document.querySelector(`[data-chip-dot="${k}"]`);
      if (chipDot) chipDot.classList.toggle('online', online);
      const accDot = document.querySelector(`[data-acc-dot="${k}"]`);
      if (accDot) accDot.classList.toggle('online', online);
      const accCount = document.querySelector(`[data-acc-count="${k}"]`);
      if (accCount) accCount.textContent = String(count);
    }

    const av = $('sidebar-avatar');
    const nameEl = $('sidebar-account-name');
    const subEl = $('sidebar-account-space');
    if (!av || !nameEl || !subEl) return;

    av.className = 'avatar-circle';
    if (onlinePans.length === 0) {
      av.classList.add('avatar-tint-0');
      av.textContent = '?';
      nameEl.textContent = '未登录网盘';
      subEl.textContent = '支持夸克 / UC / 阿里 / 迅雷';
    } else if (onlinePans.length === 1) {
      const k = onlinePans[0];
      const sum = state.accountsByPan[k];
      const p = sum.primary;
      const disp = p.remark || p.nick || p.key;
      av.classList.add(avatarTintClass(p.key || disp));
      av.innerHTML = renderAvatarInner(p.avatar_url, disp, PAN_META[k].short);
      nameEl.textContent = disp;
      subEl.textContent = sum.space?.total > 0
        ? `${panName(k)} · ${fmtBytes(sum.space.used)} / ${fmtBytes(sum.space.total)}`
        : `${panName(k)}已登录`;
    } else {
      const firstPan = onlinePans[0];
      const p = state.accountsByPan[firstPan].primary;
      av.classList.add(avatarTintClass(p.key || firstPan));
      av.innerHTML = renderAvatarInner(p.avatar_url, String(onlinePans.length), String(onlinePans.length));
      nameEl.textContent = `已登录 ${onlinePans.length} / 4 家网盘`;
      subEl.textContent = onlinePans.map((k) => panName(k).replace('网盘', '').replace('云盘', '')).join(' · ');
    }

    updateDriveSpaceDisplay(state.drive.kind);
  }

  function updateDriveSpaceDisplay(kind) {
    const sp = state.accountsByPan[kind]?.space || { total: 0, used: 0 };
    const txt = $('drive-space-text');
    const fill = $('drive-space-fill');
    if (!txt || !fill) return;
    fill.className = 'space-bar-fill ' + capacityClass(sp.used, sp.total);
    if (sp.total > 0) {
      const pct = Math.min(100, Math.round((sp.used / sp.total) * 100));
      txt.textContent = `${fmtBytes(sp.used)} / ${fmtBytes(sp.total)}`;
      fill.style.width = pct + '%';
    } else {
      txt.textContent = isPanOnline(kind) ? `${panName(kind)} 已登录` : '未登录';
      fill.style.width = '0%';
    }
  }

  async function refreshAccounts(kind) {
    const target = PAN_META[kind] ? kind : state.accountTab;
    try {
      const data = await api('GET', `/api/v1/accounts?kind=${encodeURIComponent(target)}`);
      state.accountsByPan[target] = {
        accounts: data.accounts || [],
        primary: data.primary || null,
        space: data.space || { total: 0, used: 0 },
      };
      syncAllAccountIndicators();
      renderAccountsView();
    } catch (err) {
      notify(`加载${panName(target)}账号失败：${err.message}`, 'err');
    }
  }

  function selectAccountTab(kind) {
    if (!PAN_META[kind]) return;
    state.accountTab = kind;
    document.querySelectorAll('#account-pan-tabs .pan-chip').forEach((b) => {
      b.classList.toggle('active', b.dataset.accPan === kind);
    });
    renderAccountsView();
    refreshAccounts(kind);
  }

  function renderAccountsView() {
    const kind = state.accountTab;
    const meta = PAN_META[kind];
    const sum = state.accountsByPan[kind] || emptyPanSummary();

    const supportsQR = kind === 'quark' || kind === 'aliyun';
    const isXunlei = kind === 'xunlei';
    const qrBtn = $('btn-open-qr-login');
    if (qrBtn) {
      qrBtn.classList.toggle('hidden', !supportsQR);
      if (supportsQR) qrBtn.textContent = meta.qrTitle;
    }
    $('btn-open-xl-sms')?.classList.toggle('hidden', !isXunlei);
    $('btn-open-xl-pwd')?.classList.toggle('hidden', !isXunlei);

    const cookieBtn = $('btn-open-cookie-login');
    if (cookieBtn) {
      cookieBtn.textContent = meta.manualBtn;
      cookieBtn.className = 'btn btn-sm ' + (kind === 'uc' ? 'btn-solid' : 'btn-secondary');
    }

    const heroAv = $('account-hero-avatar');
    const heroStatus = $('account-hero-status');
    const capFill = $('account-cap-fill');
    const capBadge = $('account-space-badge');

    $('account-panel-title').textContent = `${meta.name}账号`;
    $('account-panel-desc').innerHTML = meta.desc;

    if (sum.primary && !sum.primary.credential_unreadable) {
      const disp = sum.primary.remark || sum.primary.nick || sum.primary.key;
      heroAv.className = `avatar-circle avatar-lg ${avatarTintClass(sum.primary.key || disp)}`;
      heroAv.innerHTML = renderAvatarInner(sum.primary.avatar_url, disp, meta.short);
      heroStatus.className = 'badge badge-ok';
      heroStatus.textContent = `当前主号 · ${disp}`;

      if (sum.space?.total > 0) {
        const pct = Math.min(100, Math.round((sum.space.used / sum.space.total) * 100));
        capBadge.textContent = `${fmtBytes(sum.space.used)} / ${fmtBytes(sum.space.total)} (${pct}%)`;
        capFill.className = `cap-bar-fill ${capacityClass(sum.space.used, sum.space.total)}`;
        capFill.style.width = `${pct}%`;
      } else {
        capBadge.textContent = '已登录（容量未知）';
        capFill.className = 'cap-bar-fill cap-low';
        capFill.style.width = '0%';
      }
    } else {
      heroAv.className = `avatar-circle avatar-lg ${avatarTintClass(kind)}`;
      heroAv.textContent = meta.short;
      heroStatus.className = sum.primary ? 'badge badge-err' : 'badge badge-muted';
      heroStatus.textContent = sum.primary ? '凭据无法解密' : '未登录';
      capBadge.textContent = sum.primary ? '请重新导入凭据' : '未登录';
      capFill.className = 'cap-bar-fill cap-low';
      capFill.style.width = '0%';
    }

    const box = $('active-pan-account-list');
    if (!sum.accounts.length) {
      box.innerHTML = `<div class="empty-cell">暂无已保存${esc(meta.name)}账号，请使用上方按钮登录</div>`;
    } else {
      box.innerHTML = sum.accounts.map((a) => {
        const title = a.remark || a.nick || a.key;
        const tint = avatarTintClass(a.key || title);
        return `
          <div class="account-card ${a.is_primary ? 'primary' : ''}">
            <div class="account-card-head">
              <div class="avatar-circle ${tint}">${renderAvatarInner(a.avatar_url, title, meta.short)}</div>
              <div class="flex-1">
                <div class="list-row-title">
                  <span>${esc(title)}</span>
                  ${a.is_primary ? '<span class="badge badge-info">主账号</span>' : ''}
                  ${a.credential_unreadable ? '<span class="badge badge-err">凭据无法解密</span>' : ''}
                </div>
                <div class="muted">昵称：${esc(a.nick || '-')} · Key：${esc(a.key)}</div>
              </div>
            </div>
            <div class="account-card-actions">
              ${a.is_primary ? '' : `<button type="button" class="btn btn-xs btn-secondary" data-acc-act="switch" data-kind="${kind}" data-key="${esc(a.key)}">设为主账号</button>`}
              <button type="button" class="btn btn-xs btn-ghost" data-acc-act="remark" data-kind="${kind}" data-key="${esc(a.key)}" data-remark="${esc(a.remark || '')}">改备注</button>
              <button type="button" class="btn btn-xs btn-ghost" data-acc-act="export" data-kind="${kind}" data-key="${esc(a.key)}">${esc(meta.exportLabel)}</button>
              <button type="button" class="btn btn-xs btn-danger" data-acc-act="delete" data-kind="${kind}" data-key="${esc(a.key)}">删除</button>
            </div>
          </div>
        `;
      }).join('');
    }

    const ovBox = $('pan-overview-grid');
    ovBox.innerHTML = PAN_ORDER.map((k) => {
      const pMeta = state.pans.find((p) => p.kind === k);
      const s = state.accountsByPan[k] || emptyPanSummary();
      const online = isPanOnline(k);
      const primaryLabel = online ? (s.primary.remark || s.primary.nick || s.primary.key) : '未登录';
      return `
        <div class="reserved-card ${k === kind ? 'active' : ''}" data-jump-pan="${k}">
          <div class="list-row-title">
            ${panBadgeHTML(k)}
            <span class="badge ${online ? 'badge-ok' : 'badge-muted'}">${online ? '在线' : '未登录'}</span>
            ${pMeta ? `<span class="badge badge-muted">${pMeta.default_budget} 路预算</span>` : ''}
          </div>
          <div class="muted">主账号：${esc(primaryLabel)}（共 ${s.accounts.length} 个）</div>
          <div class="muted">${esc(pMeta?.capabilities?.note || '')}</div>
        </div>
      `;
    }).join('');
  }

  // ---------------- 扫码登录（夸克 / 阿里云盘） ----------------

  async function startQRLogin(kindOverride) {
    const kind = kindOverride || state.accountTab;
    if (kind !== 'quark' && kind !== 'aliyun') {
      notify(`${panName(kind)}不支持扫码登录`, 'warn');
      return;
    }
    stopQRPoll();
    state.qr.kind = kind;
    const meta = PAN_META[kind];
    $('modal-qr-title').textContent = meta.qrTitle;
    openModal('modal-qr');
    $('qr-svg-box').textContent = `正在申请${meta.name}登录二维码…`;
    setQRStatus(meta.qrScanPrompt, '');
    try {
      const res = await api('POST', '/api/v1/accounts/qr/start', { kind });
      state.qr.sessionId = res.session_id;
      $('qr-svg-box').innerHTML = res.qr_svg;
      state.qr.timer = setInterval(pollQRLogin, 2000);
    } catch (err) {
      $('qr-svg-box').textContent = '取码失败';
      setQRStatus(err.message, 'expired');
    }
  }

  async function pollQRLogin() {
    if (!state.qr.sessionId) return;
    const kind = state.qr.kind;
    const meta = PAN_META[kind] || PAN_META.quark;
    try {
      const res = await api('GET', '/api/v1/accounts/qr/poll?session_id=' + encodeURIComponent(state.qr.sessionId));
      if (res.stage === 'waiting_scan') {
        setQRStatus(res.message || meta.qrScanPrompt, '');
      } else if (res.stage === 'scanned_wait_confirm') {
        setQRStatus(res.message || '已扫码，请在手机端点击「确认登录」', 'scanned');
      } else if (res.stage === 'expired') {
        setQRStatus(res.message || '二维码已过期，请点击下方刷新', 'expired');
        stopQRPoll();
      } else if (res.stage === 'got_ticket' && res.logged_in) {
        setQRStatus(`登录成功！欢迎 ${res.account?.nick || ''}`, 'success');
        stopQRPoll();
        notify(`${meta.name}扫码登录成功`, 'ok');
        await refreshAccounts(kind);
        if (state.drive.kind === kind) {
          loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
        }
        setTimeout(() => closeModal('modal-qr'), 900);
      } else if (res.error) {
        setQRStatus(res.error, 'expired');
        stopQRPoll();
      }
    } catch (_) {}
  }

  function setQRStatus(text, cls) {
    const el = $('qr-status-text');
    if (!el) return;
    el.textContent = text;
    el.className = 'qr-status-pill ' + (cls || '');
  }

  function stopQRPoll() {
    if (state.qr.timer) {
      clearInterval(state.qr.timer);
      state.qr.timer = null;
    }
    state.qr.sessionId = '';
  }

  // ---------------- 手动凭据导入弹窗（四网盘自适应） ----------------

  function openManualCredentialModal(kindOverride) {
    const kind = kindOverride || state.accountTab;
    state.accountTab = kind;
    const meta = PAN_META[kind] || PAN_META.quark;
    $('modal-cookie-title').textContent = meta.manualTitle;
    $('modal-cookie-guide').innerHTML = meta.manualGuide;
    $('cookie-input').value = '';
    $('cookie-input').placeholder = meta.manualPlaceholder;
    $('cookie-remark').value = '';
    const snippetBox = $('modal-cookie-snippet-box');
    if (meta.manualSnippet) {
      $('modal-cookie-snippet').textContent = meta.manualSnippet;
      snippetBox.classList.remove('hidden');
    } else {
      snippetBox.classList.add('hidden');
    }
    openModal('modal-cookie');
  }

  // ---------------- 迅雷短信 / 密码原生登录弹窗 ----------------

  function resetXunleiSMSModal() {
    $('xl-sms-verify-alert').classList.add('hidden');
    $('xl-sms-code').value = '';
    $('xl-sms-remark').value = '';
  }

  function startSMSCountdown(sec) {
    if (state.xlSMS.countdownTimer) clearInterval(state.xlSMS.countdownTimer);
    state.xlSMS.countdown = sec;
    const btn = $('btn-xl-sms-send');
    btn.disabled = true;
    btn.textContent = `${sec}s 后重发`;
    state.xlSMS.countdownTimer = setInterval(() => {
      state.xlSMS.countdown--;
      if (state.xlSMS.countdown <= 0) {
        clearInterval(state.xlSMS.countdownTimer);
        state.xlSMS.countdownTimer = null;
        btn.disabled = false;
        btn.textContent = '发送验证码';
      } else {
        btn.textContent = `${state.xlSMS.countdown}s 后重发`;
      }
    }, 1000);
  }

  // ---------------- 分享链接解析与多选浏览 ----------------

  function guessPanKindFromInput(text) {
    const t = String(text || '').toLowerCase();
    if (t.includes('uc.cn')) return 'uc';
    if (t.includes('alipan.com') || t.includes('aliyundrive.com')) return 'aliyun';
    if (t.includes('xunlei.com')) return 'xunlei';
    return 'quark';
  }

  async function parseShare(rawText, passcode) {
    const input = (rawText ?? $('share-url-input').value).trim();
    const pwd = (passcode ?? $('share-pwd-input').value).trim();
    if (!input) {
      notify('请先粘贴分享链接或分享文案', 'warn');
      return;
    }
    $('share-status-hint').textContent = '正在解析分享链接…';
    island.showStage('正在解析分享链接…');
    try {
      const res = await api('POST', '/api/v1/share/parse', { text: input, passcode: pwd });
      state.share.ref = res.ref;
      state.share.capabilities = res.capabilities || null;
      state.share.stoken = res.stoken || '';
      state.share.path = [{ fid: res.ref.start_fid || '0', name: '分享根目录' }];
      state.share.items = res.items || [];
      state.share.selected.clear();
      state.share.lastClickIdx = -1;
      if (res.ref.passcode) $('share-pwd-input').value = res.ref.passcode;
      $('share-status-hint').textContent = `${panName(res.ref.kind)}解析成功 · 共 ${state.share.items.length} 项`;
      $('btn-share-fav-link').disabled = false;
      renderShareTable();
      island.show(`${panName(res.ref.kind)}解析成功 · 共 ${state.share.items.length} 项`, { kind: 'ok', duration: 1800 });
    } catch (err) {
      $('share-status-hint').textContent = '';
      if (err.status === 401) {
        island.showNeedLogin(guessPanKindFromInput(input), err.message);
      } else {
        notify('解析失败：' + err.message, 'err');
      }
    }
  }

  async function openShareDir(fid, name, crumbIdx) {
    if (!state.share.ref) return;
    $('share-status-hint').textContent = '正在加载子目录…';
    island.showStage('正在加载目录…');
    try {
      const res = await api('POST', '/api/v1/share/dir', {
        ref: state.share.ref,
        stoken: state.share.stoken,
        parent_fid: fid,
      });
      if (typeof crumbIdx === 'number') {
        state.share.path = state.share.path.slice(0, crumbIdx + 1);
      } else {
        state.share.path.push({ fid, name });
      }
      if (res.stoken) state.share.stoken = res.stoken;
      state.share.items = res.items || [];
      state.share.selected.clear();
      state.share.lastClickIdx = -1;
      $('share-status-hint').textContent = `${panName(state.share.ref.kind)} · 当前目录 ${state.share.items.length} 项`;
      renderShareTable();
      island.hide();
    } catch (err) {
      notify('读取目录失败：' + err.message, 'err');
    }
  }

  function renderShareTable() {
    const bc = $('share-breadcrumbs');
    const upBtn = $('btn-share-up');
    if (upBtn) upBtn.classList.toggle('hidden', state.share.path.length <= 1);
    if (!state.share.ref) {
      bc.innerHTML = '<span class="muted">请先粘贴并解析一条分享链接</span>';
    } else {
      const crumbs = state.share.path.map((p, idx) => {
        const isLast = idx === state.share.path.length - 1;
        return `${idx > 0 ? '<span class="crumb-sep">/</span>' : ''}<button type="button" class="crumb ${isLast ? 'active' : ''}" data-share-crumb="${idx}">${esc(p.name)}</button>`;
      }).join('');
      bc.innerHTML = `${panBadgeHTML(state.share.ref.kind)}${crumbs}`;
    }
    const q = ($('share-search').value || '').trim().toLowerCase();
    const visible = state.share.items.filter((it) => !q || (it.name || '').toLowerCase().includes(q));
    renderFileRows($('share-file-tbody'), visible, state.share.selected, 'share');
    updateShareActionBar();
  }

  function updateShareActionBar() {
    const chosen = state.share.items.filter((it) => state.share.selected.has(it.fid));
    const hasSel = chosen.length > 0;
    const kind = state.share.ref?.kind || 'quark';
    const supportsFree = state.share.capabilities ? !!state.share.capabilities.transfer_free : (kind !== 'xunlei');
    const totalSize = chosen.reduce((acc, it) => acc + (it.is_dir ? 0 : (it.size || 0)), 0);
    const dirCount = chosen.filter((it) => it.is_dir).length;
    $('share-selected-summary').textContent = hasSel
      ? `已选 ${chosen.length} 项${dirCount ? `（含 ${dirCount} 个文件夹）` : ''} · 文件大小 ${fmtBytes(totalSize)}`
      : '未选择文件（按住 Shift 点击可连选，右键打开菜单）';
    $('btn-share-dl-auto').disabled = !hasSel;
    const freeBtn = $('btn-share-dl-free');
    freeBtn.disabled = !hasSel || !supportsFree;
    if (kind === 'xunlei') {
      freeBtn.title = '迅雷云盘官方协议不支持免转存直取，请使用智能下载或转存下载';
    } else if (kind === 'uc') {
      freeBtn.title = 'UC 网盘支持大文件免转存三入口择优直下';
    } else if (kind === 'aliyun') {
      freeBtn.title = '阿里云盘优先免转存直下，受限时自动降级转存 /GeZi 并在完成后清理';
    } else {
      freeBtn.title = '≤10MB 小文件免转存直接取链';
    }
    $('btn-share-dl-save').disabled = !hasSel;
    $('btn-share-export').disabled = !hasSel;
    $('btn-share-fav-file').disabled = !hasSel;
    const checkAll = $('share-check-all');
    if (checkAll) {
      checkAll.checked = state.share.items.length > 0 && chosen.length === state.share.items.length;
    }
  }

  async function downloadShareSelected(mode) {
    const chosen = state.share.items.filter((it) => state.share.selected.has(it.fid));
    if (!chosen.length || !state.share.ref) return;
    island.showStage('正在检查文件并生成下载任务…');
    try {
      const res = await api('POST', '/api/v1/share/download', {
        ref: state.share.ref,
        stoken: state.share.stoken,
        entries: chosen,
        mode,
      });
      const totalBytes = (res.tasks || []).reduce((acc, t) => acc + (t.total || 0), 0);
      island.enqueueBatch(res.count || (res.tasks || []).length, totalBytes);
    } catch (err) {
      if (err.status === 401) {
        island.showNeedLogin(state.share.ref.kind, err.message);
      } else {
        notify('创建下载任务失败：' + err.message, 'err');
      }
    }
  }

  async function favoriteShareSelected() {
    const chosen = state.share.items.filter((it) => state.share.selected.has(it.fid));
    if (!chosen.length || !state.share.ref) return;
    const first = chosen[0];
    try {
      const res = await api('POST', '/api/v1/favorites', {
        pan_kind: state.share.ref.kind || 'quark',
        share_id: state.share.ref.share_id,
        passcode: state.share.ref.passcode || '',
        start_fid: state.share.path[state.share.path.length - 1]?.fid || '0',
        url: state.share.ref.raw_url || '',
        name: first.name,
        is_file: !first.is_dir,
        fid: first.fid,
      });
      notify(res.added ? `已收藏 ${first.name}` : '该条目已在收藏夹中', 'ok');
      refreshLibrary();
    } catch (err) {
      notify('收藏失败：' + err.message, 'err');
    }
  }

  // ---------------- 二维码图片识别（原生 BarcodeDetector + Canvas 多轮增强） ----------------

  async function decodeQRImageBlob(blob) {
    if (!('BarcodeDetector' in window)) {
      notify('当前浏览器不支持原生 BarcodeDetector 二维码识图，请使用 Chrome/Edge 或直接粘贴分享链接', 'warn');
      return;
    }
    island.showStage('正在识别二维码图片…');
    try {
      const detector = new window.BarcodeDetector({ formats: ['qr_code'] });
      const bmp = await createImageBitmap(blob);

      const attempts = [
        () => bmp,
        () => renderCanvasVariant(bmp, 2.0, false, false),
        () => renderCanvasVariant(bmp, 2.0, true, false),
        () => renderCanvasVariant(bmp, 2.0, true, true),
      ];
      let decoded = '';
      for (const makeSource of attempts) {
        const src = makeSource();
        const codes = await detector.detect(src);
        if (codes && codes.length > 0 && codes[0].rawValue) {
          decoded = codes[0].rawValue.trim();
          break;
        }
      }
      if (bmp.close) bmp.close();
      if (!decoded) {
        notify('未能从图片中识别出二维码，请确保二维码清晰完整', 'warn');
        return;
      }
      $('share-url-input').value = decoded;
      parseShare(decoded, '');
    } catch (err) {
      notify('二维码识图失败：' + err.message, 'err');
    }
  }

  function renderCanvasVariant(bmp, scale, highContrast, centerCrop) {
    const c = document.createElement('canvas');
    const sx = centerCrop ? Math.floor(bmp.width * 0.15) : 0;
    const sy = centerCrop ? Math.floor(bmp.height * 0.15) : 0;
    const sw = centerCrop ? Math.floor(bmp.width * 0.7) : bmp.width;
    const sh = centerCrop ? Math.floor(bmp.height * 0.7) : bmp.height;
    c.width = Math.max(1, Math.floor(sw * scale));
    c.height = Math.max(1, Math.floor(sh * scale));
    const ctx = c.getContext('2d');
    if (highContrast) ctx.filter = 'grayscale(1) contrast(220%)';
    ctx.drawImage(bmp, sx, sy, sw, sh, 0, 0, c.width, c.height);
    return c;
  }

  // ---------------- 四网盘「我的网盘」浏览与下载 ----------------

  function updateDrivePanChips() {
    document.querySelectorAll('#drive-pan-bar .pan-chip').forEach((b) => {
      b.classList.toggle('active', b.dataset.pan === state.drive.kind);
    });
    const aliSwitch = $('aliyun-drive-switch');
    aliSwitch?.classList.toggle('hidden', state.drive.kind !== 'aliyun');
    document.querySelectorAll('#aliyun-drive-switch .seg-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.driveType === state.drive.aliyunDriveType);
    });
    updateDriveSpaceDisplay(state.drive.kind);
  }

  async function loadDriveDir(parentFid, newPath) {
    updateDrivePanChips();
    const kind = state.drive.kind;
    let url = `/api/v1/drive/list?kind=${encodeURIComponent(kind)}&parent_id=${encodeURIComponent(parentFid)}`;
    if (kind === 'aliyun') {
      url += `&drive_type=${encodeURIComponent(state.drive.aliyunDriveType)}`;
    }
    try {
      const res = await api('GET', url);
      if (newPath) state.drive.path = newPath;
      if (kind === 'aliyun' && res.drive_type) {
        state.drive.aliyunDriveType = res.drive_type;
        updateDrivePanChips();
      }
      state.drive.items = res.items || [];
      state.drive.selected.clear();
      state.drive.lastClickIdx = -1;
      if (res.space) {
        state.accountsByPan[kind].space = res.space;
        syncAllAccountIndicators();
      }
      renderDriveTable();
    } catch (err) {
      state.drive.items = [];
      state.drive.selected.clear();
      updateDriveActionBar();
      $('drive-file-tbody').innerHTML = `<tr><td colspan="4" class="empty-cell">${esc(err.message)}</td></tr>`;
    }
  }

  function renderDriveTable() {
    const bc = $('drive-breadcrumbs');
    const upBtn = $('btn-drive-up');
    if (upBtn) upBtn.classList.toggle('hidden', state.drive.path.length <= 1);
    const crumbs = state.drive.path.map((p, idx) => {
      const isLast = idx === state.drive.path.length - 1;
      return `${idx > 0 ? '<span class="crumb-sep">/</span>' : ''}<button type="button" class="crumb ${isLast ? 'active' : ''}" data-drive-crumb="${idx}">${esc(p.name)}</button>`;
    }).join('');
    bc.innerHTML = `${panBadgeHTML(state.drive.kind)}${crumbs}`;
    const q = ($('drive-search').value || '').trim().toLowerCase();
    const visible = state.drive.items.filter((it) => !q || (it.name || '').toLowerCase().includes(q));
    renderFileRows($('drive-file-tbody'), visible, state.drive.selected, 'drive');
    updateDriveActionBar();
  }

  function updateDriveActionBar() {
    const chosen = state.drive.items.filter((it) => state.drive.selected.has(it.fid));
    const hasSel = chosen.length > 0;
    const totalSize = chosen.reduce((acc, it) => acc + (it.is_dir ? 0 : (it.size || 0)), 0);
    $('drive-selected-summary').textContent = hasSel
      ? `已选 ${chosen.length} 项 · 文件大小 ${fmtBytes(totalSize)}`
      : '未选择文件（按住 Shift 点击可连选，右键打开菜单）';
    $('btn-drive-download').disabled = !hasSel;
    $('btn-drive-export').disabled = !hasSel;
    const checkAll = $('drive-check-all');
    if (checkAll) {
      checkAll.checked = state.drive.items.length > 0 && chosen.length === state.drive.items.length;
    }
  }

  async function downloadDriveSelected() {
    const chosen = state.drive.items.filter((it) => state.drive.selected.has(it.fid));
    if (!chosen.length) return;
    island.showStage('正在获取直链并创建下载任务…');
    try {
      const res = await api('POST', '/api/v1/drive/download', {
        kind: state.drive.kind,
        drive_type: state.drive.kind === 'aliyun' ? state.drive.aliyunDriveType : '',
        entries: chosen,
      });
      const totalBytes = (res.tasks || []).reduce((acc, t) => acc + (t.total || 0), 0);
      island.enqueueBatch(res.count || (res.tasks || []).length, totalBytes);
    } catch (err) {
      if (err.status === 401) {
        island.showNeedLogin(state.drive.kind, err.message);
      } else {
        notify('下载入队失败：' + err.message, 'err');
      }
    }
  }

  function renderFileRows(tbody, items, selectedSet, scope) {
    if (!items.length) {
      tbody.innerHTML = '<tr><td colspan="4" class="empty-cell">当前目录为空</td></tr>';
      return;
    }
    tbody.innerHTML = items.map((it, idx) => {
      const sel = selectedSet.has(it.fid);
      return `
        <tr class="${sel ? 'selected' : ''}" data-scope="${scope}" data-idx="${idx}" data-fid="${esc(it.fid)}" data-dir="${it.is_dir ? '1' : '0'}" data-name="${esc(it.name)}">
          <td class="col-check"><input type="checkbox" ${sel ? 'checked' : ''} data-row-check="1"></td>
          <td>
            <div class="file-name-cell">
              ${fileIconHTML(it)}
              <span class="file-name-text ${it.is_dir ? 'file-dir-link' : ''}" data-enter-dir="${it.is_dir ? '1' : '0'}" title="${esc(it.name)}">${esc(it.name)}</span>
            </div>
          </td>
          <td class="col-size">${it.is_dir ? '-' : fmtBytes(it.size)}</td>
          <td class="col-type"><span class="badge badge-muted">${it.is_dir ? '文件夹' : '文件'}</span></td>
        </tr>
      `;
    }).join('');
  }

  // ---------------- 任务管理：二维折叠分组（网盘 -> 批次）+ 64 车道进度条 + Mini 仪表盘 ----------------

  function setAllTasks(list) {
    state.tasks.clear();
    state.taskOrder = [];
    for (const t of list) {
      state.tasks.set(t.id, t);
      state.taskOrder.push(t.id);
    }
    renderTasks();
  }

  function upsertTask(task) {
    if (!state.tasks.has(task.id)) {
      state.taskOrder.push(task.id);
    }
    state.tasks.set(task.id, task);
    renderTasks();
  }

  async function refreshTasks() {
    try {
      const data = await api('GET', '/api/v1/tasks');
      setAllTasks(data.tasks || []);
    } catch (_) {}
  }

  function renderMiniDashboard(stats) {
    if (!isMiniView) return;
    const titleEl = $('mini-title');
    const speedEl = $('mini-speed');
    const doneEl = $('mini-done');
    const remEl = $('mini-rem');
    if (!titleEl || !speedEl || !doneEl || !remEl) return;

    titleEl.textContent = stats.activeTasks > 0 ? `下载中（${stats.activeTasks}）` : '鸽子下载';
    speedEl.textContent = fmtSpeed(stats.totalSpeed);
    speedEl.classList.toggle('active', stats.totalSpeed > 0);
    doneEl.textContent = `${stats.completedCount}/${stats.totalCount}`;
    const remaining = Math.max(0, stats.totalCount - stats.completedCount - stats.cancelledCount);
    remEl.textContent = `${remaining} 个`;
  }

  function renderTasks() {
    let totalSpeed = 0;
    let totalConns = 0;
    let activeTasks = 0;
    const counts = { all: 0, active: 0, paused: 0, completed: 0, failed: 0 };
    let cancelledCount = 0;

    for (const id of state.taskOrder) {
      const t = state.tasks.get(id);
      if (!t) continue;
      counts.all++;
      if (t.state === 'downloading' || t.state === 'queued' || t.state === 'cancelling') {
        counts.active++;
        if (t.state === 'downloading' || t.state === 'queued') activeTasks++;
      } else if (t.state === 'paused') {
        counts.paused++;
      } else if (t.state === 'completed') {
        counts.completed++;
      } else if (t.state === 'failed' || t.state === 'cancelled') {
        counts.failed++;
        if (t.state === 'cancelled') cancelledCount++;
      }
      if (t.state === 'downloading') {
        totalSpeed += (t.display_speed || t.speed || 0);
        totalConns += (t.active_conns || 0);
      }
    }

    renderMiniDashboard({
      totalSpeed,
      activeTasks,
      totalCount: counts.all,
      completedCount: counts.completed,
      cancelledCount,
    });

    if ($('global-speed')) $('global-speed').textContent = fmtSpeed(totalSpeed);
    if ($('global-conn-stat')) {
      $('global-conn-stat').textContent = activeTasks > 0
        ? `${activeTasks} 个任务 · ${totalConns} 条连接`
        : '空闲 · 0 连接';
    }

    for (const [k, v] of Object.entries(counts)) {
      const el = document.querySelector(`[data-filter-count="${k}"]`);
      if (el) el.textContent = String(v);
    }

    const badge = $('nav-active-badge');
    if (badge) {
      badge.textContent = String(activeTasks);
      badge.classList.toggle('hidden', activeTasks === 0);
    }

    const listEl = $('task-list');
    if (!listEl) return;

    const filtered = state.taskOrder
      .map((id) => state.tasks.get(id))
      .filter((t) => {
        if (!t) return false;
        switch (state.taskFilter) {
          case 'active': return t.state === 'downloading' || t.state === 'queued' || t.state === 'cancelling';
          case 'paused': return t.state === 'paused';
          case 'completed': return t.state === 'completed';
          case 'failed': return t.state === 'failed' || t.state === 'cancelled';
          default: return true;
        }
      })
      .reverse();

    if (!filtered.length) {
      listEl.innerHTML = `<div class="empty-state card">${svgIcon('download', 'empty-ico')}<div>暂无匹配的下载任务</div></div>`;
      return;
    }

    // 二维分组：Level 1 网盘 -> Level 2 批次（GroupID / GroupName）
    const panBuckets = new Map();
    for (const t of filtered) {
      const kind = PAN_META[t.pan_kind] ? t.pan_kind : 'quark';
      if (!panBuckets.has(kind)) panBuckets.set(kind, new Map());
      const groups = panBuckets.get(kind);
      const gid = t.group_id || `single:${t.id}`;
      if (!groups.has(gid)) {
        groups.set(gid, {
          id: gid,
          name: t.group_name || t.name,
          tasks: [],
        });
      }
      groups.get(gid).tasks.push(t);
    }

    const sortedPans = [...panBuckets.keys()].sort((a, b) => PAN_ORDER.indexOf(a) - PAN_ORDER.indexOf(b));
    listEl.innerHTML = sortedPans.map((kind) => {
      const groupsMap = panBuckets.get(kind);
      const groups = [...groupsMap.values()];
      const allPanTasks = groups.flatMap((g) => g.tasks);
      const panSpeed = allPanTasks.reduce((s, t) => s + (t.state === 'downloading' ? (t.display_speed || t.speed || 0) : 0), 0);
      const panDone = allPanTasks.filter((t) => t.state === 'completed').length;
      const panCollapsed = state.collapsedPans.has(kind);

      const batchesHTML = groups.map((g) => {
        const gKey = `${kind}:${g.id}`;
        const gCollapsed = state.collapsedGroups.has(gKey);
        const gDone = g.tasks.filter((t) => t.state === 'completed').length;
        const gSpeed = g.tasks.reduce((s, t) => s + (t.state === 'downloading' ? (t.display_speed || t.speed || 0) : 0), 0);
        const hasActive = g.tasks.some((t) => t.state === 'downloading' || t.state === 'queued');
        const hasPaused = g.tasks.some((t) => t.state === 'paused' || t.state === 'failed');
        const taskIdsCSV = g.tasks.map((t) => t.id).join(',');

        return `
          <div class="batch-group ${gCollapsed ? 'is-collapsed' : ''}" data-batch-key="${esc(gKey)}">
            <div class="batch-group-header" data-toggle-batch="${esc(gKey)}">
              <div class="group-header-left">
                ${svgIcon('chevron-down', 'group-chevron')}
                ${svgIcon('folder', 'file-ico is-dir')}
                <span class="batch-name" title="${esc(g.name)}">${esc(g.name)}</span>
                <span class="batch-stats">${gDone}/${g.tasks.length} 完成</span>
              </div>
              <div class="group-header-right">
                ${gSpeed > 0 ? `<span class="batch-speed">${fmtSpeed(gSpeed)}</span>` : ''}
                ${hasActive ? `<button type="button" class="icon-btn" data-batch-act="pause" data-ids="${esc(taskIdsCSV)}" title="暂停此批次">${svgIcon('pause')}</button>` : ''}
                ${hasPaused ? `<button type="button" class="icon-btn" data-batch-act="resume" data-ids="${esc(taskIdsCSV)}" title="恢复此批次">${svgIcon('play')}</button>` : ''}
              </div>
            </div>
            <div class="batch-group-body">
              ${g.tasks.map(renderTaskRow).join('')}
            </div>
          </div>
        `;
      }).join('');

      return `
        <div class="pan-group ${panCollapsed ? 'is-collapsed' : ''}" data-pan-group="${kind}">
          <div class="pan-group-header" data-toggle-pan="${kind}">
            <div class="group-header-left">
              ${svgIcon('chevron-down', 'group-chevron')}
              ${panBadgeHTML(kind)}
              <span class="batch-stats">${groups.length} 个批次 · ${panDone}/${allPanTasks.length} 已完成</span>
            </div>
            <div class="group-header-right">
              ${panSpeed > 0 ? `<span class="batch-speed">${fmtSpeed(panSpeed)}</span>` : ''}
            </div>
          </div>
          <div class="pan-group-body">${batchesHTML}</div>
        </div>
      `;
    }).join('');
  }

  function renderTaskRow(t) {
    const pct = t.total > 0 ? Math.min(100, (t.done / t.total) * 100) : (t.state === 'completed' ? 100 : 0);
    const stateMeta = {
      queued: ['排队中', 'badge-muted'],
      downloading: [t.phase === 'verifying' ? '校验中…' : '下载中', 'badge-info'],
      paused: ['已暂停', 'badge-warn'],
      completed: ['已完成', 'badge-ok'],
      failed: ['失败', 'badge-err'],
      cancelling: ['取消中…', 'badge-warn'],
      cancelled: ['已取消', 'badge-muted'],
    }[t.state] || [t.state, 'badge-muted'];

    const srcLabel = { own: '网盘', share_free: '免转存', share_saved: '转存' }[t.source] || '下载';
    const lanes = (Array.isArray(t.lanes) && t.lanes.length === 64)
      ? t.lanes
      : Array.from({ length: 64 }, (_, i) => (t.state === 'completed' ? 100 : ((i + 1) * 100 / 64 <= pct ? 100 : 0)));

    const laneHTML = lanes.map((v) => {
      if (v >= 100) {
        return `<div class="lane-cell ${t.state === 'completed' ? 'done-complete' : 'done'}"></div>`;
      }
      if (v > 0) {
        const op = Math.max(0.25, v / 100).toFixed(2);
        return `<div class="lane-cell partial" style="opacity:${op}"></div>`;
      }
      return '<div class="lane-cell"></div>';
    }).join('');

    const canPlay = !!(state.platform && state.platform.vlc_available) && isVideoName(t.name) && (t.state === 'downloading' || t.state === 'paused' || t.state === 'completed');
    const canReveal = !!(state.platform && state.platform.can_reveal);
    const speedDisplay = t.state === 'downloading' ? fmtSpeed(t.display_speed || t.speed) : '-';

    return `
      <div class="task-card" data-task-id="${esc(t.id)}">
        <div class="task-top">
          <div class="task-title-wrap">
            ${fileIconHTML({ name: t.name, is_dir: false })}
            <span class="task-name" title="${esc(t.dest)}">${esc(t.name)}</span>
            <span class="badge ${stateMeta[1]}">${stateMeta[0]}</span>
            <span class="badge badge-muted">${srcLabel}</span>
          </div>
          <div class="task-actions">
            ${t.state === 'downloading' || t.state === 'queued'
              ? `<button type="button" class="icon-btn" data-task-act="pause" data-id="${esc(t.id)}" title="暂停">${svgIcon('pause')}</button>`
              : ''}
            ${t.state === 'paused' || t.state === 'failed'
              ? `<button type="button" class="icon-btn" data-task-act="resume" data-id="${esc(t.id)}" title="恢复">${svgIcon('play')}</button>`
              : ''}
            ${canPlay
              ? `<button type="button" class="btn btn-xs btn-play" data-task-act="play" data-id="${esc(t.id)}" title="拉起本机 VLC 边下边播">${svgIcon('play')}<span>边下边播</span></button>`
              : ''}
            ${canReveal && t.state !== 'cancelled'
              ? `<button type="button" class="icon-btn" data-task-act="reveal" data-id="${esc(t.id)}" title="${state.platform && state.platform.os === 'windows' ? '在资源管理器中定位' : '在访达/目录中定位'}">${svgIcon('folder')}</button>`
              : ''}
            ${t.state === 'downloading' || t.state === 'queued' || t.state === 'paused'
              ? `<button type="button" class="icon-btn" data-task-act="cancel" data-id="${esc(t.id)}" title="取消任务">${svgIcon('close')}</button>`
              : `<button type="button" class="icon-btn" data-task-act="remove" data-id="${esc(t.id)}" title="移除记录">${svgIcon('trash')}</button>`}
          </div>
        </div>

        <div class="lane-strip" title="64 段分片连接车道进度">${laneHTML}</div>

        <div class="task-meta">
          <div class="task-meta-left">
            <span>${fmtBytes(t.done)} / ${t.total > 0 ? fmtBytes(t.total) : '未知'} (${pct.toFixed(1)}%)</span>
            <span class="task-speed">${speedDisplay}</span>
            <span>连接 ${t.active_conns || 0}/${t.workers || 0}</span>
          </div>
          <div class="task-meta-right">
            ${t.error ? `<span class="${t.state === 'failed' ? 'task-err' : 'muted'}">${esc(t.error)}</span>` : ''}
          </div>
        </div>
      </div>
    `;
  }

  async function runTaskAction(act, id) {
    try {
      if (act === 'pause') await api('POST', `/api/v1/tasks/${id}/pause`);
      else if (act === 'resume') await api('POST', `/api/v1/tasks/${id}/resume`);
      else if (act === 'cancel') {
        await api('POST', `/api/v1/tasks/${id}/cancel`);
        notify('任务已取消并清理临时残留', 'warn');
      } else if (act === 'remove') {
        await api('DELETE', `/api/v1/tasks/${id}`);
      } else if (act === 'delete_file') {
        if (!window.confirm('确定移除任务并同时删除本地已下载文件吗？')) return;
        await api('DELETE', `/api/v1/tasks/${id}?delete_file=true`);
        notify('已移除任务并删除本地文件', 'warn');
      } else if (act === 'reveal') {
        await api('POST', `/api/v1/tasks/${id}/reveal`);
      } else if (act === 'play') {
        await api('POST', `/api/v1/tasks/${id}/play`);
        notify('已优先加速头部并拉起播放器', 'ok');
      }
    } catch (err) {
      notify(err.message, 'err');
    }
  }

  // ---------------- 导出直链弹窗 ----------------

  async function openExportModal(source) {
    state.exportCtx.source = source;
    state.exportCtx.format = 'plain';
    state.exportCtx.redact = false;
    $('export-redact').checked = false;
    document.querySelectorAll('#export-format-bar .seg-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.fmt === 'plain');
    });
    $('export-output').value = '正在获取直链…';
    openModal('modal-export');
    await fetchExportContent();
  }

  async function fetchExportContent() {
    try {
      let res;
      if (state.exportCtx.source === 'share') {
        const chosen = state.share.items.filter((it) => state.share.selected.has(it.fid));
        res = await api('POST', '/api/v1/share/export', {
          ref: state.share.ref,
          stoken: state.share.stoken,
          entries: chosen,
          format: state.exportCtx.format,
          redact_cookie: state.exportCtx.redact,
        });
      } else {
        const chosen = state.drive.items.filter((it) => state.drive.selected.has(it.fid));
        res = await api('POST', '/api/v1/drive/export', {
          kind: state.drive.kind,
          drive_type: state.drive.kind === 'aliyun' ? state.drive.aliyunDriveType : '',
          entries: chosen,
          format: state.exportCtx.format,
          redact_cookie: state.exportCtx.redact,
        });
      }
      $('export-output').value = res.content || '（未能获取到直链）';
    } catch (err) {
      $('export-output').value = '导出失败：' + err.message;
    }
  }

  // ---------------- 收藏夹、解析历史与下载历史模态框 ----------------

  async function refreshLibrary() {
    try {
      const [favs, hist] = await Promise.all([
        api('GET', '/api/v1/favorites'),
        api('GET', '/api/v1/history'),
      ]);
      state.favorites = favs.items || [];
      state.shareHistory = hist.shares || [];
      state.dlHistory = hist.downloads || [];
      renderLibrary();
    } catch (err) {
      notify('刷新收藏与历史失败：' + err.message, 'err');
    }
  }

  function validityBadge(v) {
    if (v === 1) return '<span class="badge badge-ok">有效</span>';
    if (v === 2) return '<span class="badge badge-err">已失效</span>';
    return '<span class="badge badge-muted">未检测</span>';
  }

  function renderLibrary() {
    const favCountPill = $('fav-count-pill');
    if (favCountPill) {
      favCountPill.textContent = String(state.favorites.length);
      favCountPill.classList.toggle('hidden', state.favorites.length === 0);
    }

    const favBox = $('favorites-list');
    if (favBox) {
      if (!state.favorites.length) {
        favBox.innerHTML = '<div class="empty-cell">暂无收藏条目</div>';
      } else {
        favBox.innerHTML = state.favorites.map((f, idx) => `
          <div class="list-row">
            <div class="list-row-main">
              <div class="list-row-title">
                ${panBadgeHTML(f.pan_kind || 'quark')}
                ${svgIcon(f.is_file ? 'file' : 'link')}
                <span>${esc(f.name || f.share_id)}</span>
                ${validityBadge(f.validity)}
              </div>
              <div class="list-row-sub">
                <span>ID: ${esc(f.share_id)}</span>
                ${f.passcode ? `<span>提取码: ${esc(f.passcode)}</span>` : ''}
                <span>${esc(f.time || '')}</span>
              </div>
            </div>
            <div class="list-row-actions">
              <button type="button" class="btn btn-xs btn-secondary" data-fav-act="open" data-idx="${idx}">解析打开</button>
              <button type="button" class="btn btn-xs btn-ghost" data-fav-act="rename" data-idx="${idx}">重命名</button>
              <button type="button" class="btn btn-xs btn-danger" data-fav-act="delete" data-idx="${idx}">删除</button>
            </div>
          </div>
        `).join('');
      }
    }

    const shBox = $('share-history-list');
    if (shBox) {
      if (!state.shareHistory.length) {
        shBox.innerHTML = '<div class="empty-cell">暂无解析历史</div>';
      } else {
        shBox.innerHTML = state.shareHistory.map((h, idx) => `
          <div class="list-row">
            <div class="list-row-main">
              <div class="list-row-title">
                ${panBadgeHTML(h.pan_kind || 'quark')}
                ${svgIcon(h.pinned ? 'pin' : 'history')}
                <span>${esc(h.name || h.pwd_id)}</span>
                ${validityBadge(h.validity)}
              </div>
              <div class="list-row-sub">
                <span>ID: ${esc(h.pwd_id)}</span>
                ${h.passcode ? `<span>提取码: ${esc(h.passcode)}</span>` : ''}
                <span>${esc(h.time || '')}</span>
              </div>
            </div>
            <div class="list-row-actions">
              <button type="button" class="btn btn-xs btn-secondary" data-sh-act="open" data-idx="${idx}">重新解析</button>
              <button type="button" class="btn btn-xs btn-ghost" data-sh-act="pin" data-idx="${idx}">${h.pinned ? '取消置顶' : '置顶'}</button>
              <button type="button" class="btn btn-xs btn-danger" data-sh-act="delete" data-idx="${idx}">删除</button>
            </div>
          </div>
        `).join('');
      }
    }

    const dlBox = $('dl-history-list');
    if (dlBox) {
      if (!state.dlHistory.length) {
        dlBox.innerHTML = '<div class="empty-cell">暂无下载历史</div>';
      } else {
        dlBox.innerHTML = state.dlHistory.map((r, idx) => `
          <div class="list-row">
            <div class="list-row-main">
              <div class="list-row-title">
                ${fileIconHTML({ name: r.name, is_dir: false })}
                <span>${esc(r.name)}</span>
                <span class="badge ${r.status === '完成' ? 'badge-ok' : 'badge-err'}">${esc(r.status)}</span>
              </div>
              <div class="list-row-sub">
                <span>${fmtBytes(r.size)}</span>
                <span>${esc(r.time)}</span>
                <span>${esc(r.path)}</span>
              </div>
            </div>
            ${state.platform && state.platform.can_reveal
              ? `<div class="list-row-actions"><button type="button" class="btn btn-xs btn-ghost" data-dlh-act="reveal" data-idx="${idx}">${svgIcon('folder')}<span>定位</span></button></div>`
              : ''}
          </div>
        `).join('');
      }
    }
  }

  // ---------------- 设置与脱敏日志（四网盘独立并发滑块） ----------------

  function applySettingsToUI(s) {
    if (!s) return;
    if ($('set-outdir')) $('set-outdir').value = s.out_dir || '';
    if ($('set-concurrent')) $('set-concurrent').value = s.concurrent_tasks || 3;
    setTierUI(
      s.speed_tier || 0,
      s.threads_quark || s.threads || 256,
      s.threads_uc || 256,
      s.threads_aliyun || 64,
      s.threads_xunlei || 16
    );
    if ($('set-autoclean')) $('set-autoclean').checked = !!s.auto_clean;
    if ($('set-strictverify')) $('set-strictverify').checked = !!s.strict_verify;
    if ($('set-proxy')) $('set-proxy').checked = !!s.use_system_proxy;
    if ($('set-clipboard-auto')) {
      $('set-clipboard-auto').checked = s.clipboard_auto_parse !== false;
    }
    const closeAct = ['ask', 'minimize_to_tray', 'exit'].includes(s.on_close_action) ? s.on_close_action : 'ask';
    document.querySelectorAll('#close-action-picker .close-act-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.closeAct === closeAct);
    });
    requestAnimationFrame(() => syncSlidingThumb('close-action-picker', '.seg-thumb', '.close-act-btn.active'));
    applyTheme(s.theme || 'system');
  }

  function setSliderVal(sliderId, labelId, min, max, val) {
    const el = $(sliderId);
    if (!el) return;
    el.min = String(min);
    el.max = String(max);
    const v = Math.min(max, Math.max(min, Number(val || el.value || min)));
    el.value = String(v);
    if ($(labelId)) $(labelId).textContent = String(v);
  }

  function setTierUI(tier, qVal, uVal, aVal, xVal) {
    const caps = [512, 1024, 3000];
    const t = [0, 1, 2].includes(Number(tier)) ? Number(tier) : 0;
    const cap = caps[t] || 512;
    const picker = $('tier-picker');
    if (picker) picker.setAttribute('data-active-tier', String(t));
    document.querySelectorAll('.tier-btn').forEach((b) => {
      b.classList.toggle('active', Number(b.dataset.tier) === t);
    });
    setSliderVal('set-threads-quark', 'set-threads-quark-label', 16, cap, qVal);
    setSliderVal('set-threads-uc', 'set-threads-uc-label', 16, Math.min(cap, 512), uVal);
    setSliderVal('set-threads-aliyun', 'set-threads-aliyun-label', 4, 64, aVal);
    setSliderVal('set-threads-xunlei', 'set-threads-xunlei-label', 2, 16, xVal);
    requestAnimationFrame(() => syncSlidingThumb('tier-picker', '.tier-thumb', '.tier-btn.active'));
  }

  async function refreshLogs() {
    try {
      const data = await api('GET', '/api/v1/logs');
      state.logs = data.entries || [];
      renderLogs();
    } catch (_) {}
  }

  function renderLogs() {
    const box = $('log-console');
    if (!box) return;
    const lvl = $('log-level-filter').value;
    const kw = ($('log-search').value || '').trim().toLowerCase();
    const lines = state.logs.filter((e) => {
      if (lvl !== 'ALL' && e.level !== lvl) return false;
      if (kw && !(e.message || '').toLowerCase().includes(kw)) return false;
      return true;
    });
    box.innerHTML = lines.map((e) => {
      const t = (e.time || '').replace('T', ' ').slice(0, 19);
      return `<div class="log-line ${esc(e.level)}">${esc(t)} [${esc(e.level)}] ${esc(e.message)}</div>`;
    }).join('');
    box.scrollTop = box.scrollHeight;
  }

  // ---------------- 模态框控制 ----------------

  function openModal(id) {
    hideContextMenu();
    $(id)?.classList.remove('hidden');
  }
  function closeModal(id) {
    $(id)?.classList.add('hidden');
    if (id === 'modal-qr') stopQRPoll();
  }

  // ---------------- 全局事件绑定 ----------------

  function bindEvents() {
    // 迷你窗口按钮与顶部拖拽
    $('btn-mini-close')?.addEventListener('click', () => {
      if (!postDesktopAction('hide-mini')) {
        window.location.href = '/';
      }
    });
    $('btn-mini-open-main')?.addEventListener('click', () => {
      if (!postDesktopAction('open-main')) {
        window.location.href = '/';
      }
    });
    document.querySelector('.mini-topbar')?.addEventListener('mousedown', (e) => {
      if (e.button !== 0 || e.target.closest('button')) return;
      postDesktopAction('drag-mini');
    });

    // 桌面无边框标题栏按钮、原生拖拽与双击最大化
    $('desktop-titlebar')?.addEventListener('mousedown', (e) => {
      if (e.button !== 0 || e.target.closest('.titlebar-controls')) return;
      if (e.detail >= 2) return;
      postDesktopAction('drag-main');
    });
    $('desktop-titlebar')?.addEventListener('dblclick', (e) => {
      if (e.target.closest('.titlebar-controls')) return;
      postDesktopAction('maximize');
    });
    $('desktop-titlebar')?.addEventListener('click', (e) => {
      const btn = e.target.closest('[data-win-act]');
      if (!btn) return;
      const act = btn.dataset.winAct;
      if (act === 'maximize') {
        state.maximized = !state.maximized;
        const useEl = $('tb-max-ico')?.querySelector('use');
        if (useEl) useEl.setAttribute('href', state.maximized ? '#icon-restore' : '#icon-maximize');
      }
      postDesktopAction(act);
    });
    document.addEventListener('visibilitychange', () => {
      if (!document.hidden && !isMiniView) syncLatestClipboardShare();
    });

    // 全局点击关闭右键菜单、Escape 关闭弹窗/菜单
    document.addEventListener('click', (e) => {
      if (!e.target.closest('#ctx-menu')) hideContextMenu();
    });
    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape') {
        hideContextMenu();
        document.querySelectorAll('.modal-backdrop:not(.hidden)').forEach((m) => closeModal(m.id));
      }
    });
    window.addEventListener('resize', () => {
      hideContextMenu();
      syncAllSliders();
    });

    // 侧边导航 + 点击波纹
    $('nav-list').addEventListener('click', (e) => {
      const btn = e.target.closest('.nav-item');
      if (!btn) return;
      spawnNavRipple(btn, e);
      switchView(btn.dataset.view);
    });
    $('sidebar-account').addEventListener('click', () => switchView('accounts'));

    // 外观主题切换（View Transition 圆形扩散 + 持久化）
    $('theme-switch').addEventListener('click', async (e) => {
      const btn = e.target.closest('.theme-btn');
      if (!btn) return;
      const theme = btn.dataset.themeOpt;
      switchThemeWithTransition(theme, e);
      if (state.settings) {
        state.settings.theme = theme;
        try {
          await api('PUT', '/api/v1/settings', state.settings);
          const names = { light: '浅色', dark: '深色', system: '跟随系统' };
          notify(`外观已切换为${names[theme] || theme}模式`, 'ok');
        } catch (_) {}
      }
    });

    // 窗口与后台设置即时保存（剪贴板自动解析 + 关闭主窗口行为）
    $('set-clipboard-auto')?.addEventListener('change', async (e) => {
      if (!state.settings) return;
      state.settings.clipboard_auto_parse = !!e.target.checked;
      try {
        const res = await api('PUT', '/api/v1/settings', state.settings);
        state.settings = res.settings;
        notify(state.settings.clipboard_auto_parse ? '已开启剪贴板自动解析' : '已关闭剪贴板自动解析', 'ok');
      } catch (err) {
        notify('保存设置失败：' + err.message, 'err');
      }
    });
    $('close-action-picker')?.addEventListener('click', async (e) => {
      const btn = e.target.closest('.close-act-btn');
      if (!btn) return;
      const act = btn.dataset.closeAct;
      document.querySelectorAll('#close-action-picker .close-act-btn').forEach((b) => {
        b.classList.toggle('active', b === btn);
      });
      requestAnimationFrame(() => syncSlidingThumb('close-action-picker', '.seg-thumb', '.close-act-btn.active'));
      if (state.settings) {
        state.settings.on_close_action = act;
        try {
          const res = await api('PUT', '/api/v1/settings', state.settings);
          state.settings = res.settings;
          const trayLabel = (state.platform && state.platform.os === 'windows') ? '系统托盘' : '状态栏';
          const labels = { ask: '每次询问', minimize_to_tray: `最小化到${trayLabel}`, exit: '直接退出' };
          notify(`关闭按钮行为已设为：${labels[act] || act}`, 'ok');
        } catch (err) {
          notify('保存设置失败：' + err.message, 'err');
        }
      }
    });

    // 下载页：分享链接 ↔ 我的网盘
    $('download-mode-switch').addEventListener('click', (e) => {
      const btn = e.target.closest('.seg-btn');
      if (!btn) return;
      const tab = btn.dataset.dlTab;
      document.querySelectorAll('#download-mode-switch .seg-btn').forEach((b) => b.classList.toggle('active', b === btn));
      $('subpanel-share').classList.toggle('active', tab === 'share');
      $('subpanel-drive').classList.toggle('active', tab === 'drive');
      requestAnimationFrame(() => syncSlidingThumb('download-mode-switch', '.seg-thumb', '.seg-btn.active'));
      if (tab === 'drive' && state.drive.items.length === 0) {
        loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
      }
    });

    // 收藏夹 / 解析历史 / 下载历史弹窗入口
    $('btn-open-favorites').addEventListener('click', () => {
      refreshLibrary();
      openModal('modal-favorites');
    });
    $('btn-open-share-history').addEventListener('click', () => {
      refreshLibrary();
      openModal('modal-share-history');
    });
    $('btn-open-dl-history').addEventListener('click', () => {
      refreshLibrary();
      openModal('modal-dl-history');
    });

    // 分享解析与二维码识图
    $('btn-parse-share').addEventListener('click', () => parseShare());
    $('share-url-input').addEventListener('keydown', (e) => { if (e.key === 'Enter') parseShare(); });
    $('share-pwd-input').addEventListener('keydown', (e) => { if (e.key === 'Enter') parseShare(); });
    $('btn-qr-file').addEventListener('click', () => $('qr-image-input').click());
    $('qr-image-input').addEventListener('change', (e) => {
      const file = e.target.files?.[0];
      if (file) decodeQRImageBlob(file);
      e.target.value = '';
    });

    // 拖拽二维码图片
    const dz = $('share-dropzone');
    dz.addEventListener('dragover', (e) => { e.preventDefault(); dz.classList.add('drag-over'); });
    dz.addEventListener('dragleave', () => dz.classList.remove('drag-over'));
    dz.addEventListener('drop', (e) => {
      e.preventDefault();
      dz.classList.remove('drag-over');
      const file = e.dataTransfer?.files?.[0];
      if (file && file.type.startsWith('image/')) decodeQRImageBlob(file);
    });

    // Cmd+V 粘贴二维码截图
    document.addEventListener('paste', (e) => {
      if (!$('view-download')?.classList.contains('active')) return;
      const items = e.clipboardData?.items || [];
      for (const it of items) {
        if (it.type && it.type.startsWith('image/')) {
          const blob = it.getAsFile();
          if (blob) {
            e.preventDefault();
            decodeQRImageBlob(blob);
            return;
          }
        }
      }
    });

    // 分享目录面包屑、返回上级、筛选、收藏、下载与导出
    $('btn-share-up').addEventListener('click', () => {
      if (state.share.path.length <= 1) return;
      const idx = state.share.path.length - 2;
      const target = state.share.path[idx];
      openShareDir(target.fid, target.name, idx);
    });
    $('share-breadcrumbs').addEventListener('click', (e) => {
      const btn = e.target.closest('[data-share-crumb]');
      if (!btn) return;
      const idx = Number(btn.dataset.shareCrumb);
      const target = state.share.path[idx];
      if (target) openShareDir(target.fid, target.name, idx);
    });
    $('share-search').addEventListener('input', renderShareTable);
    $('share-check-all').addEventListener('change', (e) => {
      state.share.selected.clear();
      if (e.target.checked) state.share.items.forEach((it) => state.share.selected.add(it.fid));
      renderShareTable();
    });
    $('btn-share-dl-auto').addEventListener('click', () => downloadShareSelected('auto'));
    $('btn-share-dl-free').addEventListener('click', () => downloadShareSelected('transfer_free'));
    $('btn-share-dl-save').addEventListener('click', () => downloadShareSelected('save'));
    $('btn-share-export').addEventListener('click', () => openExportModal('share'));
    $('btn-share-fav-link').addEventListener('click', async () => {
      if (!state.share.ref) return;
      try {
        const res = await api('POST', '/api/v1/favorites', {
          pan_kind: state.share.ref.kind || 'quark',
          share_id: state.share.ref.share_id,
          passcode: state.share.ref.passcode || '',
          start_fid: state.share.ref.start_fid || '0',
          url: state.share.ref.raw_url || $('share-url-input').value.trim(),
          name: state.share.items[0]?.name || state.share.ref.share_id,
          is_file: false,
        });
        notify(res.added ? '已收藏该分享链接' : '该链接已在收藏夹中', 'ok');
        refreshLibrary();
      } catch (err) { notify('收藏失败：' + err.message, 'err'); }
    });
    $('btn-share-fav-file').addEventListener('click', favoriteShareSelected);

    // 我的网盘：四网盘自由切换 + 阿里云盘资源库/备份盘切换
    $('drive-pan-bar').addEventListener('click', (e) => {
      const btn = e.target.closest('.pan-chip');
      if (!btn || !btn.dataset.pan) return;
      const nextKind = btn.dataset.pan;
      if (!PAN_META[nextKind]) return;
      state.drive.kind = nextKind;
      state.drive.path = [{ fid: '0', name: '全部文件' }];
      state.drive.items = [];
      state.drive.selected.clear();
      loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
    });
    $('aliyun-drive-switch').addEventListener('click', (e) => {
      const btn = e.target.closest('[data-drive-type]');
      if (!btn) return;
      state.drive.aliyunDriveType = btn.dataset.driveType;
      loadDriveDir('0', [{ fid: '0', name: state.drive.aliyunDriveType === 'backup' ? '备份盘根目录' : '资源库根目录' }]);
    });
    $('btn-drive-up').addEventListener('click', () => {
      if (state.drive.path.length <= 1) return;
      const next = state.drive.path.slice(0, state.drive.path.length - 1);
      loadDriveDir(next[next.length - 1].fid, next);
    });
    $('drive-breadcrumbs').addEventListener('click', (e) => {
      const btn = e.target.closest('[data-drive-crumb]');
      if (!btn) return;
      const idx = Number(btn.dataset.driveCrumb);
      const next = state.drive.path.slice(0, idx + 1);
      loadDriveDir(next[next.length - 1].fid, next);
    });
    $('drive-search').addEventListener('input', renderDriveTable);
    $('btn-drive-refresh').addEventListener('click', () => {
      const cur = state.drive.path[state.drive.path.length - 1];
      loadDriveDir(cur ? cur.fid : '0');
    });
    $('drive-check-all').addEventListener('change', (e) => {
      state.drive.selected.clear();
      if (e.target.checked) state.drive.items.forEach((it) => state.drive.selected.add(it.fid));
      renderDriveTable();
    });
    $('btn-drive-download').addEventListener('click', downloadDriveSelected);
    $('btn-drive-export').addEventListener('click', () => openExportModal('drive'));

    // 文件表格通用点击（文件夹进入 + Shift 连选 + 双击进入文件夹 + 右键菜单）
    function handleTableClick(e, scope) {
      const tr = e.target.closest('tr[data-fid]');
      if (!tr) return;
      const fid = tr.dataset.fid;
      const isDir = tr.dataset.dir === '1';
      const idx = Number(tr.dataset.idx);
      const model = scope === 'share' ? state.share : state.drive;

      if (e.target.dataset.enterDir === '1' && isDir) {
        if (scope === 'share') openShareDir(fid, tr.dataset.name);
        else loadDriveDir(fid, [...state.drive.path, { fid, name: tr.dataset.name }]);
        return;
      }

      const q = ($(scope === 'share' ? 'share-search' : 'drive-search').value || '').trim().toLowerCase();
      const visible = model.items.filter((it) => !q || (it.name || '').toLowerCase().includes(q));
      if (e.shiftKey && model.lastClickIdx >= 0) {
        const [a, b] = [Math.min(model.lastClickIdx, idx), Math.max(model.lastClickIdx, idx)];
        for (let i = a; i <= b; i++) {
          if (visible[i]) model.selected.add(visible[i].fid);
        }
      } else {
        if (model.selected.has(fid)) model.selected.delete(fid);
        else model.selected.add(fid);
      }
      model.lastClickIdx = idx;
      if (scope === 'share') renderShareTable();
      else renderDriveTable();
    }

    function handleTableDblClick(e, scope) {
      const tr = e.target.closest('tr[data-fid]');
      if (!tr || tr.dataset.dir !== '1') return;
      if (scope === 'share') openShareDir(tr.dataset.fid, tr.dataset.name);
      else loadDriveDir(tr.dataset.fid, [...state.drive.path, { fid: tr.dataset.fid, name: tr.dataset.name }]);
    }

    function handleTableContextMenu(e, scope) {
      const tr = e.target.closest('tr[data-fid]');
      if (!tr) return;
      e.preventDefault();
      const fid = tr.dataset.fid;
      const model = scope === 'share' ? state.share : state.drive;
      if (!model.selected.has(fid)) {
        model.selected.clear();
        model.selected.add(fid);
        model.lastClickIdx = Number(tr.dataset.idx);
        if (scope === 'share') renderShareTable();
        else renderDriveTable();
      }

      if (scope === 'share') {
        const kind = state.share.ref?.kind || 'quark';
        const supportsFree = state.share.capabilities ? !!state.share.capabilities.transfer_free : (kind !== 'xunlei');
        showContextMenu(e.clientX, e.clientY, [
          { icon: 'download', label: '下载', onClick: () => downloadShareSelected('auto') },
          {
            icon: 'link',
            label: '免转存下载',
            disabled: !supportsFree,
            title: kind === 'xunlei' ? '迅雷云盘官方协议不支持免转存直取' : '',
            onClick: () => downloadShareSelected('transfer_free'),
          },
          { icon: 'folder', label: '转存下载', onClick: () => downloadShareSelected('save') },
          { sep: true },
          { icon: 'star', label: '收藏', onClick: favoriteShareSelected },
          { icon: 'copy', label: '导出直链', onClick: () => openExportModal('share') },
        ]);
      } else {
        showContextMenu(e.clientX, e.clientY, [
          { icon: 'download', label: '下载选中', onClick: downloadDriveSelected },
          { icon: 'copy', label: '导出直链', onClick: () => openExportModal('drive') },
        ]);
      }
    }

    $('share-file-tbody').addEventListener('click', (e) => handleTableClick(e, 'share'));
    $('share-file-tbody').addEventListener('dblclick', (e) => handleTableDblClick(e, 'share'));
    $('share-file-tbody').addEventListener('contextmenu', (e) => handleTableContextMenu(e, 'share'));

    $('drive-file-tbody').addEventListener('click', (e) => handleTableClick(e, 'drive'));
    $('drive-file-tbody').addEventListener('dblclick', (e) => handleTableDblClick(e, 'drive'));
    $('drive-file-tbody').addEventListener('contextmenu', (e) => handleTableContextMenu(e, 'drive'));

    // 任务筛选、折叠与操作（含右键菜单）
    $('task-filter-bar').addEventListener('click', (e) => {
      const btn = e.target.closest('.tab-btn');
      if (!btn) return;
      state.taskFilter = btn.dataset.taskFilter;
      document.querySelectorAll('#task-filter-bar .tab-btn').forEach((b) => b.classList.toggle('active', b === btn));
      requestAnimationFrame(() => syncSlidingThumb('task-filter-bar', '.tab-underline', '.tab-btn.active'));
      renderTasks();
    });
    $('btn-tasks-pause-all').addEventListener('click', () => api('POST', '/api/v1/tasks/pause-all').then(() => notify('已暂停全部任务')));
    $('btn-tasks-resume-all').addEventListener('click', () => api('POST', '/api/v1/tasks/resume-all').then(() => notify('已恢复全部任务', 'ok')));
    $('btn-tasks-clear-done').addEventListener('click', () => api('POST', '/api/v1/tasks/clear-completed').then((r) => { notify(`已清空 ${r.removed || 0} 条已完成记录`); refreshTasks(); }));
    $('btn-open-outdir').addEventListener('click', () => api('POST', '/api/v1/system/open-outdir').catch((e) => notify(e.message, 'err')));

    $('task-list').addEventListener('click', async (e) => {
      const batchActBtn = e.target.closest('[data-batch-act]');
      if (batchActBtn) {
        e.stopPropagation();
        const act = batchActBtn.dataset.batchAct;
        const ids = (batchActBtn.dataset.ids || '').split(',').filter(Boolean);
        await Promise.all(ids.map((id) => api('POST', `/api/v1/tasks/${id}/${act}`).catch(() => {})));
        notify(act === 'pause' ? '已暂停该批次任务' : '已恢复该批次任务', 'ok');
        return;
      }
      const togglePan = e.target.closest('[data-toggle-pan]');
      if (togglePan) {
        const k = togglePan.dataset.togglePan;
        if (state.collapsedPans.has(k)) state.collapsedPans.delete(k);
        else state.collapsedPans.add(k);
        renderTasks();
        return;
      }
      const toggleBatch = e.target.closest('[data-toggle-batch]');
      if (toggleBatch) {
        const bk = toggleBatch.dataset.toggleBatch;
        if (state.collapsedGroups.has(bk)) state.collapsedGroups.delete(bk);
        else state.collapsedGroups.add(bk);
        renderTasks();
        return;
      }
      const btn = e.target.closest('[data-task-act]');
      if (!btn) return;
      await runTaskAction(btn.dataset.taskAct, btn.dataset.id);
    });

    $('task-list').addEventListener('contextmenu', (e) => {
      const card = e.target.closest('.task-card[data-task-id]');
      if (!card) return;
      const t = state.tasks.get(card.dataset.taskId);
      if (!t) return;
      e.preventDefault();
      const canPlay = !!(state.platform && state.platform.vlc_available) && isVideoName(t.name) && (t.state === 'downloading' || t.state === 'paused' || t.state === 'completed');
      const canReveal = !!(state.platform && state.platform.can_reveal) && t.state !== 'cancelled';
      const items = [];
      if (t.state === 'downloading' || t.state === 'queued') {
        items.push({ icon: 'pause', label: '暂停任务', onClick: () => runTaskAction('pause', t.id) });
      }
      if (t.state === 'paused' || t.state === 'failed') {
        items.push({ icon: 'play', label: '恢复任务', onClick: () => runTaskAction('resume', t.id) });
      }
      if (canPlay) {
        items.push({ icon: 'play', label: '边下边播 (VLC)', onClick: () => runTaskAction('play', t.id) });
      }
      if (canReveal) {
        items.push({ icon: 'folder', label: '打开文件所在目录', onClick: () => runTaskAction('reveal', t.id) });
      }
      if (items.length) items.push({ sep: true });
      if (t.state === 'downloading' || t.state === 'queued' || t.state === 'paused') {
        items.push({ icon: 'close', label: '取消任务', danger: true, onClick: () => runTaskAction('cancel', t.id) });
      } else {
        items.push({ icon: 'trash', label: '移除记录', onClick: () => runTaskAction('remove', t.id) });
        items.push({ icon: 'trash', label: '移除并删除本地文件', danger: true, onClick: () => runTaskAction('delete_file', t.id) });
      }
      showContextMenu(e.clientX, e.clientY, items);
    });

    // 收藏夹、解析历史、下载历史弹窗内操作
    $('btn-probe-favorites').addEventListener('click', async () => {
      island.showStage('正在批量检测四网盘收藏有效性…');
      try {
        await api('POST', '/api/v1/favorites/probe');
        await refreshLibrary();
        notify('收藏有效性检测完成', 'ok');
      } catch (err) { notify('检测失败：' + err.message, 'err'); }
    });
    $('btn-clear-share-history').addEventListener('click', () => api('DELETE', '/api/v1/history?type=shares').then(() => { refreshLibrary(); notify('已清空解析历史'); }));
    $('btn-clear-dl-history').addEventListener('click', () => api('DELETE', '/api/v1/history?type=downloads').then(() => { refreshLibrary(); notify('已清空下载历史'); }));

    $('favorites-list').addEventListener('click', async (e) => {
      const btn = e.target.closest('[data-fav-act]');
      if (!btn) return;
      const entry = state.favorites[Number(btn.dataset.idx)];
      if (!entry) return;
      const act = btn.dataset.favAct;
      if (act === 'open') {
        const u = entry.url || buildShareURL(entry.pan_kind, entry.share_id);
        $('share-url-input').value = u;
        $('share-pwd-input').value = entry.passcode || '';
        closeModal('modal-favorites');
        switchView('download');
        document.querySelector('[data-dl-tab="share"]').click();
        parseShare(u, entry.passcode || '');
      } else if (act === 'rename') {
        const name = window.prompt('输入新名称：', entry.name || '');
        if (name && name.trim()) {
          await api('PATCH', '/api/v1/favorites', { entry, new_name: name.trim() });
          refreshLibrary();
        }
      } else if (act === 'delete') {
        await api('DELETE', '/api/v1/favorites', { entry });
        refreshLibrary();
      }
    });

    $('share-history-list').addEventListener('click', async (e) => {
      const btn = e.target.closest('[data-sh-act]');
      if (!btn) return;
      const h = state.shareHistory[Number(btn.dataset.idx)];
      if (!h) return;
      const act = btn.dataset.shAct;
      if (act === 'open') {
        const u = buildShareURL(h.pan_kind, h.pwd_id);
        $('share-url-input').value = u;
        $('share-pwd-input').value = h.passcode || '';
        closeModal('modal-share-history');
        switchView('download');
        document.querySelector('[data-dl-tab="share"]').click();
        parseShare(u, h.passcode || '');
      } else if (act === 'pin') {
        await api('PATCH', '/api/v1/history', { pan_kind: h.pan_kind, pwd_id: h.pwd_id, pinned: !h.pinned });
        refreshLibrary();
      } else if (act === 'delete') {
        await api('DELETE', `/api/v1/history?type=share_one&kind=${encodeURIComponent(h.pan_kind)}&pwd_id=${encodeURIComponent(h.pwd_id)}`);
        refreshLibrary();
      }
    });

    $('dl-history-list').addEventListener('click', async (e) => {
      const btn = e.target.closest('[data-dlh-act="reveal"]');
      if (!btn) return;
      const r = state.dlHistory[Number(btn.dataset.idx)];
      if (r && r.path) {
        api('POST', '/api/v1/system/reveal', { path: r.path }).catch((err) => notify(err.message, 'err'));
      }
    });

    // 登录页：四网盘 Tab 切换、总览卡跳转与各登录入口
    $('account-pan-tabs').addEventListener('click', (e) => {
      const btn = e.target.closest('[data-acc-pan]');
      if (btn) selectAccountTab(btn.dataset.accPan);
    });
    $('pan-overview-grid').addEventListener('click', (e) => {
      const card = e.target.closest('[data-jump-pan]');
      if (card) selectAccountTab(card.dataset.jumpPan);
    });

    $('btn-open-qr-login').addEventListener('click', () => startQRLogin(state.accountTab));
    $('btn-qr-refresh').addEventListener('click', () => startQRLogin(state.qr.kind));
    $('btn-open-cookie-login').addEventListener('click', () => openManualCredentialModal(state.accountTab));
    $('btn-copy-snippet').addEventListener('click', async () => {
      try {
        await navigator.clipboard.writeText($('modal-cookie-snippet').textContent || '');
        notify('控制台命令已复制', 'ok');
      } catch (_) { notify('复制失败，请手动复制', 'warn'); }
    });

    $('btn-submit-cookie').addEventListener('click', async () => {
      const kind = state.accountTab;
      const raw = $('cookie-input').value.trim();
      const remark = $('cookie-remark').value.trim();
      if (!raw) { notify('请先粘贴登录凭据', 'warn'); return; }
      try {
        const res = await api('POST', '/api/v1/accounts/cookie', { kind, cookie: raw, credential: raw, remark });
        let msg = `${panName(kind)}账号「${res.account?.nick || res.account?.key}」已加密保存`;
        if (res.short_lived) msg += '（短期 token，建议扫码获取长效刷新令牌）';
        notify(msg, 'ok');
        closeModal('modal-cookie');
        await refreshAccounts(kind);
        if (state.drive.kind === kind) loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
      } catch (err) { notify('导入失败：' + err.message, 'err'); }
    });

    // 迅雷短信登录
    $('btn-open-xl-sms').addEventListener('click', () => {
      resetXunleiSMSModal();
      openModal('modal-xunlei-sms');
    });
    $('btn-xl-sms-fallback-token').addEventListener('click', () => {
      closeModal('modal-xunlei-sms');
      openManualCredentialModal('xunlei');
    });
    $('btn-xl-sms-send').addEventListener('click', async () => {
      const mobile = $('xl-sms-mobile').value.trim();
      if (!mobile) { notify('请输入 11 位手机号', 'warn'); return; }
      $('xl-sms-verify-alert').classList.add('hidden');
      try {
        const res = await api('POST', '/api/v1/accounts/xunlei/sms/send', { mobile });
        state.xlSMS.sessionId = res.session_id;
        startSMSCountdown(60);
        notify('短信验证码已发送，请查收手机短信', 'ok');
      } catch (err) {
        if (err.data && err.data.verification_required) {
          $('xl-sms-verify-msg').textContent = err.message;
          $('xl-sms-verify-alert').classList.remove('hidden');
        } else {
          notify('发送失败：' + err.message, 'err');
        }
      }
    });
    $('btn-xl-sms-verify').addEventListener('click', async () => {
      const code = $('xl-sms-code').value.trim();
      const remark = $('xl-sms-remark').value.trim();
      if (!state.xlSMS.sessionId) { notify('请先发送短信验证码', 'warn'); return; }
      if (!code) { notify('请输入短信验证码', 'warn'); return; }
      $('xl-sms-verify-alert').classList.add('hidden');
      try {
        const res = await api('POST', '/api/v1/accounts/xunlei/sms/verify', {
          session_id: state.xlSMS.sessionId,
          code,
          remark,
        });
        state.xlSMS.sessionId = '';
        notify(`迅雷云盘登录成功：${res.account?.nick || res.account?.key}`, 'ok');
        closeModal('modal-xunlei-sms');
        await refreshAccounts('xunlei');
        if (state.drive.kind === 'xunlei') loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
      } catch (err) {
        if (err.data && err.data.verification_required) {
          $('xl-sms-verify-msg').textContent = err.message;
          $('xl-sms-verify-alert').classList.remove('hidden');
        } else {
          notify('验证失败：' + err.message, 'err');
        }
      }
    });

    // 迅雷账号密码登录
    $('btn-open-xl-pwd').addEventListener('click', () => {
      $('xl-pwd-verify-alert').classList.add('hidden');
      $('xl-pwd-pass').value = '';
      $('xl-pwd-remark').value = '';
      openModal('modal-xunlei-pwd');
    });
    $('btn-xl-pwd-fallback-token').addEventListener('click', () => {
      closeModal('modal-xunlei-pwd');
      openManualCredentialModal('xunlei');
    });
    $('btn-xl-pwd-submit').addEventListener('click', async () => {
      const username = $('xl-pwd-user').value.trim();
      const password = $('xl-pwd-pass').value;
      const remark = $('xl-pwd-remark').value.trim();
      if (!username || !password) { notify('请输入迅雷账号和密码', 'warn'); return; }
      $('xl-pwd-verify-alert').classList.add('hidden');
      try {
        const res = await api('POST', '/api/v1/accounts/xunlei/password', { username, password, remark });
        $('xl-pwd-pass').value = '';
        notify(`迅雷云盘登录成功：${res.account?.nick || res.account?.key}`, 'ok');
        closeModal('modal-xunlei-pwd');
        await refreshAccounts('xunlei');
        if (state.drive.kind === 'xunlei') loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
      } catch (err) {
        if (err.data && err.data.verification_required) {
          $('xl-pwd-verify-msg').textContent = err.message;
          $('xl-pwd-verify-alert').classList.remove('hidden');
        } else {
          notify('登录失败：' + err.message, 'err');
        }
      }
    });

    $('btn-validate-primary').addEventListener('click', async () => {
      const kind = state.accountTab;
      island.showStage(`正在校验${panName(kind)}登录态…`);
      try {
        const res = await api('POST', '/api/v1/accounts/validate', { kind });
        notify(res.ok ? `${panName(kind)}登录态有效：${res.nick || ''}` : `${panName(kind)}登录态失效：${res.error || ''}`, res.ok ? 'ok' : 'err');
        refreshAccounts(kind);
      } catch (err) { notify(err.message, 'err'); }
    });

    $('active-pan-account-list').addEventListener('click', async (e) => {
      const btn = e.target.closest('[data-acc-act]');
      if (!btn) return;
      const act = btn.dataset.accAct;
      const kind = btn.dataset.kind || state.accountTab;
      const key = btn.dataset.key;
      try {
        if (act === 'switch') {
          await api('POST', '/api/v1/accounts/switch', { kind, key });
          notify(`已切换${panName(kind)}主账号`, 'ok');
          await refreshAccounts(kind);
          if (state.drive.kind === kind) loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
        } else if (act === 'remark') {
          const r = window.prompt('输入账号备注（留空恢复昵称）：', btn.dataset.remark || '');
          if (r !== null) {
            await api('PATCH', '/api/v1/accounts/remark', { kind, key, remark: r.trim() });
            refreshAccounts(kind);
          }
        } else if (act === 'export') {
          const res = await api('POST', '/api/v1/accounts/export', { kind, key });
          await navigator.clipboard.writeText(res.credential || res.cookie || '');
          notify(`${panName(kind)}凭据已复制到剪贴板`, 'ok');
        } else if (act === 'delete') {
          if (window.confirm(`确定删除${panName(kind)}账号 ${key} 吗？`)) {
            await api('DELETE', `/api/v1/accounts?kind=${encodeURIComponent(kind)}&key=${encodeURIComponent(key)}`);
            notify('账号已删除', 'warn');
            refreshAccounts(kind);
          }
        }
      } catch (err) { notify(err.message, 'err'); }
    });

    // 设置与日志（四网盘独立并发滑块）
    $('tier-picker').addEventListener('click', (e) => {
      const btn = e.target.closest('.tier-btn');
      if (btn) {
        setTierUI(
          Number(btn.dataset.tier),
          $('set-threads-quark').value,
          $('set-threads-uc').value,
          $('set-threads-aliyun').value,
          $('set-threads-xunlei').value
        );
      }
    });
    for (const [sliderId, labelId] of [
      ['set-threads-quark', 'set-threads-quark-label'],
      ['set-threads-uc', 'set-threads-uc-label'],
      ['set-threads-aliyun', 'set-threads-aliyun-label'],
      ['set-threads-xunlei', 'set-threads-xunlei-label'],
    ]) {
      $(sliderId).addEventListener('input', (e) => {
        $(labelId).textContent = e.target.value;
      });
    }
    $('btn-settings-open-dir').addEventListener('click', () => {
      api('POST', '/api/v1/system/open-outdir').catch((e) => notify(e.message, 'err'));
    });
    $('btn-save-settings').addEventListener('click', async () => {
      const activeTierBtn = document.querySelector('.tier-btn.active');
      const payload = {
        ...(state.settings || {}),
        out_dir: $('set-outdir').value.trim(),
        concurrent_tasks: Number($('set-concurrent').value) || 3,
        speed_tier: activeTierBtn ? Number(activeTierBtn.dataset.tier) : 0,
        threads: Number($('set-threads-quark').value) || 256,
        threads_quark: Number($('set-threads-quark').value) || 256,
        threads_uc: Number($('set-threads-uc').value) || 256,
        threads_aliyun: Number($('set-threads-aliyun').value) || 64,
        threads_xunlei: Number($('set-threads-xunlei').value) || 16,
        auto_clean: $('set-autoclean').checked,
        strict_verify: $('set-strictverify').checked,
        use_system_proxy: $('set-proxy').checked,
        clipboard_auto_parse: $('set-clipboard-auto') ? $('set-clipboard-auto').checked : true,
        on_close_action: document.querySelector('#close-action-picker .close-act-btn.active')?.dataset.closeAct || (state.settings?.on_close_action || 'ask'),
      };
      try {
        const res = await api('PUT', '/api/v1/settings', payload);
        state.settings = res.settings;
        applySettingsToUI(state.settings);
        notify('设置已保存并立即生效', 'ok');
      } catch (err) { notify('保存失败：' + err.message, 'err'); }
    });

    $('log-level-filter').addEventListener('change', renderLogs);
    $('log-search').addEventListener('input', renderLogs);
    $('btn-copy-logs').addEventListener('click', async () => {
      const txt = state.logs.map((e) => `${e.time} [${e.level}] ${e.message}`).join('\n');
      try {
        await navigator.clipboard.writeText(txt);
        notify('脱敏日志已复制', 'ok');
      } catch (_) { notify('复制失败', 'err'); }
    });
    $('btn-clear-logs').addEventListener('click', async () => {
      await api('DELETE', '/api/v1/logs');
      state.logs = [];
      renderLogs();
      notify('日志已清空');
    });

    // 导出弹窗格式切换与复制
    $('export-format-bar').addEventListener('click', (e) => {
      const btn = e.target.closest('.seg-btn');
      if (!btn) return;
      state.exportCtx.format = btn.dataset.fmt;
      document.querySelectorAll('#export-format-bar .seg-btn').forEach((b) => b.classList.toggle('active', b === btn));
      fetchExportContent();
    });
    $('export-redact').addEventListener('change', (e) => {
      state.exportCtx.redact = e.target.checked;
      fetchExportContent();
    });
    $('btn-copy-export').addEventListener('click', async () => {
      try {
        await navigator.clipboard.writeText($('export-output').value);
        notify('已复制到剪贴板', 'ok');
      } catch (_) { notify('复制失败，请手动全选复制', 'warn'); }
    });

    // 通用关闭模态框
    document.querySelectorAll('[data-close-modal]').forEach((b) => {
      b.addEventListener('click', () => closeModal(b.dataset.closeModal));
    });
    document.querySelectorAll('.modal-backdrop').forEach((bd) => {
      bd.addEventListener('click', (e) => { if (e.target === bd) closeModal(bd.id); });
    });
  }

  document.addEventListener('DOMContentLoaded', () => {
    initShellMode();
    island.init();
    bindEvents();
    bootstrap();
    connectSSE();
  });
})();
