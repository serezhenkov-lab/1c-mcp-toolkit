'use strict';
const $ = s => document.querySelector(s);
const view = $('#view'), login = $('#login'), health = $('#health');
const labels = {
  rdp_dvc:'Виртуальный канал RDP',bound:'Привязан',online:'На связи',offline:'Нет связи',syncing:'Сверка состояния',stopping:'Остановка прокси',
  channel_busy:'Канал занят',reconnect_rdp:'Проверьте подключение RDP и форму 1С',check_approval:'Проверьте запрос подтверждения в 1С',
  reconciliation_required:'Нужна сверка результата',storage_unavailable:'Хранилище недоступно',protocol_error:'Ошибка протокола',
  stale_generation:'Соединение устарело',access_denied:'Доступ запрещён',message_too_large:'Превышен размер сообщения',operation_pending:'Итог ещё не получен',
  configured:'Постоянный',dynamic:'Временный',legacy:'HTTP без регистрации',skew:'Расхождение часов',
  idle:'Свободна',polling:'Опрашивает прокси',waiting_executor:'Ожидает исполнителя',busy:'Занята',paused:'Пауза',awaiting_approval:'Ждёт подтверждения',
  compatible:'Совместимо',not_advertised:'Возможности не заявлены',unsupported_protocol:'Протокол не поддерживается',
  presence:'сигнал формы',registration:'регистрация',connection_diagnostics:'диагностика подключения',
  threshold_overlap:'Интервал пересекает порог',clock_jump:'Обнаружен скачок часов',probe_timeout:'Проба просрочена',
  no_response:'Нет ответа на пробу',invalid_stamp:'Некорректная метка',missing_stamp:'Нет метки времени',
  success:'Успешно',error:'Ошибка',unknown:'Исход неизвестен',active:'Выполняется',denied:'Отказ в доступе',cancelled:'Отмена',
  ready:'Есть связь',stale:'Сигнал устарел',duplicate:'Несколько форм',contact:'Есть контакт',open:'Допуск открыт',
  blocked:'Заблокирован',checking:'Идёт проверка',read_only:'Только чтение',rdp:'Файлы · RDP',local:'Файлы · локально',
  file:'Файловый',http:'HTTP',started:'Вызов принят',queued:'В очереди',publishing:'Подготовка выдачи',intent:'Выдача зарегистрирована',
  dispatched:'Задание выдано',claimed:'Задание захвачено',approval:'Ожидание подтверждения в 1С',running:'Исполнение в 1С',
  received:'Ответ получен',returned:'Ответ MCP сформирован',stopped:'Ожидание прекращено',conflict:'Противоречивые ответы',
  delivery_unknown:'Доставка не подтверждена',withdrawn:'Отозвано до захвата',interrupted:'Прокси перезапущен',
  invalid_params:'Неверные параметры',timeout:'Время ожидания истекло',tool_error:'Ошибка инструмента',unknown_tool:'Неизвестный инструмент',
  user_declined:'Пользователь отклонил запрос',mode_deny:'Действие запрещено',approval_stale:'Подтверждение устарело',
  file_channel_blocked:'Канал заблокирован',file_channel_read_only:'Канал доступен только для чтения',file_repeat_blocked:'Повтор заблокирован',
  verify_previous_execution:'Проверьте выполнение в 1С',wait_for_result:'Дождитесь результата',inspect_evidence:'Проверьте состояние выдачи',
  wait_for_reconciliation:'Дождитесь проверки канала',none:'Действий не требуется',succeeded:'Успешно',failed:'Ошибка',rejected:'Отклонено',
  awaiting_approval:'Ожидает подтверждения',result_expired:'Срок хранения результата истёк',execution_unknown:'Исполнение не подтверждено',
  operation_not_found:'Операция не найдена',consumer_unavailable:'Исполнитель недоступен',request_conflict:'Конфликт ключа операции'
};
const label = v => Object.hasOwn(labels,v) ? labels[v] : v || 'Нет данных';
function el(tag, cls, ...children) {
  const node=document.createElement(tag);
  if(cls) node.className=cls;
  node.append(...children.filter(c=>c!==null && c!==undefined));
  return node;
}
const small = text => el('small','',text);
const badge = v => el('span','badge '+(v||''),label(v));
const ms = n => n==null ? 'Нет данных' : n.toLocaleString('ru',{maximumFractionDigits:1})+' мс';
const date = v => v ? new Date(v).toISOString().replace('T',' ').slice(0,23) : 'Нет данных';
const percent = n => n==null?'Нет данных':(100*n).toLocaleString('ru',{maximumFractionDigits:1})+' %';
const project = c => [c.project,c.title].filter(Boolean).join(' · ') || 'Без проекта';
const base = c => c.purpose || 'Назначение неизвестно';
function projectCell(c) {
  const box=el('div','',project(c));
  if(c.ticket) {
    const a=el('a','ticket','№ '+c.ticket+' ↗');
    a.href='https://infostart.ru/bpm/task/'+c.ticket+'/';
    a.target='_blank'; a.rel='noopener noreferrer';
    box.append(a);
  }
  return box;
}
function url(route,params={}) {
  const q=new URLSearchParams(params);
  for(const key of [...q.keys()]) if(!q.get(key)) q.delete(key);
  return '#'+route+(q.size?'?'+q:'');
}
function link(text,route,params,cls='') {
  const a=el('a',cls,text);
  a.href=url(route,params);
  return a;
}
function table(headers,rows) {
  if(!rows.length) return el('p','empty','Нет совпадений');
  const body=el('tbody');
  for(const values of rows) {
    const tr=el('tr');
    values.forEach((v,i)=>{
      const td=el('td','',v);
      td.dataset.title=headers[i];
      tr.append(td);
    });
    body.append(tr);
  }
  return el('div','table',el('table','',el('thead','',el('tr','',...headers.map(h=>el('th','',h)))),body));
}
function facts(entries) {
  return el('dl','facts',...Object.entries(entries).map(([k,v])=>el('div','',el('dt','',k),el('dd','',v??'Нет данных'))));
}
function button(text,action) {
  const b=el('button','secondary',text);
  b.onclick=action;
  return b;
}
function heading(title,...actions) {return el('div','heading',el('h1','',title),...actions)}
function warning(d) {
  return d.gap ? el('p','warn','История неполна. Возможны пропуски с '+date(d.gap)+' UTC.') : null;
}
function coverage(d) {
  return el('div','',small('Вызовы инструментов MCP с '+date(d.since)+' UTC · '+new Date(d.since).toLocaleString('ru')+' по местному времени'),
    small('Просмотр монитора и служебные опросы не создают записей. Старые задания из базы операций не учитываются в статистике MCP.'),warning(d),
    d.partial ? el('p','warn','Начало периода выходит за границу сохранённой истории.') : null);
}
function visibility(policy) {
  const rdp=policy.rdp_monitor===false?' Для просмотра виртуальных каналов RDP включите пароль монитора.':
    policy.rdp_monitor?(policy.visibility==='automatic'?' Также видны привязки RDP этого профиля.':' Для виртуального канала RDP укажите connection = rdp_dvc.'):'';
  return scopeHint(policy)+rdp;
}
function scopeHint(policy) {
  if(policy.visibility==='empty') return 'Список monitor.channels пуст. Чтобы увидеть канал, добавьте его имя в этот список в конфигурации прокси.';
  if(policy.visibility==='allowlist') return 'Видны только имена из monitor.channels. Подключение формы не добавляет имя в этот список.';
  return policy.auto_register?'Видны постоянные каналы и временные каналы с действующей регистрацией.':'Видны постоянные каналы из конфигурации и параметров запуска прокси.';
}
const registration = c => c.registration?label(c.registration):'Тип регистрации неизвестен';
function clockValue(side) {
  if(side.state==='unknown')return side.reason==='not_advertised'?'Форма не заявила поддержку проб':label(side.reason);
  const value=ms(Math.round(side.offset_ms))+' ± '+ms(Math.ceil(side.uncertainty_ms));
  if(side.state==='skew')return el('div','',badge('skew'),small(value));
  return el('div','',value,side.reason?small(label(side.reason)):null);
}
function formTable(forms) {
  return table(['Форма','Состояние','Версия EPF','Совместимость','Часы клиента','Часы сервера','Обмен'],forms.map(f=>{
    const clock=f.clock;
    const compatibility=f.compatibility==='unknown'?'Нет данных о версии протокола':label(f.compatibility);
    return [f.instance||'Последний опрос',el('div','',f.fresh?label(f.state):badge('stale'),small(Math.floor(f.age_seconds)+' с назад')),
      el('div','',f.epf_version||'Нет данных',f.protocol_version?small('Протокол '+f.protocol_version):null),
      el('div','',compatibility,f.missing_capabilities?small(f.missing_capabilities.map(label).join(', ')):null),
      clock?clockValue(clock.client):'—',clock?clockValue(clock.server):'—',
      clock?el('div','',ms(clock.round_trip_ms),clock.age_seconds==null?null:small('Замер '+Math.floor(clock.age_seconds)+' с назад')):'—'];
  }));
}
function dispatch(c) {
  return c.can_dispatch?'Выдача доступна':'Выдача приостановлена';
}
function dvcFacts(c) {
  return facts({
    'Протокол':'RDP DVC · v'+c.version,'Связь с 1С':badge(c.link),'Последний контакт · UTC':date(c.lastSeen),
    'Допуск':dispatch(c),'Этап':label(c.stage),'Ограничение':c.reason?label(c.reason):'Нет','Что делать':label(c.action)
  });
}
function channels(d,p) {
  const rows=d.channels.sort((a,b)=>a.name.localeCompare(b.name));
  const result=el('section','',heading('Каналы',el('span','count',rows.length),button('Обновить',()=>render())),warning(d));
  result.append(small('Прокси '+(d.build||d.version)+' · обновлено '+date(d.now)+' UTC · каждые 5 с'));
  if(!p.channel) result.append(el('p','policy','Авторегистрация '+(d.policy.auto_register?'включена':'выключена')+'. '+visibility(d.policy)));
  const groups=new Map();
  for(const c of rows){
    const id=c.database_id||'';
    if(!groups.has(id)) groups.set(id,[]);
    groups.get(id).push(c);
  }
  if(!rows.length) groups.set('',[]);
  for(const [id,items] of groups){
    if(id) result.append(el('h2','','База · '+id.slice(0,12)+' · каналов '+items.length));
    else if(groups.size>1) result.append(el('h2','','Без идентификатора базы'));
    result.append(table(['Проект','Канал / база','Связь с 1С','Допуск','Последний вызов · UTC','Итог',''],items.map(c=>{
    const last=c.last;
    return [projectCell(c.info),el('div','',link(c.name,'channels',{channel:c.name}),small(registration(c)+' · '+label(c.info.connection)),small(base(c.info))),
      el('div','',c.signal==='unknown'?'Нет данных о связи':badge(c.link||c.signal),small(c.lastSeen?date(c.lastSeen):'Сигнал не получен')),
      c.transport==='rdp_dvc'?el('div','',dispatch(c),c.reason && c.reason!==c.link?small(label(c.reason)):null,c.reason?small(label(c.action)):null):label(c.admission),
      last?el('div','',link(last.Tool,'call',{id:last.ID}),small(date(last.Start))):'Вызовов нет',
      last?badge(last.Outcome):'—',link('Журнал →','log',{channel:c.name})];
  })));
  }
  if(p.channel && rows.length) {
    const c=rows[0];
    result.append(heading(c.name,link('Все каналы','channels')));
    if(c.transport==='rdp_dvc'){
      result.append(dvcFacts(c),small('Привязка сохраняется после разрыва RDP. Для выдачи новой команды дождитесь готовности 1С.'));
      return result;
    }
    result.append(facts({
      'Регистрация':registration(c),'Версия прокси':d.build||d.version,'Платформа':c.platform,'Форм со свежим сигналом':c.session_count,
      'В очереди':c.queue,'Ожидают ответа':c.waiting,'Поколение':c.generation,'Этап':label(c.stage),'Ограничение':c.reason||'Не сообщено','Что делать':label(c.action)
    }),small('Без регистрации формы время последнего контакта не подтверждает готовность 1С.'));
    if(c.registration==='dynamic')result.append(small('После отключения последней формы или истечения срока регистрации временный канал исчезнет из обзора.'));
    if(c.registration==='configured')result.append(small('Постоянный канал остаётся в обзоре после отключения форм.'));
    if(c.forms?.length) {
      result.append(el('h2','','Экземпляры обработки'),formTable(c.forms));
      const clock=c.forms.find(f=>f.clock)?.clock;
      if(clock)result.append(small('Смещение относительно прокси с погрешностью. Порог '+ms(clock.threshold_ms)+'. В обмен входит ожидание опроса 1С. Замер не меняет срок команды.'));
    }
  }
  return result;
}
const outcomes=['success','error','active','unknown','denied','cancelled'];
function filters(route,p) {
  const form=el('form','filters');
  for(const [name,title] of Object.entries({from:'С · UTC',to:'До · UTC, исключая',project:'Проект',channel:'Канал',tool:'Инструмент',outcome:'Итог'})){
    const input=el(name==='outcome'?'select':'input');
    input.name=name;
    if(name==='outcome') for(const v of ['',...outcomes]) input.add(new Option(v?label(v):'Все',v));
    else if(name==='from'||name==='to'){input.type='datetime-local';input.step='1'}
    else input.placeholder=name==='project'?'ID или ~':'Все';
    input.value=input.type==='datetime-local'?(p[name]||'').replace(/Z$/,''):(p[name]||'');
    form.append(el('label','',title,input));
  }
  form.append(el('button','','Применить'),link('Сбросить',route));
  form.onsubmit=e=>{
    e.preventDefault();
    const values=Object.fromEntries(new FormData(form));
    for(const k of ['from','to']) if(values[k]) values[k]=new Date(values[k]+'Z').toISOString();
    location.hash=url(route,values);
  };
  return form;
}
function list(route,p,d) {
  const stats=route==='stats';
  const baseParams={...p,page:'',version:d.version};
  const section=el('section','',heading(stats?'Статистика':'Журнал команд',el('span','count',stats?d.totals.Count:d.count),link(stats?'В журнал →':'Статистика →',stats?'log':'stats',baseParams),button('Обновить',refresh)),
    filters(route,p),coverage(d),p.measured==='1'?small('Только успешные и ошибочные вызовы с измеренной длительностью'):null);
  if(stats) {
    const t=d.totals;
    const metric=(title,value,filter,note)=>link(el('div','',small(title),el('strong','',value),small(note)),'log',{...baseParams,...filter},'metric');
    section.append(el('div','metrics',
      metric('Вызовов',t.Count,{},'За выбранный период'),
      metric('Ошибки',t.Errors,{outcome:'error'},percent(t.Rate)+' · из '+(t.Success+t.Errors)),
      metric('Среднее время',ms(t.Average),{measured:'1'},'Замеров '+t.Measured+' · пропусков '+(t.Success+t.Errors-t.Measured)),
      metric('Выполняются',t.Active,{outcome:'active'},'Сейчас'),
      metric('Неизвестный итог',t.Unknown,{outcome:'unknown'},'Нужна проверка')));
    for(const [key,title] of Object.entries({outcome:'Исходы',tool:'Инструменты',project:'Проекты',channel:'Каналы',day:'По дням · UTC'})) {
      const pairs=Object.entries(d.groups[key]).sort(([a,x],[b,y])=>key==='day'?b.localeCompare(a):y.Count-x.Count);
      section.append(el('h2','',title),table(['Группа','Вызовы','Доля вызовов','Ошибки','Доля ошибок','Среднее','Замеры'],pairs.map(([v,g])=>{
        const target={...baseParams,[key]:v};
        if(key==='day') {
          delete target.day;
          const start=Date.parse(v+'T00:00:00Z');
          target.from=new Date(Math.max(start,p.from?Date.parse(p.from):0)).toISOString();
          target.to=new Date(Math.min(start+86400000,p.to?Date.parse(p.to):Infinity)).toISOString();
        }
        const bar=el('progress');bar.max=t.Count;bar.value=g.Count;
        return [link(key==='outcome'?label(v):v==='~'?'Без проекта':v,'log',target),g.Count,el('div','bar',bar,percent(g.Count/t.Count)),g.Errors,percent(g.Rate),ms(g.Average),g.Measured];
      })));
    }
  } else {
    const page=Number(p.page||0);
    section.append(table(['Начало · UTC','Проект','Канал','Инструмент','Итог','Время','Сводка'],d.calls.map(r=>[
      date(r.Start),project(r.Info),el('div','',r.Channel,small(label(r.Info.connection))),link(r.Tool,'call',{id:r.ID}),badge(r.Outcome),ms(r.Duration),summary(r)
    ])),el('div','pager',small('Всего '+d.count+' · страница '+(page+1)),
      page?link('← Назад','log',{...baseParams,page:page-1}):null,
      (page+1)*d.size<d.count?link('Далее →','log',{...baseParams,page:page+1}):null));
  }
  return section;
}
function summary(r) {
  if(r.Outcome==='unknown')return 'Проверьте выполнение в 1С';
  if(r.Operation)return 'Операция · '+label(r.OperationState);
  if(r.Times?.stopped && r.Receipt)return 'Получен поздний ответ';
  if(r.Reason)return label(r.Reason);
  return r.Receipt?'Ответ 1С':r.Job?'Задание создано':'В прокси';
}
function back() {return button('← Назад',()=>{if(history.state?.inside)history.back();else location.hash='#log'})}
function card(d) {
  const r=d.call, times=r.Times;
  const span=(a,b)=>times[a] && times[b]?ms(Math.max(0,Date.parse(times[b])-Date.parse(times[a]))):'Нет замера';
  const result=el('section','',heading(r.Tool,back(),button('Обновить',()=>render())),warning(d),
    el('div','summary',badge(r.Outcome),summary(r)),facts({
      'Проект':projectCell(r.Info),'Канал':link(r.Channel,'channels',{channel:r.Channel}),'Назначение базы':base(r.Info),'Подключение':label(r.Info.connection),
      'Вызов':r.ID,'Транспорт MCP':r.Transport,'Задание 1С':r.Job||'Не наблюдалось',...(!d.channel_status?{'Сеанс выдачи':r.Session||'Не наблюдался'}:{}),
      'Итог MCP':label(r.MCP),'Ответ 1С':r.Receipt?label(r.Receipt):'Не наблюдался','Длительность вызова':ms(r.Duration),'Исполнение по данным 1С':ms(r.Execution),
      'Очередь':span('queued','publishing'),'Ожидание подтверждения':span('approval','running'),'Выдача до ответа':span('dispatched','received'),'Причина':r.Reason?label(r.Reason):'—'
    }));
  if(d.channel_status)result.append(el('h2','','Канал сейчас'),dvcFacts(d.channel_status));
  result.append(el('h2','','Ход команды · UTC'));
  const line=el('ol','timeline');
  for(const k of r.Order || Object.keys(times).sort((a,b)=>Date.parse(times[a])-Date.parse(times[b])))line.append(el('li','',el('time','',date(times[k])),el('span','',label(k))));
  result.append(line,small('Показаны только полученные этапы. Решение о выполнении принимается в 1С.'));
  if(r.Operation)result.append(el('h2','','Операция · '+label(r.OperationState)),el('code','',r.Operation),...d.related.map(id=>link(id,'call',{id},'related')));
  result.append(el('h2','','Запрос и результат'),!d.details?el('p','','Сводка скрыта настройками канала.'):facts({'Лимит строк':r.Limit,'Получено строк':r.Rows}),
    small('Полный текст запроса и ответа ищите в журнале открытой формы 1С по ID задания, если запись сохранилась.'));
  return result;
}
function settings(d,p) {
  const path=el('code','config-path',d.path);
  const copy=button('Копировать путь',async()=>{
    try {
      await navigator.clipboard.writeText(d.path);
      copy.textContent='Путь скопирован';
    } catch {
      const range=document.createRange();
      range.selectNodeContents(path);
      const selection=window.getSelection();
      selection.removeAllRanges();selection.addRange(range);
      copy.textContent='Нажмите Ctrl+C';
    }
  });
  const file=link(d.name,'settings',p.file?{}:{file:'monitor'});
  file.setAttribute('aria-expanded',String(!!p.file));
  const box=el('div','timeline',
    el('div','bar',file,copy),path,
    small('Нажмите на имя файла, чтобы посмотреть настройки монитора без хеша пароля.'),
    small('Чтобы открыть исходный файл, скопируйте путь, нажмите Ctrl+O в текстовом редакторе и вставьте путь в поле «Имя файла». Изменения применятся после перезапуска прокси.'));
  if(p.file)box.append(el('pre','config-preview',JSON.stringify({monitor:d.monitor},null,2)));
  const scope={automatic:'Без списка имён',empty:'Пустой список',allowlist:'По списку имён'};
  const info={'Авторегистрация':d.policy.auto_register?'Включена':'Выключена','Видимость':scope[d.policy.visibility],
    'Каналов в обзоре':d.visible_count,'Вход в монитор':d.monitor.use_password?'По паролю':'Без пароля'};
  if(d.policy.allowlist_count!=null)info['Имён в monitor.channels']=d.policy.allowlist_count;
  return el('section','',heading('Настройки'),facts(info),el('p','policy',visibility(d.policy)),
      el('p','','Подписи проектов и назначение каналов задаются в monitor.labels. Подпись не открывает доступ к каналу.'),
    el('h2','','Файл конфигурации GoProxy'),box);
}
function signIn(unavailable) {
  sessionStorage.removeItem('monitorToken');
  login.hidden=false; $('nav').hidden=true; view.replaceChildren();
  health.className='';
  health.textContent='Требуется вход';
  if(unavailable){
    login.replaceChildren(el('p','warn','Пароль монитора не настроен или повреждён. Задайте его командой toolkit-proxy.exe -set-monitor-password и перезапустите прокси.'),button('Обновить',()=>render()));
    return;
  }
  login.replaceChildren($('#password-form').content.cloneNode(true));
  login.querySelector('form').onsubmit=submitPassword;
  login.querySelector('input').focus();
}
async function submitPassword(e) {
  e.preventDefault();
  const field=login.querySelector('input'), error=$('#error');
  const submit=login.querySelector('button');
  submit.disabled=true;
  try {
    const res=await fetch('/ui/login',{method:'POST',headers:{'Content-Type':'text/plain'},body:field.value,signal:AbortSignal.timeout(8000)});
    if(res.status===403){error.textContent='Неверный пароль.';return}
    if(res.status===429){error.textContent='Повторите вход через несколько секунд.';return}
    if(res.status===400){error.textContent='Пароль должен занимать от 1 до 1024 байт.';return}
    if(!res.ok)throw Error();
    sessionStorage.monitorToken=(await res.json()).token;
    error.textContent='';
    render();
  } catch {error.textContent='Вход не выполнен. Проверьте доступность прокси.'}
  finally {field.value='';submit.disabled=false}
}
let serial=0;
function refresh() {
  const [route,query]=location.hash.slice(1).split('?');
  const params=new URLSearchParams(query);
  params.delete('version');params.delete('page');
  history.replaceState(history.state,'',url(route,params));
  render();
}
async function render(poll=false) {
  const seq=++serial;
  const [key,query]=location.hash.slice(1).split('?');
  const route=['log','stats','call','settings'].includes(key)?key:'channels';
  const q=new URLSearchParams(query), p=Object.fromEntries(q);
  if(!poll && view.dataset.route!==route) view.replaceChildren();
  try {
    const headers=sessionStorage.monitorToken?{Authorization:'Bearer '+sessionStorage.monitorToken}:{};
    const res=await fetch('/ui/'+route+'?'+q,{headers,signal:AbortSignal.timeout(4500)});
    if(seq!==serial)return;
    if(res.headers.get('X-Monitor-Error')==='password-unavailable'){signIn(true);return}
    if(res.status===401){signIn();return}
    login.hidden=true; login.replaceChildren(); $('nav').hidden=false;
    for(const a of document.querySelectorAll('nav a'))a.classList.toggle('selected',a.hash==='#'+(route==='call'?'log':route));
    health.className='online';health.textContent='Прокси на связи · '+new Date().toLocaleTimeString('ru');
    if(!res.ok){
      const msg={404:'Запись недоступна или срок хранения истёк.',409:'Выборка изменилась. Обновите данные для сверки.',503:'История недоступна. Сбор данных прерван.'}[res.status]||'Проверьте отборы.';
      view.replaceChildren(el('p','warn',msg),route==='call'?back():button('Обновить',refresh));return;
    }
    const d=await res.json();
    if(seq!==serial)return;
    if(d.version && !p.version)history.replaceState(history.state,'',url(route,{...p,version:d.version}));
    view.replaceChildren(route==='settings'?settings(d,p):route==='channels'?channels(d,p):route==='call'?card(d):list(route,p,d));
    view.dataset.route=route;
    if(!poll)scrollTo(0,history.state?.top||0);
  } catch {
    if(seq!==serial)return;
    health.textContent='Прокси недоступен · данные устарели';health.className='offline';
  }
}
history.scrollRestoration='manual';
document.addEventListener('click',e=>{
  const a=e.target.closest('a');
  if(!a || !a.hash || a.origin!==location.origin || e.ctrlKey || e.metaKey || e.shiftKey)return;
  e.preventDefault();
  history.replaceState({...history.state,top:scrollY},'');
  history.pushState({inside:true},'',a.href);
  render();
});
window.addEventListener('popstate',()=>render());
setInterval(()=>{if(!document.hidden && view.dataset.route==='channels' && login.hidden)render(true)},5000);
render();
