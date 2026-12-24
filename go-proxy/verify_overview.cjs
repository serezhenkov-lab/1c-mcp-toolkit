// Runs against TestOverviewBrowser's isolated server, without a live 1C database.
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');
(async()=>{
  const browser=await chromium.launch({headless:true,executablePath:process.env.CHROME_EXE});
  try {
    const page=await browser.newPage({viewport:{width:1440,height:950}});
    page.setDefaultTimeout(8000);
    const errors=[];
    page.on('pageerror',err=>errors.push(err.message));
    // Capture the copy action without altering the operator's clipboard.
    await page.addInitScript(()=>Object.defineProperty(navigator,'clipboard',{value:{writeText:async value=>window.copied=value}}));
    await page.goto(process.argv[2]+'/ui');
    const view=page.locator('#view');
    const row=name=>view.getByRole('row').filter({has:page.getByRole('link',{name,exact:true})});
    await row('alpha').waitFor();
    assert.doesNotMatch(await view.innerText(),/hidden-dvc|RDP DVC/);
    assert.equal(await view.getByRole('heading',{name:'Одно имя',exact:true}).count(),2);
    assert.equal(await view.locator('.db-title').count(),7);
    assert.equal(await view.getByText('GUID БСП',{exact:true}).count(),1);
    assert.doesNotMatch(await view.innerText(),/c{64}|d{64}/);
    assert.match(await row('retired').innerText(),/Устарел.*Подключение отключено/s);
    assert.equal(await row('retired').getByRole('button').count(),0);
    assert.equal(await row('retired').getByRole('link').count(),1);
    assert.match(await row('alpha').innerText(),/Разные сборки.*есть формы без версии/);
    assert.match(await row('alpha').innerText(),/Свежих форм · 3/);
    assert.match(await row('lost').innerText(),/Проверьте подключение формы/);
    assert.match(await row('queue').innerText(),/В очереди 1 · до/);
    assert.doesNotMatch(await view.innerText(),/undefined|зависание/i);
    await view.getByRole('button',{name:'Копировать ID'}).first().click();
    assert.equal(await page.evaluate(()=>window.copied),'a'.repeat(64));
    const filter=view.getByLabel('Тип регистрации');
    for(const [type,name] of [['obsolete','retired'],['legacy','legacy'],['other','unknown'],['dynamic','beta']]){
      await filter.selectOption(type);
      await view.locator('tbody tr').first().waitFor();
      await page.waitForFunction(n=>document.querySelectorAll('tbody tr').length===1 && document.querySelector('tbody tr a').textContent===n,name);
    }
    const stamp=await view.locator('small').first().innerText();
    await page.waitForFunction(s=>document.querySelector('#view small').innerText!==s,stamp);
    assert.equal(await filter.inputValue(),'dynamic');
    await row('beta').getByRole('link',{name:'beta'}).click();
    await view.getByRole('link',{name:'К отбору'}).click();
    await filter.waitFor();
    assert.equal(await filter.inputValue(),'dynamic');
    await page.setViewportSize({width:390,height:844});
    assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth),390);
    await view.getByRole('link',{name:'Журнал →'}).click();
    const channel=view.locator('input[name=channel]');
    await channel.waitFor();
    assert.equal(await channel.inputValue(),'beta');
    assert.deepEqual(errors,[]);
  } finally {await browser.close()}
})().catch(e=>{console.error(e);process.exitCode=1});
