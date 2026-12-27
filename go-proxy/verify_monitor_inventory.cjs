// Run against a local startup fixture, or cover all UI states with stub data.
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');
const path=require('node:path');

(async()=>{
  const browser=await chromium.launch({executablePath:process.env.CHROME_EXE,headless:true});
  try{
    const page=await browser.newPage({viewport:{width:1360,height:840}});
    page.setDefaultTimeout(5000);
    const errors=[];
    page.on('pageerror',err=>errors.push(String(err)));
    if(process.argv[2]){
      const debug=process.argv[3]==='file_debug';
      await page.goto(process.argv[2]+'/ui#stats?inventory=1&channel=file-a&tool=debug_continue');
      const box=page.locator('.inventory');
      await box.getByRole('cell',{name:debug?'Опубликован':'Нет в каталоге'}).waitFor();
      assert.deepEqual(await box.locator('tbody tr td').allTextContents(),
        ['debug_continue',debug?'Опубликован':'Нет в каталоге',debug?'0':'—']);
      await box.getByRole('link',{name:'Все инструменты'}).click();
      await box.getByRole('link',{name:'execute_query',exact:true}).waitFor();
      await box.getByRole('link',{name:'get_operation_by_request_id',exact:true}).waitFor();
      assert.equal(await box.locator('tbody tr').count(),debug?38:19);
      assert.deepEqual(errors,[]);
      return;
    }
    const start='2026-12-26T12:00:00Z',end='2026-12-26T13:00:00Z';
    const common={Channel:'test',Project:'demo',Version:'1.2.3',Build:'26.D26.P06',EPF:'',From:start,To:end};
    const tool={Name:'debug_continue',State:'published',Calls:0};
    const intervals=[
      {...common,Mode:'file_debug',Listed:start,Observed:start,Ready:false,Tools:[tool]},
      {...common,Mode:'dvc',From:end,To:null,Listed:null,Observed:null,Ready:null,Tools:[{...tool,State:'absent',Calls:null}]},
      {...common,Channel:'other',Mode:'',Tools:[{...tool,State:'unknown',Calls:null}]}
    ];
    await page.route('**/*',route=>{
      const url=new URL(route.request().url()),p=url.searchParams;
      const asset={'/ui':'index.html','/ui/app.js':'app.js','/ui/app.css':'app.css'}[url.pathname];
      if(asset)return route.fulfill({path:path.join(__dirname,'monitor',asset)});
      if(url.pathname!=='/ui/stats')return route.abort();
      const data={since:start,version:'snapshot',totals:{Count:0,Errors:0,Success:0,Measured:0,Unknown:0,Active:0},
        groups:{channel:{},tool:{},project:{},outcome:{},day:{}}};
      if(p.get('inventory')==='1'){
        const filter=p.get('channel');
        data.inventory={Intervals:intervals.filter(i=>!filter||i.Channel===filter),Partial:true,Truncated:true};
      }
      return route.fulfill({json:data});
    });
    await page.goto('http://127.0.0.1/ui#stats');
    const box=page.locator('.inventory'),entries=box.locator('details');
    await box.getByRole('link',{name:'Показать доступность инструментов'}).click();
    await box.getByRole('heading',{name:'Доступность инструментов'}).waitFor();
    assert.equal(await entries.count(),3);
    assert.match(await box.innerText(),/неполны/);
    assert.match(await box.innerText(),/часть интервалов/);
    await entries.first().locator('summary').click();
    const row=entries.first().locator('tbody tr');
    await row.waitFor();
    assert.deepEqual(await row.locator('td').allTextContents(),[tool.Name,'Опубликован','0']);
    assert.match(await entries.first().innerText(),/Недоступна/);
    await row.getByRole('link').click();
    await entries.nth(1).locator('summary').getByText(/Нет в каталоге/).waitFor();
    assert.equal(await page.getByLabel('Инструмент',{exact:true}).inputValue(),tool.Name);
    assert.match(await entries.nth(2).innerText(),/Неизвестно/);
    await page.setViewportSize({width:390,height:844});
    await entries.nth(1).locator('summary').click();
    await entries.nth(1).locator('tbody tr').waitFor();
    assert.deepEqual(await entries.nth(1).locator('td').allTextContents(),[tool.Name,'Нет в каталоге','—']);
    assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth),390);
    const selectChannel=async channel=>{
      await page.getByLabel('Канал',{exact:true}).fill(channel);
      await page.getByRole('button',{name:'Применить'}).click();
    };
    await selectChannel('other');
    await entries.first().getByRole('cell',{name:'Неизвестно'}).waitFor();
    await box.getByRole('link',{name:'Все инструменты'}).click();
    await entries.first().getByRole('link',{name:tool.Name}).waitFor();
    assert.match(page.url(),/channel=other/);
    await selectChannel('missing');
    await box.getByText(/Нет сведений о каталоге/).waitFor();
    assert.match(page.url(),/inventory=1/);
    await box.getByRole('link',{name:'Скрыть доступность инструментов'}).click();
    await box.getByRole('link',{name:'Показать доступность инструментов'}).waitFor();
    assert.doesNotMatch(page.url(),/inventory=/);
    assert.deepEqual(errors,[]);
    console.log('Inventory UI OK');
  }finally{await browser.close()}
})().catch(err=>{console.error(err);process.exit(1)});
