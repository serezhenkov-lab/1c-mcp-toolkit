// For the disposable loopback stand in management_stand.py only.
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');
(async()=>{
 const browser=await chromium.launch({headless:true,executablePath:process.env.CHROME_EXE});
 try {
 const page=await browser.newPage({viewport:{width:1500,height:960}});
 const url='http://127.0.0.1:'+Number(process.argv[2]);
 const reset=process.argv[3]==='reset';
 const name=reset?'alpha':'unused';
 await page.goto(url+'/ui');
 await page.locator('input[name=password]').fill(process.env.STAND_PASSWORD);
 await page.getByRole('button',{name:'Войти'}).click();
 const row=page.getByRole('row').filter({has:page.getByRole('link',{name,exact:true})});
 const verb=reset?'Сбросить':'Удалить';
 const dialog=page.getByRole('dialog');
 page.setDefaultTimeout(12000);
 await row.getByRole('button',{name:verb,exact:true}).click();
 await dialog.getByRole('button',{name:verb+' канал'}).click();
 await dialog.getByRole('button',{name:'Закрыть'}).waitFor();
 const result=await dialog.innerText();
 assert.ok(result.includes(reset?'Канал сброшен':'Канал удалён'),result);
 await dialog.getByRole('button',{name:'Закрыть'}).click();
 if(!reset)await row.waitFor({state:'detached'});
 await page.getByRole('link',{name:'beta',exact:true}).waitFor();
 console.log(process.argv[3],'OK');
 }finally{await browser.close()}
})().catch(e=>{console.error(e);process.exitCode=1});
