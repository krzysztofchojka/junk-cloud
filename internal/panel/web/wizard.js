// Kreator serwera: domena, HTTPS, porty i dyski, krok po kroku. Dotyczy
// serwera, z którym panel jest połączony. Pomocnicze funkcje daje app.js.
export function makeWizard({h,api,btn,field,inp,card,st,copy,toast,state,redraw,provForm,provTable,go,totp,kit}){
 let step=0,role='',info=null,domain='',ip='',way='',res=null,busy='',note='',taken='',chg=false,on='';
 const STEPS=['Rola','Domena','HTTPS','Sprawdzenie','Dyski','Gotowe'];
 const me=()=>state().nodes.find(n=>n.me);
 const nat=()=>role==='nat';
 const to=n=>{step=n;note='';res=n===3?res:null;redraw();scrollTo(0,0)};
 // W sieci bez domeny kroki 1–3 nie mają sensu dla serwera za NAT-em.
 const next=()=>to(nat()&&step===0?4:step+1),back=()=>to(nat()&&step===4?0:step-1);
 async function load(){info=await api('setup');ip=ip||info.ip;domain=domain||info.addr.domain||'';if(!way&&info.https)way='own';if(info.addr.s3)role=role||'public'}
 const act=async(what,f)=>{busy=what;note='';redraw();try{await f()}catch(e){note=h('div.note.err',{role:'alert'},e.message)}busy='';redraw()};
 const opt=(name,cur,k,title,text,set)=>h('label.opt',{},h('input',{type:'radio',name,value:k,checked:cur===k,onchange:()=>{set(k);redraw()}}),h('span',{},h('b',{},title),h('small',{},text)));
 const foot=(ok,skip)=>h('div.wfoot',{},step>0&&btn('Wstecz',back),h('span.sp'),!ok&&skip&&btn(skip,next),step<5&&btn('Dalej',next,'.pri',{disabled:!ok||!!busy}));

 function roleStep(){return[h('p',{},'Jak ten serwer będzie dostępny?'),h('div.opts',{},
   opt('rola',role,'public','Publiczny serwer','Ma publiczny adres IP albo przekierowany port 443. Aplikacje i panel łączą się z nim z internetu.',v=>role=v),
   opt('rola',role,'nat','Tylko dyski (za NAT-em)','Bez domeny i otwartych portów. Udostępnia sieci swoje dyski, a z zewnątrz korzysta się z nich przez publiczne serwery. W sieci lokalnej działa normalnie.',v=>role=v)),
  nat()&&h('div.note.warn',{},'To nadal pełny serwer: ma klucze i całą bazę sieci. Na cudzym komputerze go nie stawiaj. Znajomemu wyślij zaproszenie do skarbca (Serwery → Zaproś znajomego z dyskiem).'),
  nat()&&(info.peers?h('div.note',{},st('ok','Połączony z siecią'),' Serwer sam łączy się na zewnątrz przez port 443, więc na routerze nic nie ustawiasz.'):h('div.note.warn',{},'Nie widzę innych serwerów. Serwer za NAT-em ma sens tylko w sieci z co najmniej jednym publicznym.')),
  foot(role&&(!nat()||info.peers>0),nat()&&'Pomiń mimo to')]}

 function domainStep(){const suf=info.site?'.'+info.site:'',d=inp('d',suf&&domain.endsWith(suf)?domain.slice(0,-suf.length):domain,{placeholder:suf?'abc0':'abc0.example.com'}),i=inp('ip',ip,{placeholder:'203.0.113.5'});
  const read=()=>{domain=d.value.trim().toLowerCase();if(domain&&suf&&!domain.endsWith(suf))domain+=suf;ip=i.value.trim()};
  d.addEventListener('input',()=>{read();more.disabled=!domain});i.addEventListener('input',read);
  const set=rep=>act('dns',async()=>{taken='';const r=await api('dns/set',{Domain:domain,IP:ip,Replace:!!rep});if(r.taken){taken=r.taken;return}toast('Rekord DNS ustawiony.');step=2});
  const tok=inp('t','',{type:'password',placeholder:'token'});
  const more=btn('Dalej',next,info.dns?'':'.pri',{disabled:!domain});
  return[h('div.two',{},field('Nazwa serwera w domenie',suf?h('div.suf',{},d,h('span.muted',{},suf)):d),field('Publiczny adres IP',i,'Wykryty automatycznie. Popraw, jeśli serwer przyjmuje ruch na innym.')),
   info.dns&&!chg?[h('p',{},'Kreator ustawi w Cloudflare rekord „DNS only” w strefie ',h('b',{},info.zone),'. ',btn('Zmień token',()=>{chg=true;redraw()})),
     taken?h('div.note.warn',{},`${domain} ma już rekord ${taken}. Zmiana skieruje tę nazwę na ${ip} i odłączy to, co działa tam teraz. `,btn('Zmień na '+ip,()=>set(true),'.bad')):btn(busy==='dns'?'Ustawiam…':'Ustaw rekord w Cloudflare',()=>set(),'.pri',{disabled:!!busy}),
     h('p.hint',{},'Rekord już istnieje albo dodasz go ręcznie? Wybierz „Dalej”.')]
   :[card('Automatycznie: token Cloudflare',h('div.b',{},h('ol',{},h('li',{},'Otwórz ',h('a',{href:'https://dash.cloudflare.com/profile/api-tokens',target:'_blank',rel:'noopener'},'dash.cloudflare.com → API Tokens'),' i wybierz Create Token.'),h('li',{},'Przy szablonie „Edit zone DNS” kliknij Use template.'),h('li',{},'W Zone Resources wybierz Include → Specific zone → swoją domenę.'),h('li',{},'Continue to summary → Create Token i skopiuj token.')),
      field('Token',tok,'Zapisany zaszyfrowany, wspólny dla wszystkich serwerów. Podajesz go raz.'),btn('Sprawdź i zapisz token',()=>{read();act('tok',async()=>{const v=tok.value.trim();if(!v)throw new Error('Wklej token.');await api('dns/token',{Token:v,Domain:domain});chg=false;await load();toast('Token zapisany.')})},'.pri',{disabled:!!busy}),info.dns&&[' ',btn('Anuluj',()=>{chg=false;redraw()}),' ',btn('Usuń zapisany token',()=>act('tok',async()=>{await api('dns/token',{Token:''});chg=false;await load();toast('Token usunięty z sieci. Unieważnij go też w Cloudflare.')}),'.bad')])),
     card('Ręcznie',h('div.b',{},h('p',{},'Dodaj u operatora domeny rekord:'),h('p',{},'Typ A, nazwa ',h('b',{},domain||'abc0'+(suf||'.example.com')),', adres ',copy(ip||'publiczne IP'),', w Cloudflare „DNS only” (szara chmurka).')))],
   note,h('div.wfoot',{},btn('Wstecz',back),h('span.sp'),more)]}

 function httpsStep(){const lan=(info.s3||'').split(',').map(x=>x.trim()).filter(Boolean),far=lan.filter(x=>!x.startsWith('127.')),near=lan.find(x=>x.startsWith('127.')||x.startsWith('0.0.0.0'));
  const nginx=`server {
    listen 443 ssl;
    server_name ${domain};
    ssl_certificate     /etc/letsencrypt/live/${domain}/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/${domain}/privkey.pem;

    location / {
        proxy_pass http://${(near||far[0]||'127.0.0.1:7771').replace('0.0.0.0','127.0.0.1')};
        proxy_http_version 1.1;
        proxy_set_header Host $http_host;
        proxy_set_header Upgrade $http_upgrade;       # połączenia między serwerami
        proxy_set_header Connection $http_connection;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Real-IP $remote_addr;
        client_max_body_size 0;
        proxy_request_buffering off;
        proxy_buffering off;
        proxy_read_timeout 1h;
        proxy_send_timeout 1h;
    }
}`;
  return[h('p',{},'Kto obsługuje HTTPS dla ',h('b',{},domain),'?'),h('div.opts',{},
   opt('https',way,'own','junk-cloud sam','Najprościej, gdy na tym komputerze nic nie używa portu 443. Certyfikat Let\u2019s Encrypt pobierze się i odnowi sam. Port 80 nie jest potrzebny.',v=>way=v),
   opt('https',way,'proxy','Mam już proxy','nginx, Nginx Proxy Manager, Caddy albo Traefik na tym lub innym komputerze.',v=>way=v)),
   way==='own'&&(info.https===domain?h('div.note',{},st('ok','Port 443 działa na tym serwerze'),' Certyfikat pobierze się przy pierwszym połączeniu.'):btn(busy==='https'?'Włączam…':'Włącz HTTPS na porcie 443',()=>act('https',async()=>{await api('setup/https',{Domain:domain});await load()}),'.pri',{disabled:!!busy})),
   way==='proxy'&&[info.https&&h('p',{},'Własny HTTPS jest włączony i zajmuje port 443. ',btn('Wyłącz go',()=>act('https',async()=>{await api('setup/https',{Domain:''});await load()}))),
    card('Nginx Proxy Manager',h('div.b',{},h('ol',{},h('li',{},'Hosts → Add Proxy Host, Domain Names: ',copy(domain)),h('li',{},'Scheme http, Forward: ',far.length?far.map(copy):h('span',{style:'color:var(--amber)'},'S3 słucha tylko na '+(near||'127.0.0.1')+'. Dopisz adres tego serwera w sieci lokalnej do [s3] listen w /etc/junk-cloud/config.toml i uruchom usługę ponownie.')),h('li',{},'Włącz „Websockets Support”, wyłącz „Cache Assets”.'),h('li',{},'SSL → Request a new SSL Certificate, Force SSL.'),h('li',{},'Advanced: ',copy('client_max_body_size 0; proxy_request_buffering off; proxy_buffering off; proxy_read_timeout 1h; proxy_send_timeout 1h;'))))),
    card('nginx',h('div.b',{},h('pre',{},nginx),btn('Kopiuj',()=>navigator.clipboard?navigator.clipboard.writeText(nginx).then(()=>toast('Skopiowano.')):toast('Zaznacz i skopiuj ręcznie.',true))))],
   note,foot(way==='proxy'||way==='own'&&info.https===domain)]}

 // Certyfikat przy pierwszym połączeniu powstaje kilka sekund, więc próbujemy kilka razy.
 const check=()=>act('check',async()=>{for(let i=0;i<(way==='own'?6:1);i++){res=await api('setup/check',{Domain:domain,IP:ip});if(res.ok||res.error)break;if(i<5&&way==='own'){redraw();await new Promise(r=>setTimeout(r,5000))}}await load();if(res.ok)toast('Serwer jest dostępny z internetu.')});
 function checkStep(){const v=me().svc||{},op=p=>!res?st('warn','nie sprawdzono'):res.open[p]?st('ok','otwarty'):st('err','zamknięty');
  const row=(p,t,need,s)=>h('tr',{},h('td',{'data-l':'Port'},h('b',{},p)),h('td',{'data-l':'Do czego'},t),h('td',{'data-l':'Potrzebny?'},need),h('td',{'data-l':'Z zewnątrz'},s));
  const port=x=>(x||'').split(',')[0].split(':').pop(),svc=(k,l)=>v[k]&&row(port(v[k])+' TCP',l,'tylko jeśli chcesz go z internetu',!res?st('warn','nie sprawdzono'):res.addr[k]?st('ok','działa'):h('span.muted',{},res.notes?.[k]||'zamknięty'));
  return[h('p',{},'Otwórz w zaporze serwera, u dostawcy (np. Security List w Oracle) i na routerze:'),
   h('div.scroll',{},h('table.t',{},h('thead',{},h('tr',{},['Port','Do czego','Potrzebny?','Z zewnątrz'].map(x=>h('th',{},x)))),h('tbody',{},
    row('443 TCP','S3, API, panel i połączenia między serwerami','tak',op('443')),
    row('80 TCP','przekierowanie na HTTPS i certyfikat w proxy',way==='own'?'nie':'zależy od proxy',way==='own'&&res&&!res.open['80']?h('span.muted',{},'zamknięty, i dobrze'):op('80')),
    svc('sftp','SFTP'),svc('ftp','FTP (także porty 7780–7799)')))),
   h('p.hint',{},'Na routerze przekieruj port 443 na ',way==='proxy'?'komputer z proxy':'ten serwer','. Portów 7771 (S3) i 7772 (panel) nie otwieraj do internetu: nie mają szyfrowania. Port 7773 też nie jest potrzebny.'),
   h('p',{},btn(busy==='check'?'Sprawdzam z zewnątrz…':res?'Sprawdź ponownie':'Sprawdź',check,res?.ok?'':'.pri',{disabled:!!busy}),' ',h('span.muted',{},info.peers?'Sprawdza inny serwer sieci.':'Nie ma innego serwera, więc sprawdzam z tego. Wynik „zamknięty” może być błędny, gdy router nie wpuszcza na własny adres.')),
   res&&!busy&&(res.ok?h('div.note',{},st('ok','Działa: '+res.addr.s3),' Adres zapisany. Serwer pojawi się na liście aplikacji i w panelu.'):h('div.note.warn',{},h('b',{},'Jeszcze nie działa. '),res.error||('Pod '+domain+': '+(res.notes?.s3||'brak odpowiedzi')+'.'),h('ul',{},!res.error&&res.open['443']===false&&h('li',{},'Port 443 jest zamknięty: zapora, dostawca albo router.'),res.error&&h('li',{},'Rekord DNS bywa widoczny dopiero po kilku minutach.'),!res.error&&res.open['443']&&h('li',{},way==='proxy'?'Port jest otwarty, więc sprawdź w proxy domenę, adres docelowy i certyfikat.':'Port jest otwarty. Jeśli to nowy certyfikat, spróbuj za chwilę.'),way==='own'&&res.https_err&&h('li',{},'Certyfikat: ',h('span.mono',{},res.https_err))))),
   (res?.stranger||info.stranger)&&(()=>{const s=res?.stranger||info.stranger;return h('div.note.warn',{},h('b',{},'Zapytania przychodzą przez proxy '+s+'. '),'Jeśli to Twoje proxy, zaufaj mu. Inaczej limit nieudanych logowań potraktuje wszystkich jak jeden adres. ',btn('To moje proxy',()=>act('px',async()=>{await api('setup/proxy',{IPs:[...new Set([...(info.proxies||[]),s])]});await load();if(res)res.stranger=''})))})(),
   note,foot(res?.ok||info.addr.s3?.endsWith('//'+domain),'Pomiń na razie')]}

 function diskStep(){const mine=state().providers.filter(p=>p.node===me().id&&p.type==='local');
  return[h('p',{},'Dyski sieciowe (FileJump, S3 i inne) są wspólne dla całej sieci i pobrały się same. Dodać trzeba tylko foldery i dyski podłączone do tego komputera.'),
   h('p',{},h('b',{},mine.length?'Lokalne dyski tego serwera: '+mine.map(p=>p.name).join(', '):'Ten serwer nie ma jeszcze lokalnych dysków.')),
   h('p.hint',{},'Folder musi należeć do użytkownika usługi: ',h('span.mono',{},'sudo chown junkcloud: /mnt/macierz'),'. Folderów w /home program nie może zapisywać.'),
   btn('Dodaj folder lub dysk',()=>provForm(),mine.length?'':'.pri'),h('div',{style:'margin:14px 0'},provTable(false)),
   mine.length>0&&h('p.hint',{},'Dysk zacznie być używany, gdy dodasz go do bucketu: Buckety → Zmień.'),
   foot(!nat()||mine.length>0,'Pomiń')]}

 function doneStep(){const s=state(),a=info.addr.s3,row=(ok,t,x)=>h('div.wrow',{},st(ok?'ok':'warn',t),h('span.sp'),!ok&&x);
  return[row(info.peers>0||s.nodes.length===1,s.nodes.length===1?'Samodzielny serwer':info.peers?'Połączony z siecią':'Brak połączenia z innymi serwerami'),
   nat()?row(true,'Udostępnia dyski bez otwartych portów'):row(!!a,a?'Dostępny z internetu: '+a:'Nie ma działającej domeny',btn('Wróć do domeny',()=>to(1))),
   row(s.me.totp,s.me.totp?'2FA włączone':'2FA wyłączone',btn('Włącz 2FA',totp,'.pri')),
   row(s.kit.at&&s.kit.providers>=s.providers.length,s.kit.at?s.kit.providers>=s.providers.length?'Zestaw ratunkowy pobrany':'Zestaw ratunkowy jest nieaktualny':'Brak zestawu ratunkowego',btn('Pobierz zestaw ratunkowy',kit,'.pri')),
   a&&h('p',{style:'margin-top:14px'},'Zapisz adres panelu tego serwera na wypadek awarii Cloudflare: ',copy((me().urls.panel||[])[0]?.url||a+'/-/panel/')),
   h('div.wfoot',{},btn('Wstecz',back),h('span.sp'),btn('Zakończ',async()=>{
    // Po pierwszej instalacji panel idzie przez tymczasowy serwer kreatora.
    if(location.port==='7770'){await fetch('/setup/done',{method:'POST',headers:{'X-JC':'1'}}).catch(()=>{});const p=(me().urls.panel||[]).find(u=>u.scope!=='local');alert(p?'Gotowe. Panel tego serwera: '+p.url:'Gotowe. Panel działa na tym serwerze pod http://127.0.0.1:7772');if(p)location.href=p.url;return}
    step=0;info=null;go('serwery')},'.pri'))]}

 return()=>{const box=h('div');
  // Panel mógł w międzyczasie przejść na inny serwer: zaczynamy od nowa.
  if(on!==me().id){on=me().id;step=0;role=domain=ip=way=taken=note='';info=res=null}
  const paint=()=>box.replaceChildren(h('ol.steps',{},STEPS.map((t,i)=>nat()&&i>0&&i<4?null:h('li'+(i===step?'.on':i<step?'.ok':''),{'aria-current':i===step?'step':false},t))),h('section.card',{},h('div.b',{},[roleStep,domainStep,httpsStep,checkStep,diskStep,doneStep][step]())));
  if(info)paint();else{box.append('Wczytuję…');load().then(paint).catch(e=>box.replaceChildren(h('div.note.err',{},e.message)))}
  return[h('div.top',{},h('h1',{},'Kreator serwera '+me().name)),box]}}
