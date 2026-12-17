'use strict';
const $ = id => document.getElementById(id);
const titles = { pikpak: 'PikPak', '115': '115 网盘', baidu: '百度网盘', local: '本地目录' };
const routes = { system: '系统环境', direct: '直连', proxy: '代理' };
const phases = { download: '下载', upload: '上传', verifySource: '计算 SHA1 校验', verifyCache: '复核缓存 SHA1', verifyUpload: '计算上传 SHA1', verifyTarget: '校验目标文件' };
let defaults = {};
const stages = {
  queued: '排队中', scanning: '扫描中', running: '迁移中', retry: '等待重试', disk: '等待空间',
  pausing: '正在暂停', paused: '已暂停', canceling: '正在取消', canceled: '已取消',
  auth: '待验证', failed: '失败', interrupted: '已中断', done: '已完成'
};
const controls = {
  pause: ['queued', 'scanning', 'running', 'retry', 'disk'],
  resume: ['paused', 'failed', 'interrupted', 'retry'],
  cancel: ['queued', 'scanning', 'running', 'retry', 'disk', 'paused', 'auth', 'interrupted', 'failed'],
  delete: ['done', 'canceled', 'failed', 'interrupted']
};
const controlNames = { pause: '暂停', resume: '继续', cancel: '取消', delete: '删除记录' };
const controlIcons = { pause: 'pause', resume: 'play', cancel: 'close', delete: 'trash' };
const statusIcons = {
  queued: 'clock', scanning: 'search', running: 'activity', retry: 'reload-icon', disk: 'disk',
  pausing: 'pause', paused: 'pause', canceling: 'loader', canceled: 'ban', auth: 'key-icon',
  failed: 'alert-circle', interrupted: 'alert-triangle', done: 'check-circle'
};
const phaseIcons = { download: 'download', upload: 'upload', verifySource: 'shield', verifyCache: 'shield', verifyUpload: 'shield', verifyTarget: 'shield' };
let removable = new Set();
let accountKinds = new Map();
const login = $('login'), connect = $('connect'), transfer = $('transfer');
const account = $('account'), browse = $('browse');
let active = false, refreshID = 0, refreshTimer, stateRequest, lastSync, accountSnapshot, taskSnapshot;
let liveState, syncing = false, polling = false, stream, streamReady = false;
let handshakeNote, streamDeadline, retryTimer, retryDelay = 3000;
const syncTime = new Intl.DateTimeFormat('zh-CN', { timeStyle: 'medium', hour12: false });
const taskRates = new WeakMap();
const browseCache = new Map();

function node(tag, css, text) {
  const el = document.createElement(tag);
  if (css) el.className = css;
  if (text != null) el.textContent = text;
  return el;
}
function icon(name) {
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg'), use = document.createElementNS(ns, 'use');
  svg.setAttribute('aria-hidden', 'true');
  use.setAttribute('href', '#' + name);
  svg.append(use);
  return svg;
}
function button(css, text, action) {
  const el = node('button', css, text);
  el.type = 'button';
  el.addEventListener('click', action);
  return el;
}
function size(bytes) {
  if (!Number.isFinite(bytes) || bytes < 0) return '未知';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];
  let i = 0;
  while (bytes >= 1024 && i < units.length - 1) { bytes /= 1024; i++; }
  return `${+bytes.toFixed(i ? 2 : 0)} ${units[i]}`;
}
function rate(bytes) {
  if (!Number.isFinite(bytes) || bytes < 0) return '未知';
  const units = ['B/s', 'KB/s', 'MB/s', 'GB/s', 'TB/s', 'PB/s'];
  let i = 0;
  while (bytes >= 1000 && i < units.length - 1) { bytes /= 1000; i++; }
  return `${+bytes.toFixed(i ? 2 : 0)} ${units[i]}`;
}
function isTransferPhase(phase) {
  return phase === 'download' || phase === 'upload';
}
function transferRate(tasks) {
  return (tasks || [])
    .filter(t => t.status === 'running' && isTransferPhase(t.progress?.phase) && t.progress.speed > 0)
    .reduce((n, t) => n + t.progress.speed, 0);
}
function activeNote(tasks, active) {
  if (!active) return '当前没有传输任务';
  const speed = transferRate(tasks);
  return speed > 0 ? `传输进行中 · ${rate(speed)}` : '传输进行中，自动刷新';
}
async function api(name, body = {}, signal) {
  const res = await fetch('/api/' + name, {
    method: 'POST', credentials: 'same-origin', mode: 'same-origin', redirect: 'error',
    headers: { 'Content-Type': 'application/json', 'X-CloudMove': '1' },
    body: JSON.stringify(body), signal
  });
  signal?.throwIfAborted();
  if (res.status === 401 && name !== 'login') {
    lock(active ? '会话已过期，请重新登录。' : '');
    throw new Error('请重新登录管理台');
  }
  const data = await res.json().catch(() => { throw new Error('响应异常，请确认服务是否可用。'); });
  if (!res.ok) throw new Error(data.error || `操作失败（HTTP ${res.status}）`);
  return data;
}
function message(error) {
  return error instanceof TypeError ? '连接失败，请检查管理台服务。写入操作请先刷新核实结果。' : error.message;
}
async function submit(btn, error, run) {
  if (btn.disabled) return;
  btn.disabled = true;
  btn.setAttribute('aria-busy', 'true');
  error.textContent = '';
  try { await run(); }
  catch (e) { if (e.name !== 'AbortError') { error.textContent = message(e); if (error.id === 'connect-error' && account.open && !$('proxy').hasAttribute('aria-invalid')) error.focus(); } }
  finally { btn.disabled = false; btn.removeAttribute('aria-busy'); }
}
function mask(form) {
  for (const btn of form.querySelectorAll('.reveal')) {
    btn.setAttribute('aria-pressed', 'false');
    btn.previousElementSibling.type = 'password';
  }
}
for (const btn of document.querySelectorAll('.reveal')) {
  btn.addEventListener('click', () => {
    const input = btn.previousElementSibling;
    const reveal = input.type === 'password';
    input.type = reveal ? 'text' : 'password';
    btn.setAttribute('aria-pressed', String(reveal));
  });
}

// Only retain the transfer editor for the current tab. Never store credentials in Web Storage.
const pageDescriptions = new Map([
  ['#new-transfer', '选择来源和目标。文件先下载到本机缓存，再上传到目标网盘。'],
  ['#transfer-queue', '查看实时进度和缓存用量，暂停、继续或取消任务。'],
  ['#drives', '连接网盘、管理文件和目录，或断开不再使用的账号。']
]);
const workLinks = document.querySelectorAll('.work-nav a');
const workPages = document.querySelectorAll('[data-work-page]');
function showWorkPage() {
  const hash = pageDescriptions.has(location.hash) ? location.hash : '#new-transfer';
  for (const page of workPages) page.hidden = `#${page.dataset.workPage}` !== hash;
  for (const link of workLinks) {
    if (link.hash === hash) {
      link.setAttribute('aria-current', 'page');
      $('work-title').textContent = link.textContent.trim();
    } else {
      link.removeAttribute('aria-current');
    }
  }
  $('work-sub').textContent = pageDescriptions.get(hash);
  document.title = `${$('work-title').textContent} · CloudMove`;
}
window.addEventListener('hashchange', () => {
  if (!active) return;
  showWorkPage();
  $('work-title').focus({ preventScroll: true });
  window.scrollTo(0, 0);
});
document.querySelector('.skip').addEventListener('click', event => {
  event.preventDefault();
  $('work-title').focus();
});

const draftKey = 'cloudmove.route';
function draft() {
  try { return JSON.parse(sessionStorage.getItem(draftKey)) || {}; } catch { return {}; }
}
function routeData() {
  return { src: $('src').value, srcPath: $('srcPath').value, dst: $('dst').value, dstDir: $('dstDir').value };
}
function saveDraft() {
  // Never persist consent to remove source data, including in a browser-restored form.
  try { sessionStorage.setItem(draftKey, JSON.stringify(routeData())); } catch { /* optional storage */ }
}
function lock(reason) {
  active = syncing = false;
  suspendSync();
  invalidateFileAction();
  listing?.abort();
  listing = null;
  browseSession = null;
  liveState = lastSync = undefined;
  $('sync-note').textContent = $('boot-status').textContent = '';
  document.querySelectorAll('dialog[open]').forEach(d => d.close());
  $('top').hidden = $('work').hidden = true;
  $('gate').hidden = false;
  document.title = '登录 · CloudMove';
  $('login-error').textContent = reason;
  $('accounts').replaceChildren(); $('tasks').replaceChildren(); $('files').replaceChildren();
  $('src').replaceChildren(); $('dst').replaceChildren(); transfer.reset();
  $('feedback').textContent = $('transfer-error').textContent = '';
  $('view-queue').hidden = true;
  $('queue-feedback').textContent = $('queue-error').textContent = '';
  $('auth-hold').hidden = true;
  removable.clear();
  browseCache.clear();
  accountSnapshot = taskSnapshot = null;
  mask(login);
}
login.addEventListener('submit', e => {
  e.preventDefault();
  submit(e.submitter || login.querySelector('[type=submit]'), $('login-error'), async () => {
    await api('login', { key: $('key').value.trim() });
    $('key').value = '';
    mask(login);
    beginSync();
  });
});
$('logout').addEventListener('click', () => submit($('logout'), $('network'), async () => {
  await api('logout');
  try { sessionStorage.removeItem(draftKey); } catch { /* optional storage */ }
  lock('');
  $('key').focus();
}));

function renderAccounts(accounts) {
  const snapshot = JSON.stringify(accounts);
  if (snapshot === accountSnapshot) return;
  const current = draft();
  if (accountSnapshot == null) {
    for (const id of ['srcPath', 'dstDir']) if (typeof current[id] === 'string') $(id).value = current[id];
  }
  accountSnapshot = snapshot;
  $('account-count').textContent = accounts.length;
  $('no-accounts').hidden = accounts.length > 0;
  $('accounts').replaceChildren(...accounts.map(({ name, kind, network }) => {
    const item = node('li', 'account-item'), row = node('article', 'account-card');
    const badge = node('span', 'badge'), label = node('div', 'name');
    row.dataset.kind = kind;
    badge.setAttribute('aria-hidden', 'true');
    badge.dataset.kind = kind;
    badge.append(icon(kind === 'local' ? 'disk' : 'cloud'));
    const meta = node('span', 'account-meta');
    meta.append(node('span', 'tag', titles[kind] || kind));
    if (network && routes[network]) meta.append(node('span', 'tag tag-route', routes[network]));
    if (kind === 'local') meta.append(node('span', 'tag tag-local', '本机缓存'));
    label.append(node('h3', '', name), meta);
    row.append(badge, label);
    const actions = node('footer', 'account-actions');
    const manage = button('plain account-manage', '管理文件', () => openBrowser({ name, kind, manage: true }));
    manage.setAttribute('aria-label', `管理文件：${name}`);
    manage.prepend(icon('folder'));
    actions.append(manage);
    if (kind !== 'local') {
      const remove = button('plain account-remove', '断开', () => disconnect(name));
      remove.setAttribute('aria-label', `断开 ${name}`);
      remove.prepend(icon('exit'));
      actions.append(remove);
    }
    row.append(actions);
    item.append(row);
    return item;
  }));
  accountKinds = new Map(accounts.map(a => [a.name, a.kind]));
  for (const id of ['src', 'dst']) {
    const select = $(id), value = select.value || current[id];
    select.replaceChildren(new Option(accounts.length ? '请选择网盘' : '请先添加网盘', ''),
      ...accounts.map(a => new Option(`${a.name} · ${titles[a.kind]}`, a.name)));
    if (accounts.some(a => a.name === value)) select.value = value;
  }
}
function disconnect(name) {
  $('remove-text').textContent = `将从管理台移除「${name}」，不会删除网盘文件。`;
  $('remove-error').textContent = '';
  $('disconnect').showModal();
  $('remove').onclick = () => submit($('remove'), $('remove-error'), async () => {
    await api('disconnect', { name });
    $('disconnect').close();
    browseCache.delete(name);
    await afterWrite();
    saveDraft();
  });
}
function remainingTime(seconds) {
  if (seconds < 60) return `约 ${Math.max(1, Math.ceil(seconds))} 秒`;
  const minutes = Math.ceil(seconds / 60);
  if (minutes < 60) return `约 ${minutes} 分钟`;
  const hours = Math.ceil(minutes / 60);
  return hours < 24 ? `约 ${hours} 小时` : `约 ${Math.ceil(hours / 24)} 天`;
}
function phaseETA(p) {
  if (!(p.size > 0) || p.phase === 'verifyTarget') return '本阶段剩余时间：暂无法估算';
  const remaining = p.size - (p.bytes || 0);
  if (remaining <= 0) return '本阶段数据已处理，正在收尾';
  if (!(p.speed > 0)) return '本阶段剩余时间：等待有效测速';
  return `本阶段剩余${remainingTime(remaining / p.speed)}`;
}
function taskETA(info, task) {
  const { status, done, total, bytes, totalBytes } = task;
  if (status !== 'running') {
    taskRates.delete(info);
    return status === 'done' ? '任务剩余 0 · 已完成' : `任务剩余时间：${stages[status] || '暂无法估算'}`;
  }
  // Sample verified data only, so the rate includes download, upload and verification.
  const now = performance.now();
  let sample = taskRates.get(info);
  if (!sample || done < sample.done || bytes < sample.bytes) {
    sample = { done, bytes, now, speed: 0 };
    taskRates.set(info, sample);
  } else if (done - sample.done >= 2 && bytes > sample.bytes && now - sample.now >= 8000) {
    const speed = (bytes - sample.bytes) / ((now - sample.now) / 1000);
    taskRates.set(info, sample = { done, bytes, now, speed: sample.speed ? (0.7 * sample.speed + 0.3 * speed) : speed });
  }
  if (done >= total) return '任务剩余时间：正在收尾';
  if (!Number.isFinite(totalBytes) || totalBytes <= bytes || (task.progress && !(task.progress.speed > 0))) {
    return '任务剩余时间：暂无法估算';
  }
  if (sample.speed > 0 && now - sample.now < 60000) return `任务剩余${remainingTime((totalBytes - bytes) / sample.speed)}`;
  return '任务剩余时间：正在收集完整文件样本';
}
function describeProgress(bar, id, text) {
  const label = node('span', 'progress-eta', text);
  label.id = id;
  bar.setAttribute('aria-describedby', id);
  return label;
}
function currentProgress(task) {
  const p = task.progress;
  if (!p || !phases[p.phase]) return;
  const row = node('div', 'meter small');
  row.dataset.phase = p.phase;
  const summary = node('div', 'row meter-head');
  const label = node('span', 'meter-label');
  label.append(icon(phaseIcons[p.phase] || 'file'), node('b', '', phases[p.phase]));
  summary.append(label);
  row.append(summary);
  const bar = node('progress');
  bar.setAttribute('aria-label', `任务 ${task.id} 当前文件${phases[p.phase]}进度`);
  if (['download', 'upload', 'verifySource', 'verifyCache', 'verifyUpload'].includes(p.phase)) {
    summary.append(node('span', 'meter-bytes', `${size(p.bytes)} / ${size(p.size)}`));
    if (p.speed > 0) summary.append(node('span', 'meter-speed', isTransferPhase(p.phase) ? rate(p.speed) : `校验速度 ${rate(p.speed)}`));
    if (p.size > 0) {
      bar.max = p.size;
      bar.value = p.bytes;
      summary.append(node('strong', 'push', `${Math.floor(100 * p.bytes / p.size)}%`));
    }
  }
  row.append(bar, describeProgress(bar, `phase-eta-${task.id}`, phaseETA(p)));
  return row;
}
// Key rows by task ID and only replace their read-only contents on state updates.
// Action buttons keep their identity, focus and in-flight state between updates.
function taskRow(task) {
  const item = node('li'), info = node('div', 'task-info'), tools = node('div', 'task-tools');
  item.dataset.id = task.id;
  item.tabIndex = -1;
  item.setAttribute('aria-label', `任务 ${task.id}`);
  for (const [action, label] of Object.entries(controlNames)) {
    const btn = button(['pause', 'resume'].includes(action) ? 'soft' : 'plain', label, () => control(item, btn, action));
    btn.dataset.action = action;
    btn.setAttribute('aria-label', `${label} · 任务 ${task.id}`);
    btn.prepend(icon(controlIcons[action]));
    tools.append(btn);
  }
  item.append(info, tools);
  return item;
}
function taskDetails(info, task) {
  const { id, status } = task;
  const tag = node('span', 'status');
  tag.dataset.status = status;
  tag.append(icon(statusIcons[status] || 'clock'), node('span', '', stages[status] || status));
  const head = node('div', 'row task-head');
  head.append(node('span', 'serial', `#${id}`), tag);
  if (task.deleteSource) {
    const risk = node('strong', 'source-risk');
    risk.append(icon('alert-triangle'), node('span', '', '逐文件校验后删除源文件'));
    head.append(risk);
  }
  const path = node('div', 'task-path');
  const from = node('span', 'path-part');
  from.append(node('span', 'path-label', '来源'), node('bdi', '', `${task.src}:${task.srcPath}`));
  const to = node('span', 'path-part');
  to.append(node('span', 'path-label', '目标'), node('bdi', '', `${task.dst}:${task.dstDir}`));
  const arrow = node('span', 'path-arrow');
  arrow.append(icon('arrow'));
  path.append(from, arrow, to);
  info.replaceChildren(head, path);
  if (task.total > 0 || status === 'scanning' || status === 'done') {
    const progress = node('div', 'small progress-summary');
    progress.append(node('span', 'progress-text', status === 'scanning' ? '正在扫描源目录' :
      `${task.done || 0} / ${task.total || 0} 个文件 · ${size(task.bytes)}`));
    const bar = node('progress');
    bar.setAttribute('aria-label', `任务 ${id} 文件进度`);
    if (status !== 'scanning') {
      bar.max = task.total || 1;
      bar.value = status === 'done' ? bar.max : (task.done || 0);
      if (task.total > 0) {
        const percent = status === 'done' ? 100 : Math.min(100, Math.round(100 * (task.done || 0) / task.total));
        progress.append(node('span', 'progress-pct', `${percent}%`));
      }
    }
    progress.append(bar, describeProgress(bar, `task-eta-${id}`, taskETA(info, task)));
    info.append(progress);
  } else {
    taskRates.delete(info);
  }
  if (task.current && !['done', 'canceled'].includes(status)) {
    const current = node('p', 'small task-current');
    current.append(icon('file'), node('span', '', `当前：${task.current}`));
    info.append(current);
  }
  const meter = status === 'running' && currentProgress(task);
  if (meter) info.append(meter);
  const notes = [];
  if (status === 'disk') notes.push(['disk', '请释放缓存盘空间，队列将自动重新检查。']);
  if (task.attempts > 0) notes.push(['reload-icon', `尝试次数：${task.attempts}`]);
  if (task.retryAt > 0 && ['retry', 'disk'].includes(status)) {
    notes.push(['clock', `下次${status === 'disk' ? '检查' : '重试'}：${new Date(task.retryAt * 1000).toLocaleString('zh-CN', { hour12: false })}`]);
  }
  if (notes.length) {
    const box = node('div', 'task-notes');
    for (const [name, text] of notes) {
      const note = node('span', 'note');
      note.append(icon(name), node('span', '', text));
      box.append(note);
    }
    info.append(box);
  }
  if (task.error) {
    const err = node('p', 'error task-error');
    err.append(icon('alert-circle'), node('span', '', task.error));
    info.append(err);
  }
}
function updateTaskETA(task) {
  const label = task && $(`task-eta-${task.id}`);
  if (!label) return;
  const text = taskETA(label.closest('.task-info'), task);
  if (label.textContent !== text) label.textContent = text;
}
function renderTasks(tasks) {
  const snapshot = JSON.stringify(tasks);
  if (snapshot === taskSnapshot) {
    updateTaskETA(tasks.find(task => task.status === 'running'));
    return;
  }
  taskSnapshot = snapshot;
  $('task-count').textContent = tasks.length;
  $('no-tasks').hidden = tasks.length > 0;
  const list = $('tasks'), focus = document.activeElement;
  const focusedRow = list.contains(focus) ? focus.closest('li') : null;
  const rows = new Map(Array.from(list.children, el => [el.dataset.id, el]));
  const finished = [];
  for (const [index, task] of tasks.entries()) {
    const id = String(task.id);
    const item = rows.get(id) || taskRow(task);
    rows.delete(id);
    if (list.children[index] !== item) list.insertBefore(item, list.children[index] || null);
    const signature = JSON.stringify(task);
    if (item.dataset.snapshot === signature) continue;
    if (item.dataset.status && item.dataset.status !== 'done' && task.status === 'done') finished.push('#' + id);
    item.dataset.status = task.status;
    item.dataset.snapshot = signature;
    taskDetails(item.firstElementChild, task);
    const tools = item.lastElementChild;
    for (const btn of tools.children) btn.hidden = !controls[btn.dataset.action].includes(task.status);
    tools.hidden = !tools.querySelector('button:not([hidden])');
  }
  for (const item of rows.values()) item.remove();
  if (focusedRow) {
    if (!focusedRow.isConnected) $('queue-title').focus();
    else if (focus.hidden) focusedRow.focus();
    else if (document.activeElement !== focus) focus.focus();
  }
  if (finished.length) $('queue-feedback').textContent = `任务 ${finished.join('、')} 已完成。`;
}
function control(item, btn, action) {
  const task = JSON.parse(item.dataset.snapshot);
  const run = async () => {
    if (!item.isConnected || !controls[action].includes(item.dataset.status)) throw new Error('任务状态已变化，请返回队列查看。');
    await api(action, { id: task.id });
    $('queue-feedback').textContent = `任务 #${task.id}：已提交${controlNames[action]}请求。`;
    await afterWrite();
  };
  $('queue-error').textContent = '';
  if (action === 'delete') {
    confirmAction(task, `删除任务 #${task.id} 的记录？`, '将清理本任务的记录和本地缓存。已上传的文件不受影响，删除后无法继续此任务。', '删除记录', run);
  } else if (action === 'cancel') {
    confirmAction(task, `取消任务 #${task.id}？`, '取消后无法继续此任务。已上传的文件不会撤回，已删除的源文件不会恢复。', '取消任务', run);
  } else if (action === 'resume' && task.deleteSource) {
    confirmAction(task, `继续任务 #${task.id}？`, '此任务会在每个文件校验成功后立即删除对应源文件，不删除文件夹。', '确认继续', run);
  } else {
    submit(btn, $('queue-error'), run);
  }
}
$('unblock').addEventListener('click', () => submit($('unblock'), $('queue-error'), async () => {
  await api('unblock');
  $('queue-feedback').textContent = '已请求恢复队列。';
  await afterWrite();
}));
function renderOverview(accounts, tasks, authPaused) {
  const remote = accounts.filter(a => a.kind !== 'local').length;
  const active = tasks.filter(t => ['running', 'scanning', 'pausing', 'canceling'].includes(t.status)).length;
  const queued = tasks.filter(t => ['queued', 'retry', 'disk', 'auth', 'paused'].includes(t.status)).length;
  const done = tasks.filter(t => t.status === 'done').length;
  const waiting = tasks.filter(t => ['queued', 'running', 'pausing', 'paused', 'retry', 'disk', 'auth'].includes(t.status));
  const scanning = tasks.some(t => t.status === 'scanning');
  const unscanned = waiting.some(t => t.totalBytes == null);
  const pendingBytes = waiting.reduce((n, t) => t.totalBytes == null ? n : n + Math.max(0, t.totalBytes - (t.bytes || 0)), 0);
  $('stat-accounts').textContent = String(accounts.length);
  $('stat-accounts-note').textContent = `${remote} 个网盘账号 · ${accounts.length - remote} 个本地目录`;
  $('stat-active').textContent = String(active);
  $('stat-active-note').textContent = activeNote(tasks, active);
  $('stat-queued').textContent = String(queued);
  $('stat-queued-note').textContent = authPaused ? '账号待验证，队列已暂停' : (queued ? '等待空间、重试或暂停中' : '队列空闲');
  $('stat-done').textContent = String(done);
  $('stat-done-note').textContent = done ? '已完成并保留源文件（除非另行确认）' : '暂无已完成任务';
  $('queue-bytes').textContent = scanning || unscanned
    ? (pendingBytes > 0 ? size(pendingBytes) + ' + ' : '') + (scanning ? '扫描中' : '待扫描')
    : size(pendingBytes);
}
function showSyncNote(text) {
  const note = $('sync-note');
  const message = `${text}当前显示 ${syncTime.format(lastSync)} 的数据，进度和剩余时间可能已变化。`;
  if (note.textContent !== message) note.textContent = message;
}
function syncReceived() {
  lastSync = new Date();
  $('sync-note').textContent = $('boot-status').textContent = '';
}
function acceptState(data) {
  const fromGate = !active && !$('gate').hidden;
  if (!active) showWorkPage();
  active = true;
  liveState = data;
  const { accounts = [], tasks = [], authPaused, network, removable: allowed, freeBytes } = data;
  $('gate').hidden = true;
  $('top').hidden = $('work').hidden = false;
  syncReceived();
  $('network').textContent = '';
  $('free').textContent = size(freeBytes);
  defaults = network || {};
  removable = new Set(allowed || []);
  renderAccounts(accounts);
  updateSourceOption();
  $('auth-hold').hidden = !authPaused;
  renderTasks(tasks);
  renderOverview(accounts, tasks, Boolean(authPaused));
  if (fromGate) $('work-title').focus();
}
function acceptProgress({ id, progress, current }) {
  const tasks = liveState.tasks;
  const index = tasks?.findIndex(t => t.id === id && t.status === 'running' && (current === undefined || t.current === current));
  if (!(index >= 0)) return;
  const task = tasks[index] = { ...tasks[index], progress };
  const item = $('tasks').querySelector(`li[data-id="${id}"]`);
  if (!item) return;
  // Do not rebuild the list or replace focused task controls for byte counters.
  const info = item.firstElementChild;
  const previous = info.querySelector('.meter');
  const next = currentProgress(task);
  if (previous && next) previous.replaceWith(next);
  else if (previous) previous.remove();
  else if (next) info.insertBefore(next, info.querySelector('.task-notes, .task-error'));
  item.dataset.snapshot = JSON.stringify(task);
  taskSnapshot = null;
  updateTaskETA(task);
  $('stat-active-note').textContent = activeNote(liveState.tasks, true);
}
function stopPolling() {
  polling = false;
  refreshID++;
  clearTimeout(refreshTimer);
  stateRequest?.abort();
  stateRequest = undefined;
}
async function refresh() {
  if (!polling || document.hidden) return;
  const request = ++refreshID;
  clearTimeout(refreshTimer);
  stateRequest?.abort();
  const controller = stateRequest = new AbortController();
  const slow = setTimeout(() => {
    if (active && !$('sync-note').textContent) showSyncNote('状态同步较慢。');
    else if (!active && $('gate').hidden) $('boot-status').textContent = '正在连接管理台，服务响应较慢，请稍候。';
  }, 2500);
  const timeout = setTimeout(() => controller.abort(), 12000);
  let delay = 15000;
  try {
    const data = await api('state', {}, controller.signal);
    if (request !== refreshID) return;
    acceptState(data);
    const tasks = data.tasks || [];
    if (tasks.some(t => ['running', 'scanning', 'pausing', 'canceling'].includes(t.status))) delay = 1000;
    else if (tasks.some(t => ['queued', 'retry', 'disk', 'auth'].includes(t.status))) delay = 5000;
  } catch (e) {
    if (request !== refreshID) return;
    if (active) {
      showSyncNote('暂未同步到最新状态，将自动重试。');
      delay = 5000;
    } else {
      lock(controller.signal.aborted ? '连接管理台超时，请重试。' : message(e));
    }
  } finally {
    clearTimeout(slow);
    clearTimeout(timeout);
    if (stateRequest === controller) stateRequest = undefined;
    if (request === refreshID && polling && !document.hidden) refreshTimer = setTimeout(refresh, delay);
  }
}
function closeStream() {
  clearTimeout(handshakeNote);
  clearTimeout(streamDeadline);
  stream?.close();
  stream = undefined;
  streamReady = false;
}
function suspendSync() {
  clearTimeout(retryTimer);
  closeStream();
  stopPolling();
}
function scheduleReconnect() {
  clearTimeout(retryTimer);
  retryTimer = setTimeout(openStream, retryDelay);
  retryDelay = Math.min(retryDelay * 2, 30000);
}
function openStream() {
  if (!syncing || document.hidden || stream) return;
  if (typeof EventSource !== 'function') {
    polling = true;
    void refresh();
    return;
  }
  const source = stream = new EventSource('/api/events');
  function fail() {
    if (stream !== source) return;
    const needsFallback = !polling;
    closeStream(); // Reconnect ourselves so native retries and polling do not race.
    if (!syncing || document.hidden) return;
    if (needsFallback) {
      if (active) showSyncNote('实时连接已中断，正在尝试更新状态。');
      polling = true;
      void refresh();
    }
    scheduleReconnect();
  }
  if (!polling) handshakeNote = setTimeout(() => {
    if (active && !$('sync-note').textContent) showSyncNote('状态同步较慢。');
    else if (!active && $('gate').hidden) $('boot-status').textContent = '正在连接管理台，服务响应较慢，请稍候。';
  }, 2500);
  streamDeadline = setTimeout(fail, 5000); // HTTP open alone isn't a fresh snapshot.
  source.addEventListener('error', fail);
  source.addEventListener('session', () => {
    if (stream === source) lock('会话已过期，请重新登录。');
  });
  for (const type of ['snapshot', 'state', 'progress', 'heartbeat']) {
    source.addEventListener(type, event => {
      if (stream !== source || (!streamReady && type !== 'snapshot')) return;
      let data;
      try { data = JSON.parse(event.data); } catch { fail(); return; }
      if (!data || typeof data !== 'object' || Array.isArray(data)) { fail(); return; }
      if (type === 'snapshot') {
        if (!Array.isArray(data.accounts) || !Array.isArray(data.tasks)) { fail(); return; }
        clearTimeout(handshakeNote);
        stopPolling(); // Ignore any in-flight /api/state response before applying the snapshot.
        streamReady = true;
        retryDelay = 3000;
        acceptState(data);
      } else if (type === 'state') {
        acceptState({ ...liveState, ...data });
      } else {
        if (type === 'progress') acceptProgress(data);
        else updateTaskETA(liveState.tasks?.find(task => task.status === 'running'));
        syncReceived();
      }
      clearTimeout(streamDeadline);
      streamDeadline = setTimeout(fail, 35000);
    });
  }
}
function beginSync() {
  syncing = true;
  retryDelay = 3000;
  openStream();
}
function afterWrite() {
  // A healthy stream observes the same durable writes, including from other tabs.
  if (polling) return refresh();
}
$('refresh').addEventListener('click', () => submit($('refresh'), $('network'), async () => {
  if (polling) await afterWrite();
  else {
    closeStream();
    openStream(); // Request a new authoritative snapshot without racing the live stream.
  }
}));
document.addEventListener('visibilitychange', () => {
  if (document.hidden) suspendSync();
  else if (syncing) beginSync();
});
window.addEventListener('pagehide', suspendSync);
window.addEventListener('pageshow', event => { if (event.persisted && syncing) beginSync(); });

// Login approval requests never overlap. A changed method or a closed dialog cancels the old flow.
let approvalTimer, pending;
function stopApproval() {
  clearTimeout(approvalTimer);
  pending?.abort(); pending = null;
  $('approval').hidden = true;
  $('connect-btn').hidden = false;
  $('qr').removeAttribute('src');
  $('poll-status').textContent = '';
}
function method() {
  const form = connect.elements;
  if (form.kind.value === 'baidu') return 'cookie';
  if (form.mode.value === 'token') return 'token';
  return { pikpak: 'password', '115': 'qr' }[form.kind.value];
}
function setMode() {
  stopApproval();
  const kind = connect.elements.kind.value, mode = method();
  const labels = { pikpak: ['邮箱密码', '刷新令牌', 'Refresh Token'], '115': ['扫码登录', 'Cookie', '115 Cookie'] };
  $('auth-method').hidden = $('auth-method').disabled = kind === 'baidu';
  if (labels[kind]) [$('main-label').textContent, $('alt-label').textContent, $('token-label').textContent] = labels[kind];
  $('connect-btn').textContent = mode === 'qr' ? '获取二维码' : '登录并添加';
  $('connect-error').textContent = '';
  mask(connect);
  for (const key of ['password', 'cookie', 'token']) {
    const group = $(key + '-group');
    group.hidden = mode !== key;
    for (const input of group.querySelectorAll('input')) {
      input.disabled = group.hidden;
      if (group.hidden || input.id === 'token') input.value = '';
    }
  }
}
function setRoute() {
  const custom = $('route').value === 'custom';
  const fallback = defaults[connect.elements.kind.value] || 'system';
  $('network-default').textContent = `跟随服务设置（${routes[fallback]}）`;
  $('proxy-group').hidden = $('proxy').disabled = !custom;
  if (!custom) $('proxy').value = '';
  mask(connect);
}
$('add').addEventListener('click', () => { setMode(); setRoute(); account.showModal(); });
account.addEventListener('close', () => { stopApproval(); connect.reset(); mask(connect); });
connect.addEventListener('change', e => {
  if (e.target.name === 'kind') { $('auth-main').checked = true; $('route').value = ''; }
  if (['kind', 'route'].includes(e.target.name)) setRoute();
  if (['kind','mode'].includes(e.target.name)) setMode();
});
connect.addEventListener('input', e => {
  $('proxy').removeAttribute('aria-invalid');
  if (e.target.type !== 'radio') stopApproval();
  $('connect-error').textContent = '';
});
function connected(name) {
  account.close();
  browseCache.delete(name);
  $('feedback').textContent = `已连接「${name}」。`;
  void afterWrite();
}
function approve(result, name, signal) {
  if (!result.image?.startsWith('data:image/png;base64,')) throw new Error('无法显示二维码');
  $('qr').src = result.image;
  $('connect-btn').hidden = true;
  $('approval').hidden = false;
  $('poll-status').textContent = '使用 115 手机应用扫码，再确认登录。';
  const interval = 3000;
  async function check() {
    if (signal.aborted || !account.open) return;
    try {
      const { status } = await api('qr/poll', { id: result.id }, signal);
      if (signal.aborted || !account.open) return;
      if (status === 'done') return connected(name);
      if (!['waiting','scanned'].includes(status)) throw new Error('授权已结束，请重新获取。');
      if (status === 'scanned') $('poll-status').textContent = '扫码成功，请在手机上确认登录。';
      approvalTimer = setTimeout(check, interval);
    } catch (e) {
      if (signal.aborted) return;
      stopApproval();
      $('connect-error').textContent = message(e);
    }
  }
  approvalTimer = setTimeout(check, interval);
}
connect.addEventListener('submit', e => {
  e.preventDefault();
  if (!$('approval').hidden) return;
  submit($('connect-btn'), $('connect-error'), async () => {
    stopApproval();
    pending = new AbortController();
    const { signal } = pending;
    const mode = method(), data = Object.fromEntries(new FormData(connect));
    const { name, kind, token, cookie, email, password } = data;
    const proxy = data.route === 'custom' ? data.proxy.trim() : data.route;
    if (data.route === 'custom' && !/^(https?|socks5h?):\/\/[^\s]+$/i.test(proxy)) {
      $('proxy').setAttribute('aria-invalid', 'true');
      $('proxy').focus();
      throw new Error('请填写完整的代理地址和协议，例如 http://127.0.0.1:7890');
    }
    if (mode === 'qr') {
      const result = await api('qr/start', { name, proxy }, signal);
      if (!signal.aborted && account.open) approve(result, name, signal);
    } else {
      await api('connect', { name, kind, email, password, token: token?.trim(), cookie: cookie?.trim(), proxy }, signal);
      if (!signal.aborted && account.open) connected(name);
    }
  });
});

let listing, browseMode = 'pick', browseSource = true, browseAccount = '', browseKind = '';
let browseCaps = { rename: false, delete: false };
let browsePath = '/', browseFiles = [], browseNotice = '', browseUse = () => {};
let fileAction = null, browseSession = null, browseSeq = 0;
const collator = new Intl.Collator('zh-CN', { numeric: true, sensitivity: 'base' });

function browseCached(name, path) {
  const dirs = browseCache.get(name);
  return dirs ? dirs.get(path) : undefined;
}
function browseRemember(name, path, files, caps) {
  let dirs = browseCache.get(name);
  if (!dirs) {
    dirs = new Map();
    browseCache.set(name, dirs);
  }
  dirs.set(path, { files, caps });
}
function trustedFileID(value) {
  if (typeof value !== 'string') return '';
  const trimmed = value.trim();
  if (!trimmed || trimmed === '0') return '';
  return value;
}

function browseForget(name, path) {
  const dirs = browseCache.get(name);
  if (!dirs) return;
  dirs.delete(path);
  if (!dirs.size) browseCache.delete(name);
}

function pick(side) {
  const select = $(side), name = select.value;
  if (!name) { select.reportValidity(); return; }
  openBrowser({ side, name, kind: accountKinds.get(name), manage: false });
}

function openBrowser({ side, name, kind, manage = false }) {
  invalidateFileAction();
  listing?.abort();
  listing = null;
  browseSession = { id: ++browseSeq };
  browseMode = manage ? 'manage' : 'pick';
  browseSource = side === 'src';
  browseAccount = name;
  browseKind = kind || accountKinds.get(name) || '';
  browseCaps = { rename: false, delete: false };
  browseFiles = [];
  browseNotice = '';
  const field = browseSource ? $('srcPath') : $('dstDir');
  const initial = manage ? '/' : (field.value.replace(/\/+$/, '') || '/');
  browsePath = initial.startsWith('/') ? initial : '/';
  browseUse = path => {
    if (browseMode !== 'pick') return;
    field.value = path;
    field.dispatchEvent(new Event('input', { bubbles: true }));
    browse.close();
  };
  $('browse-eyebrow').textContent = manage ? 'MANAGE DRIVE' : 'BROWSE';
  $('browse-title').textContent = manage ? `管理「${name}」` : (browseSource ? '选择源文件或文件夹' : '选择保存目录');
  $('file-filter').value = '';
  $('file-sort').value = 'name-asc';
  $('list-error').textContent = '';
  $('list-info').textContent = '';
  $('browse-feedback').textContent = '';
  $('use-dir').hidden = manage;
  $('files').replaceChildren();
  browse.showModal();
  loadBrowser(browsePath);
}

function entryPath(name) {
  return browsePath === '/' ? '/' + name : browsePath + '/' + name;
}

function renderCrumbs(p) {
  const nav = $('location'), fragment = document.createDocumentFragment();
  const parts = p === '/' ? [] : p.slice(1).split('/');
  function add(label, target, current) {
    const crumb = button('crumb', label, () => loadBrowser(target));
    if (current) crumb.setAttribute('aria-current', 'page');
    fragment.append(crumb);
  }
  add('根目录', '/', parts.length === 0);
  let prefix = '';
  parts.forEach((part, i) => {
    prefix += '/' + part;
    fragment.append(node('span', 'crumb-sep', '/'));
    add(part, prefix, i === parts.length - 1);
  });
  nav.replaceChildren(fragment);
}

function compareEntries(a, b) {
  if (a.dir !== b.dir) return a.dir ? -1 : 1;
  const how = $('file-sort').value;
  if (how === 'name-desc') return collator.compare(b.name, a.name);
  if (how === 'size-desc') return (b.size || 0) - (a.size || 0) || collator.compare(a.name, b.name);
  if (how === 'size-asc') return (a.size || 0) - (b.size || 0) || collator.compare(a.name, b.name);
  return collator.compare(a.name, b.name);
}

function renderBrowser() {
  const base = browseFiles.filter(f => browseMode === 'manage' || browseSource || f.dir);
  const query = $('file-filter').value.trim().toLowerCase();
  const visible = base.filter(f => !query || f.name.toLowerCase().includes(query));
  visible.sort(compareEntries);
  const dirs = visible.filter(f => f.dir).length, files = visible.length - dirs;
  const total = visible.reduce((n, f) => n + (f.dir ? 0 : Math.max(0, f.size || 0)), 0);
  let info;
  if (!visible.length) info = base.length ? '没有匹配项' : (browseMode === 'manage' ? '目录为空' : browseSource ? '目录为空' : '没有下级目录');
  else if (browseMode === 'pick' && !browseSource) info = `${dirs} 个文件夹`;
  else info = `${dirs} 个文件夹 · ${files} 个文件 · ${size(total)}`;
  if (query && base.length) info += ` · 筛选自 ${base.length} 项`;
  if (browseMode === 'pick' && browseSource && files) info += ' · 点击文件即可选择';
  $('list-info').textContent = info;
  const list = $('files');
  list.replaceChildren();
  list.scrollTop = 0;
  let offset = 0;
  function batch() {
    const fragment = document.createDocumentFragment();
    for (const f of visible.slice(offset, offset + 100)) {
      const child = entryPath(f.name);
      if (browseMode === 'manage') {
        const item = node('li', 'manage-row');
        let main;
        if (f.dir) main = button('file-pick file-folder', '', () => loadBrowser(child));
        else main = node('div', 'file-pick file-static');
        main.append(icon(f.dir ? 'folder' : 'file'), node('span', 'file-name', f.name), node('span', 'file-meta', f.dir ? '文件夹' : size(f.size)));
        if (f.dir) main.setAttribute('aria-label', `进入文件夹 ${f.name}`);
        item.append(main);
        const actions = node('div', 'file-actions');
        if (browseCaps.rename) {
          const rename = button('plain file-action', '', () => openFileAction({ mode: 'rename', name: f.name, path: child }));
          rename.prepend(icon('edit'), node('span', '', '重命名'));
          rename.setAttribute('aria-label', `重命名 ${f.name}`);
          actions.append(rename);
        }
        if (!f.dir && browseCaps.delete) {
          const id = trustedFileID(f.id);
          if (id) {
            const remove = button('plain file-action danger-quiet', '', () => openFileAction({ mode: 'delete', name: f.name, path: child, id }));
            remove.prepend(icon('trash'), node('span', '', '删除'));
            remove.setAttribute('aria-label', `删除 ${f.name}`);
            actions.append(remove);
          }
        }
        if (actions.children.length) item.append(actions);
        fragment.append(item);
      } else {
        const btn = button('plain file-pick', '', () => f.dir ? loadBrowser(child) : browseUse(child));
        btn.append(icon(f.dir ? 'folder' : 'file'), node('span', 'file-name', f.name));
        const suffix = node('span', 'file-meta push');
        if (f.dir) suffix.append(icon('next')); else suffix.textContent = size(f.size);
        btn.append(suffix);
        const item = node('li'); item.append(btn); fragment.append(item);
      }
    }
    offset += 100;
    if (offset < visible.length) {
      const more = node('li');
      more.append(button('plain show-more', '显示更多', () => { more.remove(); batch(); }));
      fragment.append(more);
    }
    list.append(fragment);
  }
  batch();
}

async function loadBrowser(p, { keepNotice = false, force = false } = {}) {
  const session = browseSession;
  if (!browse.open || !session) return undefined;
  listing?.abort();
  listing = new AbortController();
  const { signal } = listing;
  const name = browseAccount;
  browsePath = p;
  browseFiles = [];
  if (!keepNotice) browseNotice = '';
  $('files').replaceChildren();
  $('list-error').textContent = '';
  $('list-info').textContent = '正在读取目录…';
  $('browse-feedback').textContent = browseNotice;
  $('up').disabled = $('root').disabled = p === '/';
  $('use-dir').disabled = true;
  $('use-dir').onclick = () => browseUse(browsePath);
  renderCrumbs(p);
  $('location').focus();
  const cached = browseCached(name, p);
  if (cached && !force) {
    browseFiles = cached.files;
    browseCaps = cached.caps;
    $('use-dir').disabled = false;
    renderBrowser();
    return true;
  }
  try {
    const result = await api('list', { name, path: p }, signal);
    if (signal.aborted || browseSession !== session || !browse.open || p !== browsePath) return undefined;
    browseFiles = Array.isArray(result.files) ? result.files : [];
    const caps = result.capabilities || {};
    browseCaps = { rename: Boolean(caps.rename), delete: Boolean(caps.delete) };
    browseRemember(name, p, browseFiles, browseCaps);
    $('use-dir').disabled = false;
    renderBrowser();
    return true;
  } catch (e) {
    if (signal.aborted || browseSession !== session || !browse.open) return undefined;
    if (cached) {
      browseFiles = cached.files;
      browseCaps = cached.caps;
      $('use-dir').disabled = false;
      renderBrowser();
      $('list-info').textContent = '';
    } else {
      $('list-info').textContent = '';
    }
    $('list-error').textContent = message(e);
    return false;
  }
}

function resetFileActionUI() {
  const submitButton = $('file-action-submit'), cancelButton = $('file-action-cancel');
  submitButton.disabled = false;
  cancelButton.disabled = false;
  submitButton.removeAttribute('aria-busy');
  $('file-action-status').textContent = '';
}

function invalidateFileAction() {
  const action = fileAction;
  fileAction = null;
  if (action?.controller) action.controller.abort();
  const dialog = $('file-action');
  if (dialog.open) dialog.close();
  resetFileActionUI();
}

function fileActionRequest(action, value) {
  if (action.mode === 'delete') {
    if (value !== action.name) throw new Error('文件名不一致，请完整输入要删除的文件名。');
    return {
      endpoint: 'delete-file',
      body: { name: action.account, path: action.path, expectedID: action.id },
      pending: action.kind === 'local' ? `正在从本地磁盘删除「${action.name}」…` : `正在把「${action.name}」移入回收站…`,
      notice: `${action.kind === 'local' ? '已从磁盘删除' : '已移入回收站'}「${action.name}」。`
    };
  }
  const name = value.trim();
  if (!name) throw new Error(action.mode === 'rename' ? '请填写新的名称。' : '请填写文件夹名称。');
  if (action.mode === 'rename' && name === action.name) throw new Error('名称没有变化。');
  if (/[\\/]/.test(name)) throw new Error('名称不能包含路径分隔符。');
  if (action.mode === 'rename') {
    return {
      endpoint: 'rename',
      body: { name: action.account, path: action.path, newName: name },
      pending: `正在重命名「${action.name}」…`,
      notice: `已重命名为「${name}」。`
    };
  }
  return {
    endpoint: 'mkdir',
    body: { name: action.account, path: action.dir, folder: name },
    pending: `正在创建文件夹「${name}」…`,
    notice: `已创建文件夹「${name}」。`
  };
}

function openFileAction(opts) {
  if (!browse.open || !browseSession) return;
  if (opts.mode === 'delete' && !trustedFileID(opts.id)) return;
  const dialog = $('file-action');
  if (dialog.open) dialog.close();
  if (fileAction) {
    if (fileAction.controller) fileAction.controller.abort();
    fileAction = null;
  }
  const action = {
    mode: opts.mode,
    name: opts.name || '',
    path: opts.path || '',
    id: typeof opts.id === 'string' ? opts.id : '',
    account: browseAccount,
    kind: browseKind,
    dir: browsePath,
    browse: browseSession,
    pending: false,
    controller: null,
    trigger: document.activeElement instanceof HTMLElement ? document.activeElement : null
  };
  fileAction = action;
  resetFileActionUI();
  const isDelete = opts.mode === 'delete';
  const cloud = action.kind !== 'local';
  $('file-action-eyebrow').textContent = opts.mode === 'rename' ? '重命名' : isDelete ? '删除文件' : '新建文件夹';
  $('file-action-title').textContent = opts.mode === 'rename' ? `重命名「${opts.name}」` : isDelete ? `删除「${opts.name}」？` : '新建文件夹';
  $('file-action-note').textContent = opts.mode === 'rename'
    ? '只修改名称，文件仍在当前目录中。'
    : isDelete
      ? (cloud ? `将把「${action.path}」移入网盘回收站。此操作无法由 CloudMove 撤销。` : `将从本地磁盘永久删除「${action.path}」，不进入系统回收站。此操作无法恢复。`)
      : `将在当前目录「${action.dir}」下创建文件夹。`;
  $('file-action-label').textContent = opts.mode === 'rename' ? '新名称' : isDelete ? '输入文件名确认' : '文件夹名称';
  $('file-action-help').textContent = isDelete ? `请输入完整文件名「${opts.name}」后再确认` : '名称不能包含路径分隔符。';
  $('file-action-input').value = opts.mode === 'rename' ? opts.name : '';
  $('file-action-input').placeholder = isDelete ? opts.name : '输入名称';
  $('file-action-error').textContent = '';
  $('file-action-submit').textContent = opts.mode === 'rename' ? '保存名称' : isDelete ? '确认删除' : '创建文件夹';
  $('file-action-submit').className = isDelete ? 'danger' : 'primary';
  $('file-action').showModal();
  $('file-action-input').focus();
  if (opts.mode === 'rename') $('file-action-input').select();
}

$('file-action-cancel').addEventListener('click', () => {
  if (fileAction?.pending) return;
  $('file-action').close();
});
$('file-action').addEventListener('cancel', e => {
  if (fileAction?.pending) e.preventDefault();
});
$('file-action').addEventListener('close', () => {
  const dialog = $('file-action');
  if (dialog.open) return;
  const action = fileAction;
  fileAction = null;
  if (action?.controller) action.controller.abort();
  resetFileActionUI();
  if (!browse.open || !browseSession) return;
  const trigger = action?.trigger;
  setTimeout(() => {
    if (!browse.open || !browseSession || $('file-action').open) return;
    const current = document.activeElement;
    if (current && current !== document.body && browse.contains(current) && current.isConnected) return;
    if (trigger && trigger.isConnected && browse.contains(trigger)) {
      trigger.focus({ preventScroll: true });
      return;
    }
    const fallback = $('location');
    if (fallback && fallback.isConnected) fallback.focus({ preventScroll: true });
  }, 0);
});
$('file-action-form').addEventListener('submit', e => {
  e.preventDefault();
  const action = fileAction;
  if (!action || action.pending || action.browse !== browseSession || !browse.open) return;
  let request;
  try {
    request = fileActionRequest(action, $('file-action-input').value);
  } catch (error) {
    if (action === fileAction) $('file-action-error').textContent = message(error);
    return;
  }
  const controller = new AbortController();
  action.pending = true;
  action.controller = controller;
  const submitButton = $('file-action-submit'), cancelButton = $('file-action-cancel');
  $('file-action-error').textContent = '';
  $('file-action-status').textContent = request.pending;
  submitButton.disabled = true;
  cancelButton.disabled = true;
  submitButton.setAttribute('aria-busy', 'true');
  (async () => {
    let failure = null;
    try {
      await api(request.endpoint, request.body, controller.signal);
    } catch (error) {
      failure = error;
    }
    if (action !== fileAction || action.browse !== browseSession || !browse.open || !$('file-action').open || controller.signal.aborted) return;
    if (failure) {
      action.pending = false;
      action.controller = null;
      submitButton.disabled = false;
      cancelButton.disabled = false;
      submitButton.removeAttribute('aria-busy');
      $('file-action-status').textContent = '';
      $('file-action-error').textContent = message(failure);
      const dialog = $('file-action');
      if (dialog.open && !dialog.contains(document.activeElement)) $('file-action-error').focus({ preventScroll: true });
      return;
    }
    action.pending = false;
    action.controller = null;
    submitButton.disabled = false;
    cancelButton.disabled = false;
    submitButton.removeAttribute('aria-busy');
    $('file-action-status').textContent = '';
    const { account, dir } = action;
    const session = action.browse;
    $('file-action').close();
    browseForget(account, dir);
    browseNotice = request.notice;
    $('browse-feedback').textContent = browseNotice;
    if (session !== browseSession || !browse.open) return;
    const refreshed = await loadBrowser(dir, { keepNotice: true, force: true });
    if (session !== browseSession || !browse.open) return;
    if (refreshed === false) {
      const detail = $('list-error').textContent;
      $('list-error').textContent = `写入已成功，但目录刷新失败${detail ? `：${detail}` : ''}。请点击“刷新当前目录”重新读取，确认结果前请勿重复提交。`;
    }
  })();
});

$('file-filter').addEventListener('input', renderBrowser);
$('file-sort').addEventListener('change', renderBrowser);
$('browse-refresh').addEventListener('click', () => { if (browse.open) loadBrowser(browsePath, { keepNotice: true, force: true }); });
$('browse-close').addEventListener('click', () => browse.close());
$('new-folder').addEventListener('click', () => { if (browse.open) openFileAction({ mode: 'mkdir' }); });
$('up').addEventListener('click', () => { if (browsePath !== '/') loadBrowser(browsePath.slice(0, browsePath.lastIndexOf('/')) || '/'); });
$('root').addEventListener('click', () => loadBrowser('/'));
browse.addEventListener('close', () => {
  if (browse.open) return;
  invalidateFileAction();
  listing?.abort();
  listing = null;
  browseSession = null;
  $('files').replaceChildren();
  $('file-filter').value = '';
});
for (const side of ['src', 'dst']) $('pick-' + side).addEventListener('click', () => pick(side));
const confirmation = $('confirm'), challenge = $('confirm-source'), removeSource = $('delete-source');
function invalidSource(invalid) {
  challenge.setAttribute('aria-invalid', String(invalid));
  challenge.setAttribute('aria-describedby', invalid ? 'confirm-example confirm-error' : 'confirm-example');
}
challenge.addEventListener('input', () => { invalidSource(false); $('confirm-error').textContent = ''; });
$('go-back').addEventListener('click', () => confirmation.close());
confirmation.addEventListener('close', () => {
  challenge.value = '';
  $('confirm-form').onsubmit = null;
  removeSource.checked = false;
  updateSourceOption();
});
function confirmAction(task, title, note, label, run, requirePath = false) {
  $('confirm-title').textContent = title;
  $('confirm-note').textContent = note;
  $('confirm-from').textContent = `${task.src}:${task.srcPath}`;
  $('confirm-to').textContent = `${task.dst}:${task.dstDir}`;
  $('proceed').textContent = label;
  $('confirm-error').textContent = '';
  $('confirm-field').hidden = challenge.disabled = !requirePath;
  $('confirm-example').textContent = requirePath ? task.srcPath : '';
  invalidSource(false);
  $('confirm-form').onsubmit = e => {
    e.preventDefault();
    if (requirePath && challenge.value !== task.srcPath) {
      $('confirm-error').textContent = '源路径不一致，请按照上方路径完整输入。';
      invalidSource(true);
      challenge.focus();
      return;
    }
    submit($('proceed'), $('confirm-error'), async () => {
      $('go-back').disabled = true;
      try {
        await run();
        confirmation.close();
      } finally { $('go-back').disabled = false; }
    });
  };
  confirmation.showModal();
}
function normalizedRoute() {
  const data = routeData();
  for (const key of ['srcPath','dstDir']) data[key] = data[key].replace(/\/+$/, '') || '/';
  return data;
}
function updateSourceOption() {
  const { src, dst, srcPath } = normalizedRoute();
  let reason = '';
  if (!src || !dst) reason = '请选择来源和目标网盘。';
  else if (src === dst) reason = '来源和目标不能为同一账号。';
  else if (!removable.has(src)) reason = '此来源不支持删除源文件。';
  else if (srcPath === '/') reason = '不能删除网盘根目录下的全部文件。';
  else if (!srcPath.startsWith('/') || srcPath.includes('\\') || srcPath.slice(1).split('/').some(s => !s || s === '.' || s === '..')) reason = '请选择有效的绝对路径。';
  removeSource.disabled = Boolean(reason);
  if (reason) removeSource.checked = false;
  $('source-help').textContent = removeSource.checked
    ? '每个文件校验成功后立即删除对应源文件，不删除文件夹。'
    : '默认保留源文件。' + (reason || '路径以 / 开头。');
  $('source-help').classList.toggle('source-risk', removeSource.checked);
}
transfer.addEventListener('input', e => {
  $('transfer-error').textContent = $('feedback').textContent = '';
  if (e.target !== removeSource) removeSource.checked = false;
  updateSourceOption();
  saveDraft();
});
$('swap-route').addEventListener('click', () => {
  const route = routeData();
  if (!route.src || !route.dst) {
    $('transfer-error').textContent = '请先选择来源和目标账号，再交换路线。';
    $('src').focus();
    return;
  }
  $('src').value = route.dst;
  $('dst').value = route.src;
  $('srcPath').value = route.dstDir;
  $('dstDir').value = route.srcPath;
  // Swapping reverses transfer direction, so any pending delete-source consent is discarded.
  removeSource.checked = false;
  $('transfer-error').textContent = $('feedback').textContent = '';
  $('view-queue').hidden = true;
  updateSourceOption();
  saveDraft();
  $('feedback').textContent = '已交换来源与目标路线，删除源文件选项已关闭。';
});
transfer.addEventListener('submit', e => {
  e.preventDefault();
  $('feedback').textContent = $('transfer-error').textContent = '';
  $('view-queue').hidden = true;
  const data = normalizedRoute();
  if (data.src === data.dst) {
    $('transfer-error').textContent = '请选择两个不同的网盘账号。';
    $('dst').focus();
    return;
  }
  async function start(body = data) {
    const result = await api('start', body);
    $('feedback').textContent = `任务 #${result.id} 已加入队列。`;
    $('view-queue').hidden = false;
    await afterWrite();
  }
  if (!removeSource.checked) return submit($('enqueue'), $('transfer-error'), start);
  confirmAction(data, '确认逐个删除源文件？',
    '每个文件在目标端校验成功后立即清理对应源文件，不等整批完成。' +
    (data.src === '本地' ? '本地文件不进入系统回收站。' : '源文件将移入网盘回收站。') +
    '文件夹保留。中途失败或取消不会恢复已清理的文件。',
    '确认删除并加入队列', async () => {
      if (!removeSource.checked || removeSource.disabled || !removable.has(data.src) || data.srcPath === '/' ||
          JSON.stringify(normalizedRoute()) !== JSON.stringify(data)) throw new Error('路径或账号权限已变化，请返回重新选择。');
      await start({ ...data, deleteSource: true, confirmSource: challenge.value });
    }, true);
});beginSync();
