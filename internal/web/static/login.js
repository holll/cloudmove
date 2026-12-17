'use strict';
const login = document.getElementById('login');
const key = document.getElementById('key');
const error = document.getElementById('login-error');

for (const button of document.querySelectorAll('.reveal')) {
  button.addEventListener('click', () => {
    const input = button.previousElementSibling;
    const reveal = input.type === 'password';
    input.type = reveal ? 'text' : 'password';
    button.setAttribute('aria-pressed', String(reveal));
  });
}

login.addEventListener('submit', async event => {
  event.preventDefault();
  const button = event.submitter || login.querySelector('[type=submit]');
  if (button.disabled) return;
  button.disabled = true;
  button.setAttribute('aria-busy', 'true');
  error.textContent = '';
  key.value = key.value.trim();
  try {
    const res = await fetch('/api/login', {
      method: 'POST', credentials: 'same-origin', mode: 'same-origin', redirect: 'error',
      headers: { 'Content-Type': 'application/json', 'X-CloudMove': '1' },
      body: JSON.stringify({ key: key.value })
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || `登录失败（HTTP ${res.status}）`);
    location.replace('/' + location.hash);
  } catch (err) {
    error.textContent = err instanceof TypeError ? '连接失败，请检查管理台服务。' : err.message;
    key.focus();
  } finally {
    button.disabled = false;
    button.removeAttribute('aria-busy');
  }
});
