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
      if(step==='debug'){
        await page.goto(url);
        await page.getByLabel('Пароль монитора').fill('fixture');
        await page.getByRole('button',{name:'Войти'}).click();
        await check('test-a');
        await view.getByRole('link',{name:'test-a'}).click();
        await check('Отладка DVC','Согласована. Проверьте цель через debug_status','Подключён');
        await page.goto(url+'#log?channel=test-a');
        const log=page.locator('#view[data-route="log"]');
        const stop=log.getByRole('link',{name:'debug_measure_stop',exact:true});
        await stop.waitFor();
        const calls=await log.getByRole('link',{name:/^debug_/}).evaluateAll(nodes=>nodes.map(n=>n.href));
        assert.equal(calls.length,13);
        assert.equal(new Set(calls).size,13);
        await stop.click();
        await page.locator('#view[data-route="call"]').getByText('debug_measure_stop',{exact:true}).first().waitFor();
        await check('Виртуальный канал RDP','SSE','ID вызова','Журнал формы');
        assert.doesNotMatch(await view.innerText(),/ID задания|Задание 1С/);
        await page.goto(url+'#log?channel=test-a&tool=debug_measure_stop&outcome=success');
        await log.getByRole('link',{name:'debug_measure_stop',exact:true}).waitFor();
        assert.equal(await log.getByRole('link',{name:/^debug_/}).count(),1);
        await page.goto(url+'#stats?channel=test-a');
        const stats=page.locator('#view[data-route="stats"]');
        await stats.getByText('debug_measure_stop',{exact:true}).first().waitFor();
        assert.deepEqual((await stats.locator('.metrics strong').allTextContents()).slice(0,2),['13','4']);
        assert.deepEqual(errors,[]);
        console.log(step);
        continue;
      }
      if(step.startsWith('control ')){
        const [,name,number,...protocol]=step.split(' ');
        await page.goto(url);
        await page.getByLabel('Пароль монитора').fill('fixture');
        await page.getByRole('button',{name:'Войти'}).click();
        await check('test-a');
        assert.match(await view.innerText(),/Виртуальный канал RDP/);
        await page.goto(url+'#log?channel=test-a');
        await page.locator('#view[data-route="log"]').getByRole('link',{name,exact:true}).first().waitFor();
        assert.equal(await view.locator('tbody tr').count(),Number(number));
        const links=await view.getByRole('link',{name,exact:true}).evaluateAll(nodes=>nodes.map(n=>n.href));
        assert.equal(new Set(links).size,Number(number));
        for(const link of links){
          await page.goto(link);
          await page.locator('#view[data-route="call"]').getByText(name,{exact:true}).first().waitFor();
          await check('Виртуальный канал RDP',protocol.join(' '),'Ответ получен');
        }
        await page.goto(url+'#stats?channel=test-a');
        const stats=page.locator('#view[data-route="stats"]');
        await stats.getByText(name,{exact:true}).first().waitFor();
        assert.equal(await stats.locator('.metrics strong').first().textContent(),number);
        assert.deepEqual(errors,[]);
        console.log(step);
        continue;
      }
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
