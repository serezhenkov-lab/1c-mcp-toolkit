'use strict';
const $ = s => document.querySelector(s);
const view = $('#view'), login = $('#login'), health = $('#health');
const labels = {
  debug:'Локальный отладчик',embedded:'Встроенный сервер',
  operation_quota_exceeded:'Исчерпан лимит журнала',key_limit:'Исчерпан лимит ключей',active_limit:'Достигнут предел активных операций',
  payload_limit:'Нет места для данных',page_reserve:'Остался только резерв страниц',sqlite_full:'Хранилище заполнено',
  completion_reserve:'Недостаточно резерва для завершения',channel_read_limit:'Достигнут лимит чтений канала',
  operation_store_unavailable:'Журнал операций недоступен',maintenance_failed:'Не удалось получить показания',
  channel_queue_full:'Очередь канала заполнена',start_deadline_exceeded:'Срок начала истёк до выдачи',
  result_storage_quota:'Превышен лимит хранения результата',not_dispatched:'Не выдано',stored:'Ответ сохранён',
  summary_only:'Сохранён только итог',expired:'Срок хранения истёк',pending:'Доставка не подтверждена',
  reconciled:'Сверка проведена',reconciled_unknown:'Исход неизвестен · сверка проведена',
  reconciling:'Ожидается сверка результата',executor_restarted:'Исполнитель перезапущен',
  result_serialization_failed:'Не удалось преобразовать ответ в JSON',
  ok:'В пределах лимитов',warning:'Ресурс заканчивается',full:'Приём ограничен',initializing:'Нет первого замера',unavailable:'Замер недоступен',
  expired_before_claim:'Отозвана до захвата',consumer_changed:'Поколение канала изменилось',
  command_in_progress:'Команда выполняется',file_io_pending:'Ожидание файлового обмена',
  previous_read_unconfirmed:'Предыдущее чтение не подтверждено',file_dispatch_unresolved:'Выдача команды не подтверждена',
  inconsistent_file_evidence:'Сведения о выполнении расходятся',file_evidence_unavailable:'Сведения о выполнении недоступны',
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
  obsolete:'Устарел',channel_obsolete:'Старые привязки несовместимы. Подключение отключено.',
  ready:'Есть связь',stale:'Сигнал устарел',duplicate:'Несколько форм',contact:'Есть контакт',open:'Допуск открыт',
  blocked:'Заблокирован',checking:'Идёт проверка',read_only:'Только чтение',rdp:'Файлы · RDP',local:'Файлы · локально',
  file:'Файловый',http:'HTTP',started:'Вызов принят',queued:'В очереди',publishing:'Подготовка выдачи',intent:'Выдача зарегистрирована',
  dispatched:'Задание выдано',claimed:'Задание захвачено',approval:'Ожидание подтверждения в 1С',running:'Исполнение в 1С',
  received:'Ответ получен',returned:'Ответ MCP сформирован',stopped:'Ожидание прекращено',conflict:'Противоречивые ответы',
  delivery_unknown:'Доставка не подтверждена',withdrawn:'Отозвано до захвата',interrupted:'Прокси перезапущен',reused:'Повтор по ключу без новой выдачи',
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
const proxyBuild = d => d.build || 'Сборка неизвестна';
function coverage(d) {
  return el('div','',small('Вызовы инструментов MCP с '+date(d.since)+' UTC · '+new Date(d.since).toLocaleString('ru')+' по местному времени'+(d.gap?' · Неполное покрытие':'')),
    d.partial ? el('p','warn','Начало периода выходит за границу сохранённой истории.') : null);
}
function visibility(policy) {
  const rdp=policy.rdp_monitor?(policy.visibility==='automatic'?' Также видны привязки RDP этого профиля.':' Для виртуального канала RDP укажите connection = rdp_dvc.'):'';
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
function duration(seconds) {
  if(seconds==null)return 'Нет данных';
  return Math.floor(seconds/3600)+' ч '+Math.floor(seconds%3600/60)+' мин '+seconds%60+' с';
}
function formTable(forms) {
  return table(['Форма','Состояние','База и конфигурация','Клиент 1С','Регистрация · UTC','Версия EPF','Совместимость','Часы клиента','Часы сервера','Обмен'],forms.map(f=>{
    const clock=f.clock;
    const compatibility=f.compatibility==='unknown'?'Нет данных о версии протокола':label(f.compatibility);
    return [f.instance||'Последний опрос',el('div','',f.fresh?label(f.state):badge('stale'),small(Math.floor(f.age_seconds)+' с назад')),
      el('div','',f.base||'Нет данных',small(f.configuration||'Конфигурация неизвестна'),small(f.release||'Релиз неизвестен')),
      el('div','',f.client_host||'Хост неизвестен',small(f.client_ips?.join(', ')||'IP неизвестен'),small('Платформа '+(f.platform_version||'неизвестна'))),
      el('div','',date(f.registered_at),small(duration(f.connected_seconds)),small('Сигнал · '+date(f.last_seen_at))),
      el('div','',f.epf_version||'Нет данных',f.protocol_version?small('Протокол '+f.protocol_version):null),
      el('div','',compatibility,f.missing_capabilities?small(f.missing_capabilities.map(label).join(', ')):null),
      clock?clockValue(clock.client):'—',clock?clockValue(clock.server):'—',
      clock?el('div','',ms(clock.round_trip_ms),clock.age_seconds==null?null:small('Замер '+Math.floor(clock.age_seconds)+' с назад')):'—'];
  }));
}
function dispatch(c) {
  if(c.journal_limit && c.transport==='rdp_dvc')return 'Выдача приостановлена';
  return c.can_dispatch?'Выдача доступна':'Выдача приостановлена';
}
function contactText(signal) {
  if(!signal?.observed_at)return 'Нет наблюдений';
  return (signal.state==='fresh'?'Свежий сигнал':'Сигнал устарел')+' · '+date(signal.observed_at)+' UTC';
}
function journalPanels(journals) {
  const panels=el('div','journal-panels');
  const amount=n=>Number.isFinite(n)?n.toLocaleString('ru'):'—';
  const size=n=>Number.isFinite(n)?amount(n)+' Б':'—';
  for(const [key,j] of Object.entries(journals)) {
    const state=j.freshness==='stale'?'Показания устарели':label(j.state);
    const header=el('div','journal-head',el('strong','',key==='main'?'Основной журнал':'Журнал RDP'),
      el('span','badge '+(j.freshness==='stale'?'stale':j.state),state));
    const panel=el('section','journal-panel',header,small('Проверено · '+date(j.sampled_at)+' UTC'));
    if(j.reason)panel.append(small(label(j.reason)));
    if(j.keys!=null)panel.append(facts({
      'Ключи':amount(j.keys)+' из '+amount(j.key_limit),
      'Активные операции':amount(j.active)+' из '+amount(j.active_limit),
      'Данные':size(j.payload_bytes)+' из '+size(j.payload_limit_bytes),
      'Зарезервировано':size(j.reserved_bytes)+' из '+size(j.reserved_limit_bytes),
      'Занято в SQLite':size(j.used_bytes)+' из '+size(j.page_size*j.max_pages),
      'Резерв страниц':size(j.reserve_bytes),
      ...(j.read_limit_per_channel==null?{}:{'Лимит чтений канала':amount(j.read_limit_per_channel)}),
      ...(j.read_bytes_per_channel==null?{}:{'Лимит данных чтения на канал':size(j.read_bytes_per_channel)})
    }));
    panels.append(panel);
  }
  return panels;
}
function dvcFacts(c) {
  return facts({
    'Протокол':'RDP DVC · v'+c.version,'Связь с транспортом':badge(c.link),'Последний контакт · UTC':date(c.lastSeen),
    'Контакт формы':contactText(c.form_contact),'Допуск':dispatch(c),'Этап':label(c.stage),
    'Ограничение':label(c.reason||c.journal_limit||'Нет'),'Что делать':c.journal_limit?'Проверьте ёмкость журнала':label(c.action)
  });
}
const kinds=['configured','dynamic','legacy','bound','obsolete'];
const kindOf=c=>c.signal==='obsolete'?'obsolete':kinds.includes(c.registration)?c.registration:'other';
function typeFilter(selected) {
  const select=el('select');
  for(const [key,title] of [['','Все типы'],...kinds.map(k=>[k,label(k)]),['other','Тип регистрации неизвестен']]){
    select.add(new Option(title,key,false,key===selected));
  }
  select.onchange=()=>{
    history.pushState({},'',url('channels',{type:select.value}));
    render();
  };
  return el('label','channel-filter','Тип регистрации',select);
}
function versions(items) {
  const builds=[...new Set(items.flatMap(c=>c.epf_versions||[]))].sort();
  const unknown=items.some(c=>c.unknown_build);
  if(!builds.length)return 'EPF неизвестна';
  const value=builds.length>1?'Разные сборки · '+builds.join(', '):'EPF '+builds[0];
  return value+(unknown?' · есть формы без версии':'');
}
const deletionReasons={
  dynamic:'Временный канал не хранится в файле настроек.',
  not_configured:'Канал не задан в списке channels файла настроек.',
  service_dependency:'Проверьте активную отладку и режим проверки файловых команд.',
  connected:'Сначала отключите формы Toolkit и дождитесь окончания регистрации.',
  unsettled:'Дождитесь завершения команд и сверки файлового канала.'
};
const actionOutcomes={
  waiting_form:'Ожидается подтверждение из формы 1С',cancelled:'Перепривязка отменена',
  reviewed:'Сверка подтверждена',
  accepted:'Действие принято',reset:'Канал сброшен',deleted:'Канал удалён из настроек',
  reset_unknown:'Канал сброшен. Исход переданной команды неизвестен.',
  verification_required:'Требуется сверка выполнения в 1С',
  write_denied:'Не удалось записать настройки. Проверьте права на файл и каталог.',
  config_changed:'Настройки изменились. Сверьте файл и перезапустите прокси.',
  config_dependency:'Проверьте зависимости и состав списка каналов в файле настроек.',
  restart_required:'Изменение прервано. Сверьте файл и перезапустите прокси для восстановления.',
  channel_busy:'Канал занят. Дождитесь завершения обмена.',
  storage_unavailable:'Недоступен журнал операций. Проверьте диск.'
};
const rebindBlocks={
  busy:'Есть активная форма или очередь. Дождитесь отключения и завершения команд.',
  unverified:'Попытка не подтверждена. Подключите новую форму через совместимый компонент и плагин RDP.',
  unresolved:'Сначала сверьте исход прежних команд и дождитесь квитанций.',
  location:'Проверьте идентификатор и размещение базы. Не подменяйте оригинал копией.',
  binding_conflict:'Привязка уже используется. Проверьте действующий канал.',
  changed:'Регистрация изменилась. Заново проверьте канал.',
  storage:'Проверьте доступность обоих журналов.'
};
function channelActions(c) {
  if(!c.can_reset && !c.can_delete && !c.delete_reason && !c.can_reconcile && !c.can_rebind && !c.rebind_waiting)return null;
  return el('div','channel-actions',
    c.can_reconcile?button('Подтвердить сверку',()=>confirmChannel(c.name,'reconcile')):null,
    c.can_reset?button('Сбросить',()=>confirmChannel(c.name,'reset')):null,
    c.can_rebind?button('Сбросить с перепривязкой',()=>confirmChannel(c.name,'rebind')):null,
    c.rebind_waiting?button('Отменить перепривязку',()=>confirmChannel(c.name,'cancel-rebind')):null,
    c.can_delete?button('Удалить',()=>confirmChannel(c.name,'delete')):null,
    c.delete_reason?small('Удаление недоступно. '+(deletionReasons[c.delete_reason]||'Проверьте настройку '+c.delete_reason)):null);
}
async function confirmChannel(channel,action) {
  if(document.querySelector('dialog[open]'))return;
  const token=sessionStorage.monitorToken;
  const dialog=el('dialog','management');
  const close=()=>dialog.close();
  const cancel=button('Отмена',close);
  const remove=action==='delete',review=action==='reconcile';
  const replace=action==='rebind',release=action==='cancel-rebind';
  const title=el('h2','',replace?'Сбросить с перепривязкой?':release?'Отменить перепривязку?':review?'Подтвердить сверку в 1С?':remove?'Удалить канал?':'Сбросить канал?');
  dialog.append(title,el('p','','Проверяем состояние канала…'),cancel);
  document.body.append(dialog);
  dialog.onclose=()=>dialog.remove();
  dialog.showModal();
  const show=(msg)=>dialog.replaceChildren(title,el('p','warn',msg),button('Закрыть',close));
  const send=async (confirmation,evidence)=>{
    if(sessionStorage.monitorToken!==token){show('Сеанс изменился. Откройте подтверждение заново.');return}
    const res=await fetch('/ui/'+action,{method:'POST',headers:{...(token?{Authorization:'Bearer '+token}:{}),'Content-Type':'application/json'},
      body:JSON.stringify({channel,confirmation,...evidence}),signal:AbortSignal.timeout(10000)});
    if(!dialog.open)return;
    if(res.status===401){close();signIn();return}
    if(res.status===409){show('Подтверждение устарело или действие недоступно. Проверьте канал заново.');return}
    if(res.status===403 || res.status===404){show('Управление каналом недоступно.');return}
    if(!res.ok)throw Error();
    return res.json();
  };
  try {
    const p=await send();
    if(!p || !dialog.open)return;
    const checks=[];
    const accept=button(replace?'Подтвердить попытку':release?'Снять резерв':review?'Подтвердить сверку':remove?'Удалить канал':'Сбросить канал',async()=>{
      if(accept.disabled)return;
      accept.disabled=cancel.disabled=true;
      for(const field of checks)field.disabled=true;
      dialog.oncancel=e=>e.preventDefault();
      try{
        const response=await send(p.confirmation,replace?{data_verified:checks[0].checked}:review?{operation_id:p.operation_id,...Object.fromEntries(checks.map(c=>[c.name,c.checked]))}:null);
        if(response?.outcome){
          const outcome=response.outcome;
          const detail=outcome==='waiting_form'?'Подтвердите попытку '+p.candidate.attempt+' в выбранной форме до '+date(p.expires)+' UTC. Затем проверьте готовность канала и обновите закреплённую привязку клиента.':
            outcome==='cancelled'?'Прежняя привязка сохранена.':outcome==='reviewed'?
            'Подключите прежнюю форму Toolkit с тем же профилем и именем канала. На ПК и терминале используйте согласованный комплект с поддержкой восстановления. Не удаляйте канал. Исход операции остаётся неизвестным. Команда не будет отправлена повторно.':
            ['verification_required','reset_unknown'].includes(outcome)?
            'Проверьте последнюю команду и состояние формы в 1С. Не повторяйте команду до сверки.':
            outcome==='deleted'?'Журнал сохранён.':outcome==='reset'?'Проверьте подключение Toolkit.':'Проверьте состояние канала после обновления.';
          dialog.replaceChildren(el('h2','',actionOutcomes[outcome]||'Проверьте результат'),el('p','',detail),button('Закрыть',close));
          if(outcome==='deleted')location.hash='channels';
          render();
        }
      }catch{show('Исход неизвестен. Проверьте состояние канала и данные в 1С. Не повторяйте команду.')}
      finally{dialog.oncancel=null}
    });
    accept.classList.add('danger');
    if(replace || release){
      const f=p.candidate;
      if(!f || p.channel!==channel){show('Попытка недоступна.');return}
      dialog.replaceChildren(title,facts({'Канал':channel,'Попытка':f.attempt,'Прежняя база':f.previous,'Новая база':f.requested,
        'Транспорт':(f.transport==='file'?'Файлы':'RDP DVC')+' → RDP DVC','Активные формы':0,'В очереди':0,'До':date(p.expires)+' UTC'}));
      if(replace){
        const field=el('input');
        field.type='checkbox';
        checks.push(field);
        accept.disabled=true;
        field.onchange=()=>{accept.disabled=!field.checked};
        dialog.append(el('p','warn','Обычный сброс сохраняет базу. Перепривязка заменит её после подтверждения в 1С. Старые ключи и сеансы перестанут работать. Обновите привязку клиентов через их настройки. История и соседние каналы сохранятся.'),
          el('label','review-check',field,'Я сверил обе базы и номер попытки с формой 1С.'));
      }else dialog.append(el('p','','Прежняя привязка останется в силе.'));
      dialog.append(el('div','channel-actions',cancel,accept));
      cancel.focus();
      return;
    }
    if(review){
      if(!p.operation_id || p.channel!==channel){show('Данные сверки недоступны.');return}
      accept.disabled=true;
      const check=(name,text)=>{
        const field=el('input');
        field.type='checkbox';
        field.name=name;
        field.onchange=()=>{accept.disabled=!checks.every(c=>c.checked)};
        checks.push(field);
        return el('label','review-check',field,text);
      };
      dialog.replaceChildren(title,
        facts({'Канал':channel,'База':p.database_label||'Нет подписи','ID операции':p.operation_id}),
        el('p','warn','Исход останется неизвестным. Сверка разрешит восстановление канала. Она не отменяет изменения в 1С и не запускает команду повторно.'),
        check('execution_stopped','Прежнее выполнение остановлено или завершено.'),
        check('data_verified','Я независимо проверил данные в 1С по этой операции.'),
        check('outcome_unknown','Я понимаю, что исход останется неизвестным.'),
        el('div','channel-actions',cancel,accept));
      cancel.focus();
      return;
    }
    dialog.replaceChildren(title,facts({'Канал':channel,'База':p.database_label||p.bases?.join(', ')||'Неизвестна',
      'ID базы':p.database_id||'Нет данных','Активные формы':p.forms,'В очереди':p.queued,'Ожидают ответа':p.awaiting}),
      el('p','',remove?'Прокси удалит канал, его подпись и настройки отладки этого канала. История сохранится.'+(p.auto_register?' При новом подключении возможна временная регистрация.':''):
        'Привязка базы сохранится. Выдача команд приостановится. Команды в очереди будут отозваны. Уже переданная работа может завершиться в 1С. Откат не гарантирован.'),
      el('div','channel-actions',cancel,accept));
    cancel.focus();
  }catch{show('Не удалось получить состояние канала. Действие не отправлено.')}
}
function groupTitle(items) {
  const first=items[0];
  const id=items.find(c=>c.database_id)?.database_id;
  const distinct=field=>[...new Set(items.flatMap(c=>c[field]||[]))].sort().join(' / ');
  const title=first.database_label||distinct('bases')||(id?'База '+id.slice(0,12):'Канал '+first.name);
  const head=el('div','db-title',el('h2','',title),el('span','count','Каналов '+items.length));
  if(first.database_source) head.append(small(first.database_source==='bsp'?'GUID БСП':'GUID Toolkit'));
  if(id){
    const copy=button('Копировать ID',async()=>{
      try{await navigator.clipboard.writeText(id);copy.textContent='ID скопирован'}
      catch{copy.replaceWith(el('code','',id))}
    });
    copy.title=id;
    head.append(el('code','',id.slice(0,12)),copy);
  }
  return el('div','db-group',head,small([distinct('configurations'),distinct('releases'),versions(items)].filter(Boolean).join(' · ')));
}
function workload(c) {
  const counter=(title,count,seconds)=>title+' '+(count??'—')+(count>0 && seconds!=null?' · до '+duration(seconds):'');
  return el('div','',counter('В очереди',c.queue,c.oldest_queued_seconds),
    small(counter('Ждут ответа',c.waiting,c.oldest_awaiting_result_seconds)));
}
function diagnosis(c) {
  const dvc=c.transport==='rdp_dvc';
  const box=el('div','',dvc?dispatch(c):c.admission && c.admission!=='open'?label(c.admission):c.can_dispatch!=null?dispatch(c):'Допуск неизвестен');
  if(c.dvc_refusal)box.append(small(c.rebind_waiting?'Ожидается подтверждение из формы 1С':c.dvc_refusal.hint));
  if(c.dispatch_reason && c.dispatch_reason!==c.reason)box.append(small(label(c.dispatch_reason)));
  if(c.journal_limit)box.append(small('Новые операции · '+label(c.journal_limit)));
  if(c.reset_result){
    box.append(small('Последний сброс · '+(actionOutcomes[c.reset_result]||'Выполняется')));
    if(c.reset_result!=='resetting')box.append(small(!c.session_count && c.signal!=='ready'?'Ожидает подключения':
      c.admission==='open'||c.signal==='ready'?'Готов к командам':'Подключён · проверьте допуск'));
  }
  if(c.reason && c.reason!==c.link)box.append(small(label(c.reason)));
  if(c.action && c.action!=='none')box.append(small(label(c.action)));
  else if(!dvc){
    if(c.signal==='stale'||c.signal==='unknown')box.append(small('Проверьте подключение формы 1С'));
    else if(c.signal==='duplicate')box.append(small('Проверьте список экземпляров'));
    else if(c.waiting>0)box.append(small(label('wait_for_result')));
    else if(c.queue>0)box.append(small('Дождитесь выдачи команды'));
  }
  return box;
}
// Terminal operations use a separate read-only feed. Tool names, operation
// IDs and visible channel aliases come only from the server's projection.
const agentStates={starting:'Запускается',running:'Выполняется',waiting_user:'Нужен пользователь',
  reviewed:'Сверено',accepted:'Принято',interrupted:'Связь прервалась',reused:'Повтор',conflict:'Конфликт'};
const toolkitStates={unverified:'Нет подтверждения',absent:'Нет подключения',connected:'Форма на связи',
  conflict:'Конфликт привязки',no_delegation:'Нет права на проверку',wrong_connection:'Другое подключение RDP',
  read_failed:'Ошибка контрольного чтения',ready:'Чтение подтверждено'};
function agentChannel(job) {
  if(!job.channel)return '—';
  return el('div','',link(job.channel,'channels',{channel:job.channel}),
    job.toolkit?small(toolkitStates[job.toolkit]):null);
}
function agentBadge(state) {
  const tone=({succeeded:'success',failed:'error',rejected:'error',running:'active',waiting_user:'warning',paused:'warning'})[state]||state;
  return el('span','badge '+tone,agentStates[state]||label(state));
}
const terminalLink=name=>link(name,'channels',{terminal:name});
const jobLink=(name,id,title)=>link(title||id,'log',{scope:'terminals',terminal:name,request_id:id});
const terminalModes={observe:'Наблюдение',standard:'Стандартный режим',development:'Разработка',legacy:'Режим не передан'};
const reportReasons={report_input_changed:'Исходный CSV не совпадает',access_changed:'Доступ изменился',report_output_failed:'Файл не создан',invalid_report_data:'Неверные данные CSV',unknown_task_version:'Версия недоступна'};
function jobProgress(job) {
  if(job.version){
    const result=job.complete==null?reportReasons[job.reason]:job.complete?'Полный результат':'Неполный результат';
    return el('div','',small('Версия '+job.version),small('Шаги '+job.steps+' из 3 · запусков '+job.runs),result?small(result):null);
  }
  if(!job.size)return job.size===0 && job.state==='succeeded'?'0 Б':'—';
  const bar=el('progress');
  bar.max=job.size;bar.value=job.offset;
  const text=job.offset.toLocaleString('ru')+' из '+job.size.toLocaleString('ru')+' Б';
  bar.setAttribute('aria-label',text);
  return el('div','agent-progress',bar,small(text));
}
function jobsTable(name,jobs) {
  return table(['Задание','Состояние','Ход задания','Канал 1С','Обновлено · UTC'],jobs.map(j=>[
    el('div','',jobLink(name,j.request_id,j.tool),small(j.request_id)),agentBadge(j.state),jobProgress(j),
    agentChannel(j),date(j.updated_ms)
  ]));
}
function terminalGroup(d,name) {
  const group=el('section','agent-group');
  if(name)group.append(heading(name,link('Все каналы','channels'),button('Обновить',refresh)));
  else group.append(el('div','db-title',el('h2','','Терминалы'),el('span','count',d.terminals.length),
    link('Журнал терминалов','log',{scope:'terminals'}),link('Статистика терминалов','stats',{scope:'terminals'})));
  group.append(small('Здесь показана связь с агентом. Готовность 1С смотрите в карточке канала.'));
  const cards=el('div','agent-cards');
  for(const t of d.terminals){
    const params={scope:'terminals',terminal:t.terminal};
    const card=el('article','agent-card',el('div','db-title',
      name?el('b','','Сеансы'):terminalLink(t.terminal),el('span','kind bound','Протокол '+t.protocol),
      link('Вызовы','log',params),link('Итоги','stats',params)));
    if(!t.sessions.length)card.append(el('p','',badge('offline')));
    for(const s of t.sessions){
      const seconds=Math.max(0,Math.floor((Date.parse(d.now)-s.last_seen_ms)/1000));
      const last=s.last_seen_ms?'Контакт '+seconds+' с назад':'Нет времени контакта';
      card.append(el('div','agent-session',agentBadge(s.state),small(terminalModes[s.access_mode]||terminalModes.legacy),small(last),
        small(s.tools.length?s.tools.join(' · '):'Действия недоступны')));
    }
    if(t.channels?.length)card.append(terminalChannels(t.channels));
    const job=t.jobs.find(j=>['running','starting','waiting_user','unknown'].includes(j.state))||t.jobs[0];
    if(!name && job){
      card.append(el('div','agent-session',jobLink(t.terminal,job.request_id,job.tool),agentBadge(job.state),
        job.version||job.size!=null?jobProgress(job):null,job.channel?agentChannel(job):null));
    }
    cards.append(card);
  }
  group.append(cards);
  if(name)group.append(el('h2','','Последние задания'),jobsTable(name,d.terminals[0].jobs));
  return group;
}
function terminalHistory(route,p,d) {
  const stats=route==='stats';
  const title=stats?'Статистика терминалов':'Журнал терминалов';
  const section=el('section','agent-history',heading(title,el('span','count',d.count),
    link(stats?'Журнал терминалов':'Статистика терминалов',stats?'log':'stats',{...p,page:''}),
    link(stats?'Статистика 1С':'Журнал 1С',route,{}),button('Обновить',refresh)),
    small('До '+d.limit+' последних вызовов MCP на терминал с запуска прокси. Служебные сообщения и части файлов не учитываются.'));
  if(p.request_id){
    section.append(el('h2','','Задание ',el('code','',p.request_id)),terminalLink(p.terminal),
      d.job?jobsTable(p.terminal,[d.job]):small('Текущее состояние задания недоступно.'));
  }
  const form=el('form','filters');
  for(const [key,text] of [['terminal','Терминал'],['tool','Инструмент'],['state','Состояние'],['q','Поиск по вызовам']]){
    const input=el('input');input.name=key;input.maxLength=128;input.value=p[key]||'';
    input.readOnly=!!p.request_id && key==='terminal';
    form.append(el('label','',text,input));
  }
  form.append(el('button','','Применить'),link('Сбросить',route,{scope:'terminals'}));
  form.onsubmit=e=>{
    e.preventDefault();
    location.hash=url(route,{scope:'terminals',request_id:p.request_id||'',...Object.fromEntries(new FormData(form))});
  };
  section.append(form);
  if(stats){
    const metric=(title,n)=>el('div','metric',small(title),el('strong','',n));
    if(d.report_receipts) section.append(small('Запусков отчётов по доступным квитанциям — '+d.report_runs+' · заданий с квитанцией — '+d.report_receipts));
    section.append(el('div','metrics',metric('Вызовы MCP',d.count),metric('Разные задания',d.tasks),
      metric('Проверки состояния',d.polls),metric('Ошибки и отказы',d.failures)),
      table(['Инструмент','Вызовы'],Object.entries(d.groups).map(([tool,count])=>[
        link(tool,'log',{...p,page:'',tool}),count
      ])));
  }else{
    const page=Number(p.page||0);
    section.append(table(['Ответ · UTC','Терминал','Инструмент','Состояние','Время MCP','ID задания'],d.calls.map(c=>[
      date(c.at_ms),terminalLink(c.terminal),c.tool,agentBadge(c.state),ms(c.duration_ms),
      c.request_id?jobLink(c.terminal,c.request_id):'—'
    ])),el('div','pager',small('Всего '+d.count+' · страница '+(page+1)),
      page?link('← Назад',route,{...p,page:page-1}):null,
      (page+1)*d.size<d.count?link('Далее →',route,{...p,page:page+1}):null));
  }
  return section;
}
function terminalChannels(names,close) {
  const links=el('div','agent-session',small('Каналы 1С'));
  for(const name of names){
    const a=link(name,'channels',{channel:name});
    if(close)a.addEventListener('click',close);
    links.append(a);
  }
  return links;
}
// Management credentials live only for this dialog. Never use the route,
// the history or the read-only monitor token as the owner's grant.
async function manageTerminals() {
  const modal=el('dialog','pair-dialog'), status=el('p',''), body=el('div','pair-body');
  const label=crypto.randomUUID().slice(0,8);
  let owner='',busy=false;
  const close=button('Закрыть',()=>modal.close());
  const reason={invalid:'Неверный код. После трёх ошибок нужен новый код.',expired:'Приглашение истекло. Откройте мастер заново.',
    busy:'Сначала завершите задания и сверьте неизвестные результаты, затем выйдите из прежнего агента через значок у часов.',
    storage:'Не удалось сохранить решение на ПК. Проверьте доступ к профилю и обновите список.',
    conflict:'Не удалось сохранить пару. Проверьте имя и существующие привязки.',pending:'Доступ приостановлен. Повторите сохранение отзыва.',
    unknown:'Нет подтверждения. Обновите список и сверьте состояние агента.',denied:'Управление не разрешено или срок доступа истёк. Откройте окно заново.'};
  modal.append(heading('Терминалы RDP',close),status,body);
  document.body.append(modal);
  const abort=new AbortController();
  modal.onclose=()=>{abort.abort();owner='';body.replaceChildren();modal.remove();render()};
  modal.showModal();
  const request=async payload=>{
    const headers={'Content-Type':'application/json','X-Toolkit-Action':'pair'};
    if(owner)headers['X-Toolkit-Owner']=owner;
    if(sessionStorage.monitorToken)headers.Authorization='Bearer '+sessionStorage.monitorToken;
    const r=await fetch('/ui/pair',{method:'POST',headers,body:JSON.stringify(payload),cache:'no-store',
      signal:AbortSignal.any([abort.signal,AbortSignal.timeout(65000)])});
    if(r.status===403)throw Error('denied');
    const result=await r.json();
    if(!r.ok)throw Error(result.error||'unknown');
    return result;
  };
  const act=async task=>{
    if(busy)return;
    busy=true;body.inert=true;
    try{await task()}catch(e){status.className='warn';status.textContent=reason[e.message]||reason.unknown}
    finally{busy=false;body.inert=false}
  };
  const list=async notice=>{
    const data=await request({Action:'list'});
    status.className='';status.textContent=notice||(data.invitations.length?'Выберите метку, которую показывает агент на терминале.':'');
    body.replaceChildren(button('Обновить список',()=>act(()=>list())));
    if(!data.invitations.length&&!data.terminals?.length)body.append(el('p','empty','Нет приглашений. Откройте мастер на терминале.'));
    for(const i of data.invitations){
      const name=el('input',''),code=el('input','');
      name.placeholder='Например, support';name.maxLength=48;name.autocomplete='off';
      code.type='password';code.inputMode='numeric';code.autocomplete='one-time-code';code.maxLength=6;
      const connect=button('Подключить',()=>act(async()=>{
        if(!/^[A-Za-z0-9_-]{1,48}$/.test(name.value)||!/^\d{6}$/.test(code.value)){
          status.textContent='Укажите имя латиницей без пробелов и шесть цифр кода.';return;
        }
        const value=code.value;code.value='';
        status.textContent='Проверяю код…';
        await request({Action:'pair',ID:i.id,Name:name.value,Code:value});
        await list('Привязка сохранена. Проверьте связь после подключения агента.');
      }));
      body.append(el('section','pair-row',el('h3','','Метка '+i.label),small('До '+new Date(i.expires_ms).toLocaleTimeString('ru')),
        el('label','','Имя терминала',name),el('label','','Код агента',code),
        small('После подключения агент сможет передавать файлы в папках обмена, запускать 1С и доверенные задания, управлять своими процессами и делать снимки экрана.'),connect));
    }
    for(const t of data.terminals||[]){
      const state=t.pending?'Отзыв не сохранён':t.sessions?'На связи':'Нет связи';
      const revoke=button(t.pending?'Сохранить отзыв':'Отозвать доверие',()=>{
        const confirm=button('Подтверждаю отзыв',()=>act(async()=>{
          await request({Action:'revoke',Name:t.name,Confirm:t.name});
          await list('Доверие отозвано.');
        }));
        body.replaceChildren(el('p','','Отключить терминал «'+t.name+'»? Агент потеряет доступ. Проверьте уже начатые задания отдельно. Каналы 1С сохранятся.'),
          confirm,button('Отмена',()=>act(()=>list())));
      });
      const row=el('section','pair-row',el('h3','',t.name));
      if(t.pending)row.append(el('p','warn',state));
      else {
        row.append(small('Протокол '+t.protocol));
        if(!t.sessions)row.append(badge('offline'));
        for(const s of t.details||[]){
          row.append(el('div','agent-session',agentBadge(s.state),
            small(s.last_seen_ms?'Контакт '+new Date(s.last_seen_ms).toLocaleTimeString('ru'):'Нет времени контакта'),
            small(s.tools.length?s.tools.join(' · '):'Действия недоступны')));
        }
        row.append(t.channels?.length?terminalChannels(t.channels,()=>modal.close()):small('Нет подтверждённых каналов 1С'));
      }
      if(t.legacy){
        row.append(small('Действуют прежние ограничения.'),button('Перейти на полный набор',()=>{
          const confirm=button('Подтверждаю переход',()=>act(async()=>{
            await request({Action:'upgrade',Name:t.name,ID:t.pair_id,Confirm:t.name});
            await list('Согласие на ПК сохранено. Теперь запустите мастер на терминале и подтвердите переход. До этого связь с прежним агентом приостановлена.');
          }));
          body.replaceChildren(el('p','','Перевести терминал «'+t.name+'» на полный набор?'),
            el('p','','Откроются обмен файлами в отдельных папках, запуск 1С и доверенных заданий, управление своими процессами и снимки экрана. Права на базы проверяются отдельно.'),
            el('p','','Завершите задания, затем выйдите из прежнего агента через значок у часов. После согласия на ПК старый агент не подключится до подтверждения в мастере терминала.'),
            confirm,button('Отмена',()=>act(()=>list())));
        }));
      }
      if(t.legacy===false&&!t.pending)row.append(small('База определяется при запуске 1С. Повторно подключать терминал для другой базы не нужно.'));
      row.append(revoke);
      body.append(row);
    }
  };
  status.textContent='Сверьте метку страницы '+label+' в окне GoProxy на этом ПК. Подтвердите управление на 5 минут.';
  await act(async()=>{owner=(await request({Action:'open',Label:label})).owner;await list()});
}
function channels(d,p) {
  if(p.terminal)return terminalGroup(d,p.terminal);
  const type=[...kinds,'other'].includes(p.type)?p.type:'';
  const rows=d.channels.filter(c=>p.channel||!type||kindOf(c)===type).sort((a,b)=>a.name.localeCompare(b.name));
  const result=el('section','',heading('Каналы',el('span','count',rows.length),p.channel?null:typeFilter(type),button('Обновить',()=>render())));
  result.append(small('Прокси · '+proxyBuild(d)+' · обновлено '+date(d.now)+' UTC · каждые 5 с'));
  if(!p.channel && !type && d.pairing)result.append(button('Подключить терминал',manageTerminals));
  if(!p.channel && !type && d.terminals?.length)result.append(terminalGroup(d));
  if(!p.channel && type && type!=='bound' && d.channels.some(c=>c.can_reconcile)){
    result.append(el('p','policy',link('Показать каналы RDP, ожидающие сверки','channels',{type:'bound'})));
  }
  if(!p.channel && d.journals)result.append(journalPanels(d.journals));
  if(!p.channel) result.append(el('p','policy','Авторегистрация '+(d.policy.auto_register?'включена':'выключена')+'. '+visibility(d.policy)));
  const groups=new Map();
  for(const c of rows){
    const id=c.database_group||c.database_id||c;
    if(!groups.has(id)) groups.set(id,[]);
    groups.get(id).push(c);
  }
  if(!rows.length) result.append(el('p','empty',!type && d.terminals?.length?'Нет доступных каналов 1С':'Нет совпадений'));
  for(const items of groups.values()){
    result.append(groupTitle(items));
    result.append(table(['Проект','Канал','Связь','Команды','Допуск и действия','Последний вызов · UTC','Итог',''],items.map(c=>{
    const last=c.last;
    if(c.signal==='obsolete')return [projectCell(c.info),link(c.name,'channels',{channel:c.name,type}),
      badge('obsolete'),'—',label('channel_obsolete'),'—','—','—'];
    return [projectCell(c.info),el('div','',link(c.name,'channels',{channel:c.name,type}),
      el('small','',el('span','kind '+kindOf(c),registration(c)),' · '+label(c.info.connection)),
      small(base(c.info)),items.length>1?small(versions([c])):null),
      el('div','',c.signal==='unknown'?'Нет данных о связи':badge(c.link||c.signal),
        small('Транспорт · '+contactText(c.transport_contact)),small('Форма · '+contactText(c.form_contact)),
        c.transport!=='rdp_dvc'?small('Свежих форм · '+(c.session_count??'—')):null),
      workload(c),diagnosis(c),
      last?el('div','',link(last.Tool,'call',{id:last.ID}),small(date(last.Start))):'Вызовов нет',
      last?badge(last.Outcome):'—',el('div','',link('Журнал →','log',{channel:c.name}),channelActions(c))];
  })));
  }
  if(p.channel && rows.length) {
    const c=rows[0];
    result.append(heading(c.name,link(type?'К отбору':'Все каналы','channels',{type})));
    if(c.signal==='obsolete'){
      result.append(el('p','policy','Сведения сохранены для сверки. Для работы создайте канал с другим ID.'));
      return result;
    }
    if(c.rebound)result.append(small('Привязка изменена. Для MCP используйте ключ новой привязки. Готовность проверяйте по допуску к командам.'));
    const f=c.dvc_refusal;
    if(f){
      result.append(el('h2','',c.rebind_waiting?'Ожидается подтверждение из формы 1С':'Последний отказ RDP'),
        facts({'Время UTC':date(f.at),'Этап':f.stage==='hello'?'Согласование протокола':'Регистрация','Попытка':f.attempt||'Нет номера',
          'Код':f.reason,'Прежняя база':f.previous||'Нет данных','Запрошенная база':f.requested||'Нет данных'}),
        el('p','policy',f.hint));
      if(f.possible_bsp)result.append(small('Прежний ID совпал с адресом. Возможен переход на идентификатор БСП. Сверьте базу вручную.'));
      if(f.alternatives?.length)result.append(small('Проверьте другой канал этой базы — '+f.alternatives.join(', ')));
      if(f.blocked)result.append(small('Перепривязка недоступна. '+rebindBlocks[f.blocked]));
    }
    const actions=channelActions(c);
    if(actions)result.append(actions);
    if(c.location_id){
      result.append(el('h2','','Привязка базы'),facts({'Поколение':c.database_generation,
        'Отпечаток размещения':c.location_id}));
      if(c.requested_location_id){
        result.append(el('p','policy','Подключение с другого адреса отклонено. Перед переносом сверьте источник заявки. Копия может содержать тот же GUID.'),
          facts({'Последняя отклонённая заявка':c.requested_location_id}));
      }
    }
    const prev=c.last_connection;
    if(prev) result.append(el('h2','','Последнее подключение · '+date(prev.last_seen_at)+' UTC'),
      facts({'База':prev.base,'Конфигурация':prev.configuration,'Релиз':prev.release,'Платформа':prev.platform_version,
        'Версия EPF':prev.epf_version,'Хост клиента':prev.client_host,'IP клиента':prev.client_ips?.join(', ')}));
    if(c.transport==='rdp_dvc'){
      if(c.debug_relay) result.append(facts({
        'Отладка DVC':c.debug_relay==='negotiated'?'Согласована. Проверьте цель через debug_status':'Не согласована с текущей формой',
        'Журнал замеров':c.debug_relay==='negotiated'?(c.debug_profiles?'Подключён':'Недоступен'):undefined
      }));
      result.append(facts({'База':c.base,'Конфигурация':c.configuration,'Релиз':c.release,'Платформа':c.platform_version,
        'Версия EPF':c.epf_version,'Хост клиента':c.client_host,'IP клиента':c.client_ips?.join(', ')}));
      result.append(facts({'Версия прокси':proxyBuild(d),'Регистрация DVC · UTC':date(c.registered_at),'Длительность':duration(c.connected_seconds)}),dvcFacts(c),small('Привязка сохраняется после разрыва RDP. Для выдачи новой команды дождитесь готовности 1С.'));
      return result;
    }
    result.append(facts({
      'Регистрация':registration(c),'Версия прокси':proxyBuild(d),'Платформа':c.platform,'Форм со свежим сигналом':c.session_count,
      'Контакт транспорта':contactText(c.transport_contact),'Контакт формы':contactText(c.form_contact),
      'В очереди':c.queue,'Ожидают ответа':c.waiting,'Поколение':c.generation,'Этап':label(c.stage),'Ограничение':label(c.reason||c.dispatch_reason||c.journal_limit),'Что делать':label(c.action)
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
const toolModes={http:'HTTP',http_debug:'HTTP с отладкой',file:'Файловый',file_debug:'Файловый с отладкой',dvc:'RDP DVC',host:'Серверный исполнитель'};
const dimensions={mode:'Режим',proxy:'Версия прокси',build:'Сборка прокси',epf:'Версия EPF'};
const groupName=(key,v)=>v==='~'?(key==='project'?'Без проекта':'Нет данных'):
  key==='outcome'?label(v):key==='mode' && Object.hasOwn(toolModes,v)?toolModes[v]:v;

function reportModes(p) {
  const daily=p.daily==='1';
  const box=el('div','report-modes');
  box.setAttribute('role','group');
  box.setAttribute('aria-label','Источник статистики');
  // Each report has its own snapshot. Keep the version for drill-down
  // within that report only.
  const other={...p,page:'',version:''};
  let rounded=false;
  if(daily){
    delete other.daily;
    for(const key in dimensions)delete other[key];
  }else{
    other.daily='1';
    for(const key of ['inventory','diagnostics','operation','measured'])delete other[key];
    // Daily aggregates cover whole UTC days. Keep the exclusive end at
    // midnight, only rounding it up when it falls within a day.
    for(const key of ['from','to'])if(p[key]){
      const stamp=Date.parse(p[key]);
      const day=(key==='from'?Math.floor:Math.ceil)(stamp/86400000)*86400000;
      other[key]=new Date(day).toISOString();
      rounded ||= stamp!==day;
    }
  }
  for(const [i,title] of ['По журналу','За длительный период'].entries()){
    const current=i===Number(daily);
    const a=link(title,'stats',current?p:other);
    if(current)a.setAttribute('aria-current','page');
    box.append(a);
  }
  if(rounded)box.append(small('При переходе к суточным итогам период расширится до полных дней UTC.'));
  if(daily && Object.keys(dimensions).some(k=>p[k]))box.append(small('В режиме «По журналу» отборы по режиму и версиям снимаются.'));
  return box;
}

function dailyCoverage(d) {
  const reasons={
    before_collection:'Часть периода предшествует началу сбора.',
    history_gap:'Часть событий не попала в журнал.',
    interrupted:'После прерывания работы часть событий могла быть потеряна.',
    collection_paused:'В журнале есть период без суточного учёта.',
    daily_limit:'Достигнут лимит суточных итогов.',
    daily_age:'Истёк срок хранения части суточных итогов.',
    late_limit:'Достигнут лимит связей для уточнения ответов.',
    late_expired:'Истёк срок сверки позднего ответа.',
    late_ambiguous:'Поздний ответ не удалось однозначно связать с вызовом.',
    late_unmatched:'Для позднего ответа не найдена связь с вызовом.',
    storage_pressure:'Для хранения статистики недостаточно места.'
  };
  const box=el('div','daily-coverage',small('Суточные итоги с '+d.from.slice(0,10)+' до '+d.to.slice(0,10)+' UTC. Верхняя граница исключена. Начало учёта '+date(d.since)+' UTC.'),
    d.incomplete_day?small('Текущий день ещё не завершён.'):null);
  if(d.partial){
    const reason=Object.hasOwn(reasons,d.reason)?reasons[d.reason]:'Сведения за часть периода отсутствуют.';
    const gap=d.gap && Date.parse(d.gap)>=Date.parse(d.from)?' Последний пропуск '+date(d.gap)+' UTC.':'';
    box.append(el('p','warn','Неполные данные. '+reason+gap));
  }
  return box;
}

function filters(route,p) {
  const form=el('form','filters');
  const daily=p.daily==='1';
  const fields={from:'С · UTC',to:'До · UTC, исключая',project:'Проект',channel:'Канал',tool:'Инструмент',outcome:'Итог'};
  if(daily)Object.assign(fields,dimensions);
  for(const [name,title] of Object.entries(fields)){
    const input=el(name==='outcome'||name==='mode'?'select':'input');
    input.name=name;
    if(name==='outcome') for(const v of ['',...outcomes]) input.add(new Option(v?label(v):'Все',v));
    else if(name==='mode')for(const v of ['',...Object.keys(toolModes),'~'])input.add(new Option(v?groupName(name,v):'Все',v));
    else if(name==='from'||name==='to'){input.type=daily?'date':'datetime-local';input.step='1'}
    else input.placeholder=name==='project'?'ID или ~':Object.hasOwn(dimensions,name)?'Версия или ~':'Все';
    const value=p[name]||'';
    input.value=input.type==='date'?value.slice(0,10):input.type==='datetime-local'?value.replace(/Z$/,''):value;
    form.append(el('label','',title,input));
  }
  form.append(el('button','','Применить'),link('Сбросить',route,daily?{daily:1}:{}));
  form.oninput=()=>form.elements.to.setCustomValidity('');
  form.onsubmit=e=>{
    e.preventDefault();
    const values=Object.fromEntries(new FormData(form));
    if(daily){
      values.daily='1';
      if(values.from && values.to && values.from>=values.to){
        form.elements.to.setCustomValidity('Укажите день после начала периода. Верхняя граница не входит в отбор.');
        form.reportValidity();
        return;
      }
    }else if(route==='stats'){
      if(p.diagnostics==='1')values.diagnostics='1';
      if(p.inventory==='1')values.inventory='1';
    }
    for(const k of ['from','to'])if(values[k])values[k]=daily?values[k]+'T00:00:00Z':new Date(values[k]+'Z').toISOString();
    location.hash=url(route,values);
  };
  return form;
}
function toolInventory(d,p) {
  const s=d.inventory;
  const toggle=link(s?'Скрыть доступность инструментов':'Показать доступность инструментов','stats',{...p,inventory:s?'':'1'});
  toggle.setAttribute('aria-expanded',String(!!s));
  const box=el('div','inventory',toggle);
  if(!s)return box;
  const intervals=s.Intervals||[];
  box.append(el('h2','','Доступность инструментов'),
    small('Время в UTC. Конец интервала исключён. Число вызовов учитывает отборы и сохранённую историю.'),
    small('Ответ на tools/list подтверждает выдачу каталога клиенту. Неизвестно, показал ли клиент список модели.'));
  if(p.tool)box.append(link('Все инструменты','stats',{...p,tool:''}));
  if(s.Partial)box.append(el('p','warn','Данные о публикации неполны. Для части периода доступность неизвестна.'));
  if(s.Truncated)box.append(el('p','warn','Показана часть интервалов. Уточните период или канал.'));
  if(!intervals.length)box.append(el('p','empty','Нет сведений о каталоге для этих отборов.'));
  const state=t=>t.State==='published'?'Опубликован':t.State==='absent'?'Нет в каталоге':'Неизвестно';
  for(const i of intervals){
    const tools=i.Tools||[];
    const mode=groupName('mode',i.Mode||'~');
    const summary=el('summary','',el('strong','',i.Channel),' · ',mode,' · ',date(i.From),' — ',i.To?date(i.To):'по настоящее время');
    if(p.tool && tools.length===1){
      const t=tools[0];
      summary.append(small(t.Name+' · '+state(t)+(t.Calls==null?'':' · Вызовов '+t.Calls)));
    }
    const item=el('details','',summary);
    const fill=()=>{
      if(item.childElementCount>1)return;
      item.append(facts({
        'Проект':i.Project||'Без проекта','Версия прокси':i.Version||null,'Сборка прокси':i.Build||null,'Версия EPF':i.EPF||null,
        'Выдача каталога клиенту':date(i.Listed),'Последнее наблюдение':date(i.Observed),
        'Выдача команды при наблюдении':i.Ready==null?'Неизвестно':i.Ready?'Доступна':'Недоступна'
      }),tools.length?table(['Инструмент','Публикация','Вызовы'],tools.map(t=>[
        p.tool?t.Name:link(t.Name,'stats',{...p,tool:t.Name}),state(t),t.Calls??'—'
      ])):small(i.Mode?'Каталог пуст.':'Сведения об инструментах отсутствуют.'));
    };
    item.ontoggle=()=>{if(item.open)fill()};
    item.open=intervals.length===1;
    box.append(item);
  }
  return box;
}
function toolDiagnostics(d,p) {
  const s=d.diagnostics;
  const box=el('div','',link(s?'Скрыть диагностику':'Показать диагностику инструментов','stats',{...p,diagnostics:s?'':'1'}));
  if(!s)return box;
  const pairs=Object.entries(s.Tools).sort(([,a],[,b])=>b.Calls-a.Calls);
  const tool=name=>link(name,'log',{...p,diagnostics:'',tool:name});
  const times=v=>v.Count?el('div','',ms(v.P50)+' / '+ms(v.P95),small('Замеров '+v.Count)):'—';
  box.append(el('h2','','Диагностика инструментов'),
    el('p',s.Truncated?'warn':'',(s.Truncated?'Последние ':'В выборке ')+s.Count+' из '+d.totals.Count+'. Отборы и пропуски журнала влияют на выборку.'),
    small('Успешный вызов MCP может вернуть статус. Исходы 1С считаются только для наблюдавшихся выдач. Выдача сама по себе не подтверждает вход в 1С.'),
    table(['Инструмент','Вызовы','Успех MCP','Чтения статуса','Повторы по ключу','Выдачи','Ответы','Поздние','Только итог'],
      pairs.map(([k,v])=>[tool(k),v.Calls,v.MCPSuccess,v.Lookups,v.Reused,v.Dispatched,v.Receipts,v.Late,v.SummaryOnly])),
    el('h2','','Исходы выданных команд'),
    table(['Инструмент','Успех','Ошибка','Отказ','Исход неизвестен','В работе','Нет подтверждения'],
      pairs.filter(([,v])=>v.Dispatched).map(([k,v])=>[tool(k),v.Succeeded,v.Failed,v.Rejected,v.Unknown,v.Pending,v.Unconfirmed])),
    el('h2','','Время · медиана / 95-й процентиль'),
    small('Поздний ответ приходит после завершения ожидания MCP. Время от выдачи до ответа включает ожидание пользователя.'),
    table(['Инструмент','Вызов MCP','До выдачи','Выдача до ответа','По данным 1С'],
      pairs.map(([k,v])=>[tool(k),times(v.MCP),times(v.BeforeDispatch),times(v.RoundTrip),times(v.Execution)])));
  return box;
}
function list(route,p,d) {
  const stats=route==='stats';
  const daily=p.daily==='1';
  const baseParams={...p,page:'',version:d.version};
  if(daily && d.from && d.to)Object.assign(baseParams,{from:d.from,to:d.to});
  const jump=daily?(stats?
    (d.saved?link('Карточек в журнале · '+d.saved+' →','log',baseParams):small('Карточек в журнале не осталось')):
    link('← К суточным итогам','stats',baseParams)):
    link(stats?'В журнал →':'Статистика →',stats?'log':'stats',baseParams);
  const section=el('section','',heading(stats?'Статистика':'Журнал команд',el('span','count',stats?d.totals.Count:d.count),jump,button('Обновить',refresh)),
    d.terminal_history?link(stats?'Статистика терминалов':'Журнал терминалов',route,{scope:'terminals'}):null,
    stats?reportModes(baseParams):daily?small('Сохранённые карточки из суточных итогов.'):null,
    filters(route,baseParams),daily?dailyCoverage(d):coverage(d),
    p.measured==='1'?small('Только успешные и ошибочные вызовы с измеренной длительностью'):null);
  if(stats) {
    const t=d.totals;
    const metric=(title,value,filter,note)=>{
      const card=el('div','',small(title),el('strong','',value),small(note));
      if(daily && (filter.measured || !filter.outcome && !d.saved)){
        card.className='metric';
        return card;
      }
      return link(card,daily && filter.outcome?'stats':'log',{...baseParams,...filter},'metric');
    };
    section.append(el('div','metrics',
      metric('Вызовов',t.Count,{},daily?'Сохранилось карточек '+d.saved:'За выбранный период'),
      metric('Ошибки',t.Errors,{outcome:'error'},percent(t.Rate)+' · из '+(t.Success+t.Errors)),
      metric('Среднее время',ms(t.Average),{measured:'1'},'Замеров '+t.Measured+' · пропусков '+(t.Success+t.Errors-t.Measured)),
      metric('Выполняются',t.Active,{outcome:'active'},'Сейчас'),
      metric('Неизвестный итог',t.Unknown,{outcome:'unknown'},'Нужна проверка')));
    const groups={outcome:'Исходы',tool:'Инструменты',project:'Проекты',channel:'Каналы',day:'По дням · UTC'};
    if(daily){
      Object.assign(groups,dimensions);
      section.append(small('Название группы отбирает её итоги. Число карточек открывает сохранившиеся записи журнала. Для неизвестной версии укажите ~.'));
    }else section.append(toolInventory(d,baseParams),toolDiagnostics(d,baseParams));
    const columns=['Группа','Вызовы','Доля вызовов','Ошибки','Доля ошибок','Среднее','Замеры'];
    if(daily)columns.splice(2,0,'Карточки');
    for(const [key,title] of Object.entries(groups)) {
      const pairs=Object.entries(d.groups[key]||{}).sort(([a,x],[b,y])=>key==='day'?b.localeCompare(a):y.Count-x.Count);
      section.append(el('h2','',title),table(columns,pairs.map(([v,g])=>{
        const target={...baseParams,[key]:v};
        if(key==='day') {
          delete target.day;
          const start=Date.parse(v+'T00:00:00Z');
          target.from=new Date(Math.max(start,p.from?Date.parse(p.from):0)).toISOString();
          target.to=new Date(Math.min(start+86400000,p.to?Date.parse(p.to):Infinity)).toISOString();
        }
        const bar=el('progress');bar.max=t.Count;bar.value=g.Count;
        const group=link(groupName(key,v),daily?'stats':'log',target);
        const row=[group,g.Count,el('div','bar',bar,percent(g.Count/t.Count)),g.Errors,percent(g.Rate),ms(g.Average),g.Measured];
        if(daily){
          const saved=d.saved_groups[key]?.[v];
          const cardLink=saved>0?link(saved,'log',target):0;
          if(saved>0)cardLink.setAttribute('aria-label',group.textContent+' · карточек в журнале '+saved);
          row.splice(2,0,cardLink);
        }
        return row;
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
  if(r.DeliveryStatus==='reconciled')return label('reconciled_unknown');
  if(r.OperationState==='awaiting_approval')return label(r.OperationState);
  if(r.AckPending)return 'Квитанция не подтверждена';
  if(['queued','running'].includes(r.OperationState))return label(r.OperationState);
  if(r.ExecutionOutcome==='unknown' || r.Outcome==='unknown')return 'Проверьте выполнение в 1С';
  if(r.DeliveryStatus && r.DeliveryStatus!=='stored')return [label(r.OperationState||r.ExecutionOutcome),label(r.DeliveryStatus)].join(' · ');
  if(r.Operation)return 'Операция · '+label(r.OperationState);
  if(r.Times?.stopped && r.Receipt)return 'Получен поздний ответ';
  if(r.Reason)return label(r.Reason);
  return r.Receipt?'Ответ 1С':r.Job?'Задание создано':'В прокси';
}
function back() {return button('← Назад',()=>{if(history.state?.inside)history.back();else location.hash='#log'})}
function card(d) {
  const r=d.call, times=r.Times;
  const debug=r.Tool.startsWith('debug_');
  const delivery={queued:'Передано в очередь формы',native:'Буфер встроенного сервера',unsupported:'Форма не согласовала приём событий',
    no_form:'Нет привязанной формы',ambiguous:'Найдено несколько форм',stale:'Подключение изменилось',unconfirmed:'Связь с формой не подтверждена'};
  const span=(a,b)=>times[a] && times[b]?ms(Math.max(0,Date.parse(times[b])-Date.parse(times[a]))):'Нет замера';
  const result=el('section','',heading(r.Tool,back(),button('Обновить',()=>render())),
    el('div','summary',badge(r.Outcome),summary(r)),facts({
      'Проект':projectCell(r.Info),'Канал':r.Channel.startsWith('@')?r.Channel:link(r.Channel,'channels',{channel:r.Channel}),'Назначение базы':base(r.Info),'Подключение':label(r.Info.connection),
      [debug?'ID вызова':'Вызов']:r.ID,'Транспорт MCP':r.Transport,
      ...(debug?{'Журнал формы':delivery[r.FormJournal]||'Сведения о доставке отсутствуют'}:{
        'Задание 1С':r.Job||'Не наблюдалось',...(!d.channel_status?{'Сеанс выдачи':r.Session||'Не наблюдался'}:{}),
        'Ответ 1С':r.Receipt?label(r.Receipt):'Не наблюдался','Исполнение по данным 1С':ms(r.Execution),
        'Очередь':span('queued','publishing'),'Ожидание подтверждения':span('approval','running'),'Выдача до ответа':span('dispatched','received')}),
      'Итог MCP':label(r.MCP),'Длительность вызова':ms(r.Duration),'Причина':r.Reason?label(r.Reason):'—'
    }));
  if(r.Operation || r.DeliveryStatus)result.append(el('h2','','Исполнение и доставка'),facts({
    'Исход исполнения':label(r.ExecutionOutcome),'Доставка':label(r.DeliveryStatus),
    ...(r.AckPending?{'Квитанция':'Подтверждение ещё не получено'}:{}),
    'Полный ответ':r.ResultAvailable==null?(r.DeliveryStatus==='stored'?'Получен на момент записи':'Нет сведений'):r.ResultAvailable?'Доступен':'Недоступен',
    'Причина недоступности':r.ResultReason?label(r.ResultReason):'—'
  }));
  if(d.channel_status)result.append(el('h2','','Канал сейчас'),dvcFacts(d.channel_status));
  result.append(el('h2','','Ход команды · UTC'));
  const line=el('ol','timeline');
  for(const k of r.Order || Object.keys(times).sort((a,b)=>Date.parse(times[a])-Date.parse(times[b])))line.append(el('li','',el('time','',date(times[k])),el('span','',label(k))));
  if(debug) {
    result.append(line,small('Для сверки с журналом формы 1С используйте ID вызова. На точке останова форма обновится после продолжения. Длительность относится к команде.'));
    return result;
  }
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
  info['Разрешение управления']=!d.monitor.allow_management?'Выключено':'Включено';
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
  if(poll && document.querySelector('dialog[open]'))return;
  const seq=++serial;
  const [key,query]=location.hash.slice(1).split('?');
  const route=['log','stats','call','settings'].includes(key)?key:'channels';
  const q=new URLSearchParams(query), p=Object.fromEntries(q);
  const agents=(route==='log'||route==='stats') && p.scope==='terminals';
  if(agents)q.delete('scope');
  if(route==='channels'){
    q.delete('type');
    if(poll && document.activeElement?.matches('.channel-filter select'))return;
  }
  if(!poll && view.dataset.route!==route) view.replaceChildren();
  try {
    const headers=sessionStorage.monitorToken?{Authorization:'Bearer '+sessionStorage.monitorToken}:{};
    const res=await fetch('/ui/'+(agents?'terminals':route)+'?'+q,{headers,signal:AbortSignal.timeout(4500)});
    if(seq!==serial)return;
    if(res.headers.get('X-Monitor-Error')==='password-unavailable'){signIn(true);return}
    if(res.status===401){signIn();return}
    login.hidden=true; login.replaceChildren(); $('nav').hidden=false;
    for(const a of document.querySelectorAll('nav a'))a.classList.toggle('selected',a.hash==='#'+(route==='call'?'log':route));
    health.className='online';health.textContent='Прокси на связи · '+new Date().toLocaleTimeString('ru');
    if(!res.ok){
      const msg={404:'Запись недоступна или срок хранения истёк.',409:'Выборка изменилась. Обновите данные для сверки.',503:'История недоступна. Сбор данных прерван.'}[res.status]||'Проверьте отборы.';
      view.replaceChildren(el('p','warn',msg),route==='call'?back():button('Обновить',refresh));
      if(p.daily==='1' && res.status===400)view.append(link('Сбросить отборы','stats',{daily:'1'}));
      return;
    }
    const d=await res.json();
    if(seq!==serial)return;
    if(d.version && !p.version)history.replaceState(history.state,'',url(route,{...p,version:d.version}));
    view.replaceChildren(agents?terminalHistory(route,p,d):route==='settings'?settings(d,p):route==='channels'?channels(d,p):route==='call'?card(d):list(route,p,d));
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
