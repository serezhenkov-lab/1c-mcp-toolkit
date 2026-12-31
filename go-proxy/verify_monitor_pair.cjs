'use strict';
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');
const input=require('node:readline').createInterface({input:process.stdin});
const lines=input[Symbol.asyncIterator]();
(async()=>{
  const [label,wrong,code]=JSON.parse((await lines.next()).value);
  const [url,disabled,off]=process.argv.slice(2);
  assert.match(url,/^http:\/\/127\.0\.0\.1:\d+$/);
  assert.match(disabled,/^http:\/\/127\.0\.0\.1:\d+$/);
  assert.match(off,/^http:\/\/127\.0\.0\.1:\d+$/);
  const browser=await chromium.launch({executablePath:process.env.CHROME_EXE,headless:true});
  try {
    const page=await browser.newPage();
    page.setDefaultTimeout(7000);
    const errors=[];
    page.on('pageerror',()=>errors.push('page error'));
    let stale=true, two=false;
    await page.route('**/*',async r=>{
      const req=r.request();
      if(req.url().startsWith(disabled+'/ui') && req.method()==='GET')return r.continue();
      if(req.url()===url+'/ui/pair'&&req.method()==='POST'){
        const body=req.postDataJSON();
        if(stale&&body.Action==='pair'){
          stale=false;
          return r.continue({postData:JSON.stringify({...body,ID:'expired'})});
        }
        if(two&&body.Action==='list'){
          return r.fulfill({json:{invitations:[],terminals:[{name:'stand',sessions:1,protocol:1,
            details:[{state:'paused',tools:[]}],channels:['alpha','bravo']}]}});
        }
      }
      if(req.url().startsWith(url+'/ui')&&!req.url().includes(code)&&
         (req.method()==='GET'||(req.method()==='POST' && req.url()===url+'/ui/pair')))return r.continue();
      errors.push('unexpected request');return r.abort();
    });
    await page.goto(url+'/ui/');
    const click=name=>page.getByRole('button',{name,exact:true}).click();
    await click('Подключить терминал');
    await page.getByText('Метка '+label,{exact:true}).waitFor();
    await page.getByLabel('Имя терминала').fill('stand');
    await page.getByLabel('Код агента').fill(wrong);
    await click('Подключить');
    await page.getByText(/Приглашение истекло/).waitFor();
    await page.getByLabel('Код агента').fill(wrong);
    await click('Подключить');
    await page.getByText(/Неверный код/).waitFor();
    assert.equal(await page.getByLabel('Код агента').inputValue(),'');
    await page.getByLabel('Код агента').fill(code);
    await click('Подключить');
    await page.getByText(/Привязка сохранена/).waitFor();
    await page.getByText('Нет подтверждённых каналов 1С').waitFor();
    // Keep this very pair until Go checks the agent without any 1C channel.
    process.stdout.write('paired\n');
    assert.equal((await lines.next()).value,'checked');
    two=true;
    await click('Обновить список');
    for(const name of ['alpha','bravo'])await page.locator('dialog').getByRole('link',{name,exact:true}).waitFor();
    assert.equal(await page.locator('dialog a').count(),2);
    two=false;
    await click('Обновить список');
    await page.getByText('Нет подтверждённых каналов 1С').waitFor();
    await click('Отозвать доверие');
    await click('Отмена');
    await click('Отозвать доверие');
    await click('Подтверждаю отзыв');
    await page.getByText('Доверие отозвано.').waitFor();
    const state=await page.evaluate(()=>JSON.stringify([location.href,history.state,localStorage,sessionStorage]));
    assert(!state.includes(code)&&!state.includes('owner'));
    await click('Закрыть');
    await page.goto(disabled+'/ui/');
    await page.getByRole('heading',{name:'Каналы',exact:true}).waitFor();
    assert.equal(await page.getByRole('button',{name:'Подключить терминал'}).count(),0);
    const offline=await browser.newPage();
    await assert.rejects(offline.goto(off+'/ui/',{timeout:6000}),/ERR_CONNECTION_REFUSED/);
    assert.deepEqual(errors,[]);
  } finally {await browser.close()}
})().catch(e=>{console.error(e.message);process.exitCode=1}).finally(()=>input.close());
