// Run with Node 20+, Playwright and a built Windows proxy. Only uses disposable
// routes and synthetic poll/heartbeat records. No 1C jobs are submitted.
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const assert=require('node:assert/strict');
const fs=require('node:fs');
const os=require('node:os');
const path=require('node:path');
const net=require('node:net');
const {randomUUID}=require('node:crypto');
const {spawn}=require('node:child_process');
const {setTimeout:wait}=require('node:timers/promises');
const proxy=path.resolve(process.argv[2]);
const db='a'.repeat(64), form=randomUUID(), other=randomUUID();
async function until(fn,timeout=12000){
  const limit=Date.now()+timeout;
  do {if(await fn())return;await wait(150)}while(Date.now()<limit);
  throw Error('Condition timed out: '+fn);
}
async function stand(browser,auto,channels,test){
  const server=net.createServer();
  await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));
  const port=server.address().port;
  await new Promise(resolve=>server.close(resolve));
  const root=fs.mkdtempSync(path.join(os.tmpdir(),'monitor-'));
  const config=path.join(root,'config.json');
  const raw=JSON.stringify({port,auto_register:auto,channels:['file'],monitor:{enabled:true,channels},mcp_discovery_channels:['*']});
  fs.writeFileSync(config,raw);
  const proc=spawn(proxy,['-config',config,'-exchange',path.join(root,'exchange'),'-http-channel','100','-journal-copy',path.join(root,'journal','operations.sqlite3')],{cwd:root,windowsHide:true,env:{...process.env,LOCALAPPDATA:root}});
  const url='http://127.0.0.1:'+port;
  const page=await browser.newPage({viewport:{width:1360,height:840}});
  const errors=[];
  page.on('pageerror',e=>errors.push(String(e)));
  const text=()=>page.locator('#view').innerText();
  const api=async endpoint=>(await fetch(url+'/ui/'+endpoint)).json();
  const poll=async(name,id,attempt,report,disconnect=false)=>{
    const headers={'X-Toolkit-Instance':id,'X-Toolkit-Attempt':attempt,'X-Toolkit-Database':db};
    if(report)headers['X-Toolkit-Connection']=Buffer.from(JSON.stringify(report)).toString('base64');
    const res=await fetch(url+'/1c/'+(disconnect?'disconnect':'poll')+'?channel='+name,{headers,method:disconnect?'POST':'GET'});
    assert.equal(res.status,204);
  };
  try {
    await until(async()=>{if(proc.exitCode!=null)throw Error('proxy exited');try{return (await fetch(url+'/ui/settings')).ok}catch{return false}});
    await page.goto(url+'/ui');
    await page.waitForSelector('.policy');
    await test({page,api,poll,text,root});
    assert.equal(fs.readFileSync(config,'utf8'),raw);
    assert.deepEqual(errors,[]);
  } finally {
    await page.close();
    if(proc.exitCode==null)proc.kill();
  }
}
async function check({page,api,poll,text,root}){
  const a=randomUUID(),b=randomUUID(),c=randomUUID();
  const modern={version:1,build:'26.D20.U19',enabled:false,capabilities:['connection_diagnostics','registration']};
  await poll('100',form,a,modern);
  await poll('100',other,c,{version:2,build:'26.D20.T41',enabled:false});
  const dir=path.join(root,'exchange','file','presence');
  await until(()=>fs.existsSync(path.join(dir,'probe.json')));
  const probe=JSON.parse(fs.readFileSync(path.join(dir,'probe.json')));
  const instance=randomUUID(),stamp=Date.now()+62135596800000;
  fs.writeFileSync(path.join(dir,instance+'.json'),JSON.stringify({
    instance,version:1,seq:1,state:'idle',session:probe.session,channel:'file',probe:probe.id,build:'26.D20.U19',
    capabilities:['presence','clock_probe'],clock:{id:probe.clock_id,session:probe.session,client:stamp-30000,server:stamp+90000}
  }));
  await until(async()=>(await text()).includes('Несколько форм'));
  await page.getByRole('link',{name:'100',exact:true}).click();
  await page.waitForSelector('text=Экземпляры обработки');
  assert.match(await text(),/Совместимо/);
  assert.match(await text(),/Протокол не поддерживается/);
  assert.match(await text(),/Постоянный канал остаётся/);
  await page.locator('a[href="#channels"]').first().click();
  await page.getByRole('link',{name:'file',exact:true}).click();
  await page.waitForSelector('text=Экземпляры обработки');
  assert.match(await text(),/Возможности не заявлены/);
  assert.equal(await page.locator('.skew').count(),2);
  await page.setViewportSize({width:390,height:844});
  assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth),390);
  await page.setViewportSize({width:1360,height:840});
  await poll('100',form,a,null,true);
  await poll('101',form,b);
  await page.locator('nav a[href="#channels"]').click();
  await page.getByRole('link',{name:'101',exact:true}).click();
  await page.waitForSelector('text=Экземпляры обработки');
  assert.match(await text(),/Нет данных о версии протокола/);
  assert.match(await text(),/временный канал исчезнет/);
  await page.locator('a[href^="#log?channel=101"]').click();
  await page.waitForSelector('input[name=channel]');
  assert.equal(await page.locator('input[name=channel]').inputValue(),'101');
  await page.locator('nav a[href="#channels"]').click();
  await page.waitForSelector('text=каналов 2');
  await poll('100',form,randomUUID(),modern);
  await until(async()=>(await text()).includes('Несколько форм'));
  assert.equal((await api('settings')).visible_count,3);
  console.log('switch, duplicate, group, file, compatibility, journal and mobile passed');
  // Simulate a lost disconnect: 101 must disappear on its own.
  await until(async()=>!(await text()).includes('101\nВременный') && !(await page.getByRole('link',{name:'101',exact:true}).count()),75000);
  await page.locator('nav a[href="#settings"]').click();
  await page.waitForSelector('text=Каналов в обзоре');
  assert.equal((await api('settings')).visible_count,2);
  assert.match(await text(),/Включена/);
  console.log('expiry and settings passed');
}
(async()=>{
  const browser=await chromium.launch({executablePath:process.env.CHROME_EXE,headless:true});
  try {
    for(const channels of [{},{'100':{}}]){
      await stand(browser,true,channels,async({page,api,poll,text})=>{
        const before=await api('settings'), hint=await page.locator('.policy').innerText();
        await poll('101',form,randomUUID());
        await page.getByRole('button',{name:'Обновить'}).click();
        const after=await api('settings');
        assert.deepEqual(before,after);
        assert.equal(after.visible_count,Object.keys(channels).length);
        assert.equal(await page.locator('.policy').innerText(),hint);
        assert(!JSON.stringify(await api('channels')).includes(db));
        assert.equal(await page.getByRole('link',{name:'101',exact:true}).count(),0);
        await page.locator('nav a[href="#settings"]').click();
        await page.waitForSelector('text=Каналов в обзоре');
        assert.equal('Авторегистрация включена. '+await page.locator('.policy').innerText(),hint);
        assert.match(await text(),Object.keys(channels).length?/По списку имён/:/Пустой список/);
      });
    }
    await stand(browser,false,undefined,async({text})=>assert.match(await text(),/Авторегистрация выключена/));
    console.log('hidden and absent channels, empty scope and disabled registration passed');
    await stand(browser,true,undefined,check);
  } finally {await browser.close()}
})().catch(err=>{console.error(err);process.exitCode=1});
