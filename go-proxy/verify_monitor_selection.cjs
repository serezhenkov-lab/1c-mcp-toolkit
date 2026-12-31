'use strict';
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');

(async()=>{
  const [url,mode]=process.argv.slice(2);
  assert.match(url,/^http:\/\/127\.0\.0\.1:\d+$/);
  assert.ok(['legacy','project'].includes(mode));
  const browser=await chromium.launch({executablePath:process.env.CHROME_EXE,headless:true});
  try {
    const page=await browser.newPage();
    page.setDefaultTimeout(7000);
    const errors=[];
    let upgrades=0;
    const actions=[];
    page.on('pageerror',()=>errors.push('page error'));
    await page.route('**/*',async r=>{
      const req=r.request();
      if(req.url().startsWith(url+'/ui')&&req.method()==='GET')return r.continue();
      if(req.url()===url+'/ui/pair'&&req.method()==='POST'){
        const body=req.postDataJSON();
        actions.push(body.Action);
        if(body.Action==='project'||body.Action==='forget_project'){
          errors.push('unexpected project request');return r.abort();
        }
        if(mode==='project'&&body.Action==='list'&&actions.length===3){
          // Old responses must not bring back the picker or expose a previous project.
          return r.fulfill({json:{invitations:[],terminals:[{name:'lab',legacy:false,protocol:1,
            sessions:1,details:[{state:'online',tools:['list_1c']}],channels:['test-a'],
            can_select:true,project:'harness-stale',delegated:true}]}});
        }
        if(body.Action==='upgrade'&&++upgrades===1){
          return r.continue({postData:JSON.stringify({...body,ID:'stale'})});
        }
        return r.continue();
      }
      errors.push('unexpected request');return r.abort();
    });
    const click=name=>page.getByRole('button',{name,exact:true}).click();
    await page.goto(url+'/ui/');
    await click('Подключить терминал');
    if(mode==='legacy'){
      await click('Перейти на полный набор');
      await click('Отмена');
      await click('Перейти на полный набор');
      assert.equal(upgrades,0);
      await click('Подтверждаю переход');
      await page.getByText(/Управление не разрешено/).waitFor();
      await click('Подтверждаю переход');
      await page.getByText(/Согласие на ПК сохранено/).waitFor();
      assert.equal(upgrades,2);
      assert.equal(await page.getByRole('button',{name:'Перейти на полный набор'}).count(),0);
    }else{
      const dialog=page.locator('dialog.pair-dialog');
      const checkTerminal=async()=>{
        await dialog.getByRole('heading',{name:'lab',exact:true}).waitFor();
        await dialog.locator('.agent-session .badge.online').waitFor();
        await dialog.getByRole('button',{name:'Отозвать доверие'}).waitFor();
        assert.equal(await dialog.locator('input').count(),0);
        assert.doesNotMatch(await dialog.textContent(),/Выбрать базу|Выбрать файл|Выбран проект|Снять выбор|Откройте мастер|Выберите метку/);
      };
      await checkTerminal();
      await click('Обновить список');
      await dialog.getByRole('link',{name:'test-a',exact:true}).waitFor();
      await checkTerminal();
      assert.deepEqual(actions,['open','list','list']);
      assert.equal(await page.evaluate(()=>/harness-stale|sample-secret|HarnessTest/.test(JSON.stringify([
        document.body.textContent,location.href,history.state,localStorage,sessionStorage]))),false);
    }
    await click('Закрыть');
    assert.deepEqual(errors,[]);
  }finally{await browser.close();}
})().catch(err=>{console.error(err);process.exitCode=1;});
