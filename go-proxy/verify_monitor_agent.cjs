// Run via TOOLKIT_AGENT_BROWSER=1 go test -run TestMonitorTerminalBrowser -v .
// All URLs are short-lived 127.0.0.1 servers for synthetic monitor fixtures.
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');

(async()=>{
  const urls=process.argv.slice(2);
  assert.equal(urls.length,4,'Start with TestMonitorTerminalBrowser');
  const views=JSON.parse(require('node:fs').readFileSync(0,'utf8'));
  for(const url of urls)assert.match(url,/^http:\/\/127\.0\.0\.1:\d+$/);
  const browser=await chromium.launch({executablePath:process.env.CHROME_EXE,headless:true});
  try{
    for(const [index,url] of urls.entries()){
      const channel=index>=2,terminal=index%2===1;
      const page=await browser.newPage({viewport:{width:1360,height:840}});
      page.setDefaultTimeout(5000);
      const errors=[];
      page.on('pageerror',err=>errors.push(String(err)));
      await page.route('**/*',route=>{
        const request=route.request();
        if(request.method()==='GET' && request.url().startsWith(url+'/ui'))return route.continue();
        errors.push('unexpected request');
        return route.abort();
      });
      const role=(role,name)=>page.getByRole(role,{name,exact:true});
      const link=name=>role('link',name);
      const scope=page.locator('.agent-group');
      await page.goto(url+'/ui#channels');
      await page.locator('#view[data-route="channels"]').waitFor();
      assert.equal(await scope.count(),Number(terminal));
      assert.equal(await page.locator('.db-group').count(),Number(channel));
      assert.equal(await scope.locator('a[href*="channel="]').count(),0);
      assert.doesNotMatch(await page.locator('main').innerText(),/private|hidden-terminal|secret/i);
      if(!terminal){
        await page.goto(url+'/ui#log');
        await page.locator('#view[data-route="log"]').waitFor();
        assert.equal(await link('Журнал терминалов').count(),0);
        await page.goto(url+'/ui#log?scope=terminals&terminal=lab');
        await page.locator('#view .warn').waitFor();
        assert.equal(await page.locator('.agent-history').count(),0);
        assert.doesNotMatch(await page.locator('main').innerText(),/rdp_screenshot|rdp_select_test_item|rdp_fill_test_field/);
      }else{
        await scope.getByRole('link',{name:'lab',exact:true}).click();
        await role('heading','lab').waitFor();
        await scope.getByText('На связи',{exact:true}).waitFor();
        await scope.getByText('Протокол 1',{exact:true}).waitFor();
        await scope.getByText('Стандартный режим',{exact:true}).waitFor();
        await scope.getByText('Версия 2.1',{exact:true}).waitFor();
        await scope.getByText('Шаги 3 из 3 · запусков 1',{exact:true}).waitFor();
        await scope.getByText('Неполный результат',{exact:true}).waitFor();
        assert.doesNotMatch(await scope.innerText(),/private|hidden-terminal|secret|aaaaaaa/i);
        assert.equal(await scope.locator('progress').evaluate(p=>p.value/p.max),.42);
        const sizes=scope.locator('tbody tr').filter({hasText:'rdp_download'}).locator('td:nth-child(3)');
        assert.deepEqual(await sizes.allTextContents(),['0 Б','—']);
        assert.equal(await scope.locator('a[href*="channel="]').count(),Number(channel));
        assert.equal(await scope.getByText('Чтение подтверждено',{exact:true}).count(),Number(channel));
        if(channel){
          await link('db-test').click();
          await role('heading','db-test').waitFor();
          assert.equal(await scope.count(),0);
          await page.goBack();
          await role('heading','lab').waitFor();
        }
        await link('rdp_upload').click();
        const history=page.locator('.agent-history');
        await history.locator('h2 code').waitFor();
        const jobID=await history.locator('h2 code').textContent();
        assert.equal(await history.getByRole('link',{name:jobID,exact:true}).count(),3);
        assert.equal(await history.locator('a[href*="channel="]').count(),0);
        await link('Сбросить').click();
        await history.getByText('Отклонено',{exact:true}).waitFor();
        await page.getByLabel('Поиск по вызовам').fill('UPLOad');
        await role('button','Применить').click();
        await history.getByText('Всего 2 · страница 1',{exact:true}).waitFor();
        assert.equal(await history.locator('tbody tr').count(),2);
        await link('Статистика терминалов').click();
        await history.locator('.metrics').waitFor();
        assert.deepEqual(await history.locator('.metric strong').allTextContents(),['2','1','0','0']);
        await link('Сбросить').click();
        await history.locator('.metric strong').getByText('4',{exact:true}).waitFor();
        assert.deepEqual(await history.locator('.metric strong').allTextContents(),['4','1','1','1']);
        await link('Статистика 1С').click();
        await link('Статистика терминалов').waitFor();
        assert.equal(await page.locator('.metric strong').first().textContent(),String(Number(channel)));
        assert.doesNotMatch(await page.locator('main').innerText(),/rdp_upload|rdp_task_status/);
        await page.setViewportSize({width:390,height:844});
        await page.goto(url+'/ui#channels');
        await scope.locator('.agent-card').waitFor();
        assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),true);
      }
      assert.deepEqual(errors,[]);
      console.log('channel='+channel+' terminal='+terminal+' ok');
      await page.close();
    }
    // Replay the HTTP snapshots from the authenticated in-process MCP test.
    const page=await browser.newPage();
    page.setDefaultTimeout(5000);
    let stage=0;
    await page.route('**/*',route=>{
      const req=route.request();
      if(req.method()!=='GET'||!req.url().startsWith(urls[1]+'/ui'))return route.abort();
      if((stage===6 || stage===8) && new URL(req.url()).pathname==='/ui/terminals'){
        return route.fulfill({contentType:'application/json',body:views[stage+1]});
      }
      if(stage===5 && new URL(req.url()).pathname==='/ui/terminals'){
        return route.fulfill({contentType:'application/json',body:views[5]});
      }
      if(new URL(req.url()).pathname==='/ui/channels'){
        return route.fulfill({contentType:'application/json',body:views[stage]});
      }
      return route.continue();
    });
    await page.goto(urls[1]+'/ui#channels');
    const card=page.locator('.agent-card');
    for(const state of ['На связи','Пауза','Нет связи','На связи']){
      if(stage)await page.getByRole('button',{name:'Обновить',exact:true}).click();
      await card.getByText(state,{exact:true}).waitFor();
      assert.equal((await card.innerText()).includes('rdp_list_files'),state==='На связи');
      assert.equal(await page.locator('.db-group').count(),0);
      stage++;
    }
    console.log('online / paused / offline / reconnected ok');
    await page.goto(urls[1]+'/ui#channels?terminal=lab');
    await page.getByText('Версия 1.0',{exact:true}).waitFor();
    await page.getByText('Шаги 3 из 3 · запусков 1',{exact:true}).waitFor();
    await page.getByText('Стандартный режим',{exact:true}).waitFor();
    const id=JSON.parse(views[5]).job.request_id;
    stage=5;
    await page.goto(urls[1]+'/ui#stats?scope=terminals&terminal=lab&request_id='+id);
    await page.locator('.agent-history .metrics').waitFor();
    await page.getByText('Неполный результат',{exact:true}).waitFor();
    assert.deepEqual(await page.locator('.metric strong').allTextContents(),['3','1','1','0']);
    const text=await page.locator('main').innerText();
    assert.match(text,/Запусков отчётов по доступным квитанциям — 1/);
    assert.doesNotMatch(text,/severity|private|\.csv|audit_|sha256/i);
    console.log('MCP report after reconnect: three calls, one run');
    stage=6;
    await page.goto(urls[1]+'/ui#channels?terminal=lab');
    await page.locator('.agent-card').getByText(/rdp_screenshot/).waitFor();
    await page.goto(urls[1]+'/ui#log?scope=terminals&terminal=lab');
    const rows=page.locator('.agent-history tbody tr');
    await rows.filter({hasText:'rdp_screenshot'}).waitFor();
    assert.equal(await rows.count(),1);
    assert.equal(await rows.locator('img,canvas,video,button,[download]').count(),0);
    assert.doesNotMatch(await page.locator('main').innerHTML(),/image\/png|iVBORw0KGgo|data:image|hidden-terminal|private/);
    console.log('MCP screenshot: one call, no frame or replay control');
    stage=8;
    await page.goto(urls[1]+'/ui#channels?terminal=lab');
    await page.locator('.agent-card').getByText(/rdp_select_test_item/).first().waitFor();
    await page.goto(urls[1]+'/ui#log?scope=terminals&terminal=lab');
    await rows.filter({hasText:'rdp_fill_test_field'}).first().waitFor();
    assert.equal(await rows.locator('img,canvas,video,button,[download]').count(),0);
    assert.doesNotMatch(await page.locator('main').innerHTML(),/test_form\.|private_sample|TEST-114|second_selected|sample_present|hidden-terminal|image\/png/);
    console.log('Test form: action metadata only');
  }finally{await browser.close()}
})().catch(err=>{console.error(err);process.exitCode=1});
