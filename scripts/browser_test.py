"""Run after building ./cloudmove, or --source-ui to test unembedded changes.

Use only an isolated loopback service, scratch files and intercepted queue APIs.
"""
import json, re, shutil, subprocess, sys, tempfile, time
from pathlib import Path
from playwright.sync_api import sync_playwright, expect

def workspace_page(page, section):
    link = page.locator(f'.work-nav a[href="#{section}"]')
    link.click()
    expect(link).to_have_attribute('aria-current', 'page')
    expect(page.locator(f'[data-work-page="{section}"]')).to_be_visible()
    expect(page.locator('[data-work-page]:visible')).to_have_count(1)


def workspace_layout_test(page, url, fit):
    expect(page.locator('#work-title')).to_have_text('我的网盘')
    workspace_page(page, 'transfer-queue')
    expect(page.locator('#work-title')).to_be_focused()
    assert page.locator('#work-title').evaluate('el => getComputedStyle(el).outlineStyle') == 'none'
    page.go_back()
    expect(page.locator('#storage')).to_be_visible()
    page.go_forward()
    expect(page.locator('#queue')).to_be_visible()
    page.reload()
    expect(page).to_have_title('迁移队列 · CloudMove')
    expect(page.locator('#queue')).to_be_visible()
    expect(page.locator('#storage')).to_be_hidden()
    aliases = ['a2754319641', 'L' * 40]
    state = dict(accounts=[dict(name='本地', kind='local'), dict(name=aliases[0], kind='pikpak', network='system'),
                           dict(name=aliases[1], kind='115', network='proxy')])
    page.route('**/api/state', lambda route: route.fulfill(json=state))
    viewport = page.viewport_size
    page.set_viewport_size(dict(width=291, height=viewport['height']))
    workspace_page(page, 'drives')
    page.reload()
    expect(page.locator('.account-card')).to_have_count(3)
    for alias in aliases:
        card = page.locator('.account-card', has=page.get_by_role('heading', name=alias, exact=True))
        name = card.locator('.name').bounding_box()
        actions = card.locator('.account-actions').bounding_box()
        assert actions['y'] >= name['y'] + name['height'], (name, actions)
        assert name['width'] > 125, name
        for button in card.get_by_role('button').all():
            assert button.bounding_box()['height'] >= 44
    assert page.get_by_role('heading', name=aliases[0], exact=True).evaluate('''el => {
        const range = document.createRange(); range.selectNodeContents(el);
        return range.getClientRects().length === 1;
    }''')
    fit()
    page.set_viewport_size(viewport)
    page.unroute('**/api/state')
    page.goto(url + '/#drives')
    page.reload()
    expect(page.locator('.account-card')).to_have_count(1)


def queue_test(page, fit):
    statuses = ['running', 'paused', 'queued', 'scanning', 'retry', 'disk', 'auth', 'interrupted',
                'failed', 'done', 'canceled', 'pausing', 'canceling']
    sample = dict(src='照片', dst='归档', srcPath='/测试 文件.txt', dstDir='/相册', total=8, done=3, bytes=400, totalBytes=1000)
    tasks = [dict(sample, id=i, status=status) for i, status in enumerate(statuses, 1)]
    tasks[0].update(progress=dict(phase='upload', size=512, bytes=128, speed=64))
    tasks[1].update(progress=dict(phase='download', size=512, bytes=128, speed=500000000))
    tasks[3].update(totalBytes=None)
    tasks[4].update(attempts=2, retryAt=int(time.time())+60)
    tasks[5].update(current='很长的文件名' * 80, error='磁盘空间不足')
    tasks[7].update(deleteSource=True)
    state = dict(authPaused=True, removable=['照片'], freeBytes=2048, tasks=tasks,
                 accounts=[dict(name='本地',kind='local'), dict(name='照片',kind='pikpak'), dict(name='归档',kind='115')])
    calls = []
    page.route('**/api/state',lambda route: route.fulfill(json=state))
    def write(route):
        req = route.request
        assert req.method == 'POST' and req.headers.get('x-cloudmove') == '1'
        action = req.url.rsplit('/', 1)[1]
        calls.append((action, req.post_data_json))
        if action == 'unblock': state['authPaused'] = False
        route.fulfill(json={'id': 40+len(calls)} if action == 'start' else {})
    page.route(re.compile(r'/api/(start|pause|resume|cancel|delete|unblock)$'),write)
    workspace_page(page, 'transfer-queue')
    page.click('#refresh')
    expect(page.locator('#tasks li')).to_have_count(len(tasks))
    expect(page.locator('.meter-speed')).to_contain_text('64 B/s')
    expect(page.locator('#stat-active-note')).to_have_text('传输进行中 · 64 B/s')
    assert page.evaluate('rate(999)') == '999 B/s'
    assert page.evaluate('rate(1000)') == '1 KB/s'
    assert page.evaluate('rate(1024)') == '1.02 KB/s'
    assert page.evaluate('rate(1000000)') == '1 MB/s'
    assert page.evaluate('rate(1048576)') == '1.05 MB/s'
    assert page.evaluate('rate(1500000)') == '1.5 MB/s'
    assert page.evaluate('rate(125000000)') == '125 MB/s'
    assert page.evaluate('rate(-1)') == '未知'
    assert page.evaluate('size(1024)') == '1 KiB'
    assert page.evaluate('size(1048576)') == '1 MiB'
    assert 'MiB/s' not in page.locator('.meter-speed').inner_text()
    tasks[0]['progress']['speed'] = 125000000
    page.evaluate('refresh()')
    expect(page.locator('.meter-speed')).to_contain_text('125 MB/s')
    expect(page.locator('#stat-active-note')).to_have_text('传输进行中 · 125 MB/s')
    tasks[0]['progress']['phase'] = 'verifySource'
    page.evaluate('refresh()')
    expect(page.locator('.meter-speed')).to_have_text('校验速度 125 MB/s')
    expect(page.locator('#stat-active-note')).to_have_text('传输进行中，自动刷新')
    assert '125 MB/s' not in page.locator('#stat-active-note').inner_text()
    tasks[0]['progress']['phase'] = 'upload'
    page.evaluate('refresh()')
    expect(page.locator('.meter-speed')).to_contain_text('125 MB/s')
    expect(page.locator('#queue-bytes')).to_have_text('4.1 KiB + 扫描中')
    expect(page.locator('#auth-hold')).to_be_visible()
    expect(page.locator('#queue-feedback')).not_to_contain_text('账号需要验证')
    expect(page.locator('#tasks')).to_contain_text('尝试次数：2')
    expect(page.locator('#tasks')).to_contain_text('下次重试')
    expect(page.locator('#tasks')).to_contain_text('等待空间')
    fit()
    def actions(n): return page.locator(f'#tasks li[data-id="{n}"] .task-tools')
    expected = ['pause cancel', 'resume cancel', 'pause cancel', 'pause cancel', 'pause resume cancel',
                'pause cancel', 'cancel', 'resume cancel delete', 'resume cancel delete', 'delete', 'delete', '', '']
    for i, available in enumerate(expected,1):
        assert actions(i).locator('button:visible').evaluate_all('els => els.map(el => el.dataset.action)') == available.split()
    page.click('#unblock');expect(page.locator('#auth-hold')).to_be_hidden()
    assert calls.pop() == ('unblock', {})
    pause = actions(1).locator('[data-action=pause]')
    pause.focus();tasks[0]['progress']['bytes']=384;page.evaluate('refresh()')
    expect(pause).to_be_focused();expect(page.locator('.meter')).to_contain_text('75%')
    pause.click();actions(2).locator('[data-action=resume]').click()
    assert calls == [('pause', {'id':1}), ('resume', {'id':2})];calls.clear()
    for action,i in [('cancel',3),('delete',10),('resume',8)]:
        btn=actions(i).locator(f'[data-action={action}]')
        btn.click();expect(page.locator('#go-back')).to_be_focused();fit()
        page.keyboard.press('Escape');expect(page.locator('#confirm')).to_be_hidden();assert not calls
        btn.click();page.click('#proceed');expect(page.locator('#confirm')).to_be_hidden()
        assert calls.pop() == (action, {'id':i})
    # A running task doesn't prevent submitting another. Deletion must never be implicit.
    workspace_page(page, 'new-transfer')
    remove=page.locator('#delete-source')
    page.select_option('#dst','归档');expect(remove).to_be_disabled()
    page.select_option('#src','照片');page.fill('#srcPath','/');expect(remove).to_be_disabled()
    page.fill('#srcPath','/测试 文件.txt');page.select_option('#dst','照片');expect(remove).to_be_disabled()
    page.select_option('#dst','归档');page.fill('#dstDir','/相册');expect(remove).not_to_be_checked()
    page.click('#enqueue');expect(page.locator('#feedback')).to_contain_text('已加入队列')
    route={k: sample[k] for k in ['src','dst','srcPath','dstDir']}
    assert calls.pop() == ('start',route)
    page.click('#view-queue');expect(page.locator('#queue')).to_be_visible()
    page.go_back();expect(page.locator('#srcPath')).to_have_value(sample['srcPath'])
    remove.check();page.evaluate('refresh()');expect(remove).to_be_checked()
    assert 'deleteSource' not in page.evaluate('JSON.stringify(sessionStorage)')
    page.reload();expect(page.locator('#work')).to_be_visible();expect(remove).not_to_be_checked()
    remove.check();page.fill('#dstDir','/别处');expect(remove).not_to_be_checked();page.fill('#dstDir','/相册')
    remove.check();page.click('#enqueue');expect(page.locator('#go-back')).to_be_focused();fit()
    page.fill('#confirm-source','/错误');page.click('#proceed');expect(page.locator('#confirm-source')).to_be_focused()
    expect(page.locator('#confirm-source')).to_have_attribute('aria-invalid','true');assert not calls
    page.fill('#confirm-source',sample['srcPath']);page.click('#proceed');expect(page.locator('#confirm')).to_be_hidden()
    assert calls.pop() == ('start',dict(route,deleteSource=True,confirmSource=sample['srcPath']))
    expect(remove).not_to_be_checked();fit()
    # A queued task whose scan has not finished cannot contribute a size yet.
    tasks[3]['status']='interrupted'
    tasks[2]['totalBytes']=None
    page.evaluate('refresh()')
    expect(page.locator('#queue-bytes')).to_have_text('3.52 KiB + 待扫描')


def progress_feedback_test(page, fit):
    workspace_page(page, 'transfer-queue')
    page.clock.install()
    task = dict(id=101, src='来源', dst='目标', srcPath='/样本', dstDir='/', status='running',
                total=8, done=0, bytes=0, totalBytes=1000,
                progress=dict(phase='upload', bytes=128, size=512, speed=64))
    pending = []
    hold = False

    def state(route):
        if hold:
            pending.append(route)
        else:
            route.fulfill(json=dict(tasks=[task], freeBytes=2048))

    page.route('**/api/state', state)
    page.click('#refresh')
    whole, phase = page.locator('#task-eta-101'), page.locator('#phase-eta-101')
    expect(whole).to_contain_text('正在收集')
    expect(phase).to_have_text('本阶段剩余约 6 秒')
    expect(page.locator('.meter progress')).to_have_attribute('aria-describedby', 'phase-eta-101')
    page.clock.fast_forward(10000)
    task.update(done=2, bytes=400)
    page.click('#refresh')
    expect(whole).to_have_text(re.compile(r'任务剩余约 \d+ 秒'))
    page.clock.fast_forward(61000)
    page.click('#refresh')
    expect(whole).to_contain_text('正在收集')

    hold = True
    page.evaluate('void refresh()')
    page.clock.fast_forward(3000)
    expect(page.locator('#sync-note')).to_contain_text('状态同步较慢')
    expect(phase).to_have_text('本阶段剩余约 6 秒')
    fit()
    pending.pop().abort('failed')
    expect(page.locator('#sync-note')).to_contain_text('将自动重试')
    hold = False
    task['progress'].pop('speed')
    page.click('#refresh')
    expect(page.locator('#sync-note')).to_be_empty()
    expect(phase).to_contain_text('等待有效测速')
    task.update(status='paused')
    page.click('#refresh')
    expect(whole).to_contain_text('已暂停')
    expect(phase).to_have_count(0)


def manage_test(page, fit, local, list_calls):
    """Browse and manage the local account through the same UI used for cloud drives."""
    (local / "管理 文件.txt").write_text("manage")
    try:
        _manage_ui(page, fit, list_calls)
    finally:
        shutil.rmtree(local / "备份", ignore_errors=True)

def _manage_ui(page, fit, list_calls):
    page.locator('.account-card', has_text='本地').locator('.account-manage').click()
    expect(page.locator('#browse')).to_be_visible()
    expect(page.locator('#browse-title')).to_contain_text('管理「本地」')
    expect(page.locator('#use-dir')).to_be_hidden()
    expect(page.locator('#files')).to_contain_text('管理 文件.txt')
    assert list_calls.count('/') == 1, list_calls
    fit()
    page.fill('#file-filter', '管理')
    expect(page.locator('#files .manage-row')).to_have_count(1)
    page.fill('#file-filter', '')
    page.click('#browse-refresh')
    expect(page.locator('#files')).to_contain_text('管理 文件.txt')
    assert list_calls.count('/') == 2, list_calls
    page.click('#new-folder')
    expect(page.locator('#file-action')).to_be_visible()
    expect(page.locator('#file-action-title')).to_contain_text('新建文件夹')
    fit()
    page.fill('#file-action-input', '备份')
    page.click('#file-action-submit')
    expect(page.locator('#file-action')).to_be_hidden()
    expect(page.locator('#browse-feedback')).to_contain_text('已创建文件夹「备份」')
    assert list_calls.count('/') == 3, list_calls
    folder = page.locator('.manage-row', has_text='备份')
    expect(folder).to_be_visible()
    expect(folder.locator('[aria-label="删除 备份"]')).to_have_count(0)
    folder.locator('.file-folder').click()
    expect(page.locator('#location')).to_contain_text('备份')
    expect(page.locator('#list-info')).to_contain_text('目录为空')
    assert list_calls.count('/备份') == 1 and list_calls.count('/') == 3, list_calls
    page.click('#up')
    expect(page.locator('#up')).to_be_disabled()
    assert list_calls.count('/') == 3, list_calls
    page.locator('.manage-row', has_text='备份').locator('.file-folder').click()
    expect(page.locator('#location')).to_contain_text('备份')
    expect(page.locator('#list-info')).to_contain_text('目录为空')
    assert list_calls.count('/备份') == 1, list_calls
    page.click('#up')
    expect(page.locator('#up')).to_be_disabled()
    assert list_calls.count('/') == 3, list_calls
    page.locator('[aria-label="重命名 管理 文件.txt"]').click()
    expect(page.locator('#file-action-title')).to_contain_text('重命名「管理 文件.txt」')
    fit()
    page.fill('#file-action-input', '重命名.txt')
    page.click('#file-action-submit')
    expect(page.locator('#file-action')).to_be_hidden()
    expect(page.locator('#browse-feedback')).to_contain_text('已重命名为「重命名.txt」')
    expect(page.locator('#files')).to_contain_text('重命名.txt')
    assert list_calls.count('/') == 4, list_calls
    page.locator('[aria-label="删除 重命名.txt"]').click()
    expect(page.locator('#file-action-title')).to_contain_text('删除「重命名.txt」')
    fit()
    page.fill('#file-action-input', '重命名')
    page.click('#file-action-submit')
    expect(page.locator('#file-action-error')).to_contain_text('不一致')
    page.fill('#file-action-input', '重命名.txt')
    page.click('#file-action-submit')
    expect(page.locator('#file-action')).to_be_hidden()
    expect(page.locator('#browse-feedback')).to_contain_text('已从磁盘删除「重命名.txt」')
    expect(page.locator('#files')).not_to_contain_text('重命名.txt')
    assert list_calls.count('/') == 5, list_calls
    page.click('#browse-close')
    expect(page.locator('#browse')).to_be_hidden()
    page.locator('.account-card', has_text='本地').locator('.account-manage').click()
    expect(page.locator('#files')).to_contain_text('备份')
    assert list_calls.count('/') == 5, list_calls
    page.click('#browse-close')
    expect(page.locator('#browse')).to_be_hidden()

def pending_action_test(page, fit, local, list_calls):
    """Exercise pending file-action states, cancellation and refresh failure."""
    files = ["待确认.txt", "另存为.txt", "刷新失败.txt", "慢刷新.txt"]
    for name in files:
        (local / name).write_text("pending")
    created = local / "延迟创建"
    renamed = local / "刷新后.txt"

    def wait_until(predicate, timeout=4):
        deadline = time.time() + timeout
        while time.time() < deadline:
            if predicate():
                return
            page.wait_for_timeout(25)
        assert predicate()

    try:
        page.locator('.account-card', has_text='本地').locator('.account-manage').click()
        expect(page.locator('#browse')).to_be_visible()
        page.click('#browse-refresh')
        expect(page.locator('#files')).to_contain_text('待确认.txt')
        fit()

        # Delayed delete: pending status, locked buttons, Esc ignored, one write.
        held, writes, base = [], [], list_calls.count('/')
        def hold_delete(route):
            writes.append(route.request.post_data_json)
            held.append(route)
        page.route('**/api/delete-file', hold_delete)
        page.locator('.manage-row', has_text='待确认.txt').locator('[aria-label="删除 待确认.txt"]').click()
        expect(page.locator('#file-action-title')).to_contain_text('删除「待确认.txt」')
        page.fill('#file-action-input', '待确认.txt')
        page.click('#file-action-submit')
        wait_until(lambda: len(held) == 1)
        status = page.locator('#file-action-status')
        expect(status).to_have_attribute('role', 'status')
        expect(status).to_be_visible()
        expect(status).to_contain_text('正在从本地磁盘删除「待确认.txt」')
        expect(page.locator('#file-action-submit')).to_be_disabled()
        expect(page.locator('#file-action-cancel')).to_be_disabled()
        page.keyboard.press('Escape')
        expect(page.locator('#file-action')).to_be_visible()
        page.evaluate("$('file-action-submit').click(); $('file-action-cancel').click(); $('file-action-form').dispatchEvent(new Event('submit', {bubbles:true,cancelable:true}))")
        page.locator('#file-action-input').press('Enter')
        page.wait_for_timeout(250)
        assert len(writes) == 1, writes
        expect(page.locator('#file-action')).to_be_visible()
        held.pop().continue_()
        expect(page.locator('#file-action')).to_be_hidden()
        expect(page.locator('#browse-feedback')).to_contain_text('已从磁盘删除「待确认.txt」')
        expect(page.locator('#files')).not_to_contain_text('待确认.txt')
        wait_until(lambda: list_calls.count('/') == base + 1)
        assert len(writes) == 1, writes
        page.unroute('**/api/delete-file', hold_delete)

        # Cancel and Esc still close before a write starts and send nothing.
        rename_writes = []
        def record_rename(route):
            rename_writes.append(route.request.post_data_json)
            route.continue_()
        page.route('**/api/rename', record_rename)
        page.locator('.manage-row', has_text='另存为.txt').locator('[aria-label="重命名 另存为.txt"]').click()
        page.fill('#file-action-input', '未提交.txt')
        page.click('#file-action-cancel')
        expect(page.locator('#file-action')).to_be_hidden()
        page.locator('.manage-row', has_text='另存为.txt').locator('[aria-label="重命名 另存为.txt"]').click()
        page.fill('#file-action-input', '未提交.txt')
        page.keyboard.press('Escape')
        expect(page.locator('#file-action')).to_be_hidden()
        assert not rename_writes, rename_writes

        # Delayed rename locks the same way and completes once.
        held, base = [], list_calls.count('/')
        def hold_rename(route):
            rename_writes.append(route.request.post_data_json)
            held.append(route)
        page.unroute('**/api/rename', record_rename)
        page.route('**/api/rename', hold_rename)
        page.locator('.manage-row', has_text='另存为.txt').locator('[aria-label="重命名 另存为.txt"]').click()
        fit()
        page.fill('#file-action-input', '已改名.txt')
        page.click('#file-action-submit')
        wait_until(lambda: len(held) == 1)
        expect(page.locator('#file-action-status')).to_contain_text('正在重命名「另存为.txt」')
        expect(page.locator('#file-action-submit')).to_be_disabled()
        expect(page.locator('#file-action-cancel')).to_be_disabled()
        page.keyboard.press('Escape')
        expect(page.locator('#file-action')).to_be_visible()
        page.evaluate("$('file-action-form').dispatchEvent(new Event('submit', {bubbles:true,cancelable:true}))")
        page.wait_for_timeout(200)
        assert len(rename_writes) == 1, rename_writes
        held.pop().continue_()
        expect(page.locator('#file-action')).to_be_hidden()
        expect(page.locator('#browse-feedback')).to_contain_text('已重命名为「已改名.txt」')
        expect(page.locator('#files')).to_contain_text('已改名.txt')
        expect(page.locator('#files')).not_to_contain_text('另存为.txt')
        wait_until(lambda: list_calls.count('/') == base + 1)
        assert len(rename_writes) == 1, rename_writes
        page.unroute('**/api/rename', hold_rename)
        expect(page.locator('#new-folder')).to_be_enabled()

        # Delayed mkdir: pending status, duplicate submit ignored, then success.
        held, writes, base = [], [], list_calls.count('/')
        def hold_mkdir(route):
            writes.append(route.request.post_data_json)
            held.append(route)
        page.route('**/api/mkdir', hold_mkdir)
        page.click('#new-folder')
        expect(page.locator('#file-action-title')).to_contain_text('新建文件夹')
        page.fill('#file-action-input', '延迟创建')
        page.click('#file-action-submit')
        wait_until(lambda: len(held) == 1)
        expect(page.locator('#file-action-status')).to_have_attribute('role', 'status')
        expect(page.locator('#file-action-status')).to_contain_text('正在创建文件夹「延迟创建」')
        expect(page.locator('#file-action-submit')).to_be_disabled()
        expect(page.locator('#file-action-cancel')).to_be_disabled()
        page.keyboard.press('Escape')
        expect(page.locator('#file-action')).to_be_visible()
        page.evaluate("$('file-action-form').dispatchEvent(new Event('submit', {bubbles:true,cancelable:true}))")
        page.wait_for_timeout(200)
        assert len(writes) == 1, writes
        held.pop().continue_()
        expect(page.locator('#file-action')).to_be_hidden()
        expect(page.locator('#browse-feedback')).to_contain_text('已创建文件夹「延迟创建」')
        expect(page.locator('#files')).to_contain_text('延迟创建')
        wait_until(lambda: list_calls.count('/') == base + 1)
        assert len(writes) == 1, writes
        page.unroute('**/api/mkdir', hold_mkdir)

        # A successful rename whose refresh fails still reports success, guides
        # a manual refresh, and never retries the write.
        fail_refresh = [True]
        failed_lists, rename_writes = [], []
        def fail_list(route):
            data = json.loads(route.request.post_data or '{}')
            if fail_refresh[0] and data.get('path') == '/':
                fail_refresh[0] = False
                failed_lists.append(data)
                route.fulfill(status=500, json={'error': 'test-only refresh failure'})
            else:
                route.continue_()
        def record_rename(route):
            rename_writes.append(route.request.post_data_json)
            route.continue_()
        page.route('**/api/list', fail_list)
        page.route('**/api/rename', record_rename)
        base = list_calls.count('/')
        page.locator('.manage-row', has_text='刷新失败.txt').locator('[aria-label="重命名 刷新失败.txt"]').click()
        page.fill('#file-action-input', '刷新后.txt')
        page.click('#file-action-submit')
        expect(page.locator('#file-action')).to_be_hidden()
        expect(page.locator('#browse-feedback')).to_contain_text('已重命名为「刷新后.txt」')
        expect(page.locator('#list-error')).to_contain_text('写入已成功')
        expect(page.locator('#list-error')).to_contain_text('目录刷新失败')
        expect(page.locator('#list-error')).to_contain_text('刷新当前目录')
        wait_until(lambda: len(failed_lists) == 1)
        wait_until(lambda: list_calls.count('/') == base + 1)
        page.wait_for_timeout(300)
        assert len(rename_writes) == 1, rename_writes
        assert list_calls.count('/') == base + 1, list_calls
        page.click('#browse-refresh')
        expect(page.locator('#files')).to_contain_text('刷新后.txt')
        expect(page.locator('#list-error')).to_be_empty()
        expect(page.locator('#browse-feedback')).to_contain_text('已重命名为「刷新后.txt」')
        assert len(rename_writes) == 1, rename_writes
        page.unroute('**/api/rename', record_rename)
        page.unroute('**/api/list', fail_list)

        # A manual refresh aborts the slow automatic refresh of the successful
        # write. The superseded read must not report a refresh failure.
        slow_held, slow_writes = [], []
        slow_base = list_calls.count('/')
        def slow_list(route):
            data = json.loads(route.request.post_data or '{}')
            if data.get('path') == '/' and not slow_held:
                slow_held.append(route)
                return
            route.continue_()
        def record_slow_rename(route):
            slow_writes.append(route.request.post_data_json)
            route.continue_()
        page.route('**/api/list', slow_list)
        page.route('**/api/rename', record_slow_rename)
        page.locator('.manage-row', has_text='慢刷新.txt').locator('[aria-label="重命名 慢刷新.txt"]').click()
        page.fill('#file-action-input', '快速刷新.txt')
        page.click('#file-action-submit')
        wait_until(lambda: len(slow_held) == 1)
        page.click('#browse-refresh')
        expect(page.locator('#files')).to_contain_text('快速刷新.txt')
        expect(page.locator('#files')).not_to_contain_text('慢刷新.txt')
        expect(page.locator('#list-error')).to_be_empty()
        expect(page.locator('#browse-feedback')).to_contain_text('已重命名为「快速刷新.txt」')
        wait_until(lambda: list_calls.count('/') == slow_base + 2)
        page.wait_for_timeout(300)
        expect(page.locator('#list-error')).to_be_empty()
        assert len(slow_writes) == 1, slow_writes
        assert list_calls.count('/') == slow_base + 2, list_calls
        try:
            slow_held[0].abort()
        except Exception:
            pass
        page.unroute('**/api/rename', record_slow_rename)
        page.unroute('**/api/list', slow_list)
        page.click('#browse-close')
        expect(page.locator('#browse')).to_be_hidden()
        assert (local / '刷新后.txt').is_file() and created.is_dir()
        assert (local / '快速刷新.txt').is_file()
    finally:
        for name in files + ['已改名.txt', '刷新后.txt', '快速刷新.txt', '未提交.txt']:
            (local / name).unlink(missing_ok=True)
        shutil.rmtree(created, ignore_errors=True)


def open_workspace(page, url, key):
    page.goto(url + '/#transfer-queue')
    page.fill('#key', key)
    page.press('#key', 'Enter')


def native_stream_test(browser, url, key):
    page = browser.new_page()
    events, polls = [], []
    page.on('request', lambda r: events.append(r) if r.url.endswith('/api/events') else None)
    page.on('request', lambda r: polls.append(r) if r.url.endswith('/api/state') else None)
    open_workspace(page, url, key)
    expect(page.locator('#queue')).to_be_visible()
    expect(page.locator('#task-count')).to_have_text('0')
    assert len(events) == 1 and events[0].method == 'GET' and not polls
    page.evaluate("$('free').textContent = '正在重新读取'")
    with page.expect_request('**/api/events'):
        page.click('#refresh')
    expect(page.locator('#free')).not_to_have_text('正在重新读取')
    assert len(events) == 2 and not polls
    # A second login invalidates the old session and its already-open stream.
    other = browser.new_page()
    try:
        open_workspace(other, url, key)
        expect(other.locator('#queue')).to_be_visible()
        expect(page.locator('#gate')).to_be_visible()
        expect(page.locator('#login-error')).to_contain_text('会话已过期')
        assert not polls
        page.route('**/api/events', lambda route: route.fulfill(status=503))
        page.fill('#key', key)
        with page.expect_request('**/api/state') as fallback:
            page.press('#key', 'Enter')
        expect(page.locator('#queue')).to_be_visible()
        assert fallback.value.method == 'POST'
    finally:
        other.close()
        page.close()


def stream_recovery_test(browser, url, key):
    page = browser.new_page()
    page.clock.install()
    # The real HTTP stream is tested separately. A controllable EventSource
    # lets us freeze the clock and send events in otherwise rare race windows.
    page.add_init_script('''
        window.sources = [];
        window.EventSource = class extends EventTarget {
            constructor() {
                super();
                sources.push(this);
                document.documentElement.dataset.testStreams = sources.length;
            }
            close() { this.closed = true; }
            send(type, value) { this.dispatchEvent(new MessageEvent(type, {data: JSON.stringify(value)})); }
        };
    ''')
    pending, polls = [], []
    task = dict(id=21, src='来源', dst='目标', srcPath='/样本', dstDir='/', current='film.mkv',
                status='running', total=2, done=0, bytes=0, totalBytes=1024,
                progress=dict(phase='download', bytes=64, size=512, speed=64))
    snapshot = dict(tasks=[task], accounts=[], freeBytes=2048)
    hold = True

    def state(route):
        polls.append(route.request)
        if hold:
            pending.append(route)
        else:
            route.fulfill(json=dict(snapshot, freeBytes=4096))

    page.route('**/api/state', state)
    open_workspace(page, url, key)
    html = page.locator('html')
    expect(html).to_have_attribute('data-test-streams', '1')
    def send(index, event, value):
        page.evaluate('([index, event, value]) => sources[index].send(event, value)', [index, event, value])
    send(0, 'state', dict(tasks=[]))  # Must not unlock before a full snapshot.
    assert page.locator('#work').is_hidden()
    send(0, 'snapshot', snapshot)
    phase = page.locator('#phase-eta-21')
    pause = page.locator('#tasks [data-action=pause]')
    expect(phase).to_have_text('本阶段剩余约 7 秒')
    note = page.locator('#stat-active-note')
    expect(note).to_have_text('传输进行中 · 64 B/s')
    verify = dict(task['progress'], phase='verifySource', bytes=123, speed=125000000)
    send(0, 'progress', dict(id=21, progress=verify))
    expect(page.locator('.meter-speed')).to_have_text('校验速度 125 MB/s')
    expect(note).to_have_text('传输进行中，自动刷新')
    send(0, 'progress', dict(id=21, progress=task['progress']))
    expect(page.locator('.meter-speed')).to_have_text('64 B/s')
    expect(note).to_have_text('传输进行中 · 64 B/s')
    pause.focus()
    progress = dict(task['progress'], bytes=384)
    send(0, 'progress', dict(id=21, current='another-file', progress=progress))
    expect(phase).to_have_text('本阶段剩余约 7 秒')
    send(0, 'progress', dict(id=21, progress=progress))
    expect(phase).to_have_text('本阶段剩余约 2 秒')
    expect(pause).to_be_focused()
    send(0, 'progress', dict(id=21, progress=None))
    expect(phase).to_have_count(0)
    send(0, 'progress', dict(id=21, progress=progress))
    page.clock.fast_forward(20000)
    send(0, 'heartbeat', {})
    page.clock.fast_forward(20000)
    assert not polls and not page.evaluate('Boolean(sources[0].closed)')

    # An open but silent stream (e.g. buffering proxy) still falls back.
    page.clock.fast_forward(16000)
    expect(page.locator('#sync-note')).to_contain_text('实时连接已中断')
    expect(phase).to_have_text('本阶段剩余约 2 秒')
    assert page.evaluate('sources[0].closed')
    pending.pop().abort('failed')
    expect(page.locator('#sync-note')).to_contain_text('将自动重试')
    hold = False
    page.clock.fast_forward(5000)
    expect(page.locator('#free')).to_have_text('4 KiB')
    expect(page.locator('#sync-note')).to_be_empty()
    expect(html).to_have_attribute('data-test-streams', '2')

    # Recovered stream wins over an in-flight polling fallback and stale events.
    hold = True
    with page.expect_request('**/api/state'):
        page.evaluate('void refresh()')
    send(1, 'snapshot', dict(snapshot, freeBytes=8192))
    pending.pop().fulfill(json=dict(snapshot, freeBytes=1, tasks=[]))
    send(0, 'state', dict(freeBytes=1, tasks=[]))
    expect(page.locator('#free')).to_have_text('8 KiB')
    send(1, 'state', dict(freeBytes=16384))
    expect(page.locator('#free')).to_have_text('16 KiB')
    expect(phase).to_have_text('本阶段剩余约 7 秒')
    expect(pause).to_be_focused()
    count = len(polls)
    page.clock.fast_forward(2000)
    assert len(polls) == count

    page.evaluate('''() => {
        Object.defineProperty(document, 'hidden', {configurable: true, value: true});
        document.dispatchEvent(new Event('visibilitychange'));
    }''')
    assert page.evaluate('sources[1].closed')
    page.clock.fast_forward(60000)
    assert len(polls) == count and page.evaluate('sources.length') == 2
    page.evaluate('''() => { delete document.hidden; document.dispatchEvent(new Event('visibilitychange')); }''')
    expect(html).to_have_attribute('data-test-streams', '3')
    send(2, 'snapshot', dict(snapshot, tasks=[dict(task, status='done', done=2, progress=None)]))
    expect(page.locator('#tasks')).to_contain_text('已完成')
    expect(page.locator('#queue-feedback')).to_contain_text('任务 #21 已完成')
    send(2, 'session', {})
    expect(page.locator('#gate')).to_be_visible()
    expect(page.locator('#tasks li')).to_have_count(0)
    assert page.evaluate('sources[2].closed')
    page.close()


with tempfile.TemporaryDirectory(prefix='cloudmove-browser-') as tmp, sync_playwright() as pw:
    base=Path(tmp)
    data=base/'data'
    local=base/'files'
    local.mkdir()
    (local/'测试 文件.txt').write_text('cloudmove')
    server=subprocess.Popen(['./cloudmove','serve','-data',str(data),'-local',str(local),'-port','0'],stderr=subprocess.PIPE,text=True)
    try:
        url=None
        for _ in range(20):
            startup=server.stderr.readline()
            match=re.search(r'http://127\.0\.0\.1:\d+',startup)
            if match:
                url=match[0]
                break
        if not url:
            raise RuntimeError('服务未输出监听地址')
        key=subprocess.check_output(['./cloudmove','key','-data',str(data)],text=True).strip()
        browser=pw.chromium.launch()
        native_stream_test(browser, url, key)
        stream_recovery_test(browser, url, key)
        print('SSE native, recovery and fallback OK')
        for w,h in [(1366,850),(375,812),(812,375)]:
            page=browser.new_page(viewport={'width':w,'height':h},reduced_motion='reduce')
            # Layout/action fixtures intercept /api/state. Exercise the same
            # fallback used by environments without EventSource here.
            page.add_init_script('window.EventSource = undefined')
            page.set_default_timeout(4500)
            errors=[]
            page.on('pageerror',lambda e: errors.append(str(e)))
            page.on('console',lambda msg: errors.append(msg.text) if 'Content Security Policy' in msg.text else None)
            if '--source-ui' in sys.argv:
                for path_name, name in [('/', 'index.html'), ('/login', 'login.html'), ('/login.js', 'login.js'), ('/style.css', 'style.css'), ('/app.js', 'app.js')]:
                    path = Path('internal/web/static') / name
                    page.route(url + path_name,
                               lambda r, request, p=path: r.fulfill(response=r.fetch(), body=p.read_bytes()))
            page.goto(url + '/login#drives')
            def fit():
                assert page.evaluate('document.documentElement.scrollWidth<=innerWidth && [...document.querySelectorAll("dialog[open]")].every(d=>d.scrollWidth<=d.clientWidth+1)'), w
            expect(page.locator('#gate')).to_be_visible();fit()
            page.fill('#key','wrong');page.press('#key','Enter');expect(page.locator('#login-error')).to_contain_text('不正确')
            page.fill('#key',key);page.press('#key','Enter');expect(page.locator('#work')).to_be_visible();fit()
            workspace_layout_test(page, url, fit)
            page.click('#add');expect(page.locator('#email')).to_be_visible();fit()
            page.click('label[for=pan]');expect(page.locator('#connect-btn')).to_have_text('获取二维码');fit()
            page.click('label[for=bd]');expect(page.locator('#cookie')).to_be_visible();fit()
            expect(page.locator('#auth-method')).to_be_hidden();expect(page.locator('#clientID')).to_have_count(0)
            page.fill('#alias','我的百度');page.fill('#cookie','BDUSS=placeholder; STOKEN=do-not-save')
            page.select_option('#route','custom');page.fill('#proxy','invalid');page.click('#connect-btn')
            expect(page.locator('#proxy')).to_be_focused();expect(page.locator('#connect-error')).to_contain_text('代理');fit()
            page.fill('#proxy','http://private:do-not-save@localhost:8080')
            page.route('**/api/connect',lambda route:route.fulfill(json={'error':'test-only'},status=400))
            with page.expect_request('**/api/connect') as req:
                page.click('#connect-btn')
            assert req.value.post_data_json == dict(name='我的百度',kind='baidu',cookie='BDUSS=placeholder; STOKEN=do-not-save',proxy='http://private:do-not-save@localhost:8080')
            expect(page.locator('#connect-error')).to_contain_text('test-only')
            page.click('label[for=pk]');expect(page.locator('#cookie')).to_have_value('');expect(page.locator('#proxy')).to_have_value('')
            page.click('#alt-label');expect(page.locator('#token')).to_be_visible();page.fill('#token','do-not-save')
            page.keyboard.press('Escape');page.click('#add');expect(page.locator('#token')).to_have_value('');page.keyboard.press('Escape')
            assert page.evaluate("!JSON.stringify([sessionStorage,localStorage]).includes('do-not-save')")
            workspace_page(page, 'new-transfer')
            page.select_option('#src','本地');page.click('#pick-src');page.locator('#files button').first.click();expect(page.locator('#srcPath')).to_have_value('/测试 文件.txt');fit()
            page.reload();expect(page.locator('#srcPath')).to_have_value('/测试 文件.txt')
            list_calls = []
            def record_list(req):
                if req.method == 'POST' and req.url.endswith('/api/list'):
                    try: list_calls.append(json.loads(req.post_data or '{}').get('path'))
                    except Exception: pass
            page.on('request', record_list)
            workspace_page(page, 'drives')
            manage_test(page, fit, local, list_calls)
            pending_action_test(page, fit, local, list_calls)
            workspace_page(page, 'transfer-queue')
            for phase,caption in [('download','下载'),('upload','上传'),('verifySource','计算 SHA1 校验'),('verifyCache','复核缓存 SHA1'),('verifyUpload','计算上传 SHA1'),('verifyTarget','校验目标文件')]:
                page.evaluate('''phase => renderTasks([{id:7,src:'源',dst:'目标',current:'/样本.txt',srcPath:'/样本.txt',dstDir:'/',total:2,done:0,status:'running',progress:{phase,bytes:256,size:1024}}])''',phase)
                expect(page.locator('.meter')).to_contain_text(caption);fit()
                if phase!='verifyTarget':
                    expect(page.locator('.meter')).to_contain_text('25%');expect(page.locator('.meter progress')).to_have_attribute('value','256')
                else: assert page.locator('.meter progress').get_attribute('value') is None
            queue_test(page, fit)
            if w == 1366:
                progress_feedback_test(page, fit)
            page.click('#logout');expect(page.locator('#gate')).to_be_visible()
            assert not errors,errors
            print(w,h,'OK')
            page.close()
        browser.close()
    finally:
        server.terminate(); server.wait(timeout=10)
