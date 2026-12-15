"""Run after building ./cloudmove, or --source-ui to test unembedded changes.

Use only an isolated loopback service, scratch files and intercepted queue APIs.
"""
import re, subprocess, sys, tempfile, time
from pathlib import Path
from playwright.sync_api import sync_playwright, expect

def queue_test(page, fit):
    statuses = ['running', 'paused', 'queued', 'scanning', 'retry', 'disk', 'auth', 'interrupted',
                'failed', 'done', 'canceled', 'pausing', 'canceling']
    sample = dict(src='照片', dst='归档', srcPath='/测试 文件.txt', dstDir='/相册', total=8, done=3, bytes=400)
    tasks = [dict(sample, id=i, status=status) for i, status in enumerate(statuses, 1)]
    tasks[0].update(progress=dict(phase='upload', size=512, bytes=128))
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
    page.click('#refresh')
    expect(page.locator('#tasks li')).to_have_count(len(tasks))
    expect(page.locator('#auth-hold')).to_be_visible()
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
    remove=page.locator('#delete-source')
    page.select_option('#dst','归档');expect(remove).to_be_disabled()
    page.select_option('#src','照片');page.fill('#srcPath','/');expect(remove).to_be_disabled()
    page.fill('#srcPath','/测试 文件.txt');page.select_option('#dst','照片');expect(remove).to_be_disabled()
    page.select_option('#dst','归档');page.fill('#dstDir','/相册');expect(remove).not_to_be_checked()
    page.click('#enqueue');expect(page.locator('#feedback')).to_contain_text('已加入队列')
    route={k: sample[k] for k in ['src','dst','srcPath','dstDir']}
    assert calls.pop() == ('start',route)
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

with tempfile.TemporaryDirectory(prefix='cloudmove-browser-') as tmp, sync_playwright() as pw:
    base=Path(tmp)
    data=base/'data'
    local=base/'files'
    local.mkdir()
    (local/'测试 文件.txt').write_text('cloudmove')
    server=subprocess.Popen(['./cloudmove','serve','-data',str(data),'-local',str(local),'-port','0'],stderr=subprocess.PIPE,text=True)
    try:
        startup=server.stderr.readline()
        url=re.search(r'http://127\.0\.0\.1:\d+',startup)[0]
        key=subprocess.check_output(['./cloudmove','key','-data',str(data)],text=True).strip()
        browser=pw.chromium.launch()
        for w,h in [(1366,850),(375,812),(812,375)]:
            page=browser.new_page(viewport={'width':w,'height':h},reduced_motion='reduce')
            page.set_default_timeout(4500)
            errors=[]
            page.on('pageerror',lambda e: errors.append(str(e)))
            page.on('console',lambda msg: errors.append(msg.text) if 'Content Security Policy' in msg.text else None)
            if '--source-ui' in sys.argv:
                for name in ['index.html','style.css','app.js']:
                    path = Path('internal/web/static') / name
                    page.route(url + ('/' if name == 'index.html' else '/' + name),
                               lambda r, request, p=path: r.fulfill(response=r.fetch(), body=p.read_bytes()))
            page.goto(url)
            def fit():
                assert page.evaluate('document.documentElement.scrollWidth<=innerWidth && [...document.querySelectorAll("dialog[open]")].every(d=>d.scrollWidth<=d.clientWidth+1)'), w
            expect(page.locator('#gate')).to_be_visible();fit()
            page.fill('#key','wrong');page.press('#key','Enter');expect(page.locator('#login-error')).to_contain_text('不正确')
            page.fill('#key',key);page.press('#key','Enter');expect(page.locator('#work')).to_be_visible();fit()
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
            page.select_option('#src','本地');page.click('#pick-src');page.locator('#files button').first.click();expect(page.locator('#srcPath')).to_have_value('/测试 文件.txt');fit()
            page.reload();expect(page.locator('#srcPath')).to_have_value('/测试 文件.txt')
            for phase,caption in [('download','下载'),('upload','上传'),('verifyTarget','校验目标文件')]:
                page.evaluate('''phase => renderTasks([{id:7,src:'源',dst:'目标',current:'/样本.txt',srcPath:'/样本.txt',dstDir:'/',total:2,done:0,status:'running',progress:{phase,bytes:256,size:1024}}])''',phase)
                expect(page.locator('.meter')).to_contain_text(caption);fit()
                if phase!='verifyTarget':
                    expect(page.locator('.meter')).to_contain_text('25%');expect(page.locator('.meter progress')).to_have_attribute('value','256')
                else: assert page.locator('.meter progress').get_attribute('value') is None
            queue_test(page, fit)
            page.click('#logout');expect(page.locator('#gate')).to_be_visible()
            assert not errors,errors
            print(w,h,'OK')
            page.close()
        browser.close()
    finally:
        server.terminate(); server.wait(timeout=10)
