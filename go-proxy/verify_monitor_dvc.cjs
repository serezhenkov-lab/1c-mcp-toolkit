// Started by TestDVCMonitorLifecycle. Each input line marks a completed
// transition on the real Go server. No synthetic browser responses.
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');
const readline=require('node:readline');
(async()=>{
  const browser=await chromium.launch({executablePath:process.env.CHROME_EXE,headless:true});
  try {
    const page=await browser.newPage({viewport:{width:1360,height:840}});
    page.setDefaultTimeout(6000);
    const errors=[];
    page.on('pageerror',err=>errors.push(String(err)));
    const view=page.locator('#view');
    const list=await browser.newPage({viewport:{width:1360,height:840}});
    list.setDefaultTimeout(6000);
    const check=async (...expected)=>{
      for(const value of expected)await view.getByText(value,{exact:true}).first().waitFor();
      assert.doesNotMatch(await view.innerText(),/private-|dvc:|undefined/);
      assert.deepEqual(errors,[]);
    };
    const url=process.argv[2]+'/ui';
    let card;
    for await(const step of readline.createInterface({input:process.stdin})){
      if(step==='idle' && !card){
        await page.goto(url);
        await page.getByLabel('Пароль монитора').fill('fixture');
        await page.getByRole('button',{name:'Войти'}).click();
        await check('test-a','На связи','Выдача доступна','files','http');
        // Use the same signed-in tab's session for both views.
        const token=await page.evaluate(()=>sessionStorage.monitorToken);
        await list.addInitScript(value=>sessionStorage.monitorToken=value,token);
        await list.goto(url);
        await list.getByRole('link',{name:'test-a'}).waitFor();
        assert.match(await view.innerText(),/Файлы · RDP/);
        assert.match(await view.innerText(),/· HTTP/);
        await view.getByRole('link',{name:'test-a'}).click();
        await check('RDP DVC · v1','Действий не требуется');
        await page.setViewportSize({width:390,height:844});
        assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth),390);
        await page.setViewportSize({width:1360,height:840});
      }else if(step==='awaiting_approval'){
        await view.getByRole('button',{name:'Обновить'}).click();
        await check('Канал занят','Выдача приостановлена','Проверьте запрос подтверждения в 1С');
        await view.getByRole('link',{name:'execute_code_operation'}).click();
        await check('Канал сейчас','Виртуальный канал RDP','Streamable HTTP','Ожидание подтверждения в 1С');
        card=page.url();
      }else{
        await view.getByRole('button',{name:'Обновить'}).click();
        if(step==='running')await check('Исполнение в 1С','Дождитесь результата');
        if(step==='offline')await check('Нет связи','Нужна сверка результата','Доставка не подтверждена','Ожидается сверка результата');
        if(step==='syncing')await check('Сверка состояния','Дождитесь проверки канала');
        if(step==='idle'){
          await check('На связи','Выдача доступна','Ответ получен','Операция · Успешно');
          assert.doesNotMatch(await view.innerText(),/Ожидается сверка результата/);
          await page.getByRole('link',{name:'Журнал команд'}).click();
          await check('execute_code_operation','Виртуальный канал RDP');
          assert.equal(await view.locator('tbody tr').count(),1);
          await view.getByRole('link',{name:'execute_code_operation'}).click();
          await check('Ответ получен');
        }
        assert.equal(page.url(),card);
      }
      await list.getByRole('button',{name:'Обновить'}).click();
      const row=list.getByRole('row').filter({hasText:'test-a'});
      const expected={idle:'Выдача доступна',offline:'Нет связи',syncing:'Сверка состояния',
        awaiting_approval:'Проверьте запрос подтверждения в 1С',running:'Дождитесь результата'};
      await row.getByText(expected[step],{exact:true}).waitFor();
      assert.match(await row.innerText(),/Виртуальный канал RDP/);
      assert.doesNotMatch(await list.locator('#view').innerText(),/private-route/);
      console.log(step);
    }
  }finally{await browser.close()}
})().catch(err=>{console.error(err);process.exit(1)});
