const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');
(async()=>{
  const browser=await chromium.launch({executablePath:process.env.CHROME_EXE,headless:true});
  try {
    const page=await browser.newPage({viewport:{width:1360,height:840}});
    page.setDefaultTimeout(6000);
    const errors=[];
    page.on('pageerror',e=>errors.push(e.message));
    const button=name=>page.getByRole('button',{name,exact:true}).last();
    await page.goto(process.argv[2]+'/ui');
    await page.getByRole('link',{name:'test-a',exact:true}).click();
    await page.getByText(/Возможен переход на идентификатор БСП/).waitFor();
    await button('Сбросить с перепривязкой').click();
    await button('Отмена').click();
    await button('Сбросить с перепривязкой').click();
    assert(await button('Подтвердить попытку').isDisabled());
    await page.locator('dialog input').check();
    await button('Подтвердить попытку').click();
    await page.locator('dialog').getByText('Ожидается подтверждение из формы 1С').waitFor();
    await button('Закрыть').click();
    await button('Отменить перепривязку').click();
    await button('Снять резерв').click();
    await page.getByText('Перепривязка отменена').waitFor();
    assert.deepEqual(errors,[]);
  } finally {await browser.close()}
})().catch(e=>{console.error(e);process.exitCode=1});
