'use strict';
const $ = id => document.getElementById(id);
const titles = { pikpak: 'PikPak', '115': '115 网盘', baidu: '百度网盘', local: '本地目录' };
const routes = { system: '系统环境', direct: '直连', proxy: '代理' };
const phases = { download: '下载', upload: '上传', verifySource: '校验下载文件', verifyCache: '复核本地缓存', verifyTarget: '校验目标文件' };
let defaults = {};
const stages = { scanning: '扫描中', running: '迁移中', failed: '失败', interrupted: '已中断', done: '已完成' };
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
function saveDraft() {
  try { sessionStorage.setItem(draftKey, JSON.stringify(Object.fromEntries(new FormData(transfer)))); } catch { /* optional storage */ }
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
  $('feedback').textContent = $('transfer-error').textContent = $('resume-error').textContent = '';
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
function renderTasks(tasks) {
  const snapshot = JSON.stringify(tasks);
  if (snapshot === taskSnapshot) return;
  taskSnapshot = snapshot;
  $('task-count').textContent = tasks.length;
  $('no-tasks').hidden = tasks.length > 0;
  const oldRows = new Map(Array.from($('tasks').children, el => [el.dataset.id, el]));
  for (const [index, task] of tasks.entries()) {
    const id = String(task.id);
    const item = oldRows.get(id) || node('li');
    oldRows.delete(id);
    item.dataset.id = id;
    if ($('tasks').children[index] !== item) $('tasks').insertBefore(item, $('tasks').children[index] || null);
    const signature = JSON.stringify(task);
    if (item.dataset.snapshot === signature) continue;
    item.dataset.snapshot = signature;
    const path = node('div', 'task-path');
    path.append(node('b', '', `#${id}   ${task.src}:${task.srcPath}`), node('span', '', `→  ${task.dst}:${task.dstDir}`));
    const progress = node('div', 'small', `${task.done || 0} / ${task.total || 0} 个文件 · ${size(task.bytes)}`);
    const bar = node('progress');
    bar.setAttribute('aria-label', `任务 ${id} 文件进度`);
    if (task.status !== 'scanning') {
      bar.max = task.total || 1;
      bar.value = task.status === 'done' ? bar.max : (task.done || 0);
    }
    progress.append(bar);
    const status = node('div', 'task-status'), tag = node('span', '', stages[task.status] || task.status);
    tag.dataset.status = task.status;
    status.append(tag);
    if (['failed', 'interrupted'].includes(task.status)) {
      const resume = button('soft', '恢复', () => submit(resume, $('resume-error'), async () => {
        await api('resume', { id: task.id });
        await refresh();
      }));
      resume.setAttribute('aria-label', `恢复任务 ${id}`);
      status.append(resume);
    }
    item.replaceChildren(path, progress, status);
    if (task.current && task.status !== 'done') item.append(node('p', 'small current', `当前：${task.current}`));
    currentProgress(item, task);
    if (task.error) item.append(node('p', 'error', task.error));
  }
  for (const item of oldRows.values()) item.remove();
}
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
    renderAccounts(data.accounts || []);
    renderTasks(data.tasks || []);
    if (data.tasks?.some(t => ['running', 'scanning'].includes(t.status))) delay = 1000;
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
transfer.addEventListener('input', () => {
  $('transfer-error').textContent = $('feedback').textContent = '';
  saveDraft();
});
transfer.addEventListener('submit', e => {
  e.preventDefault();
  submit(e.submitter || transfer.querySelector('[type=submit]'), $('transfer-error'), async () => {
    $('feedback').textContent = '';
    const data = Object.fromEntries(new FormData(transfer));
    if (data.src === data.dst) { $('dst').focus(); throw new Error('请选择两个不同的网盘账号。'); }
    for (const key of ['srcPath', 'dstDir']) data[key] = data[key].replace(/\/+$/, '') || '/';
    const result = await api('start', data);
    $('feedback').textContent = `已创建任务 #${result.id}，可在下方查看进度。`;
    await refresh();
  });
});
refresh();
