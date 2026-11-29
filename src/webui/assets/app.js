/* GeZi-Web —— 零依赖原生 ES6 前端交互引擎 */
(function () {
  'use strict';

  const state = {
    version: '',
    platform: { vlc_available: false, can_reveal: false },
    settings: null,
    pans: [],
    accounts: [],
    primaryAccount: null,
    space: { total: 0, used: 0 },

    // 分享浏览状态
    share: {
      ref: null,
      stoken: '',
      path: [], // [{ fid, name }]
      items: [],
      selected: new Set(),
      lastClickIdx: -1,
    },

    // 我的网盘浏览状态
    drive: {
      kind: 'quark',
      path: [{ fid: '0', name: '全部文件' }],
      items: [],
      selected: new Set(),
      lastClickIdx: -1,
    },

    // 任务状态
    tasks: new Map(), // id -> TaskRecord
    taskOrder: [],
    taskFilter: 'all',

    // 收藏与历史
    favorites: [],
    shareHistory: [],
    dlHistory: [],

    // 日志
    logs: [],

    // QR 登录轮询
    qr: { sessionId: '', timer: null },

    // 导出弹窗上下文
    exportCtx: { source: '', format: 'plain', redact: false },
  };

  const $ = (id) => document.getElementById(id);
  const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ));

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

  function toast(msg, kind = 'info') {
    const stack = $('toast-stack');
    const el = document.createElement('div');
    el.className = `toast ${kind}`;
    el.textContent = msg;
    stack.appendChild(el);
    setTimeout(() => el.remove(), 3600);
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
      throw new Error(data.error || `请求失败 (HTTP ${resp.status})`);
    }
    return data;
  }

  // ---------------- 主题与导航 ----------------

  function applyTheme(theme) {
    const val = ['system', 'light', 'dark'].includes(theme) ? theme : 'system';
    document.documentElement.setAttribute('data-theme', val);
    document.querySelectorAll('.theme-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.themeOpt === val);
    });
  }

  function switchView(name) {
    document.querySelectorAll('.nav-item').forEach((b) => b.classList.toggle('active', b.dataset.view === name));
    document.querySelectorAll('.view').forEach((v) => v.classList.toggle('active', v.id === 'view-' + name));
    if (name === 'library') refreshLibrary();
    if (name === 'accounts') refreshAccounts();
    if (name === 'settings') refreshLogs();
  }

  // ---------------- 首屏加载与 SSE 实时事件 ----------------

  function applyPlatformCapabilities() {
    const canReveal = !!(state.platform && state.platform.can_reveal);
    $('btn-open-outdir')?.classList.toggle('hidden', !canReveal);
    $('btn-settings-open-dir')?.classList.toggle('hidden', !canReveal);
  }

  async function bootstrap() {
    try {
      const data = await api('GET', '/api/v1/bootstrap');
      state.version = data.version || '';
      state.platform = data.platform || state.platform;
      state.settings = data.settings;
      state.pans = data.pans || [];
      $('app-version').textContent = state.version ? `v${state.version}` : 'GeZi-Web';

      applyPlatformCapabilities();
      applySettingsToUI(state.settings);
      renderReservedPans();
      updateAccountState(data.accounts || [], data.primary_account, data.space);
      setAllTasks(data.tasks || []);
      state.favorites = data.favorites || [];
      state.shareHistory = data.share_history || [];
      state.dlHistory = data.download_history || [];
      renderLibrary();

      if (data.primary_account && !data.primary_account.credential_unreadable) {
        loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
      }
      refreshLogs();
    } catch (err) {
      toast('初始化失败：' + err.message, 'err');
    }
  }

  let sseRetryMs = 1000;
  function connectSSE() {
    const pill = $('sse-status');
    const es = new EventSource('/api/v1/events');

    es.onopen = () => {
      sseRetryMs = 1000;
      pill.textContent = '● 已连接';
      pill.classList.remove('disconnected');
    };
    es.onerror = () => {
      pill.textContent = '● 重连中…';
      pill.classList.add('disconnected');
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
        if ($('view-settings').classList.contains('active')) renderLogs();
      } catch (_) {}
    });
    es.addEventListener('auth_expired', (ev) => {
      try {
        const d = JSON.parse(ev.data);
        toast(d.message || '账号登录态已失效，请前往账号管理重新扫码或更新 Cookie', 'warn');
        refreshAccounts();
      } catch (_) {}
    });
  }

  // ---------------- 账号管理与扫码登录 ----------------

  function updateAccountState(accounts, primary, space) {
    state.accounts = accounts || [];
    state.primaryAccount = primary || null;
    if (space) state.space = space;

    const dot = $('nav-account-dot');
    const av = $('sidebar-avatar');
    const nameEl = $('sidebar-account-name');
    const subEl = $('sidebar-account-space');

    if (primary && !primary.credential_unreadable) {
      dot.classList.add('online');
      const disp = primary.remark || primary.nick || primary.key;
      nameEl.textContent = disp;
      if (primary.avatar_url) {
        av.innerHTML = `<img src="${esc(primary.avatar_url)}" alt="">`;
      } else {
        av.textContent = (disp || 'Q').slice(0, 1).toUpperCase();
      }
      if (state.space.total > 0) {
        const pct = Math.min(100, Math.round((state.space.used / state.space.total) * 100));
        const txt = `${fmtBytes(state.space.used)} / ${fmtBytes(state.space.total)}`;
        subEl.textContent = txt;
        $('drive-space-text').textContent = txt;
        $('drive-space-fill').style.width = pct + '%';
        $('account-space-badge').textContent = `已用 ${txt} (${pct}%)`;
      } else {
        subEl.textContent = '夸克网盘已登录';
        $('account-space-badge').textContent = '已登录';
      }
    } else {
      dot.classList.remove('online');
      av.textContent = '?';
      nameEl.textContent = primary ? '凭据无法解密' : '未登录夸克';
      subEl.textContent = '点击扫码或导入 Cookie';
      $('account-space-badge').textContent = '未登录';
    }
    renderAccounts();
  }

  async function refreshAccounts() {
    try {
      const data = await api('GET', '/api/v1/accounts?kind=quark');
      updateAccountState(data.accounts, data.primary, data.space);
    } catch (err) {
      toast('加载账号失败：' + err.message, 'err');
    }
  }

  function renderAccounts() {
    const box = $('quark-account-list');
    if (!state.accounts.length) {
      box.innerHTML = '<div class="empty-cell">暂无已保存夸克账号，点击右上角「夸克 App 扫码登录」或「粘贴 Cookie 登录」</div>';
      return;
    }
    box.innerHTML = state.accounts.map((a) => {
      const title = a.remark || a.nick || a.key;
      const avatar = a.avatar_url
        ? `<img src="${esc(a.avatar_url)}" alt="">`
        : esc((title || 'Q').slice(0, 1).toUpperCase());
      return `
        <div class="account-card ${a.is_primary ? 'primary' : ''}">
          <div class="account-card-head">
            <div class="avatar-circle">${avatar}</div>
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
            ${a.is_primary ? '' : `<button class="btn btn-sm btn-secondary" data-acc-act="switch" data-key="${esc(a.key)}">设为主账号</button>`}
            <button class="btn btn-sm btn-ghost" data-acc-act="remark" data-key="${esc(a.key)}" data-remark="${esc(a.remark || '')}">改备注</button>
            <button class="btn btn-sm btn-ghost" data-acc-act="export" data-key="${esc(a.key)}">导出 Cookie</button>
            <button class="btn btn-sm btn-danger" data-acc-act="delete" data-key="${esc(a.key)}">删除</button>
          </div>
        </div>
      `;
    }).join('');
  }

  function renderReservedPans() {
    const box = $('reserved-pan-grid');
    const others = state.pans.filter((p) => p.kind !== 'quark');
    box.innerHTML = others.map((p) => `
      <div class="reserved-card">
        <div class="list-row-title">
          <span>${esc(p.name)}</span>
          <span class="badge badge-muted">预算 ${p.default_budget} 路</span>
        </div>
        <div class="muted">${esc(p.credential_hint || '')}</div>
        <div class="muted">${esc(p.capabilities?.note || '协议适配层后续接入')}</div>
      </div>
    `).join('');
  }

  async function startQRLogin() {
    stopQRPoll();
    openModal('modal-qr');
    $('qr-svg-box').textContent = '正在申请夸克登录二维码…';
    setQRStatus('请使用手机夸克 App 扫一扫', '');
    try {
      const res = await api('POST', '/api/v1/accounts/qr/start', {});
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
    try {
      const res = await api('GET', '/api/v1/accounts/qr/poll?session_id=' + encodeURIComponent(state.qr.sessionId));
      if (res.stage === 'waiting_scan') {
        setQRStatus('请使用手机夸克 App 扫一扫', '');
      } else if (res.stage === 'scanned_wait_confirm') {
        setQRStatus('已扫码，请在手机端点击「确认登录」', 'scanned');
      } else if (res.stage === 'expired') {
        setQRStatus('二维码已过期，请点击下方刷新', 'expired');
        stopQRPoll();
      } else if (res.stage === 'got_ticket' && res.logged_in) {
        setQRStatus(`登录成功！欢迎 ${res.account?.nick || ''}`, 'success');
        stopQRPoll();
        toast('夸克扫码登录成功', 'ok');
        await refreshAccounts();
        loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
        setTimeout(() => closeModal('modal-qr'), 900);
      } else if (res.error) {
        setQRStatus(res.error, 'expired');
        stopQRPoll();
      }
    } catch (_) {}
  }

  function setQRStatus(text, cls) {
    const el = $('qr-status-text');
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

  // ---------------- 分享链接解析与多选浏览 ----------------

  async function parseShare(rawText, passcode) {
    const input = (rawText ?? $('share-url-input').value).trim();
    const pwd = (passcode ?? $('share-pwd-input').value).trim();
    if (!input) {
      toast('请先粘贴分享链接或分享文案', 'warn');
      return;
    }
    $('share-status-hint').textContent = '正在解析分享链接…';
    try {
      const res = await api('POST', '/api/v1/share/parse', { text: input, passcode: pwd });
      state.share.ref = res.ref;
      state.share.stoken = res.stoken;
      state.share.path = [{ fid: res.ref.start_fid || '0', name: '分享根目录' }];
      state.share.items = res.items || [];
      state.share.selected.clear();
      state.share.lastClickIdx = -1;
      if (res.ref.passcode) $('share-pwd-input').value = res.ref.passcode;
      $('share-status-hint').textContent = `解析成功 · 共 ${state.share.items.length} 项`;
      $('btn-share-fav-link').disabled = false;
      renderShareTable();
    } catch (err) {
      $('share-status-hint').textContent = '';
      toast('解析失败：' + err.message, 'err');
    }
  }

  async function openShareDir(fid, name, crumbIdx) {
    if (!state.share.ref) return;
    $('share-status-hint').textContent = '正在加载子目录…';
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
      state.share.items = res.items || [];
      state.share.selected.clear();
      state.share.lastClickIdx = -1;
      $('share-status-hint').textContent = `当前目录 ${state.share.items.length} 项`;
      renderShareTable();
    } catch (err) {
      toast('读取目录失败：' + err.message, 'err');
    }
  }

  function renderShareTable() {
    const bc = $('share-breadcrumbs');
    if (!state.share.ref) {
      bc.innerHTML = '<span class="muted">请先解析一条分享链接</span>';
    } else {
      bc.innerHTML = state.share.path.map((p, idx) => {
        const isLast = idx === state.share.path.length - 1;
        return `${idx > 0 ? '<span class="crumb-sep">/</span>' : ''}<button class="crumb ${isLast ? 'active' : ''}" data-share-crumb="${idx}">${esc(p.name)}</button>`;
      }).join('');
    }
    const q = ($('share-search').value || '').trim().toLowerCase();
    const visible = state.share.items.filter((it) => !q || (it.name || '').toLowerCase().includes(q));
    renderFileRows($('share-file-tbody'), visible, state.share.selected, 'share');
    updateShareActionBar();
  }

  function updateShareActionBar() {
    const chosen = state.share.items.filter((it) => state.share.selected.has(it.fid));
    const hasSel = chosen.length > 0;
    const totalSize = chosen.reduce((acc, it) => acc + (it.is_dir ? 0 : (it.size || 0)), 0);
    const dirCount = chosen.filter((it) => it.is_dir).length;
    $('share-selected-summary').textContent = hasSel
      ? `已选 ${chosen.length} 项${dirCount ? `（含 ${dirCount} 个文件夹）` : ''} · 文件大小 ${fmtBytes(totalSize)}`
      : '未选择文件（按住 Shift 点击可连选）';
    $('btn-share-dl-auto').disabled = !hasSel;
    $('btn-share-dl-free').disabled = !hasSel;
    $('btn-share-dl-save').disabled = !hasSel;
    $('btn-share-export').disabled = !hasSel;
    $('btn-share-fav-file').disabled = !hasSel;
  }

  async function downloadShareSelected(mode) {
    const chosen = state.share.items.filter((it) => state.share.selected.has(it.fid));
    if (!chosen.length || !state.share.ref) return;
    try {
      const res = await api('POST', '/api/v1/share/download', {
        ref: state.share.ref,
        stoken: state.share.stoken,
        entries: chosen,
        mode,
      });
      toast(`已加入 ${res.count || 0} 个下载任务`, 'ok');
      switchView('tasks');
    } catch (err) {
      toast('创建下载任务失败：' + err.message, 'err');
    }
  }

  // ---------------- 二维码图片识别（原生 BarcodeDetector + Canvas 多轮增强） ----------------

  async function decodeQRImageBlob(blob) {
    if (!('BarcodeDetector' in window)) {
      toast('当前浏览器不支持原生 BarcodeDetector 二维码识图，请使用 Chrome/Edge 或直接粘贴分享链接', 'warn');
      return;
    }
    try {
      const detector = new window.BarcodeDetector({ formats: ['qr_code'] });
      const bmp = await createImageBitmap(blob);

      // 多轮尝试：原图 -> 2x 放大 -> 对比度增强 -> 中心区域裁剪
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
        toast('未能从图片中识别出二维码，请确保二维码清晰完整', 'warn');
        return;
      }
      $('share-url-input').value = decoded;
      toast('二维码识别成功，正在自动解析…', 'ok');
      parseShare(decoded, '');
    } catch (err) {
      toast('二维码识图失败：' + err.message, 'err');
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

  // ---------------- 我的网盘浏览与下载 ----------------

  async function loadDriveDir(parentFid, newPath) {
    try {
      const res = await api('GET', `/api/v1/drive/list?kind=${encodeURIComponent(state.drive.kind)}&parent_id=${encodeURIComponent(parentFid)}`);
      if (newPath) state.drive.path = newPath;
      state.drive.items = res.items || [];
      state.drive.selected.clear();
      state.drive.lastClickIdx = -1;
      if (res.space) updateAccountState(state.accounts, state.primaryAccount, res.space);
      renderDriveTable();
    } catch (err) {
      $('drive-file-tbody').innerHTML = `<tr><td colspan="4" class="empty-cell">${esc(err.message)}</td></tr>`;
    }
  }

  function renderDriveTable() {
    const bc = $('drive-breadcrumbs');
    bc.innerHTML = state.drive.path.map((p, idx) => {
      const isLast = idx === state.drive.path.length - 1;
      return `${idx > 0 ? '<span class="crumb-sep">/</span>' : ''}<button class="crumb ${isLast ? 'active' : ''}" data-drive-crumb="${idx}">${esc(p.name)}</button>`;
    }).join('');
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
      : '未选择文件（按住 Shift 点击可连选）';
    $('btn-drive-download').disabled = !hasSel;
    $('btn-drive-export').disabled = !hasSel;
  }

  function renderFileRows(tbody, items, selectedSet, scope) {
    if (!items.length) {
      tbody.innerHTML = '<tr><td colspan="4" class="empty-cell">当前目录为空</td></tr>';
      return;
    }
    tbody.innerHTML = items.map((it, idx) => {
      const sel = selectedSet.has(it.fid);
      const icon = it.is_dir ? '📁' : (isVideoName(it.name) ? '🎬' : '📄');
      return `
        <tr class="${sel ? 'selected' : ''}" data-scope="${scope}" data-idx="${idx}" data-fid="${esc(it.fid)}" data-dir="${it.is_dir ? '1' : '0'}" data-name="${esc(it.name)}">
          <td class="col-check"><input type="checkbox" ${sel ? 'checked' : ''} data-row-check="1"></td>
          <td>
            <div class="file-name-cell">
              <span>${icon}</span>
              <span class="${it.is_dir ? 'file-dir-link' : ''}" data-enter-dir="${it.is_dir ? '1' : '0'}">${esc(it.name)}</span>
            </div>
          </td>
          <td class="col-size">${it.is_dir ? '-' : fmtBytes(it.size)}</td>
          <td class="col-type"><span class="badge badge-muted">${it.is_dir ? '文件夹' : '文件'}</span></td>
        </tr>
      `;
    }).join('');
  }

  // ---------------- 任务管理与 64 段连接车道条 ----------------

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

  function renderTasks() {
    let totalSpeed = 0;
    let totalConns = 0;
    let activeTasks = 0;

    for (const id of state.taskOrder) {
      const t = state.tasks.get(id);
      if (!t) continue;
      if (t.state === 'downloading' || t.state === 'queued') {
        activeTasks++;
      }
      if (t.state === 'downloading') {
        totalSpeed += (t.display_speed || t.speed || 0);
        totalConns += (t.active_conns || 0);
      }
    }

    $('global-speed').textContent = fmtSpeed(totalSpeed);
    $('global-conn-stat').textContent = activeTasks > 0
      ? `${activeTasks} 个任务 · ${totalConns} 条活跃连接`
      : '空闲 · 0 连接';

    const badge = $('nav-active-badge');
    badge.textContent = String(activeTasks);
    badge.classList.toggle('hidden', activeTasks === 0);

    const listEl = $('task-list');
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
      .reverse(); // 新任务置顶

    if (!filtered.length) {
      listEl.innerHTML = '<div class="empty-state card">暂无匹配的传输任务</div>';
      return;
    }

    listEl.innerHTML = filtered.map(renderTaskCard).join('');
  }

  function renderTaskCard(t) {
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
    const playTitle = '拉起本机 VLC 边下边播';
    const speedDisplay = t.state === 'downloading' ? fmtSpeed(t.display_speed || t.speed) : '-';

    return `
      <div class="card task-card" data-task-id="${esc(t.id)}">
        <div class="task-top">
          <div class="task-title-wrap">
            <span class="badge ${stateMeta[1]}">${stateMeta[0]}</span>
            <span class="badge badge-muted">${srcLabel}</span>
            <span class="task-name" title="${esc(t.dest)}">${esc(t.name)}</span>
          </div>
          <div class="task-actions">
            ${t.state === 'downloading' || t.state === 'queued'
              ? `<button class="btn btn-sm btn-ghost" data-task-act="pause" data-id="${esc(t.id)}">暂停</button>`
              : ''}
            ${t.state === 'paused' || t.state === 'failed'
              ? `<button class="btn btn-sm btn-secondary" data-task-act="resume" data-id="${esc(t.id)}">恢复</button>`
              : ''}
            ${canPlay
              ? `<button class="btn btn-sm btn-play" data-task-act="play" data-id="${esc(t.id)}" title="${playTitle}">▶ 边下边播</button>`
              : ''}
            ${canReveal && t.state !== 'cancelled'
              ? `<button class="btn btn-sm btn-ghost" data-task-act="reveal" data-id="${esc(t.id)}">Finder 定位</button>`
              : ''}
            ${t.state === 'downloading' || t.state === 'queued' || t.state === 'paused'
              ? `<button class="btn btn-sm btn-danger" data-task-act="cancel" data-id="${esc(t.id)}">取消</button>`
              : `<button class="btn btn-sm btn-ghost" data-task-act="remove" data-id="${esc(t.id)}">移除</button>`}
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

  // ---------------- 收藏与历史 ----------------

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
      toast('刷新收藏与历史失败：' + err.message, 'err');
    }
  }

  function validityBadge(v) {
    if (v === 1) return '<span class="badge badge-ok">有效</span>';
    if (v === 2) return '<span class="badge badge-err">已失效</span>';
    return '<span class="badge badge-muted">未检测</span>';
  }

  function renderLibrary() {
    // Favorites
    const favBox = $('favorites-list');
    if (!state.favorites.length) {
      favBox.innerHTML = '<div class="empty-cell">暂无收藏条目</div>';
    } else {
      favBox.innerHTML = state.favorites.map((f, idx) => `
        <div class="list-row">
          <div class="list-row-main">
            <div class="list-row-title">
              <span>${f.is_file ? '📄' : '🔗'} ${esc(f.name || f.share_id)}</span>
              ${validityBadge(f.validity)}
            </div>
            <div class="list-row-sub">
              <span>ID: ${esc(f.share_id)}</span>
              ${f.passcode ? `<span>提取码: ${esc(f.passcode)}</span>` : ''}
              <span>${esc(f.time || '')}</span>
            </div>
          </div>
          <div class="list-row-actions">
            <button class="btn btn-sm btn-secondary" data-fav-act="open" data-idx="${idx}">解析打开</button>
            <button class="btn btn-sm btn-ghost" data-fav-act="rename" data-idx="${idx}">重命名</button>
            <button class="btn btn-sm btn-danger" data-fav-act="delete" data-idx="${idx}">删除</button>
          </div>
        </div>
      `).join('');
    }

    // Share History
    const shBox = $('share-history-list');
    if (!state.shareHistory.length) {
      shBox.innerHTML = '<div class="empty-cell">暂无解析历史</div>';
    } else {
      shBox.innerHTML = state.shareHistory.map((h, idx) => `
        <div class="list-row">
          <div class="list-row-main">
            <div class="list-row-title">
              <span>${h.pinned ? '📌' : '🕘'} ${esc(h.name || h.pwd_id)}</span>
              ${validityBadge(h.validity)}
            </div>
            <div class="list-row-sub">
              <span>ID: ${esc(h.pwd_id)}</span>
              ${h.passcode ? `<span>提取码: ${esc(h.passcode)}</span>` : ''}
              <span>${esc(h.time || '')}</span>
            </div>
          </div>
          <div class="list-row-actions">
            <button class="btn btn-sm btn-secondary" data-sh-act="open" data-idx="${idx}">重新解析</button>
            <button class="btn btn-sm btn-ghost" data-sh-act="pin" data-idx="${idx}">${h.pinned ? '取消置顶' : '置顶'}</button>
            <button class="btn btn-sm btn-danger" data-sh-act="delete" data-idx="${idx}">删除</button>
          </div>
        </div>
      `).join('');
    }

    // Download History
    const dlBox = $('dl-history-list');
    if (!state.dlHistory.length) {
      dlBox.innerHTML = '<div class="empty-cell">暂无下载历史</div>';
    } else {
      dlBox.innerHTML = state.dlHistory.map((r, idx) => `
        <div class="list-row">
          <div class="list-row-main">
            <div class="list-row-title">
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
            ? `<div class="list-row-actions"><button class="btn btn-sm btn-ghost" data-dlh-act="reveal" data-idx="${idx}">Finder 定位</button></div>`
            : ''}
        </div>
      `).join('');
    }
  }

  // ---------------- 设置与脱敏日志 ----------------

  function applySettingsToUI(s) {
    if (!s) return;
    $('set-outdir').value = s.out_dir || '';
    $('set-concurrent').value = s.concurrent_tasks || 3;
    setTierUI(s.speed_tier || 0, s.threads_quark || s.threads || 256);
    $('set-autoclean').checked = !!s.auto_clean;
    $('set-strictverify').checked = !!s.strict_verify;
    $('set-proxy').checked = !!s.use_system_proxy;
    applyTheme(s.theme || 'system');
  }

  function setTierUI(tier, threadsVal) {
    const caps = [512, 1024, 3000];
    const cap = caps[tier] || 512;
    document.querySelectorAll('.tier-btn').forEach((b) => {
      b.classList.toggle('active', Number(b.dataset.tier) === Number(tier));
    });
    const slider = $('set-threads-quark');
    slider.max = String(cap);
    const v = Math.min(cap, Math.max(16, Number(threadsVal || slider.value || 256)));
    slider.value = String(v);
    $('set-threads-label').textContent = String(v);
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

  function openModal(id) { $(id).classList.remove('hidden'); }
  function closeModal(id) {
    $(id).classList.add('hidden');
    if (id === 'modal-qr') stopQRPoll();
  }

  // ---------------- 全局事件绑定 ----------------

  function bindEvents() {
    // 侧边导航
    $('nav-list').addEventListener('click', (e) => {
      const btn = e.target.closest('.nav-item');
      if (btn) switchView(btn.dataset.view);
    });
    $('sidebar-account').addEventListener('click', () => switchView('accounts'));

    // 主题快捷切换
    $('theme-switch').addEventListener('click', async (e) => {
      const btn = e.target.closest('.theme-btn');
      if (!btn) return;
      const theme = btn.dataset.themeOpt;
      applyTheme(theme);
      if (state.settings) {
        state.settings.theme = theme;
        try { await api('PUT', '/api/v1/settings', state.settings); } catch (_) {}
      }
    });

    // 下载页：分享 vs 我的网盘
    $('download-mode-switch').addEventListener('click', (e) => {
      const btn = e.target.closest('.seg-btn');
      if (!btn) return;
      const tab = btn.dataset.dlTab;
      document.querySelectorAll('#download-mode-switch .seg-btn').forEach((b) => b.classList.toggle('active', b === btn));
      $('subpanel-share').classList.toggle('active', tab === 'share');
      $('subpanel-drive').classList.toggle('active', tab === 'drive');
      if (tab === 'drive' && state.drive.items.length === 0) {
        loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
      }
    });

    // 分享解析与二维码识图
    $('btn-parse-share').addEventListener('click', () => parseShare());
    $('share-url-input').addEventListener('keydown', (e) => { if (e.key === 'Enter') parseShare(); });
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
      if (!$('view-download').classList.contains('active')) return;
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

    // 分享目录面包屑、筛选、收藏、下载与导出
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
        toast(res.added ? '已收藏该分享链接' : '该链接已在收藏夹中', 'ok');
      } catch (err) { toast('收藏失败：' + err.message, 'err'); }
    });
    $('btn-share-fav-file').addEventListener('click', async () => {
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
        toast(res.added ? `已收藏 ${first.name}` : '该条目已在收藏夹中', 'ok');
      } catch (err) { toast('收藏失败：' + err.message, 'err'); }
    });

    // 我的网盘控制
    $('drive-pan-bar').addEventListener('click', (e) => {
      const btn = e.target.closest('.pan-chip');
      if (!btn) return;
      if (btn.dataset.pan !== 'quark') {
        toast('该网盘协议底座与物理隔离目录已预留，当前版本开放夸克网盘完整链路', 'info');
      }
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
    $('btn-drive-download').addEventListener('click', async () => {
      const chosen = state.drive.items.filter((it) => state.drive.selected.has(it.fid));
      if (!chosen.length) return;
      try {
        const res = await api('POST', '/api/v1/drive/download', { kind: state.drive.kind, entries: chosen });
        toast(`已加入 ${res.count || 0} 个网盘下载任务`, 'ok');
        switchView('tasks');
      } catch (err) { toast('下载入队失败：' + err.message, 'err'); }
    });
    $('btn-drive-export').addEventListener('click', () => openExportModal('drive'));

    // 文件表格通用点击（文件夹进入 + Shift 连选）
    function handleTableClick(e, scope) {
      const tr = e.target.closest('tr[data-fid]');
      if (!tr) return;
      const fid = tr.dataset.fid;
      const isDir = tr.dataset.dir === '1';
      const idx = Number(tr.dataset.idx);
      const model = scope === 'share' ? state.share : state.drive;

      if (e.target.dataset.enterDir === '1' && isDir) {
        if (scope === 'share') {
          openShareDir(fid, tr.dataset.name);
        } else {
          loadDriveDir(fid, [...state.drive.path, { fid, name: tr.dataset.name }]);
        }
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
    $('share-file-tbody').addEventListener('click', (e) => handleTableClick(e, 'share'));
    $('drive-file-tbody').addEventListener('click', (e) => handleTableClick(e, 'drive'));

    // 任务筛选与操作
    $('task-filter-bar').addEventListener('click', (e) => {
      const btn = e.target.closest('.seg-btn');
      if (!btn) return;
      state.taskFilter = btn.dataset.taskFilter;
      document.querySelectorAll('#task-filter-bar .seg-btn').forEach((b) => b.classList.toggle('active', b === btn));
      renderTasks();
    });
    $('btn-tasks-pause-all').addEventListener('click', () => api('POST', '/api/v1/tasks/pause-all').then(() => toast('已暂停全部任务')));
    $('btn-tasks-resume-all').addEventListener('click', () => api('POST', '/api/v1/tasks/resume-all').then(() => toast('已恢复全部任务', 'ok')));
    $('btn-tasks-clear-done').addEventListener('click', () => api('POST', '/api/v1/tasks/clear-completed').then((r) => { toast(`已清空 ${r.removed || 0} 条记录`); refreshTasks(); }));
    $('btn-open-outdir').addEventListener('click', () => api('POST', '/api/v1/system/open-outdir').catch((e) => toast(e.message, 'err')));

    $('task-list').addEventListener('click', async (e) => {
      const btn = e.target.closest('[data-task-act]');
      if (!btn) return;
      const act = btn.dataset.taskAct;
      const id = btn.dataset.id;
      try {
        if (act === 'pause') await api('POST', `/api/v1/tasks/${id}/pause`);
        else if (act === 'resume') await api('POST', `/api/v1/tasks/${id}/resume`);
        else if (act === 'cancel') {
          await api('POST', `/api/v1/tasks/${id}/cancel`);
          toast('任务已取消并清理临时残留', 'warn');
        } else if (act === 'remove') {
          await api('DELETE', `/api/v1/tasks/${id}`);
        } else if (act === 'reveal') {
          await api('POST', `/api/v1/tasks/${id}/reveal`);
        } else if (act === 'play') {
          await api('POST', `/api/v1/tasks/${id}/play`);
          toast('已优先加速头部并拉起播放器', 'ok');
        }
      } catch (err) {
        toast(err.message, 'err');
      }
    });

    // 收藏与历史页
    $('library-tab-bar').addEventListener('click', (e) => {
      const btn = e.target.closest('.seg-btn');
      if (!btn) return;
      const tab = btn.dataset.libTab;
      document.querySelectorAll('#library-tab-bar .seg-btn').forEach((b) => b.classList.toggle('active', b === btn));
      $('subpanel-lib-favorites').classList.toggle('active', tab === 'favorites');
      $('subpanel-lib-shares').classList.toggle('active', tab === 'shares');
      $('subpanel-lib-downloads').classList.toggle('active', tab === 'downloads');
      $('btn-probe-favorites').classList.toggle('hidden', tab !== 'favorites');
      $('btn-clear-share-history').classList.toggle('hidden', tab !== 'shares');
      $('btn-clear-dl-history').classList.toggle('hidden', tab !== 'downloads');
    });
    $('btn-probe-favorites').addEventListener('click', async () => {
      toast('正在批量检测收藏分享有效性…');
      try {
        await api('POST', '/api/v1/favorites/probe');
        await refreshLibrary();
        toast('有效性检测完成', 'ok');
      } catch (err) { toast('检测失败：' + err.message, 'err'); }
    });
    $('btn-clear-share-history').addEventListener('click', () => api('DELETE', '/api/v1/history?type=shares').then(refreshLibrary));
    $('btn-clear-dl-history').addEventListener('click', () => api('DELETE', '/api/v1/history?type=downloads').then(refreshLibrary));

    $('favorites-list').addEventListener('click', async (e) => {
      const btn = e.target.closest('[data-fav-act]');
      if (!btn) return;
      const entry = state.favorites[Number(btn.dataset.idx)];
      if (!entry) return;
      const act = btn.dataset.favAct;
      if (act === 'open') {
        const u = entry.url || `https://pan.quark.cn/s/${entry.share_id}`;
        $('share-url-input').value = u;
        $('share-pwd-input').value = entry.passcode || '';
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
        const u = `https://pan.quark.cn/s/${h.pwd_id}`;
        $('share-url-input').value = u;
        $('share-pwd-input').value = h.passcode || '';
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
        api('POST', '/api/v1/system/reveal', { path: r.path }).catch((err) => toast(err.message, 'err'));
      }
    });

    // 账号页按钮
    $('btn-open-qr-login').addEventListener('click', startQRLogin);
    $('btn-qr-refresh').addEventListener('click', startQRLogin);
    $('btn-open-cookie-login').addEventListener('click', () => {
      $('cookie-input').value = '';
      $('cookie-remark').value = '';
      openModal('modal-cookie');
    });
    $('btn-submit-cookie').addEventListener('click', async () => {
      const raw = $('cookie-input').value.trim();
      const remark = $('cookie-remark').value.trim();
      if (!raw) { toast('请先粘贴 Cookie 内容', 'warn'); return; }
      try {
        const res = await api('POST', '/api/v1/accounts/cookie', { kind: 'quark', cookie: raw, remark });
        toast(`账号「${res.account?.nick || res.account?.key}」已加密保存`, 'ok');
        closeModal('modal-cookie');
        await refreshAccounts();
        loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
      } catch (err) { toast('导入失败：' + err.message, 'err'); }
    });
    $('btn-validate-primary').addEventListener('click', async () => {
      try {
        const res = await api('POST', '/api/v1/accounts/validate', { kind: 'quark' });
        toast(res.ok ? `登录态有效：${res.nick || ''}` : `登录态失效：${res.error || ''}`, res.ok ? 'ok' : 'err');
        refreshAccounts();
      } catch (err) { toast(err.message, 'err'); }
    });
    $('quark-account-list').addEventListener('click', async (e) => {
      const btn = e.target.closest('[data-acc-act]');
      if (!btn) return;
      const act = btn.dataset.accAct;
      const key = btn.dataset.key;
      try {
        if (act === 'switch') {
          await api('POST', '/api/v1/accounts/switch', { kind: 'quark', key });
          toast('已切换主账号', 'ok');
          await refreshAccounts();
          loadDriveDir('0', [{ fid: '0', name: '全部文件' }]);
        } else if (act === 'remark') {
          const r = window.prompt('输入账号备注（留空恢复昵称）：', btn.dataset.remark || '');
          if (r !== null) {
            await api('PATCH', '/api/v1/accounts/remark', { kind: 'quark', key, remark: r.trim() });
            refreshAccounts();
          }
        } else if (act === 'export') {
          const res = await api('POST', '/api/v1/accounts/export', { kind: 'quark', key });
          await navigator.clipboard.writeText(res.cookie || '');
          toast('Cookie 已复制到剪贴板', 'ok');
        } else if (act === 'delete') {
          if (window.confirm(`确定删除账号 ${key} 吗？`)) {
            await api('DELETE', `/api/v1/accounts?kind=quark&key=${encodeURIComponent(key)}`);
            toast('账号已删除', 'warn');
            refreshAccounts();
          }
        }
      } catch (err) { toast(err.message, 'err'); }
    });

    // 设置与日志
    $('tier-picker').addEventListener('click', (e) => {
      const btn = e.target.closest('.tier-btn');
      if (btn) setTierUI(Number(btn.dataset.tier), $('set-threads-quark').value);
    });
    $('set-threads-quark').addEventListener('input', (e) => {
      $('set-threads-label').textContent = e.target.value;
    });
    $('btn-settings-open-dir').addEventListener('click', () => {
      api('POST', '/api/v1/system/open-outdir').catch((e) => toast(e.message, 'err'));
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
        auto_clean: $('set-autoclean').checked,
        strict_verify: $('set-strictverify').checked,
        use_system_proxy: $('set-proxy').checked,
      };
      try {
        const res = await api('PUT', '/api/v1/settings', payload);
        state.settings = res.settings;
        applySettingsToUI(state.settings);
        toast('设置已保存并立即生效', 'ok');
      } catch (err) { toast('保存失败：' + err.message, 'err'); }
    });

    $('log-level-filter').addEventListener('change', renderLogs);
    $('log-search').addEventListener('input', renderLogs);
    $('btn-copy-logs').addEventListener('click', async () => {
      const txt = state.logs.map((e) => `${e.time} [${e.level}] ${e.message}`).join('\n');
      try {
        await navigator.clipboard.writeText(txt);
        toast('脱敏日志已复制', 'ok');
      } catch (_) { toast('复制失败', 'err'); }
    });
    $('btn-clear-logs').addEventListener('click', async () => {
      await api('DELETE', '/api/v1/logs');
      state.logs = [];
      renderLogs();
      toast('日志已清空');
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
        toast('已复制到剪贴板', 'ok');
      } catch (_) { toast('复制失败，请手动全选复制', 'warn'); }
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
    bindEvents();
    bootstrap();
    connectSSE();
  });
})();
