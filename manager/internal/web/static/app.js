/* RustDesk Relay Manager - embedded admin UI. Vanilla JS, no external dependencies. */
(() => {
'use strict';

const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));
const esc = (v) => String(v ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

const I18N = {
  zh: {
    'login.subtitle': '智能中继调度管理后台', 'login.password': '管理员密码', 'login.submit': '登录', 'login.hint': '仅限管理员访问。会话将在闲置后过期。',
    'common.refresh': '刷新', 'common.save': '保存', 'common.cancel': '取消', 'common.delete': '删除', 'common.edit': '编辑', 'common.add': '新增', 'common.confirm': '确认', 'common.close': '关闭', 'common.loading': '加载中…', 'common.yes': '确定', 'common.none': '—',
    'nav.overview': '运行概览', 'nav.nodes': '中继管理', 'nav.scheduler': '调度策略', 'nav.test': '调度测试', 'nav.logs': '运行日志', 'nav.geoip': 'GeoIP 管理', 'nav.settings': '系统设置', 'nav.versions': '版本管理', 'nav.logout': '退出登录',
    'status.online': '在线', 'status.degraded': '降级', 'status.offline': '离线', 'status.disabled': '已禁用', 'status.maintenance': '维护中', 'status.unknown': '未知',
    'toast.saved': '已保存并热更新', 'toast.deleted': '已删除', 'toast.checked': '检测完成', 'toast.error': '操作失败',
    'page.overview': '运行概览', 'page.nodes': '中继管理', 'page.scheduler': '调度策略', 'page.test': '调度测试', 'page.logs': '运行日志', 'page.geoip': 'GeoIP 管理', 'page.settings': '系统设置', 'page.versions': '版本管理',
  },
  en: {
    'login.subtitle': 'Smart relay scheduling console', 'login.password': 'Admin password', 'login.submit': 'Sign in', 'login.hint': 'Administrators only. Sessions expire when idle.',
    'common.refresh': 'Refresh', 'common.save': 'Save', 'common.cancel': 'Cancel', 'common.delete': 'Delete', 'common.edit': 'Edit', 'common.add': 'Add', 'common.confirm': 'Confirm', 'common.close': 'Close', 'common.loading': 'Loading…', 'common.yes': 'OK', 'common.none': '—',
    'nav.overview': 'Overview', 'nav.nodes': 'Relays', 'nav.scheduler': 'Scheduling', 'nav.test': 'Simulation', 'nav.logs': 'Logs', 'nav.geoip': 'GeoIP', 'nav.settings': 'Settings', 'nav.versions': 'Versions', 'nav.logout': 'Sign out',
    'status.online': 'Online', 'status.degraded': 'Degraded', 'status.offline': 'Offline', 'status.disabled': 'Disabled', 'status.maintenance': 'Maintenance', 'status.unknown': 'Unknown',
    'toast.saved': 'Saved and hot-reloaded', 'toast.deleted': 'Deleted', 'toast.checked': 'Check finished', 'toast.error': 'Operation failed',
    'page.overview': 'Overview', 'page.nodes': 'Relay Nodes', 'page.scheduler': 'Scheduling Policy', 'page.test': 'Scheduling Simulation', 'page.logs': 'Logs', 'page.geoip': 'GeoIP', 'page.settings': 'Settings', 'page.versions': 'Versions',
  },
};
const t = (k) => (I18N[state.lang] && I18N[state.lang][k]) || I18N.zh[k] || k;

const state = {
  csrf: sessionStorage.getItem('rrm_csrf') || '',
  lang: localStorage.getItem('rrm_lang') || 'zh',
  page: 'overview',
  timer: null,
  config: null,
  nodes: [],
  modalOpen: false,
};

/* ---------------------------------------------------------------- API client */
class ApiError extends Error {
  constructor(message, status, code) { super(message); this.status = status; this.code = code; }
}
async function api(path, opts = {}) {
  const { method = 'GET', body, headers = {}, raw = false } = opts;
  const h = Object.assign({ 'Accept': 'application/json' }, headers);
  const init = { method, headers: h, credentials: 'same-origin' };
  if (body !== undefined) {
    if (typeof body === 'string') { h['Content-Type'] = 'application/json'; init.body = body; }
    else { h['Content-Type'] = 'application/json'; init.body = JSON.stringify(body); }
  }
  if (method !== 'GET' && method !== 'HEAD' && state.csrf) h['X-CSRF-Token'] = state.csrf;
  let resp;
  try { resp = await fetch(path, init); } catch (e) { throw new ApiError('network error: ' + e.message, 0, 'network'); }
  if (resp.status === 401) {
    const err = await resp.json().catch(() => ({}));
    showLogin();
    throw new ApiError((err.error && err.error.message) || 'unauthenticated', 401, 'unauthenticated');
  }
  if (raw) {
    if (!resp.ok) throw new ApiError('HTTP ' + resp.status, resp.status, 'http');
    return resp;
  }
  const ct = resp.headers.get('content-type') || '';
  const data = ct.includes('json') ? await resp.json().catch(() => null) : await resp.text();
  if (!resp.ok) {
    const msg = (data && data.error && data.error.message) || ('HTTP ' + resp.status);
    throw new ApiError(msg, resp.status, (data && data.error && data.error.code) || 'http');
  }
  return data;
}

/* ---------------------------------------------------------------- UI utilities */
function toast(msg, type = 'info') {
  const el = document.createElement('div');
  el.className = 'toast ' + type;
  el.textContent = msg;
  $('#toast-root').appendChild(el);
  setTimeout(() => el.remove(), type === 'error' ? 6000 : 3500);
}
function fmtTime(v) {
  if (!v) return t('common.none');
  const d = new Date(v);
  if (isNaN(d.getTime()) || d.getFullYear() < 2000) return t('common.none');
  return d.toLocaleString(state.lang === 'zh' ? 'zh-CN' : 'en-GB', { hour12: false });
}
function fmtBytes(n) {
  if (!n && n !== 0) return t('common.none');
  if (n < 1024) return n + ' B';
  if (n < 1048576) return (n / 1024).toFixed(1) + ' KB';
  if (n < 1073741824) return (n / 1048576).toFixed(1) + ' MB';
  return (n / 1073741824).toFixed(2) + ' GB';
}
function fmtUptime(sec) {
  sec = Math.floor(sec || 0);
  const d = Math.floor(sec / 86400), h = Math.floor((sec % 86400) / 3600), m = Math.floor((sec % 3600) / 60), s = sec % 60;
  if (d > 0) return `${d}d ${h}h ${m}m`;
  if (h > 0) return `${h}h ${m}m ${s}s`;
  if (m > 0) return `${m}m ${s}s`;
  return `${s}s`;
}
function fmtMs(v) { return (v === undefined || v === null) ? t('common.none') : (Number(v).toFixed(2) + ' ms'); }
function statusPill(status) {
  const cls = ['online', 'degraded', 'offline', 'disabled', 'maintenance', 'unknown'].includes(status) ? status : 'unknown';
  return `<span class="pill ${cls}"><span class="dot"></span>${esc(t('status.' + cls))}</span>`;
}
function openModal(html, wide = false) {
  const root = $('#modal-root');
  root.innerHTML = `<div class="modal ${wide ? 'wide' : ''}">${html}</div>`;
  root.classList.remove('hidden');
  state.modalOpen = true;
  root.onclick = (e) => { if (e.target === root) closeModal(); };
  const first = root.querySelector('input, select, textarea');
  if (first) setTimeout(() => first.focus(), 30);
}
function closeModal() { $('#modal-root').classList.add('hidden'); $('#modal-root').innerHTML = ''; state.modalOpen = false; }
function confirmDialog(title, message, danger = false) {
  return new Promise((resolve) => {
    openModal(`<h3>${esc(title)}</h3><p class="muted">${esc(message)}</p>
      <div class="modal-actions"><button class="btn" data-act="cancel">${esc(t('common.cancel'))}</button>
      <button class="btn ${danger ? 'danger' : 'primary'}" data-act="ok">${esc(t('common.confirm'))}</button></div>`);
    const root = $('#modal-root');
    root.querySelector('[data-act=cancel]').onclick = () => { closeModal(); resolve(false); };
    root.querySelector('[data-act=ok]').onclick = () => { closeModal(); resolve(true); };
  });
}
async function copyText(text) {
  try { await navigator.clipboard.writeText(text); toast('copied', 'ok'); } catch (e) { toast(text, 'info'); }
}

/* ---------------------------------------------------------------- Auth / shell */
function showLogin() {
  stopAutoRefresh();
  $('#app-view').classList.add('hidden');
  $('#login-view').classList.remove('hidden');
  $('#login-password').value = '';
  $('#login-error').classList.add('hidden');
}
function showApp() {
  $('#login-view').classList.add('hidden');
  $('#app-view').classList.remove('hidden');
}
async function initAuth() {
  try {
    const me = await api('/api/v1/auth/me');
    state.csrf = me.csrf_token; sessionStorage.setItem('rrm_csrf', state.csrf);
    showApp();
    route();
  } catch (e) { showLogin(); }
}
async function doLogin(ev) {
  ev.preventDefault();
  const pw = $('#login-password').value;
  const btn = $('#login-submit'); btn.disabled = true;
  const errEl = $('#login-error'); errEl.classList.add('hidden');
  try {
    const res = await api('/api/v1/auth/login', { method: 'POST', body: { password: pw } });
    state.csrf = res.csrf_token; sessionStorage.setItem('rrm_csrf', state.csrf);
    showApp(); route();
  } catch (e) {
    errEl.textContent = e.message; errEl.classList.remove('hidden');
  } finally { btn.disabled = false; }
}
async function doLogout() {
  try { await api('/api/v1/auth/logout', { method: 'POST' }); } catch (e) { /* ignore */ }
  state.csrf = ''; sessionStorage.removeItem('rrm_csrf'); showLogin();
}

/* ---------------------------------------------------------------- Router */
const PAGES = { overview: renderOverview, nodes: renderNodes, scheduler: renderScheduler, test: renderTest, logs: renderLogs, geoip: renderGeoIP, settings: renderSettings, versions: renderVersions };
function stopAutoRefresh() { if (state.timer) { clearInterval(state.timer); state.timer = null; } }
function route() {
  stopAutoRefresh();
  closeModal();
  let name = (location.hash || '#/overview').replace(/^#\/?/, '').split('?')[0];
  if (!PAGES[name]) name = 'overview';
  state.page = name;
  $$('#nav a').forEach((a) => a.classList.toggle('active', a.dataset.route === name));
  $('#page-title').textContent = t('page.' + name);
  $('#sidebar').classList.remove('open'); $('#sidebar-backdrop').classList.add('hidden');
  const root = $('#content');
  root.innerHTML = `<div class="empty">${esc(t('common.loading'))}</div>`;
  PAGES[name](root).catch((e) => {
    if (e && e.status === 401) return;
    root.innerHTML = `<div class="card"><div class="form-error">${esc(e.message || e)}</div></div>`;
  });
}
window.addEventListener('hashchange', route);

async function loadSettingsLabels() { /* reserved for future i18n of shell */ }

/* ---------------------------------------------------------------- Overview */
async function renderOverview(root) {
  const load = async () => {
    const s = await api('/api/v1/status');
    const n = s.nodes, sel = s.select, geo = s.geoip;
    const lat = sel.latency_ms || {};
    const cards = `
      <div class="grid cols-6">
        <div class="card"><h2>节点总数</h2><div class="value">${n.total}</div><div class="sub">备用 ${n.backup} · 默认 ${esc(n.default_node || '—')}</div></div>
        <div class="card"><h2>在线</h2><div class="value metric-ok">${n.online}</div><div class="sub">降级 ${n.degraded}</div></div>
        <div class="card"><h2>离线</h2><div class="value metric-bad">${n.offline}</div><div class="sub">未知 ${n.unknown}</div></div>
        <div class="card"><h2>禁用 / 维护</h2><div class="value">${n.disabled} / ${n.maintenance}</div><div class="sub">不参与新会话</div></div>
        <div class="card"><h2>调度请求</h2><div class="value">${sel.total}</div><div class="sub">成功 ${sel.ok} · 降级 ${sel.fallback}</div></div>
        <div class="card"><h2>调度延迟 P95</h2><div class="value">${Number(lat.p95 || 0).toFixed(2)}<span style="font-size:13px;font-weight:500"> ms</span></div><div class="sub">avg ${Number(lat.avg || 0).toFixed(2)} ms · max ${Number(lat.max || 0).toFixed(2)} ms</div></div>
      </div>
      <div class="split section">
        <div class="card">
          <div class="section-head"><h2>外挂状态</h2><span class="pill ok"><span class="dot"></span>运行中</span></div>
          <div class="kv">
            <div class="k">运行时长</div><div class="v">${fmtUptime(s.uptime_seconds)}</div>
            <div class="k">外挂版本</div><div class="v">${esc(s.version.manager.version)} (${esc(s.version.manager.commit)}) · API v${esc(s.version.manager.api_version)}</div>
            <div class="k">Hook / hbbs</div><div class="v">${esc(s.version.hook_version || '—')} / ${esc(s.version.hbbs_version || '未记录')} ${s.version.compatibility_status ? '<span class="pill info">' + esc(s.version.compatibility_status) + '</span>' : ''}</div>
            <div class="k">配置版本</div><div class="v mono">${esc((s.config.revision || '').slice(0, 16) || '—')} · ${fmtTime(s.config.loaded_at)}</div>
            ${s.config.last_reload_error ? `<div class="k">最近重载错误</div><div class="v" style="color:var(--bad)">${esc(s.config.last_reload_error)}</div>` : ''}
            <div class="k">GeoIP 数据库</div><div class="v">${geo.available ? `<span class="pill ok"><span class="dot"></span>${esc(geo.database_type || 'MMDB')}</span> 命中率 ${(100 * (geo.cache.hit_rate || 0)).toFixed(1)}% · 缓存 ${geo.cache.size}/${geo.cache.capacity}` : `<span class="pill warn"><span class="dot"></span>未加载（使用默认调度策略）</span>`}</div>
            <div class="k">健康检测</div><div class="v">周期 ${s.health.cycles} 次 · 最近耗时 ${Number(s.health.last_cycle_duration_ms || 0).toFixed(1)} ms · 累计探测 ${s.health.checks_total}</div>
            <div class="k">调度权重</div><div class="v">地理 ${s.scheduler.weights.geography}% · 健康 ${s.scheduler.weights.health}% · 权重 ${s.scheduler.weights.node_weight}%</div>
          </div>
          <div class="legend"><span>网格指标为调度接口侧统计；TCP 探测仅代表检测点可达性，不代表完整中继协议或客户端实际连接质量。</span></div>
        </div>
        <div class="card">
          <div class="section-head"><h2>节点状态</h2><a href="#/nodes" class="mini">管理 →</a></div>
          <div class="table-wrap"><table>
            <thead><tr><th>节点</th><th>状态</th><th class="num">延迟</th><th class="num">已选</th></tr></thead>
            <tbody>${state.nodes.length === 0 ? '' : ''}${(await api('/api/v1/nodes')).nodes.map((x) => `
              <tr><td><b>${esc(x.id)}</b> <span class="muted">${esc(x.name)}</span></td><td>${statusPill(x.status)}</td>
              <td class="num">${x.latency_ms ? Number(x.latency_ms).toFixed(1) + ' ms' : '—'}</td><td class="num">${x.selected_count}</td></tr>`).join('')}
            </tbody>
          </table></div>
          ${n.total === 0 ? '<div class="empty">尚未配置中继节点。前往“中继管理”新增节点，或导入配置。</div>' : ''}
        </div>
      </div>
      <div class="section">
        <div class="card">
          <div class="section-head"><h2>最近事件</h2><a href="#/logs" class="mini">全部日志 →</a></div>
          <div class="table-wrap"><table class="log-table"><thead><tr><th style="width:170px">时间</th><th style="width:70px">级别</th><th style="width:100px">组件</th><th>消息</th></tr></thead>
          <tbody>${(await api('/api/v1/logs?limit=8')).entries.map(logRow).join('') || '<tr><td colspan="4" class="empty">暂无日志</td></tr>'}</tbody></table></div>
        </div>
      </div>`;
    root.innerHTML = cards;
  };
  await load();
  state.timer = setInterval(() => { if (state.page === 'overview' && !state.modalOpen) load().catch(() => {}); }, 4000);
}

function logRow(e) {
  const f = e.fields && Object.keys(e.fields).length ? ' ' + Object.entries(e.fields).map(([k, v]) => `${k}=${typeof v === 'object' ? JSON.stringify(v) : v}`).join(' ') : '';
  return `<tr><td>${fmtTime(e.time)}</td><td><span class="log-level ${esc(e.level)}">${esc(e.level)}</span></td><td>${esc(e.component || '')}</td><td>${esc(e.message)}${esc(f)}</td></tr>`;
}

/* ---------------------------------------------------------------- Nodes */
async function renderNodes(root) {
  const load = async () => {
    const data = await api('/api/v1/nodes');
    state.nodes = data.nodes || [];
    const rows = state.nodes.map((n) => `
      <tr>
        <td><b>${esc(n.id)}</b>${n.default ? ' <span class="pill info">默认</span>' : ''}${n.backup ? ' <span class="pill muted-pill">备用</span>' : ''}</td>
        <td class="wrap">${esc(n.name)}${n.description ? `<div class="mini">${esc(n.description)}</div>` : ''}</td>
        <td class="mono">${esc(n.address)}</td>
        <td>${esc(n.country || '—')}${n.region ? ' / ' + esc(n.region) : ''}${n.city ? ' / ' + esc(n.city) : ''}</td>
        <td class="num">${n.weight} / ${n.priority}</td>
        <td>${statusPill(n.status)}${n.maintenance && n.enabled ? ' <span class="pill maintenance">维护</span>' : ''}</td>
        <td class="num">${n.latency_ms ? Number(n.latency_ms).toFixed(1) + ' ms' : '—'}</td>
        <td title="${esc(n.last_error || '')}">${fmtTime(n.last_check)}</td>
        <td class="num">${n.selected_count}</td>
        <td><div class="btn-row">
          <button class="btn small" data-act="edit" data-id="${esc(n.id)}">编辑</button>
          <button class="btn small" data-act="check" data-id="${esc(n.id)}">检测</button>
          <button class="btn small" data-act="toggle" data-id="${esc(n.id)}">${n.enabled ? '禁用' : '启用'}</button>
          <button class="btn small" data-act="maint" data-id="${esc(n.id)}">${n.maintenance ? '结束维护' : '维护'}</button>
          <button class="btn small danger" data-act="del" data-id="${esc(n.id)}">删除</button>
        </div></td>
      </tr>`).join('');
    root.innerHTML = `
      <div class="toolbar">
        <button id="node-add" class="btn primary">＋ 新增节点</button>
        <button id="node-export" class="btn">导出配置</button>
        <button id="node-import" class="btn">导入配置</button>
        <span class="spacer"></span>
        <span class="mini">共 ${state.nodes.length} 个节点 · 状态每 5 秒自动刷新</span>
      </div>
      <div class="table-wrap"><table>
        <thead><tr><th>ID</th><th>名称</th><th>地址</th><th>国家 / 地区</th><th class="num">权重 / 优先级</th><th>状态</th><th class="num">延迟</th><th>最后检测</th><th class="num">已选</th><th>操作</th></tr></thead>
        <tbody>${rows || '<tr><td colspan="10" class="empty">暂无节点，点击“新增节点”开始配置。</td></tr>'}</tbody>
      </table></div>
      <p class="mini" style="margin-top:8px">删除、禁用或维护节点仅停止分配新会话，不会中断已有连接。延迟为调度服务器到节点的 TCP 建连探测耗时。</p>`;
    $('#node-add').onclick = () => nodeForm(null, load);
    $('#node-export').onclick = () => configExport();
    $('#node-import').onclick = () => configImport(load);
    $$('[data-act]', root).forEach((b) => b.onclick = async () => {
      const id = b.dataset.id; const n = state.nodes.find((x) => x.id === id); if (!n) return;
      try {
        if (b.dataset.act === 'edit') nodeForm(n, load);
        else if (b.dataset.act === 'check') { b.disabled = true; await api(`/api/v1/nodes/${encodeURIComponent(id)}/check`, { method: 'POST' }); toast(t('toast.checked'), 'ok'); load(); }
        else if (b.dataset.act === 'toggle') { await api(`/api/v1/nodes/${encodeURIComponent(id)}`, { method: 'PUT', body: { enabled: !n.enabled } }); toast(t('toast.saved'), 'ok'); load(); }
        else if (b.dataset.act === 'maint') { await api(`/api/v1/nodes/${encodeURIComponent(id)}`, { method: 'PUT', body: { maintenance: !n.maintenance } }); toast(t('toast.saved'), 'ok'); load(); }
        else if (b.dataset.act === 'del') {
          if (!(await confirmDialog('删除节点', `确认删除节点 ${n.id}（${n.name}）？其区域代价矩阵列与相关路由规则也会一并清理。`, true))) return;
          await api(`/api/v1/nodes/${encodeURIComponent(id)}`, { method: 'DELETE' }); toast(t('toast.deleted'), 'ok'); load();
        }
      } catch (e) { toast(e.message, 'error'); b.disabled = false; }
    });
  };
  await load();
  state.timer = setInterval(() => { if (state.page === 'nodes' && !state.modalOpen) load().catch(() => {}); }, 5000);
}

function nodeForm(n, onDone) {
  const isEdit = !!n;
  const v = n || { id: '', name: '', address: '', country: '', region: '', city: '', enabled: true, weight: 100, priority: 10, default: false, backup: false, maintenance: false, description: '' };
  openModal(`
    <h3>${isEdit ? '编辑节点 · ' + esc(v.id) : '新增节点'}</h3>
    <form id="node-form">
      <div class="form-row">
        <label class="field"><span>节点 ID（小写字母/数字/._-）</span><input name="id" value="${esc(v.id)}" ${isEdit ? 'disabled' : 'required'} pattern="[a-z0-9][a-z0-9._-]{0,31}" placeholder="sg-01"></label>
        <label class="field"><span>节点名称</span><input name="name" value="${esc(v.name)}" required maxlength="64" placeholder="新加坡中继"></label>
      </div>
      <div class="form-row">
        <label class="field"><span>地址（host 或 host:port，默认端口 21117）</span><input name="address" value="${esc(v.address)}" required placeholder="rust-sg.mq1.cn:21117"></label>
        <label class="field"><span>端口（可选，地址无端口时生效）</span><input name="port" type="number" min="1" max="65535" placeholder="${isEdit ? v.port : '21117'}"></label>
      </div>
      <div class="form-row">
        <label class="field"><span>国家代码（ISO alpha-2，可选）</span><input name="country" value="${esc(v.country)}" maxlength="2" placeholder="SG"></label>
        <label class="field"><span>地区（大洲代码如 AS/EU/NA，或自定义）</span><input name="region" value="${esc(v.region || '')}" maxlength="16" placeholder="AS"></label>
      </div>
      <div class="form-row">
        <label class="field"><span>城市（可选）</span><input name="city" value="${esc(v.city || '')}" maxlength="64"></label>
        <label class="field"><span>备注</span><input name="description" value="${esc(v.description || '')}" maxlength="255"></label>
      </div>
      <div class="form-row">
        <label class="field"><span>调度权重 0-100（越大越优先）</span><input name="weight" type="number" min="0" max="100" value="${v.weight}" required></label>
        <label class="field"><span>优先级 0-1000（数值越小越优先，用于平分）</span><input name="priority" type="number" min="0" max="1000" value="${v.priority}" required></label>
      </div>
      <div class="check-row"><label class="check-row"><input type="checkbox" name="enabled" ${v.enabled ? 'checked' : ''}> 启用</label>
        <label class="check-row"><input type="checkbox" name="default" ${v.default ? 'checked' : ''}> 默认节点</label>
        <label class="check-row"><input type="checkbox" name="backup" ${v.backup ? 'checked' : ''}> 备用节点（仅无主节点可用时启用）</label>
        <label class="check-row"><input type="checkbox" name="maintenance" ${v.maintenance ? 'checked' : ''}> 维护模式</label></div>
      <div class="modal-actions"><button type="button" class="btn" id="node-cancel">${esc(t('common.cancel'))}</button><button type="submit" class="btn primary">${esc(t('common.save'))}</button></div>
    </form>`);
  $('#node-cancel').onclick = closeModal;
  $('#node-form').onsubmit = async (ev) => {
    ev.preventDefault();
    const fd = new FormData(ev.target);
    const payload = {
      name: String(fd.get('name') || '').trim(), address: String(fd.get('address') || '').trim(),
      country: String(fd.get('country') || '').trim(), region: String(fd.get('region') || '').trim(),
      city: String(fd.get('city') || '').trim(), description: String(fd.get('description') || '').trim(),
      weight: Number(fd.get('weight')), priority: Number(fd.get('priority')),
      enabled: fd.get('enabled') === 'on', default: fd.get('default') === 'on',
      backup: fd.get('backup') === 'on', maintenance: fd.get('maintenance') === 'on',
    };
    const portRaw = String(fd.get('port') || '').trim();
    if (portRaw !== '') payload.port = Number(portRaw);
    try {
      if (isEdit) await api(`/api/v1/nodes/${encodeURIComponent(v.id)}`, { method: 'PUT', body: payload });
      else { payload.id = String(fd.get('id') || '').trim(); await api('/api/v1/nodes', { method: 'POST', body: payload }); }
      closeModal(); toast(t('toast.saved'), 'ok'); onDone();
    } catch (e) { toast(e.message, 'error'); }
  };
}

async function configExport() {
  try {
    const resp = await api('/api/v1/config/export', { raw: true });
    const text = await resp.text();
    const blob = new Blob([text], { type: 'application/x-yaml' });
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob); a.download = 'rrm-config.yaml'; a.click();
    setTimeout(() => URL.revokeObjectURL(a.href), 2000);
  } catch (e) { toast(e.message, 'error'); }
}
function configImport(onDone) {
  openModal(`<h3>导入配置（YAML）</h3>
    <p class="muted">导入内容将完整校验后热更新，管理员密码哈希保持不变。建议先导出备份。</p>
    <label class="field"><span>粘贴 YAML 或选择文件</span><input type="file" id="import-file" accept=".yaml,.yml,text/yaml"></label>
    <textarea id="import-text" rows="12" class="mono" placeholder="version: 1&#10;..."></textarea>
    <div class="modal-actions"><button class="btn" id="import-cancel">${esc(t('common.cancel'))}</button><button class="btn primary" id="import-go">导入并应用</button></div>`, true);
  $('#import-cancel').onclick = closeModal;
  $('#import-file').onchange = (e) => { const f = e.target.files[0]; if (!f) return; const r = new FileReader(); r.onload = () => { $('#import-text').value = r.result; }; r.readAsText(f); };
  $('#import-go').onclick = async () => {
    const text = $('#import-text').value;
    if (!text.trim()) { toast('请粘贴 YAML 配置', 'error'); return; }
    try {
      const res = await api('/api/v1/config/import', { method: 'POST', body: text });
      closeModal(); toast(`已导入 ${res.nodes} 个节点（revision ${String(res.revision).slice(0, 8)}）`, 'ok'); onDone();
    } catch (e) { toast(e.message, 'error'); }
  };
}

/* ---------------------------------------------------------------- Scheduler policy */
async function renderScheduler(root) {
  const data = await api('/api/v1/config');
  const cfg = data.config, rev = data.revision;
  const nodes = cfg.nodes || [];
  const matrix = JSON.parse(JSON.stringify(cfg.regional_cost || {}));
  const presetCountries = ['SG', 'MY', 'TH', 'VN', 'ID', 'PH', 'US', 'CN', 'HK', 'JP', 'KR', 'IN', 'GB', 'DE', 'AE', 'OM'];
  const rowsCountries = Array.from(new Set([...Object.keys(matrix).filter((c) => c !== '*'), ...presetCountries])).sort();
  let rules = JSON.parse(JSON.stringify(cfg.scheduler.rules || []));

  const weightSum = cfg.scheduler.weights.geography + cfg.scheduler.weights.health + cfg.scheduler.weights.node_weight;
  root.innerHTML = `
    <div class="grid cols-2">
      <div class="card">
        <div class="section-head"><h2>评分权重</h2><span class="mini">综合代价 = 地理 × ${cfg.scheduler.weights.geography}% + 健康 × ${cfg.scheduler.weights.health}% + 节点权重 × ${cfg.scheduler.weights.node_weight}%（合计 ${weightSum}，按比例归一化）</span></div>
        <div class="form-row">
          <label class="field"><span>地理网络代价权重</span><input id="w-geo" type="number" min="0" max="100" value="${cfg.scheduler.weights.geography}"></label>
          <label class="field"><span>健康状态代价权重</span><input id="w-health" type="number" min="0" max="100" value="${cfg.scheduler.weights.health}"></label>
        </div>
        <div class="form-row">
          <label class="field"><span>节点配置权重</span><input id="w-node" type="number" min="0" max="100" value="${cfg.scheduler.weights.node_weight}"></label>
          <label class="field"><span>默认节点（GeoIP 未知时的优先节点）</span><select id="default-node"><option value="">无</option>${nodes.map((n) => `<option value="${esc(n.id)}" ${cfg.scheduler.default_node === n.id ? 'selected' : ''}>${esc(n.id)} · ${esc(n.name)}</option>`).join('')}</select></label>
        </div>
        <div class="form-row">
          <label class="field"><span>默认区域代价（无矩阵数据）</span><input id="cost-default" type="number" min="1" max="100" value="${cfg.scheduler.default_region_cost}"></label>
          <label class="field"><span>同国家默认代价</span><input id="cost-same" type="number" min="1" max="100" value="${cfg.scheduler.same_country_cost}"></label>
        </div>
        <div class="form-row">
          <label class="field"><span>同区域（大洲）默认代价</span><input id="cost-region" type="number" min="1" max="100" value="${cfg.scheduler.same_region_cost}"></label>
          <label class="field"><span>未知国家代价</span><input id="cost-unknown" type="number" min="1" max="100" value="${cfg.scheduler.unknown_country_cost}"></label>
        </div>
        <p class="mini">权重为 0-100 的相对比例；区域代价矩阵为人工估算/配置值，不代表客户端真实延迟。</p>
      </div>
      <div class="card">
        <div class="section-head"><h2>调度规则</h2><button class="btn small" id="rule-add">＋ 添加规则</button></div>
        <div id="rules-box"></div>
        <p class="mini">force：命中的健康节点直接胜出；prefer：降低该节点在该国家组合下的地理代价。规则按顺序匹配。来源/目标国家留空或 * 表示任意。</p>
      </div>
    </div>
    <div class="card section">
      <div class="section-head"><h2>区域代价矩阵（国家 → 中继节点，0-100，越低越优）</h2>
        <div class="btn-row"><input id="row-country" type="text" maxlength="2" placeholder="国家，如 TH" style="width:110px"><button class="btn small" id="row-add">添加国家行</button></div></div>
      <div class="table-wrap"><table class="matrix" id="matrix-table"></table></div>
      <p class="mini">列顺序与节点配置一致；未在矩阵中配置的国家按“同国家/同区域/默认代价”降级计算。删除节点时对应矩阵列自动清理。</p>
    </div>
    <div class="toolbar section"><span class="spacer"></span>
      <span class="mini">配置 revision <span class="mono">${esc(String(rev).slice(0, 10))}</span></span>
      <button class="btn primary" id="sched-save">${esc(t('common.save'))}</button></div>`;

  const renderRules = () => {
    const box = $('#rules-box');
    if (!rules.length) { box.innerHTML = '<div class="empty">暂无自定义规则，按加权评分选择节点。</div>'; return; }
    box.innerHTML = rules.map((r, i) => `
      <div class="card" style="margin-bottom:8px;padding:10px;background:var(--panel-2)" data-ri="${i}">
        <div class="form-row">
          <label class="field"><span>规则名</span><input data-f="name" value="${esc(r.name)}" placeholder="rule-${i + 1}"></label>
          <label class="field"><span>模式</span><select data-f="mode"><option value="force" ${r.mode === 'force' ? 'selected' : ''}>force</option><option value="prefer" ${r.mode === 'prefer' ? 'selected' : ''}>prefer</option></select></label>
        </div>
        <div class="form-row">
          <label class="field"><span>来源国家（留空=任意）</span><input data-f="source_country" value="${esc(r.source_country || '')}" maxlength="2" placeholder="TH"></label>
          <label class="field"><span>目标国家（留空=任意）</span><input data-f="target_country" value="${esc(r.target_country || '')}" maxlength="2" placeholder="VN"></label>
        </div>
        <div class="form-row">
          <label class="field"><span>目标节点</span><select data-f="node_id">${nodes.map((n) => `<option value="${esc(n.id)}" ${r.node_id === n.id ? 'selected' : ''}>${esc(n.id)} · ${esc(n.name)}</option>`).join('')}</select></label>
          <label class="field"><span>prefer 代价（0-100，仅 prefer 模式）</span><input data-f="cost" type="number" min="0" max="100" value="${r.cost === undefined || r.cost === null ? 0 : r.cost}"></label>
        </div>
        <div class="btn-row"><button class="btn small danger" data-del-rule="${i}">删除规则</button></div>
      </div>`).join('');
    $$('[data-del-rule]', box).forEach((b) => b.onclick = () => { collectRules(); rules.splice(Number(b.dataset.delRule), 1); renderRules(); });
    $$('input,select', box).forEach((el) => el.oninput = el.onchange = () => collectRules());
  };
  const collectRules = () => {
    $$('#rules-box [data-ri]').forEach((box) => {
      const i = Number(box.dataset.ri); const r = rules[i]; if (!r) return;
      $$('[data-f]', box).forEach((el) => {
        const f = el.dataset.f;
        if (f === 'cost') r.cost = Number(el.value); else r[f] = String(el.value).trim();
      });
    });
  };
  renderRules();
  $('#rule-add').onclick = () => {
    collectRules();
    if (!nodes.length) { toast('请先配置至少一个节点', 'error'); return; }
    rules.push({ name: `rule-${rules.length + 1}`, source_country: '', target_country: '', node_id: nodes[0].id, mode: 'force', cost: 0 });
    renderRules();
  };

  let activeCountries = Object.keys(matrix);
  const renderMatrix = () => {
    const cols = nodes.map((n) => n.id);
    const countries = Array.from(new Set(activeCountries)).sort();
    const tbl = $('#matrix-table');
    if (!cols.length) { tbl.innerHTML = '<tbody><tr><td class="empty">暂无节点，无法编辑矩阵</td></tr></tbody>'; return; }
    tbl.innerHTML = `<thead><tr><th>国家 \\ 节点</th>${cols.map((c) => `<th class="num">${esc(c)}</th>`).join('')}<th></th></tr></thead>
      <tbody>${countries.map((c) => `<tr><td><b>${esc(c)}</b></td>${cols.map((id) => {
        const val = matrix[c] && matrix[c][id] !== undefined ? matrix[c][id] : '';
        return `<td class="num"><input type="number" min="0" max="100" data-mc="${esc(c)}" data-mn="${esc(id)}" value="${val === '' ? '' : esc(val)}" placeholder="—"></td>`; }).join('')}
        <td><button class="btn small danger" data-del-row="${esc(c)}">删除行</button></td></tr>`).join('')}</tbody>`;
    $$('[data-del-row]', tbl).forEach((b) => b.onclick = () => { collectMatrix(); delete matrix[b.dataset.delRow]; activeCountries = Object.keys(matrix); renderMatrix(); });
  };
  const collectMatrix = () => {
    $$('#matrix-table input[data-mc]').forEach((el) => {
      const c = el.dataset.mc, id = el.dataset.mn; const raw = el.value.trim();
      if (raw === '') { if (matrix[c]) { delete matrix[c][id]; if (!Object.keys(matrix[c]).length) delete matrix[c]; } return; }
      const v = Math.max(0, Math.min(100, Number(raw) || 0));
      if (!matrix[c]) matrix[c] = {};
      matrix[c][id] = v;
    });
  };
  renderMatrix();
  $('#row-add').onclick = () => {
    collectMatrix();
    let c = $('#row-country').value.trim().toUpperCase();
    if (!/^[A-Z]{2}$/.test(c) && c !== '*') { toast('请输入两位 ISO 国家代码（或 * 通配行）', 'error'); return; }
    if (!matrix[c]) matrix[c] = {};
    activeCountries = Array.from(new Set([...activeCountries, c])); $('#row-country').value = ''; renderMatrix();
  };

  $('#sched-save').onclick = async () => {
    collectMatrix(); collectRules();
    const w = { geography: Number($('#w-geo').value), health: Number($('#w-health').value), node_weight: Number($('#w-node').value) };
    if (w.geography + w.health + w.node_weight <= 0) { toast('权重之和必须大于 0', 'error'); return; }
    try {
      const fresh = await api('/api/v1/config');
      const c = fresh.config;
      c.scheduler.weights = w;
      c.scheduler.default_node = $('#default-node').value;
      c.scheduler.default_region_cost = Number($('#cost-default').value);
      c.scheduler.same_country_cost = Number($('#cost-same').value);
      c.scheduler.same_region_cost = Number($('#cost-region').value);
      c.scheduler.unknown_country_cost = Number($('#cost-unknown').value);
      c.scheduler.rules = rules.filter((r) => r && r.name).map((r) => {
        const out = { name: r.name, source_country: (r.source_country || '').toUpperCase(), target_country: (r.target_country || '').toUpperCase(), node_id: r.node_id, mode: r.mode };
        if (r.mode === 'prefer') out.cost = Number(r.cost) || 0;
        return out;
      });
      c.regional_cost = matrix;
      await api('/api/v1/config', { method: 'PUT', body: { config: c, revision: fresh.revision } });
      toast(t('toast.saved'), 'ok'); renderScheduler(root);
    } catch (e) { toast(e.message, 'error'); }
  };
}

/* ---------------------------------------------------------------- Scheduler test */
async function renderTest(root) {
  root.innerHTML = `
    <div class="card">
      <div class="section-head"><h2>模拟调度</h2><span class="mini">不会写入生产调度统计</span></div>
      <div class="form-row">
        <label class="field"><span>主控端 IP（或填写国家代码）</span><input id="t-src-ip" placeholder="例如 203.0.113.10"><input id="t-src-cc" maxlength="2" placeholder="国家代码，如 TH（优先于 IP）" style="margin-top:6px"></label>
        <label class="field"><span>被控端 IP（或填写国家代码）</span><input id="t-tgt-ip" placeholder="例如 198.51.100.20"><input id="t-tgt-cc" maxlength="2" placeholder="国家代码，如 VN（优先于 IP）" style="margin-top:6px"></label>
      </div>
      <div class="toolbar">
        <button class="btn primary" id="t-run">▶ 模拟调度</button>
        <button class="btn small" data-preset="TH,VN">泰国 → 越南</button>
        <button class="btn small" data-preset="MY,MY">马来西亚 → 马来西亚</button>
        <button class="btn small" data-preset="US,SG">美国 → 新加坡</button>
        <button class="btn small" data-preset="ZZ,ZZ">未知国家</button>
      </div>
    </div>
    <div id="t-result" class="section"></div>`;
  const run = async () => {
    const body = {
      source_ip: $('#t-src-ip').value.trim(), target_ip: $('#t-tgt-ip').value.trim(),
      source_country: $('#t-src-cc').value.trim(), target_country: $('#t-tgt-cc').value.trim(),
    };
    try {
      const r = await api('/api/v1/scheduler/test', { method: 'POST', body });
      renderSim(r);
    } catch (e) { toast(e.message, 'error'); }
  };
  $('#t-run').onclick = run;
  $$('[data-preset]', root).forEach((b) => b.onclick = () => {
    const [a, c] = b.dataset.preset.split(',');
    $('#t-src-ip').value = ''; $('#t-tgt-ip').value = ''; $('#t-src-cc').value = a; $('#t-tgt-cc').value = c; run();
  });
  const renderSim = (r) => {
    const win = r.node_id;
    const reasonText = { regional_priority: '综合评分最优（区域代价优先）', best_effort: '至少一方位置未知，按综合评分最优', default_node: '双方位置未知，使用默认节点', rule_match: '自定义规则命中', backup_node: '仅备用节点可用，选择备用节点', no_available_node: '无可用节点 → 降级为官方原生调度' }[r.reason] || r.reason;
    const rows = (r.scores || []).map((s) => `
      <tr class="${s.node_id === win ? 'score-win' : ''} ${s.eligible ? '' : 'score-out'}">
        <td><b>${esc(s.node_id)}</b>${s.backup ? ' <span class="pill muted-pill">备用</span>' : ''}</td>
        <td>${s.eligible ? '<span class="pill ok">可调度</span>' : `<span class="pill muted-pill">${esc(s.excluded_reason || 'excluded')}</span>`}</td>
        <td class="num">${s.eligible ? s.source_cost : '—'}</td><td class="num">${s.eligible ? s.target_cost : '—'}</td>
        <td class="num">${s.eligible ? Number(s.geo_cost).toFixed(2) : '—'}</td>
        <td class="num">${s.eligible ? Number(s.health_cost).toFixed(2) : '—'}</td>
        <td class="num">${s.eligible ? Number(s.config_cost).toFixed(2) : '—'}</td>
        <td class="num"><b>${s.eligible ? Number(s.total).toFixed(2) : '—'}</b></td>
        <td>${s.rule ? esc(s.rule) : ''}</td>
      </tr>`).join('');
    $('#t-result').innerHTML = `
      <div class="grid cols-3">
        <div class="card"><h2>调度结果</h2><div class="value" style="font-size:20px">${r.status === 'ok' ? esc(r.node_id) + ' <span class="muted mono" style="font-size:12px;font-weight:400">' + esc(r.relay) + '</span>' : '<span class="metric-warn">fallback</span>'}</div><div class="sub">${esc(reasonText)}</div></div>
        <div class="card"><h2>位置识别</h2><div class="kv" style="grid-template-columns:90px 1fr">
          <div class="k">主控端</div><div class="v">${esc(r.source.country || '未知')} <span class="mini">(${esc(r.source.lookup_source)})</span></div>
          <div class="k">被控端</div><div class="v">${esc(r.target.country || '未知')} <span class="mini">(${esc(r.target.lookup_source)})</span></div></div></div>
        <div class="card"><h2>评分参数</h2><div class="sub" style="margin-top:6px">权重 地理 ${r.weights.geography} / 健康 ${r.weights.health} / 节点 ${r.weights.node_weight}</div><div class="sub">计算耗时 ${Number(r.duration_ms || 0).toFixed(3)} ms · GeoIP ${r.geoip_available ? '可用' : '未加载'}</div></div>
      </div>
      <div class="card section"><div class="section-head"><h2>各节点评分明细</h2><span class="mini">代价越低越优：区域 = 0.6×较差腿 + 0.4×平均腿</span></div>
        <div class="table-wrap"><table>
          <thead><tr><th>节点</th><th>状态</th><th class="num">主控端代价</th><th class="num">被控端代价</th><th class="num">区域代价</th><th class="num">健康代价</th><th class="num">配置代价</th><th class="num">综合代价</th><th>规则</th></tr></thead>
          <tbody>${rows || '<tr><td colspan="9" class="empty">暂无节点</td></tr>'}</tbody></table></div></div>`;
  };
}

/* ---------------------------------------------------------------- Logs */
async function renderLogs(root) {
  root.innerHTML = `
    <div class="toolbar">
      <select id="l-level"><option value="">全部级别</option><option value="debug">debug+</option><option value="info">info+</option><option value="warn">warn+</option><option value="error">error</option></select>
      <select id="l-comp"><option value="">全部组件</option><option>scheduler</option><option>health</option><option>health-check</option><option>geoip</option><option>config</option><option>auth</option><option>api</option><option>nodes</option><option>system</option></select>
      <select id="l-limit"><option value="100">最近 100 条</option><option value="200">最近 200 条</option><option value="500">最近 500 条</option></select>
      <label class="check-row"><input type="checkbox" id="l-auto" checked> 自动刷新</label>
      <span class="spacer"></span>
      <span class="mini" id="l-count"></span>
      <button class="btn small" id="l-reload">${esc(t('common.refresh'))}</button>
    </div>
    <div class="table-wrap"><table class="log-table"><thead><tr><th style="width:170px">时间</th><th style="width:70px">级别</th><th style="width:110px">组件</th><th>消息</th></tr></thead><tbody id="l-body"></tbody></table></div>
    <p class="mini" style="margin-top:8px">日志默认对客户端 IP 脱敏；调度明细以 debug 级别记录在内存环形缓冲区（上限 500 条），持久化日志按天/大小轮转并受总容量限制。</p>`;
  const load = async () => {
    const q = new URLSearchParams({ limit: $('#l-limit').value });
    if ($('#l-level').value) q.set('level', $('#l-level').value);
    if ($('#l-comp').value) q.set('component', $('#l-comp').value);
    try {
      const data = await api('/api/v1/logs?' + q.toString());
      $('#l-body').innerHTML = (data.entries || []).map(logRow).join('') || '<tr><td colspan="4" class="empty">暂无日志</td></tr>';
      $('#l-count').textContent = `显示 ${data.count} 条`;
    } catch (e) { $('#l-body').innerHTML = `<tr><td colspan="4" class="empty">${esc(e.message)}</td></tr>`; }
  };
  ['#l-level', '#l-comp', '#l-limit'].forEach((s) => $(s).onchange = load);
  $('#l-reload').onclick = load;
  await load();
  state.timer = setInterval(() => { if (state.page === 'logs' && $('#l-auto') && $('#l-auto').checked) load(); }, 3000);
}

/* ---------------------------------------------------------------- GeoIP */
async function renderGeoIP(root) {
  const load = async () => {
    const g = await api('/api/v1/geoip');
    const data = await api('/api/v1/config');
    const overrides = (data.config.geoip.overrides || []).slice();
    root.innerHTML = `
      <div class="grid cols-4">
        <div class="card"><h2>数据库状态</h2><div class="value" style="font-size:18px">${g.available ? '<span class="pill ok"><span class="dot"></span>已加载</span>' : '<span class="pill warn"><span class="dot"></span>未加载</span>'}</div><div class="sub">${esc(g.database_type || '未检测到 MMDB')}</div></div>
        <div class="card"><h2>构建时间</h2><div class="value" style="font-size:18px">${g.build_epoch ? new Date(g.build_epoch * 1000).toLocaleDateString() : '—'}</div><div class="sub">IP v${g.ip_version || '—'} · 节点树 ${g.node_count || 0}</div></div>
        <div class="card"><h2>缓存命中率</h2><div class="value">${(100 * (g.cache.hit_rate || 0)).toFixed(1)}<span style="font-size:13px;font-weight:500">%</span></div><div class="sub">${g.cache.size}/${g.cache.capacity} 条 · TTL ${g.cache.ttl_seconds}s · 淘汰 ${g.cache.evictions}</div></div>
        <div class="card"><h2>自动更新</h2><div class="value" style="font-size:18px">${g.auto_update ? '开启' : '关闭'}</div><div class="sub">上次尝试 ${fmtTime(g.last_update_attempt)} · 上次成功 ${fmtTime(g.last_update_success)}</div></div>
      </div>
      ${g.last_error ? `<div class="banner warn section">数据库加载错误：${esc(g.last_error)}</div>` : ''}
      ${g.last_update_error ? `<div class="banner warn section">最近更新失败：${esc(g.last_update_error)}</div>` : ''}
      <div class="split section">
        <div class="card">
          <div class="section-head"><h2>数据库信息</h2><button class="btn small primary" id="geo-update" ${g.updating ? 'disabled' : ''}>${g.updating ? '更新中…' : '手动更新数据库'}</button></div>
          <div class="kv">
            <div class="k">文件路径</div><div class="v mono">${esc(g.path)}</div>
            <div class="k">文件大小</div><div class="v">${fmtBytes(g.file_size)}</div>
            <div class="k">SHA256</div><div class="v mono">${esc(g.sha256 || '—')}</div>
            <div class="k">加载时间</div><div class="v">${fmtTime(g.loaded_at)}</div>
            <div class="k">更新地址</div><div class="v">${g.update_url_configured ? '已自定义' : '默认 MaxMind GeoLite2（需 RRM_GEOIP_LICENSE_KEY）'}</div>
            <div class="k">自定义网段</div><div class="v">${g.overrides} 条</div>
          </div>
          <p class="mini" style="margin-top:10px">更新流程：下载 → 限额读取 → MMDB 结构校验与试查询 → SHA256 比对 → 原子替换（保留 .bak）→ 热加载。任一步骤失败都会保留上一有效数据库。GeoIP 结果为公网出口位置，不代表设备物理所在地。</p>
        </div>
        <div class="card">
          <div class="section-head"><h2>自定义 IP 网段归属</h2><button class="btn small" id="ov-add">＋ 添加</button></div>
          <div id="ov-list"></div>
          <div class="toolbar" style="margin-top:10px"><span class="spacer"></span><button class="btn primary" id="ov-save">${esc(t('common.save'))}</button></div>
          <p class="mini">自定义网段优先于 GeoIP 数据库匹配（最长前缀优先），适用于内网、代理出口或数据库未覆盖的网段。</p>
        </div>
      </div>`;
    const renderOv = (list) => {
      const box = $('#ov-list');
      if (!list.length) { box.innerHTML = '<div class="empty">暂无自定义网段</div>'; return; }
      box.innerHTML = list.map((o, i) => `<div class="form-row" data-ovi="${i}" style="margin-bottom:6px">
        <input data-f="cidr" value="${esc(o.cidr)}" placeholder="203.0.113.0/24"><div class="btn-row"><input data-f="country" value="${esc(o.country)}" maxlength="2" placeholder="JP" style="width:80px"><button class="btn small danger" data-ovdel="${i}">✕</button></div></div>`).join('');
      $$('[data-ovdel]', box).forEach((b) => b.onclick = () => { collect(); overrides.splice(Number(b.dataset.ovdel), 1); renderOv(overrides); });
    };
    const collect = () => {
      $$('#ov-list [data-ovi]').forEach((row) => {
        const i = Number(row.dataset.ovi); if (!overrides[i]) return;
        overrides[i].cidr = $('[data-f=cidr]', row).value.trim();
        overrides[i].country = $('[data-f=country]', row).value.trim().toUpperCase();
      });
    };
    renderOv(overrides);
    $('#ov-add').onclick = () => { collect(); overrides.push({ cidr: '', country: '' }); renderOv(overrides); };
    $('#ov-save').onclick = async () => {
      collect();
      const clean = overrides.filter((o) => o.cidr && o.country);
      try {
        const fresh = await api('/api/v1/config');
        fresh.config.geoip.overrides = clean;
        await api('/api/v1/config', { method: 'PUT', body: { config: fresh.config, revision: fresh.revision } });
        toast(t('toast.saved'), 'ok'); load();
      } catch (e) { toast(e.message, 'error'); }
    };
    $('#geo-update').onclick = async () => {
      const btn = $('#geo-update'); btn.disabled = true; btn.textContent = '更新中…';
      try { await api('/api/v1/geoip/update', { method: 'POST' }); toast('GeoIP 数据库已更新', 'ok'); }
      catch (e) { toast(e.message, 'error'); }
      load();
    };
  };
  await load();
  state.timer = setInterval(() => { if (state.page === 'geoip' && !state.modalOpen) load().catch(() => {}); }, 10000);
}

/* ---------------------------------------------------------------- Settings */
async function renderSettings(root) {
  const data = await api('/api/v1/config');
  const c = data.config;
  const num = (id, label, v, attrs = '') => `<label class="field"><span>${label}</span><input id="${id}" type="number" value="${v}" ${attrs}></label>`;
  const chk = (id, label, v) => `<label class="check-row"><input type="checkbox" id="${id}" ${v ? 'checked' : ''}> ${label}</label>`;
  root.innerHTML = `
    <div class="grid cols-2">
      <div class="card">
        <div class="section-head"><h2>服务</h2><span class="mini">监听地址修改需重启进程生效</span></div>
        <label class="field"><span>监听地址</span><input id="s-listen" value="${esc(c.server.listen)}"></label>
        <div class="form-row">
          <label class="field"><span>日志级别</span><select id="s-loglevel">${['debug', 'info', 'warn', 'error'].map((l) => `<option ${c.server.log_level === l ? 'selected' : ''}>${l}</option>`).join('')}</select></label>
          ${num('s-session-ttl', '管理员会话有效期（分钟）', c.admin.session_ttl_minutes, 'min="1" max="43200"')}
        </div>
        <div class="form-row">
          ${num('s-hook-timeout', 'Hook 调度超时（ms，≤50）', c.hook.timeout_ms, 'min="1" max="50"')}
          ${num('s-hook-max', 'Hook 最大超时上限（ms）', c.hook.max_timeout_ms, 'min="10" max="1000"')}
        </div>
        <p class="mini">Hook 超时与熔断参数通过环境变量 <span class="mono">RRM_HOOK_TIMEOUT_MS</span> 等传递给 hbbs 容器；修改后需重启 hbbs。</p>
      </div>
      <div class="card">
        <div class="section-head"><h2>健康检测</h2></div>
        <div class="form-row">
          ${num('s-h-interval', '检测间隔（秒）', c.health.interval_seconds, 'min="1" max="300"')}
          ${num('s-h-timeout', '单次检测超时（ms）', c.health.timeout_ms, 'min="50" max="30000"')}
        </div>
        <div class="form-row">
          ${num('s-h-fail', '离线失败阈值（连续次数）', c.health.failure_threshold, 'min="1" max="50"')}
          ${num('s-h-recover', '恢复成功阈值（连续次数）', c.health.recovery_threshold, 'min="1" max="50"')}
        </div>
        <div class="form-row">
          ${num('s-h-degfail', '降级失败阈值（连续次数）', c.health.degraded_after_failures, 'min="1" max="50"')}
          ${num('s-h-deglat', '降级延迟阈值（ms，0=关闭）', c.health.degraded_latency_ms, 'min="0" max="60000"')}
        </div>
        <div class="form-row">
          ${num('s-h-conc', '检测并发上限', c.health.max_concurrency, 'min="1" max="256"')}
          <div>${chk('s-h-linklocal', '允许探测链路本地地址（如 169.254.x.x，SSRF 防护默认拒绝）', !!c.health.allow_link_local)}</div>
        </div>
      </div>
      <div class="card">
        <div class="section-head"><h2>GeoIP</h2></div>
        <label class="field"><span>数据库路径（MMDB）</span><input id="s-g-db" value="${esc(c.geoip.database)}"></label>
        <div class="form-row">
          ${num('s-g-ttl', '缓存 TTL（秒）', c.geoip.cache_ttl_seconds, 'min="1"')}
          ${num('s-g-size', '缓存容量（条）', c.geoip.cache_size, 'min="1" max="65536"')}
        </div>
        <label class="field"><span>更新下载地址（可选，支持 ${'${RRM_GEOIP_LICENSE_KEY}'} 占位符；留空使用 MaxMind 默认地址）</span><input id="s-g-url" value="${esc(c.geoip.update_url || '')}" placeholder="https://download.maxmind.com/..."></label>
        <div class="form-row">
          ${num('s-g-int', '自动更新间隔（小时）', c.geoip.update_interval_hours, 'min="1" max="720"')}
          ${num('s-g-ut', '更新超时（秒）', c.geoip.update_timeout_seconds, 'min="5" max="3600"')}
        </div>
        ${chk('s-g-auto', '启用自动更新（需配置 license key 或下载地址）', c.geoip.auto_update)}
      </div>
      <div class="card">
        <div class="section-head"><h2>日志与脱敏</h2></div>
        <label class="field"><span>日志文件路径（none 表示仅输出到 stdout）</span><input id="s-l-file" value="${esc(c.logging.file || '')}"></label>
        <div class="form-row">
          ${num('s-l-ret', '保留天数', c.logging.retention_days, 'min="1" max="365"')}
          ${num('s-l-total', '日志总空间上限（MB）', c.logging.max_total_size_mb, 'min="1"')}
        </div>
        <div class="form-row">
          ${num('s-l-filemb', '单文件上限（MB）', c.logging.max_file_size_mb, 'min="1"')}
          ${num('s-l-mem', '内存缓冲条数', c.logging.memory_entries || 500, 'min="0" max="10000"')}
        </div>
        ${chk('s-l-anon', '客户端 IP 脱敏（推荐开启）', c.logging.anonymize_ip)}
      </div>
    </div>
    <div class="toolbar section"><span class="spacer"></span><button class="btn primary" id="settings-save">${esc(t('common.save'))}</button></div>
    <div class="card section" style="max-width:520px">
      <div class="section-head"><h2>修改管理员密码</h2></div>
      <form id="pw-form" autocomplete="off">
        <label class="field"><span>当前密码</span><input type="password" id="pw-old" required autocomplete="current-password"></label>
        <label class="field"><span>新密码（至少 10 位）</span><input type="password" id="pw-new" required minlength="10" autocomplete="new-password"></label>
        <label class="field"><span>确认新密码</span><input type="password" id="pw-new2" required minlength="10" autocomplete="new-password"></label>
        <button class="btn primary" type="submit">更新密码</button>
      </form>
      <p class="mini">密码仅以 bcrypt 哈希形式保存在配置文件中；修改后所有其他会话立即失效。</p>
    </div>`;
  $('#settings-save').onclick = async () => {
    try {
      const fresh = await api('/api/v1/config');
      const n = fresh.config;
      n.server.listen = $('#s-listen').value.trim();
      n.server.log_level = $('#s-loglevel').value;
      n.admin.session_ttl_minutes = Number($('#s-session-ttl').value);
      n.hook.timeout_ms = Number($('#s-hook-timeout').value);
      n.hook.max_timeout_ms = Number($('#s-hook-max').value);
      n.health.interval_seconds = Number($('#s-h-interval').value);
      n.health.timeout_ms = Number($('#s-h-timeout').value);
      n.health.failure_threshold = Number($('#s-h-fail').value);
      n.health.recovery_threshold = Number($('#s-h-recover').value);
      n.health.degraded_after_failures = Number($('#s-h-degfail').value);
      n.health.degraded_latency_ms = Number($('#s-h-deglat').value);
      n.health.max_concurrency = Number($('#s-h-conc').value);
      n.health.allow_link_local = $('#s-h-linklocal').checked;
      n.geoip.database = $('#s-g-db').value.trim();
      n.geoip.cache_ttl_seconds = Number($('#s-g-ttl').value);
      n.geoip.cache_size = Number($('#s-g-size').value);
      n.geoip.update_url = $('#s-g-url').value.trim();
      n.geoip.update_interval_hours = Number($('#s-g-int').value);
      n.geoip.update_timeout_seconds = Number($('#s-g-ut').value);
      n.geoip.auto_update = $('#s-g-auto').checked;
      n.logging.file = $('#s-l-file').value.trim();
      n.logging.retention_days = Number($('#s-l-ret').value);
      n.logging.max_total_size_mb = Number($('#s-l-total').value);
      n.logging.max_file_size_mb = Number($('#s-l-filemb').value);
      n.logging.memory_entries = Number($('#s-l-mem').value);
      n.logging.anonymize_ip = $('#s-l-anon').checked;
      await api('/api/v1/config', { method: 'PUT', body: { config: n, revision: fresh.revision } });
      toast(t('toast.saved'), 'ok'); renderSettings(root);
    } catch (e) { toast(e.message, 'error'); }
  };
  $('#pw-form').onsubmit = async (ev) => {
    ev.preventDefault();
    const oldPw = $('#pw-old').value, n1 = $('#pw-new').value, n2 = $('#pw-new2').value;
    if (n1 !== n2) { toast('两次输入的新密码不一致', 'error'); return; }
    try {
      const res = await api('/api/v1/auth/password', { method: 'POST', body: { current_password: oldPw, new_password: n1 } });
      state.csrf = res.csrf_token; sessionStorage.setItem('rrm_csrf', state.csrf);
      toast('密码已更新，其他会话已失效', 'ok'); ev.target.reset();
    } catch (e) { toast(e.message, 'error'); }
  };
}

/* ---------------------------------------------------------------- Versions */
async function renderVersions(root) {
  const load = async () => {
    const v = await api('/api/v1/version');
    const compatCls = v.compatibility_status === 'verified' ? 'ok' : (v.compatibility_status === 'unknown' ? 'muted-pill' : 'warn');
    root.innerHTML = `
      <div class="grid cols-2">
        <div class="card">
          <div class="section-head"><h2>Go 外挂（Relay Manager）</h2><span class="pill ok"><span class="dot"></span>独立升级</span></div>
          <div class="kv">
            <div class="k">版本</div><div class="v"><b>${esc(v.manager.version)}</b></div>
            <div class="k">Commit</div><div class="v mono">${esc(v.manager.commit)}</div>
            <div class="k">构建时间</div><div class="v">${esc(v.manager.build_time)}</div>
            <div class="k">API 版本</div><div class="v">v${esc(v.manager.api_version)}（保持向后兼容）</div>
          </div>
        </div>
        <div class="card">
          <div class="section-head"><h2>Rust Hook / 官方 hbbs</h2><span class="pill ${compatCls}">${esc(v.compatibility_status)}</span></div>
          <div class="kv">
            <div class="k">Hook 版本</div><div class="v"><b>${esc(v.hook_version || '—')}</b> · API v${esc(v.hook_api_version || '1')}</div>
            <div class="k">Overlay 版本</div><div class="v">${esc(v.overlay_version || '—')}</div>
            <div class="k">hbbs 版本 / Tag</div><div class="v">${esc(v.hbbs_version || '未记录')} ${v.hbbs_tag ? '· ' + esc(v.hbbs_tag) : ''}</div>
            <div class="k">hbbs Commit</div><div class="v mono">${esc(v.hbbs_commit || '—')}</div>
            <div class="k">hbbs 构建时间</div><div class="v">${esc(v.hbbs_built_at || '—')}</div>
            <div class="k">镜像二进制 SHA256</div><div class="v mono">${esc(v.hbbs_binary_sha256 || '—')}</div>
          </div>
        </div>
      </div>
      <div class="card section" style="max-width:760px">
        <div class="section-head"><h2>版本说明</h2></div>
        <p class="mini">版本清单来自部署时生成的 <span class="mono">${esc(v.versions_file || 'data/versions.json')}</span>（构建/安装脚本写入）。</p>
        <ul class="mini" style="line-height:1.9;padding-left:18px">
          <li>修改调度算法或管理页面：仅升级 Go 外挂（独立镜像，无需重新编译 hbbs）。</li>
          <li>官方 hbbs 升级：执行 <span class="mono">./manage.sh check-update</span> 检查新版本，再执行 <span class="mono">./manage.sh upgrade</span> 自动获取源码、注入 Overlay、编译、测试并生成候选镜像。</li>
          <li>升级默认需要管理员确认，先备份生产数据；验证失败会自动回滚到上一可用版本（<span class="mono">./manage.sh rollback</span>）。</li>
          <li>出于安全考虑，Web 页面不直接执行宿主机升级操作，也不挂载 Docker Socket。</li>
        </ul>
      </div>`;
  };
  await load();
}

/* ---------------------------------------------------------------- Boot */
function boot() {
  $('#login-form').addEventListener('submit', doLogin);
  $('#logout-btn').addEventListener('click', doLogout);
  $('#refresh-btn').addEventListener('click', () => route());
  $('#nav-toggle').addEventListener('click', () => { $('#sidebar').classList.add('open'); $('#sidebar-backdrop').classList.remove('hidden'); });
  $('#nav-close').addEventListener('click', closeSidebar);
  $('#sidebar-backdrop').addEventListener('click', closeSidebar);
  $('#lang-toggle').addEventListener('click', () => {
    state.lang = state.lang === 'zh' ? 'en' : 'zh';
    localStorage.setItem('rrm_lang', state.lang);
    document.documentElement.lang = state.lang === 'zh' ? 'zh-CN' : 'en';
    $$('[data-i18n]').forEach((el) => { el.textContent = t(el.dataset.i18n); });
    if (state.page) $('#page-title').textContent = t('page.' + state.page);
  });
  initAuth();
  api('/api/v1/version').then((v) => { $('#brand-version').textContent = 'v' + v.manager.version; }).catch(() => {});
}
function closeSidebar() { $('#sidebar').classList.remove('open'); $('#sidebar-backdrop').classList.add('hidden'); }
document.addEventListener('DOMContentLoaded', boot);
})();
