// TestMonitorReconcileBrowser supplies an offline DVC fixture on localhost.
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');
(async()=>{
  const browser=await chromium.launch({headless:true,executablePath:process.env.CHROME_EXE});
  try{
    const page=await browser.newPage();
    page.setDefaultTimeout(7000);
    const errors=[];
    page.on('pageerror',error=>errors.push(String(error)));
    await page.goto(process.argv[2]+'/ui');
    await page.getByLabel('Пароль монитора').fill('fixture');
    await page.getByRole('button',{name:'Войти'}).click();
    const action=page.locator('#view').getByRole('button',{name:'Подтвердить сверку'});
    if(process.argv[4]==='restored'){
      await page.getByRole('link',{name:'execute_code_operation'}).click();
      await page.getByText('Исполнение и доставка').waitFor();
      const card=await page.locator('#view').innerText();
      assert.ok(card.includes(process.argv[3]));
      assert.match(card,/Исход неизвестен · сверка проведена/);
      assert.doesNotMatch(card,/Проверьте выполнение в 1С|private-|reconciled_unknown/);
      assert.deepEqual(errors,[]);
      return;
    }
    await action.waitFor();
    await page.getByLabel('Тип регистрации').selectOption('configured');
    await action.waitFor({state:'detached'});
    await page.getByRole('link',{name:'Показать каналы RDP, ожидающие сверки'}).click();
    await action.waitFor();
    assert.equal(await page.getByRole('button',{name:'Сбросить'}).count(),0);
    const dialog=page.getByRole('dialog');
    const confirm=dialog.getByRole('button',{name:'Подтвердить сверку'});
    await action.click();
    await confirm.waitFor();
    assert.ok((await dialog.innerText()).includes(process.argv[3]));
    assert.match(await dialog.innerText(),/Исход останется неизвестным/);
    assert.doesNotMatch(await dialog.innerText(),/private-/);
    assert.ok(await confirm.isDisabled());
    await dialog.getByRole('button',{name:'Отмена'}).click();
    await action.click();
    const checks=dialog.getByRole('checkbox');
    for(let i=0;i<3;i++){
      assert.ok(await confirm.isDisabled());
      await checks.nth(i).check();
    }
    await confirm.click();
    await dialog.getByText('Сверка подтверждена').waitFor();
    assert.match(await dialog.innerText(),/прежнюю форму Toolkit с тем же профилем и именем канала/);
    assert.match(await dialog.innerText(),/ПК и терминале используйте согласованный комплект/);
    await dialog.getByRole('button',{name:'Закрыть'}).click();
    await action.waitFor({state:'detached'});
    await page.locator('#view').getByText('Проверьте подключение RDP и форму 1С').waitFor();
    assert.deepEqual(errors,[]);
  }finally{await browser.close()}
})().catch(err=>{console.error(err);process.exit(1)});
