// Use a short-lived session from the disposable host, never the SDK credential.
const {chromium}=require(process.env.PLAYWRIGHT_PACKAGE||'playwright');
const fs=require('node:fs');
const path=require('node:path');
const assert=require('node:assert/strict');
const root=path.resolve(__dirname,'../../../../.local/rdp066');
const {channel}=JSON.parse(fs.readFileSync(path.join(root,'manifest.json')));
assert.match(channel,/^test066-[a-f0-9]{8}$/);
const host=path.join(root,'host-'+channel);
const {port}=JSON.parse(fs.readFileSync(path.join(host,'config.json')));
const origin='http://127.0.0.1:'+port;
const session=fs.readFileSync(path.join(host,'rdp/monitor.session'),'utf8').trim();
const phase=process.argv[2];
assert.ok(['before','online','offline','resumed','closed'].includes(phase));

async function run(){
  const browser=await chromium.launch({executablePath:process.env.CHROME_EXE,headless:true});
  try{
    const page=await browser.newPage({viewport:{width:1440,height:950}});
    page.setDefaultTimeout(7500);
    await page.addInitScript(({origin,session})=>{
      if(location.origin===origin)sessionStorage.monitorToken=session;
    },{origin,session});
    const view=page.locator('#view');
    const get=async endpoint=>{
      const res=await fetch(origin+'/ui/'+endpoint,{headers:{Authorization:'Bearer '+session}});
      assert.equal(res.status,200);
      return res.json();
    };
    const image=label=>page.screenshot({path:path.join(host,phase+'-'+label+'.png'),fullPage:true});
    const online=['online','resumed'].includes(phase);
    const check=async()=>{
      await view.getByText(online?'На связи':'Нет связи',{exact:true}).first().waitFor();
      await view.getByText(online?'Выдача доступна':'Выдача приостановлена').first().waitFor();
      assert.match(await view.innerText(),/Виртуальный канал RDP/);
    };
    await page.goto(origin+'/ui/#channels');
    await view.locator('.policy').waitFor();
    const response=await get('channels');
    if(phase==='before'){
      assert.equal(response.channels.length,0);
      console.log('Authenticated browser, empty monitor before binding');
      return;
    }
    assert.equal(response.channels.length,1);
    const route=response.channels[0];
    assert.equal(route.name,channel);
    assert.equal(route.transport,'rdp_dvc');
    assert.equal(route.can_dispatch,online);
    assert.equal(route.link,online?'online':'offline');
    await check();
    await image('list');
    await view.getByRole('link',{name:channel,exact:true}).click();
    await view.getByText('RDP DVC · v1',{exact:true}).waitFor().catch(async e=>{
      console.error(page.url(),(await view.innerText()).slice(-450));
      throw e;
    });
    await check();
    await image('channel');
    const saved=path.join(host,'call-id.txt');
    if(phase==='online'){
      const data=await get('log?tool=execute_query&outcome=success');
      assert.ok(data.calls.length);
      fs.writeFileSync(saved,data.calls[0].ID);
    }
    const id=fs.readFileSync(saved,'utf8');
    const card=await get('call?id='+encodeURIComponent(id));
    assert.equal(card.call.Outcome,'success');
    assert.equal(card.call.Receipt,'success');
    assert.equal(card.channel_status.link,route.link);
    assert.equal(card.channel_status.can_dispatch,online);
    await page.goto(origin+'/ui/#call?id='+encodeURIComponent(id));
    await view.getByText('Ответ получен',{exact:true}).waitFor();
    await check();
    assert.match(await view.innerText(),/Streamable HTTP/);
    await image('card');
    console.log(phase,route.link,route.can_dispatch,route.action,route.stage,card.call.Outcome,card.call.Receipt);
  }finally{await browser.close()}
}
run().catch(e=>{console.error(e.message);process.exitCode=1});
