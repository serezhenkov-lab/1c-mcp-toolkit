const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');
(async()=>{
 const browser=await chromium.launch({headless:true,executablePath:process.env.CHROME_EXE});
 try{
 const page=await browser.newPage();
 const errors=[];
 page.on('pageerror',e=>errors.push(e.message));
 page.setDefaultTimeout(9000);
 const button=name=>page.getByRole('button',{name,exact:true});
 await page.goto(process.argv[3]+'/ui');
 await page.getByRole('link',{name:'demo',exact:true}).waitFor();
 assert.equal(await page.locator('.channel-actions').count(),0);
 await page.goto(process.argv[2]+'/ui');
 const login=async()=>{
   await page.locator('input[name=password]').fill('demo-password');
   await button('Войти').click();
   await page.getByRole('link',{name:'demo',exact:true}).waitFor();
 };
 await login();
 const row=page.getByRole('row').filter({has:page.getByRole('link',{name:'demo',exact:true})});
 const open=()=>row.getByRole('button',{name:'Сбросить',exact:true}).click();
 const dialog=page.getByRole('dialog');
 await row.getByRole('button',{name:'Удалить',exact:true}).click();
 await button('Удалить канал').waitFor();
 for(const text of ['Тестовая база','demo','Активные формы','В очереди','Ожидают ответа','Прокси удалит канал, его подпись и настройки отладки этого канала'])assert.ok((await dialog.innerText()).includes(text));
 await button('Отмена').click();
 await open();
 await button('Сбросить канал').waitFor();
 const res=await page.request.post(process.argv[2]+'/ui/login',{headers:{Origin:process.argv[2],'Content-Type':'text/plain'},data:'demo-password'});
 assert.equal(res.status(),200);
 await button('Сбросить канал').click();
 await login();
 await open();
 await button('Сбросить канал').evaluate(b=>{b.click();b.click()});
 await dialog.getByText('Действие принято').waitFor();
 await button('Закрыть').click();
 assert.deepEqual(errors,[]);
 }finally{await browser.close()}
})().catch(e=>{console.error(e);process.exitCode=1});
