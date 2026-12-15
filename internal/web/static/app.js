'use strict';
const $ = id => document.getElementById(id);
const titles = { pikpak: 'PikPak', '115': '115 网盘', baidu: '百度网盘', local: '本地目录' };
const routes = { system: '系统环境', direct: '直连', proxy: '代理' };
const phases = { download: '下载', upload: '上传', verifySource: '校验下载文件', verifyCache: '复核本地缓存', verifyTarget: '校验目标文件' };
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
let removable = new Set();
const login = $('login'), connect = $('connect'), transfer = $('transfer');
const account = $('account'), browse = $('browse');
let active = false, refreshID = 0, refreshTimer, accountSnapshot, taskSnapshot;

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
async function api(name, body = {}, signal) {
  const res = await fetch('/api/' + name, {
    method: 'POST', credentials: 'same-origin', mode: 'same-origin', redirect: 'error',
    headers: { 'Content-Type': 'application/json', 'X-CloudMove': '1' },
    body: JSON.stringify(body), signal
  });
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
  active = false;
  refreshID++;
  clearTimeout(refreshTimer);
  document.querySelectorAll('dialog[open]').forEach(d => d.close());
  $('top').hidden = $('work').hidden = true;
  $('gate').hidden = false;
  document.title = '登录 · CloudMove';
  $('login-error').textContent = reason;
  $('accounts').replaceChildren(); $('tasks').replaceChildren(); $('files').replaceChildren();
  $('src').replaceChildren(); $('dst').replaceChildren(); transfer.reset();
  $('feedback').textContent = $('transfer-error').textContent = '';
  $('queue-feedback').textContent = $('queue-error').textContent = '';
  $('auth-hold').hidden = true;
  removable.clear();
  accountSnapshot = taskSnapshot = null;
  mask(login);
}
login.addEventListener('submit', e => {
  e.preventDefault();
  submit(e.submitter || login.querySelector('[type=submit]'), $('login-error'), async () => {
    await api('login', { key: $('key').value.trim() });
    $('key').value = '';
    mask(login);
    await refresh();
    if (active) $('work-title').focus();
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
    const row = node('li', 'row'), badge = node('span', 'badge'), label = node('div', 'name');
    badge.dataset.kind = kind;
    badge.append(icon(kind === 'local' ? 'disk' : 'cloud'));
    label.append(node('b', '', name), node('span', '', [titles[kind], routes[network]].filter(Boolean).join(' · ')));
    row.append(badge, label);
    if (kind !== 'local') {
      const remove = button('plain push', '断开', () => disconnect(name));
      remove.setAttribute('aria-label', `断开 ${name}`);
      row.append(remove);
    }
    return row;
  }));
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
    await refresh();
    saveDraft();
  });
}
function currentProgress(item, task) {
  const p = task.progress;
  if (!p || !phases[p.phase]) return;
  const row = node('div', 'meter small');
  row.dataset.phase = p.phase;
  const summary = node('div', 'row');
  summary.append(node('b', '', phases[p.phase]));
  row.append(summary);
  const bar = node('progress');
  bar.setAttribute('aria-label', `任务 ${task.id} 当前文件${phases[p.phase]}进度`);
  if (p.phase === 'download' || p.phase === 'upload') {
    summary.append(node('span', '', `${size(p.bytes)} / ${size(p.size)}`));
    if (p.size > 0) {
      bar.max = p.size;
      bar.value = p.bytes;
      summary.append(node('strong', 'push', `${Math.floor(100 * p.bytes / p.size)}%`));
    }
  }
  row.append(bar);
  item.append(row);
}
// Key rows by task ID and only replace their read-only contents on progress updates.
// Action buttons keep their identity, focus and in-flight state between polls.
function taskRow(task) {
  const item = node('li'), info = node('div', 'task-info'), tools = node('div', 'task-tools');
  item.dataset.id = task.id;
  item.tabIndex = -1;
  item.setAttribute('aria-label', `任务 ${task.id}`);
  for (const [action, label] of Object.entries(controlNames)) {
    const btn = button(['pause', 'resume'].includes(action) ? 'soft' : 'plain', label, () => control(item, btn, action));
    btn.dataset.action = action;
    btn.setAttribute('aria-label', `${label} · 任务 ${task.id}`);
    tools.append(btn);
  }
  item.append(info, tools);
  return item;
}
function taskDetails(info, task) {
  const { id, status } = task;
  const tag = node('span', 'status', stages[status] || status);
  tag.dataset.status = status;
  const head = node('div', 'row task-head');
  head.append(node('b', 'serial', `#${id}`), tag);
  if (task.deleteSource) head.append(node('strong', 'source-risk', '逐文件校验后删除源文件'));
  const path = node('div', 'task-path');
  path.append(node('bdi', '', `${task.src}:${task.srcPath}`), icon('arrow'), node('bdi', '', `${task.dst}:${task.dstDir}`));
  info.replaceChildren(head, path);
  if (task.total > 0 || status === 'scanning' || status === 'done') {
    const progress = node('div', 'small progress-summary', status === 'scanning' ? '正在扫描源目录' :
      `${task.done || 0} / ${task.total || 0} 个文件 · ${size(task.bytes)}`);
    const bar = node('progress');
    bar.setAttribute('aria-label', `任务 ${id} 文件进度`);
    if (status !== 'scanning') {
      bar.max = task.total || 1;
      bar.value = status === 'done' ? bar.max : (task.done || 0);
    }
    progress.append(bar);
    info.append(progress);
  }
  if (task.current && !['done', 'canceled'].includes(status)) info.append(node('p', 'small', `当前：${task.current}`));
  if (status === 'running') currentProgress(info, task);
  const notes = [];
  if (status === 'disk') notes.push('请释放缓存盘空间，队列将自动重新检查。');
  if (task.attempts > 0) notes.push(`尝试次数：${task.attempts}`);
  if (task.retryAt > 0 && ['retry', 'disk'].includes(status)) {
    notes.push(`下次${status === 'disk' ? '检查' : '重试'}：${new Date(task.retryAt * 1000).toLocaleString('zh-CN', { hour12: false })}`);
  }
  if (notes.length) info.append(node('p', 'small', notes.join(' · ')));
  if (task.error) info.append(node('p', 'error', task.error));
}
function renderTasks(tasks) {
  const snapshot = JSON.stringify(tasks);
  if (snapshot === taskSnapshot) return;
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
    await refresh();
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
  await refresh();
}));
async function refresh() {
  const request = ++refreshID;
  clearTimeout(refreshTimer);
  let delay = 15000;
  try {
    const data = await api('state');
    if (request !== refreshID) return;
    active = true;
    $('gate').hidden = true;
    $('top').hidden = $('work').hidden = false;
    document.title = '迁移工作台 · CloudMove';
    $('network').textContent = '';
    $('free').textContent = size(data.freeBytes);
    defaults = data.network || {};
    removable = new Set(data.removable || []);
    renderAccounts(data.accounts || []);
    updateSourceOption();
    if (data.authPaused && $('auth-hold').hidden) $('queue-feedback').textContent = '账号需要验证，整个队列已暂停。';
    $('auth-hold').hidden = !data.authPaused;
    const tasks = data.tasks || [];
    renderTasks(tasks);
    if (tasks.some(t => ['running', 'scanning', 'pausing', 'canceling'].includes(t.status))) delay = 1000;
    else if (tasks.some(t => ['queued', 'retry', 'disk', 'auth'].includes(t.status))) delay = 5000;
  } catch (e) {
    if (request !== refreshID) return;
    if (active) $('network').textContent = message(e);
    else lock(message(e));
  } finally {
    if (request === refreshID && active && !document.hidden) refreshTimer = setTimeout(refresh, delay);
  }
}
$('refresh').addEventListener('click', () => submit($('refresh'), $('network'), refresh));
document.addEventListener('visibilitychange', () => {
  if (document.hidden) clearTimeout(refreshTimer);
  else if (active) refresh();
});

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
  $('feedback').textContent = `已连接「${name}」。`;
  refresh();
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

let listing;
function pick(side) {
  const select = $(side), name = select.value, source = side === 'src';
  if (!name) { select.reportValidity(); return; }
  const field = source ? $('srcPath') : $('dstDir');
  $('browse-title').textContent = source ? '选择源文件或文件夹' : '选择保存目录';
  function use(path) {
    field.value = path;
    field.dispatchEvent(new Event('input', { bubbles: true }));
    browse.close();
  }
  async function load(path) {
    listing?.abort();
    listing = new AbortController();
    const { signal } = listing;
    $('location').textContent = `${name}:${path}`;
    $('files').replaceChildren();
    $('list-error').textContent = '';
    $('list-info').textContent = '正在读取目录…';
    $('up').disabled = $('root').disabled = path === '/';
    $('up').onclick = () => load(path.slice(0, path.lastIndexOf('/')) || '/');
    $('root').onclick = () => load('/');
    $('use-dir').disabled = true;
    $('use-dir').onclick = () => use(path);
    $('location').focus();
    try {
      const result = await api('list', { name, path }, signal);
      if (signal.aborted || !browse.open) return;
      const files = (result.files || []).filter(f => source || f.dir);
      files.sort((a,b) => Number(b.dir) - Number(a.dir) || a.name.localeCompare(b.name, 'zh-CN', { numeric: true }));
      $('list-info').textContent = files.length ? `共 ${files.length} 项${source ? ' · 点击文件即可选择' : ' · 只显示目录'}` : (source ? '目录为空' : '没有下级目录');
      $('use-dir').disabled = false;
      let offset = 0;
      function batch() {
        const fragment = document.createDocumentFragment();
        for (const f of files.slice(offset, offset + 100)) {
          const child = (path === '/' ? '' : path) + '/' + f.name;
          const btn = button('plain', '', () => f.dir ? load(child) : use(child));
          btn.append(icon(f.dir ? 'folder' : 'file'), node('span', '', f.name));
          const suffix = node('span', 'small push');
          if (f.dir) suffix.append(icon('next')); else suffix.textContent = size(f.size);
          btn.append(suffix);
          const item = node('li'); item.append(btn); fragment.append(item);
        }
        offset += 100;
        if (offset < files.length) {
          const more = node('li');
          more.append(button('plain', '显示更多', () => { more.remove(); batch(); }));
          fragment.append(more);
        }
        $('files').append(fragment);
      }
      batch();
      $('files').scrollTop = 0;
    } catch (e) {
      if (signal.aborted) return;
      $('list-info').textContent = '';
      $('list-error').textContent = message(e);
    }
  }
  browse.showModal();
  const initial = field.value.replace(/\/+$/, '');
  load(initial.startsWith('/') ? initial : '/');
}
browse.addEventListener('close', () => { listing?.abort(); $('files').replaceChildren(); });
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
  $('confirm-from').textContent = `来源  ${task.src}:${task.srcPath}`;
  $('confirm-to').textContent = `目标  ${task.dst}:${task.dstDir}`;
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
transfer.addEventListener('submit', e => {
  e.preventDefault();
  $('feedback').textContent = $('transfer-error').textContent = '';
  const data = normalizedRoute();
  if (data.src === data.dst) {
    $('transfer-error').textContent = '请选择两个不同的网盘账号。';
    $('dst').focus();
    return;
  }
  async function start(body = data) {
    const result = await api('start', body);
    $('feedback').textContent = `任务 #${result.id} 已加入队列。`;
    await refresh();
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
});
refresh();
