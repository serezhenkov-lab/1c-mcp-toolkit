// TestReadinessBrowser starts three disposable, password-protected Go monitors.
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');

async function checkDiagnostics(page,view,limited) {
  const stats=async(button)=>{
    const response=page.waitForResponse(r=>new URL(r.url()).pathname==='/ui/stats');
    await button.click();
    const result=await response;
    assert.equal(result.status(),200);
    return result.json();
  };
  const show=view.getByRole('link',{name:'Показать диагностику инструментов'});
  const hide=view.getByRole('link',{name:'Скрыть диагностику'});
  const heading=view.getByRole('heading',{name:'Диагностика инструментов',exact:true});
  const toolRow=(tool,column)=>view.locator('tbody tr').filter({hasText:tool}).filter({has:page.locator('td[data-title="'+column+'"]')});
  const values=async row=>(await row.locator('td').allTextContents()).slice(1).map(Number);
  const base=await stats(view.getByRole('link',{name:'Статистика →'}));
  assert.equal(base.diagnostics,undefined);
  assert.equal(base.totals.Count,5);
  const filtered=await stats(show);
  await heading.waitFor();
  assert.match(page.url(),/channel=http/);
  assert.equal(filtered.diagnostics.Count,5);
  assert.equal(filtered.diagnostics.Truncated,false);
  assert.doesNotMatch(JSON.stringify(filtered),/get_metadata|private-data/);
  assert.deepEqual(await values(toolRow('execute_code_operation','Успех MCP')),[1,1,0,0,1,1,1,1]);
  assert.deepEqual(await values(toolRow('get_operation','Успех MCP')),[3,3,3,0,0,0,0,0]);
  assert.deepEqual(await values(toolRow('execute_query','Успех MCP')),[1,1,0,1,0,0,0,0]);
  assert.deepEqual(await values(toolRow('execute_code_operation','Успех')),[1,0,0,0,0,0]);
  assert.equal(await toolRow('get_operation','Успех').count(),0);
  const times=toolRow('execute_code_operation','Вызов MCP');
  for(const [k,v] of [['Вызов MCP',13],['До выдачи',5],['Выдача до ответа',42],['По данным 1С',11]]){
    const text=await times.locator('td[data-title="'+k+'"]').innerText();
    assert.ok(text.includes(v+' мс / '+v+' мс') && text.includes('Замеров 1'),text);
  }
  await view.getByLabel('Инструмент',{exact:true}).fill('execute_code_operation');
  const one=await stats(view.getByRole('button',{name:'Применить'}));
  assert.equal(one.diagnostics.Count,1);
  await view.getByText(/В выборке 1 из 1\b/).waitFor();
  await toolRow('execute_code_operation','Успех MCP').getByRole('link').click();
  await view.getByText(/Сохранён только итог/).waitFor();
  assert.match(page.url(),/channel=http/);
  assert.match(page.url(),/tool=execute_code_operation/);
  assert.doesNotMatch(page.url(),/diagnostics=/);
  await stats(page.locator('nav').getByRole('link',{name:'Статистика'}));
  const all=await stats(show);
  await heading.waitFor();
  if(limited){
    assert.doesNotMatch(JSON.stringify(all),/get_metadata|files|private-data/);
    assert.doesNotMatch(await view.innerText(),/get_metadata|files|private-data/);
    assert.equal(all.totals.Count,5);
    assert.equal(all.diagnostics.Count,5);
    assert.equal(all.diagnostics.Truncated,false);
  }else{
    assert.match(await view.innerText(),/Последние 500 из 505\b/);
    assert.equal(all.diagnostics.Truncated,true);
    assert.equal(all.diagnostics.Tools.get_metadata.Calls,495);
  }
  assert.equal((await stats(hide)).diagnostics,undefined);
  await heading.waitFor({state:'detached'});
}

(async()=>{
  assert.equal(process.argv.length,5);
  const browser=await chromium.launch({headless:true,executablePath:process.env.CHROME_EXE});
  try {
    for(const [i,url] of process.argv.slice(2).entries()){
      const page=await browser.newPage({viewport:{width:i?410:1360,height:850}});
      page.setDefaultTimeout(6000);
      const errors=[];
      page.on('pageerror',err=>errors.push(String(err)));
      const view=page.locator('#view');
      await page.goto(url+'/ui');
      await page.getByLabel('Пароль монитора').fill('fixture');
      await page.getByRole('button',{name:'Войти'}).click();
      await view.getByText('Каналы',{exact:true}).waitFor();
      const text=await view.innerText();
      assert.match(text,/Форма · Свежий сигнал/);
      assert.match(text,/Транспорт · Свежий сигнал/);
      assert.doesNotMatch(text,/undefined|NaN|private-data/);
      if(i===1){
        assert.doesNotMatch(text,/Основной журнал|Журнал RDP|резерва для завершения/);
      } else {
        assert.match(text,/Основной журнал/);
        assert.match(text,/Журнал RDP/);
        assert.match(text,/Показания устарели/);
        if(i===2){
          assert.match(text,/Замер недоступен/);
          assert.match(text,/Не удалось получить показания/);
          assert.doesNotMatch(text,/Недостаточно резерва для завершения/);
        }else assert.match(text,/Недостаточно резерва для завершения/);
      }
      await view.getByRole('row').filter({hasText:'execute_code_operation'}).getByRole('link',{name:'Журнал →'}).click();
      await view.getByText(/Сохранён только итог/).waitFor();
      await view.getByText('Исход неизвестен · сверка проведена').waitFor();
      await view.getByText('Квитанция не подтверждена').waitFor();
      await view.getByText('Успешно · Срок хранения истёк').waitFor();
      const log=page.url();
      assert.match(log,/channel=http/);
      await view.getByRole('link',{name:'execute_code_operation'}).click();
      await view.getByText('Исполнение и доставка').waitFor();
      assert.match(await view.innerText(),/Превышен лимит хранения результата/);
      assert.match(await view.innerText(),/Полный ответ\s+Недоступен/);
      await view.getByRole('button',{name:'← Назад'}).click();
      await view.getByRole('link',{name:'execute_code_operation'}).waitFor();
      assert.equal(page.url(),log);
      await checkDiagnostics(page,view,i===1);
      assert.deepEqual(errors,[]);
      await page.close();
    }
  }finally{await browser.close()}
})().catch(err=>{console.error(err);process.exit(1)});
