"""Run after building ./cloudmove. No real provider calls or saved credentials."""
import re, subprocess, tempfile
from pathlib import Path
from playwright.sync_api import sync_playwright, expect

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
            page.click('#logout');expect(page.locator('#gate')).to_be_visible()
            assert not errors,errors
            print(w,h,'OK')
            page.close()
        browser.close()
    finally:
        server.terminate(); server.wait(timeout=10)
