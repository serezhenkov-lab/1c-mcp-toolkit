// Standalone with synthetic responses, or pass TestDailyRetentionAndBrowser's isolated
// Go monitor (1,000 calls on p1/a, including 200 retained execute_query cards).
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');
const path=require('node:path');

function fixture(page) {
  const since='2026-12-25T12:00:00Z',from='2026-12-25T00:00:00Z',to='2026-12-27T00:00:00Z';
  let version='initial';
  const mock={invalidate:()=>{version='new'}};
  const calls=Array.from({length:26},(_,i)=>({
    ID:'id-'+i,Tool:'execute_query',Outcome:'success',Start:since,Times:{started:since},
    Info:{project:'p1',connection:'file'},Channel:'a',Duration:100
  }));
  const totals=Count=>({Count,Success:Count,Errors:0,Active:0,Unknown:0,Measured:Count,Average:Count?100:null,Rate:Count?0:null});
  mock.ready=page.route('**/*',route=>{
    const u=new URL(route.request().url()),p=u.searchParams;
    const asset={'/ui':'index.html','/ui/app.js':'app.js','/ui/app.css':'app.css'}[u.pathname];
    if(asset)return route.fulfill({path:path.join(__dirname,'monitor',asset)});
    if(!['/ui/stats','/ui/log','/ui/call'].includes(u.pathname))return route.abort();
    if(p.get('version') && p.get('version')!==version)return route.fulfill({status:409});
    if(p.get('channel')==='hidden')return route.fulfill({status:404});
    if(u.pathname==='/ui/call')return route.fulfill({json:{call:calls[0],related:[]}});
    const daily=p.get('daily')==='1';
    const data={since,version,partial:false};
    if(daily)Object.assign(data,{daily:true,from:p.get('from')||from,to:p.get('to')||to,
      incomplete_day:true,partial:true,reason:version==='new'?'late_unmatched':'late_ambiguous',gap:since});
    if(daily && p.get('operation'))return route.fulfill({status:400});
    if(daily && Date.parse(data.from)>Date.parse(since))Object.assign(data,{reason:'',partial:false});
    if(u.pathname==='/ui/log'){
      const start=25*Number(p.get('page')||0);
      return route.fulfill({json:{...data,count:26,calls:calls.slice(start,start+25),size:25}});
    }
    const groups={tool:{},project:{},channel:{},day:{},outcome:{}};
    if(!daily)return route.fulfill({json:{...data,groups,totals:totals(26)}});
    const empty=p.get('project')==='empty';
    const t=empty?totals(0):{...totals(100),Success:75,Errors:25,Rate:.25,Average:200};
    const saved_groups={};
    if(!empty){
      for(const [key,value] of Object.entries({tool:'execute_query',project:'p1',channel:'a',mode:'file_debug',proxy:'0.2.0',build:'26.D26.P06',epf:'~'})){
        groups[key]={[value]:t};
        saved_groups[key]={[value]:26};
      }
      groups.day={'2026-12-25':totals(20),'2026-12-26':totals(80)};
      saved_groups.day={'2026-12-26':26};
    }
    return route.fulfill({json:{...data,groups,totals:t,saved:empty?0:26,saved_groups}});
  });
  return mock;
}

(async()=>{
  const browser=await chromium.launch({executablePath:process.env.CHROME_EXE,headless:true});
  try{
    const base=process.argv[2]||'http://127.0.0.1';
    assert.match(base,/^http:\/\/127\.0\.0\.1(:\d+)?$/);
    const page=await browser.newPage({viewport:{width:1360,height:850},timezoneId:'Asia/Tokyo'});
    page.setDefaultTimeout(6000);
    const errors=[];
    page.on('pageerror',e=>errors.push(String(e)));
    const mock=process.argv[2]?null:fixture(page);
    if(mock)await mock.ready;
    const count=mock?100:1000,saved=mock?26:200;
    const view=page.locator('#view');
    const link=name=>view.getByRole('link',{name,exact:true});
    const click=name=>link(name).click();
    const field=name=>view.locator('[name='+name+']');
    const params=()=>new URLSearchParams(new URL(page.url()).hash.split('?')[1]);
    const mode=async name=>view.locator('.report-modes [aria-current]').filter({hasText:name}).waitFor();
    const journal='По журналу',long='За длительный период';
    await page.goto(base+'/ui#stats');
    await mode(journal);
    assert.equal(await view.locator('.heading .count').innerText(),String(saved));
    await click(long);
    await mode(long);
    assert.equal(await view.locator('.heading .count').innerText(),String(count));
    assert.equal(await view.locator('.inventory').count(),0);
    const version=params().get('version');
    assert.ok(version);
    assert.equal(await field('from').getAttribute('type'),'date');
    const groupCard=link('execute_query · карточек в журнале '+saved);
    await groupCard.click();
    await view.getByRole('heading',{name:'Журнал команд'}).waitFor();
    assert.equal(params().get('daily'),'1');
    assert.equal(params().get('tool'),'execute_query');
    assert.equal(params().get('version'),version);
    assert.equal(await view.locator('.heading .count').innerText(),String(saved));
    if(mock)assert.match(await view.locator('.daily-coverage').innerText(),/однозначно/);
    await click('Далее →');
    await view.getByText(/страница 2$/).waitFor();
    assert.equal(params().get('version'),version);
    await click('← Назад');
    await view.getByText(/страница 1$/).waitFor();
    const logUrl=page.url();
    await link('execute_query').first().click();
    await view.getByRole('heading',{name:'Ход команды · UTC'}).waitFor();
    await view.getByRole('button',{name:'← Назад'}).click();
    await view.getByRole('heading',{name:'Журнал команд'}).waitFor();
    assert.equal(page.url(),logUrl);
    await click('← К суточным итогам');
    await mode(long);
    assert.equal(params().get('tool'),'execute_query');
    await click(journal);
    await mode(journal);
    assert.equal(await view.locator('.heading .count').innerText(),String(saved));
    assert.equal(params().has('daily'),false);
    assert.equal(await field('from').getAttribute('type'),'datetime-local');
    if(!mock){
      assert.deepEqual(errors,[]);
      console.log('Daily UI with live monitor OK');
      return;
    }
    await page.goto(base+'/ui#stats?from=2026-12-25T16:30:00Z&to=2026-12-26T09:00:00Z&inventory=1&diagnostics=1');
    await view.getByText(/до полных дней/).waitFor();
    await click(long);
    await mode(long);
    assert.equal(params().get('from'),'2026-12-25T00:00:00.000Z');
    assert.equal(params().get('to'),'2026-12-27T00:00:00.000Z');
    assert.ok(!params().has('diagnostics') && !params().has('inventory'));
    assert.match(await view.locator('.daily-coverage').innerText(),/Текущий день ещё не завершён/);
    assert.match(await view.locator('.daily-coverage').innerText(),/однозначно/);
    assert.match(await view.locator('.metrics').innerText(),/25 %/);
    assert.match(await view.locator('.metrics').innerText(),/200 мс/);
    assert.equal(await link('2026-12-25 · карточек в журнале 0').count(),0);
    const drill=await link('2026-12-26 · карточек в журнале 26').getAttribute('href');
    assert.match(decodeURIComponent(drill),/from=2026-12-26T00:00:00.000Z/);
    assert.match(decodeURIComponent(drill),/to=2026-12-27T00:00:00.000Z/);
    await field('to').fill('2026-12-25');
    const apply=view.getByRole('button',{name:'Применить'});
    await apply.click();
    assert.equal(await field('to').evaluate(el=>el.validity.customError),true);
    await field('to').fill('2026-12-27');
    const input={project:'p1',channel:'a',tool:'execute_query',epf:'~',proxy:'0.2.0',build:'26.D26.P06'};
    for(const [k,v] of Object.entries(input))await field(k).fill(v);
    await field('mode').selectOption('file_debug');
    await field('outcome').selectOption('success');
    await apply.click();
    await page.waitForURL(/mode=file_debug.*version=initial/);
    for(const [k,v] of Object.entries({...input,mode:'file_debug',outcome:'success',daily:'1',to:'2026-12-27T00:00:00Z'}))assert.equal(params().get(k),v);
    await page.setViewportSize({width:390,height:844});
    assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth),390);
    mock.invalidate();
    await groupCard.click();
    await view.getByText(/Выборка изменилась/).waitFor();
    await view.getByRole('button',{name:'Обновить'}).click();
    await view.getByRole('heading',{name:'Журнал команд'}).waitFor();
    assert.equal(params().get('version'),'new');
    assert.match(await view.locator('.daily-coverage').innerText(),/не найдена связь с вызовом/);
    assert.equal(params().get('daily'),'1');
    assert.equal(params().get('mode'),'file_debug');
    await click('← К суточным итогам');
    await mode(long);
    await field('project').fill('empty');
    await apply.click();
    await view.getByText(/Карточек в журнале не осталось/).waitFor();
    assert.match(await view.locator('.metrics').innerText(),/Нет данных/);
    assert.doesNotMatch(await view.innerText(),/undefined|NaN|Infinity/);
    await click('Сбросить');
    await page.waitForURL(/#stats\?daily=1&version=new$/);
    await field('channel').fill('hidden');
    await apply.click();
    await view.getByText(/Запись недоступна/).waitFor();
    assert.equal(await view.locator('.metrics').count(),0);
    await page.goto(base+'/ui#stats?daily=1&operation=invalid');
    await click('Сбросить отборы');
    await mode(long);
    await click('2026-12-26');
    await page.waitForURL(/from=2026-12-26.*to=2026-12-27/);
    await view.locator('.daily-coverage').filter({hasText:'с 2026-12-26'}).waitFor();
    assert.equal(await view.locator('.daily-coverage .warn').count(),0);
    assert.deepEqual(errors,[]);
    console.log('Daily UI fixtures OK');
  }finally{await browser.close()}
})().catch(err=>{console.error(err);process.exit(1)});
