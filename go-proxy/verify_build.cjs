// Run with Node 22+, Playwright and a test executable. No 1C session required.
const {chromium} = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const net = require('node:net');
const {spawn} = require('node:child_process');
const {once} = require('node:events');
const sleep = require('node:timers/promises').setTimeout;

async function check(browser, file) {
  const exe = path.resolve(file);
  const build = path.basename(exe).match(/^toolkit-proxy__(.+)\.exe$/)?.[1].replaceAll('_','.');
  const expected = build || 'Сборка неизвестна';
  const dir = fs.mkdtempSync(path.join(require('node:os').tmpdir(),'monitor-test-'));
  const probe = net.createServer().listen(0,'127.0.0.1');
  await once(probe,'listening');
  const {port} = probe.address();
  probe.close();
  await once(probe,'close');
  const base = 'http://127.0.0.1:'+port;
  const config = path.join(dir,'config.json');
  fs.writeFileSync(config,JSON.stringify({port,channels:['example']}));
  const page = await browser.newPage();
  const proc = spawn(exe,['-config',config],{cwd:dir,stdio:'inherit',windowsHide:true});
  const done = once(proc,'exit');
  try {
    for(let i=0;i<60;i++){
      assert.equal(proc.exitCode,null);
      if(await fetch(base+'/ui').catch(()=>null)) break;
      await sleep(100);
    }
    // Only the isolated proxy's own status, no command to a database.
    const headers = {'Content-Type':'application/json',Accept:'application/json, text/event-stream'};
    async function send(method,params,id){
      const response = await fetch(base+'/mcp?channel=example',{
        method:'POST',headers,signal:AbortSignal.timeout(5000),
        body:JSON.stringify({jsonrpc:'2.0',id,method,params})
      });
      const text = await response.text();
      assert.ok(response.ok,text);
      if(response.headers.has('mcp-session-id')) headers['Mcp-Session-Id']=response.headers.get('mcp-session-id');
      return text;
    }
    await send('initialize',{protocolVersion:'2025-06-18',capabilities:{},clientInfo:{name:'build-test',version:'1'}},1);
    await send('notifications/initialized',{});
    const raw = await send('tools/call',{name:'get_channel_status',arguments:{}},2);
    const rpc = JSON.parse(raw.startsWith('{') ? raw : raw.match(/^data: (.+)$/m)[1]);
    const status = rpc.result?.structuredContent?.result;
    assert.ok(status?.success, raw);
    assert.equal(status.proxy_build, build);
    assert.ok(status.proxy_version);
    let gap = false;
    await page.route('**/ui/**',async route=>{
      const url = new URL(route.request().url());
      if(!['/ui/channels','/ui/log','/ui/stats','/ui/call'].includes(url.pathname)) return route.continue();
      const res = await route.fetch();
      const json = await res.json();
      if(gap) json.gap='2026-12-21T06:57:41.935Z';
      else delete json.gap;
      await route.fulfill({response:res,json});
    });
    page.setDefaultTimeout(6000);
    for(const simulateGap of [false,true]){
      gap = simulateGap;
      for(const route of ['channels?channel=example','log','stats']){
        await page.goto('about:blank');
        await page.goto(base+'/ui#'+route);
        await page.locator('section:visible').first().waitFor();
        const body = await page.locator('body').innerText();
        assert.doesNotMatch(body,/История неполна|Возможны пропуски/);
        assert.equal(body.includes('Неполное покрытие'),gap && route!=='channels?channel=example');
        if(route.startsWith('channels')){
          assert.equal(body.split(expected).length-1,2,body);
          assert.match(body,/обновлено .+ UTC/);
          if(!gap){
            const stamp = page.getByText(/^Прокси · .*обновлено /);
            const before = await stamp.innerText();
            await page.waitForFunction(old=>!document.body.innerText.includes(old),before,{timeout:10000});
            assert.ok((await stamp.innerText()).includes(expected));
          }
        }
        if(route==='log'){
          await page.getByRole('link',{name:'get_channel_status',exact:true}).first().click();
          await page.getByText('Ход команды · UTC').waitFor();
          assert.doesNotMatch(await page.locator('body').innerText(),/История неполна|Возможны пропуски|Неполное покрытие/);
        }
      }
    }
    console.log('OK',expected);
  } finally {
    await page.close();
    proc.kill();
    await done;
    fs.rmSync(dir,{recursive:true,force:true});
  }
}

(async()=>{
  assert.ok(process.argv.length>2,'Pass proxy executable paths');
  const browser = await chromium.launch({channel:'chrome'});
  try {
    for(const file of process.argv.slice(2)) await check(browser,file);
  } finally {
    await browser.close();
  }
})().catch(err=>{console.error(err);process.exitCode=1});
