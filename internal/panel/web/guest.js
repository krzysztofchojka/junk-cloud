// Panel skarbca: strona dla znajomego, który udostępnia dysk. Pokazuje tylko
// to, co wie jego komputer: ile miejsca i ruchu, bez nazw i treści.
import {h} from './doc.js?v=V';
import {mascot} from './mascot.js?v=V';

const $=s=>document.querySelector(s),app=$('#app'),GB=2**30,MB=2**20;
const size=n=>{if(!n)return'0 B';const i=Math.min(5,Math.floor(Math.log2(n)/10));return(n/2**(10*i)).toLocaleString('pl',{maximumFractionDigits:i>2?1:0})+' '+['B','KiB','MiB','GiB','TiB','PiB'][i]};
const ago=t=>{if(!t)return'jeszcze nic';const s=Math.max(0,(Date.now()-t)/1000);return s<60?'przed chwilą':s<3600?Math.floor(s/60)+' min temu':s<86400?Math.floor(s/3600)+' godz. temu':new Date(t).toLocaleDateString('pl')};
const span=t=>{const m=Math.floor((Date.now()-t)/60000),d=Math.floor(m/1440),g=Math.floor(m/60)%24;return d?`${d} d ${g} godz.`:g?`${g} godz. ${m%60} min`:`${m} min`};
const st=(k,t)=>h('span.st.'+k,{},h('i'),t);
const btn=(t,f,c='')=>h('button'+c,{type:'button',onclick:f},t);
const card=(t,...b)=>h('section.card',{},h('div.h',{},h('h2',{},t)),b);
const field=(l,el,hint)=>h('label.f',{},h('span',{},l),el,hint&&h('small',{},hint));
const inp=(name,v='',a={})=>h('input',{name,value:v,autocomplete:'off',...a});
const table=(head,rows)=>h('div.scroll',{},h('table.t',{},h('thead',{},h('tr',{},head.map(x=>h('th',{},x)))),h('tbody',{},rows.map(r=>h('tr',{},r.map((x,i)=>h('td',{'data-l':head[i]},x)))))));
function toast(m,err){const t=h('div.toast'+(err?'.err':''),{},m);$('#toasts').append(t);setTimeout(()=>t.remove(),err?9000:4000)}
async function api(p,b){let r;try{r=await fetch('api/'+p,b===undefined?{cache:'no-store'}:{method:'POST',headers:{'X-JC':'1','Content-Type':'application/json'},body:JSON.stringify(b)})}catch{throw new Error('Program na tym komputerze nie odpowiada.')}
 const j=await r.json().catch(()=>({error:'Program na tym komputerze nie odpowiada.'}));if(r.status===401){login();throw Object.assign(new Error(j.error),{out:true})}if(!r.ok)throw new Error(j.error);return j}
function modal(title,body,ok,go,bad){const err=h('p',{role:'alert',style:'color:var(--danger)'}),close=()=>{m.remove();removeEventListener('keydown',esc);document.body.classList.remove('lock')},esc=e=>e.key==='Escape'&&close();
 const sub=h('button'+(bad?'.bad':'.pri'),{type:'submit'},ok);
 const f=h('form',{onsubmit:async e=>{e.preventDefault();if(sub.disabled)return;sub.disabled=true;err.textContent='';try{await go(new FormData(f));close();tick()}catch(x){err.textContent=x.message}sub.disabled=false}},h('h2',{},title),body,err,h('div.foot',{},btn('Anuluj',close),sub));
 const m=h('div.modal',{role:'dialog','aria-modal':'true'},f);document.body.append(m);document.body.classList.add('lock');addEventListener('keydown',esc);f.querySelector('input')?.focus()}

let timer,V,shell;
function login(){clearTimeout(timer);shell=null;document.querySelectorAll('.modal').forEach(m=>m.remove());document.body.classList.remove('lock');
 const er=h('p',{role:'alert',style:'color:var(--danger)'}),p=inp('p','',{type:'password',autocomplete:'current-password',required:true});
 app.replaceChildren(h('div.login',{},h('form',{onsubmit:async e=>{e.preventDefault();er.textContent='';try{await api('login',{Pass:p.value});start()}catch(x){er.textContent=x.message}}},h('div',{html:mascot('ok')}),h('h1',{},'Skarbiec'),field('Hasło panelu',p,'Ustawione przy instalacji.'),er,h('button.pri',{type:'submit'},'Zaloguj'))));p.focus()}

function face(v){const on=v.links.filter(l=>l.since).length;
 const bad=v.disks.filter(d=>d.error);
 if(bad.length)return['off',v.disks.length===1?'Dysk nie działa.':bad.length===v.disks.length?'Żaden dysk nie działa.':`Dysk ${bad[0].name} nie działa.`,bad.length>1?'Powody są na liście dysków.':bad[0].error];
 if(!v.ready)return['sync','Liczę pliki.','To trwa chwilę po każdym uruchomieniu.'];
 if(v.paused)return['slow','Drzemka.','Skarbiec jest wstrzymany: nic nie przyjmuje i nic nie oddaje.'];
 if(!on)return['off','Nie mam połączenia z siecią.','Próbuję co kilka sekund. Sprawdź internet, a jeśli działa, zapytaj właściciela sieci.'];
 if(v.leaving)return['sync','Pakujemy się.',v.files?'Właściciel sieci przenosi dane na inne dyski.':'Skarbiec jest pusty, możesz odinstalować program.'];
 if(v.used>v.quota*.98)return['slow','Pełno.','Nowe dane już się nie mieszczą. Możesz zwiększyć limit albo dodać dysk.'];
 if(v.in_speed||v.out_speed)return['sync','Noszę kawałki.','Pilnuję, żeby każdy trafił na swoje miejsce.'];
 return['ok','Pilnuję skarbca.','Wszystko działa.']}

const place=(name,path)=>h('div',{},name&&h('b',{},name),h('div.mono.muted',{style:'font-size:12px;overflow-wrap:anywhere'},path));
function disk(d){const x=d.quota?d.used/d.quota*100:0;
 return[place(d.name,d.path),
  h('div',{},d.error?st('err','nie działa'):!d.ready?st('warn','liczy pliki'):d.leaving?st('warn',d.files?'wycofywany, sieć przenosi dane':'wycofywany, już pusty'):st('ok','działa'),d.error&&h('div.muted',{style:'max-width:320px;font-size:12px;overflow-wrap:anywhere'},d.error)),
  h('div',{},h('div.bar',{},h('i'+(x>90?'.hot':''),{style:`width:${Math.min(100,x)}%`})),h('span.muted.num',{},`${size(d.used)} z ${size(d.quota)}`),!d.error&&h('div.muted',{style:'font-size:12px'},'wolne na dysku: '+size(d.free))),
  h('div.act',{},btn('Zmień limit',()=>modal('Limit: '+d.name,field('Udostępniam (GB)',inp('q',+(d.quota/GB).toFixed(2),{type:'number',min:1,step:'any',required:true}),'Mniej niż jest zajęte: stare dane zostaną, nowe nie wejdą.'),'Zapisz',async f=>{await api('vault/quota',{ID:d.id,Quota:Math.round(+f.get('q')*GB)});toast('Zapisano.')})),
   !d.main&&(d.leaving?[btn('Jednak zostaje',()=>go(()=>api('vault/disk/leave',{ID:d.id,On:false}),'Dysk znowu przyjmuje dane.')),btn('Usuń z listy',()=>leave(d),'.bad')]
    :btn('Wycofaj',()=>modal('Wycofać dysk '+d.name+'?',h('div',{},h('p',{},'Pusty dysk zniknie z sieci od razu. Jeśli są na nim dane, przestanie przyjmować nowe, a właściciel sieci dostanie wiadomość, żeby je przenieść.'),h('p',{},'Nie odłączaj dysku, dopóki leżą na nim dane sieci.')),'Wycofaj',()=>leave(d),true),'.bad')))]}
const leave=d=>go(async()=>{const r=await api('vault/disk/leave',{ID:d.id,On:true});return r.gone?'Dysk zniknął z sieci. Folder junk-cloud-skarbiec na nim możesz skasować.':'Na dysku są jeszcze dane albo używa go bucket. Zniknie, gdy sieć go zwolni.'});
async function go(f,m){try{const r=await f();toast(m||r);await tick()}catch(e){e.out||toast(e.message,true)}}
function addDisk(){modal('Dodaj dysk',h('div',{},h('p',{},'Kolejny dysk tego komputera. Zaproszenie nie jest potrzebne: właściciel sieci zobaczy go od razu, a jeśli masz tu konto, możesz na nim tworzyć własne buckety.'),
  field('Nazwa',inp('n','',{required:true,maxlength:30,placeholder:'np. backup'})),
  field('Folder',inp('p','',{required:true,placeholder:'/mnt/backup'}),h('span',{},'Pełna ścieżka na tym dysku. Dysk musi być zamontowany, a program musi mieć prawo zapisu: ',h('span.mono',{},'sudo chown junkcloud: /mnt/backup'))),
  field('Udostępniam (GB)',inp('q','',{type:'number',min:1,step:'any',required:true})),
  h('p.hint',{},'Dysk USB z exFAT lub NTFS: chown nic nie da, prawa ustala się przy montowaniu. Jeśli to będzie potrzebne, dostaniesz tu dokładną podpowiedź.')),
  'Dodaj dysk',async d=>{await api('vault/disk',{Name:d.get('n'),Path:d.get('p'),Quota:Math.round(+d.get('q')*GB)});toast('Dysk dodany.')})}

function live(v){const [k,a,b]=face(v);
 const days=[...Array(7)].map((_,i)=>{const d=new Date();d.setDate(d.getDate()-i);return[d,d.toLocaleDateString('sv')]});
 shell.face.replaceChildren(h('div.b',{},h('div',{html:mascot(k)}),h('div',{},h('div.say',{},a),h('div.muted',{},b))));
 shell.stats.replaceChildren(card('Dyski, które udostępniasz',table(['Dysk','Stan','Zajęte',''],v.disks.map(disk)),h('div.b',{},btn('Dodaj dysk',addDisk,'.pri'))),
  h('div.stats',{},[[v.files.toLocaleString('pl'),'zaszyfrowanych kawałków'],[size(v.in_speed)+'/s','przyjmuję teraz'],[size(v.out_speed)+'/s','oddaję teraz'],[size(v.in),'przyjęte łącznie'],[size(v.out),'oddane łącznie'],[span(v.started),'działa bez przerwy']].map(([n,l])=>h('div',{},h('b.num',{},n),h('span',{},l)))),
  card('Połączenia z siecią',table(['Serwer','Stan'],v.links.map(l=>[h('span.mono',{},l.addr.replace('https://','')),l.since?st('ok','połączony od '+span(l.since)):h('div',{},st('err','brak połączenia'),l.error&&h('div.muted',{style:'font-size:12px;overflow-wrap:anywhere'},l.error))]))),
  card('Ostatnie 7 dni',table(['Dzień','Przyjęte','Oddane'],days.map(([d,key],i)=>{const t=v.days?.[key]||{};return[i?d.toLocaleDateString('pl',{weekday:'short',day:'numeric',month:'short'}):'dzisiaj',size(t.in),size(t.out)]})),h('p.hint',{style:'padding:0 14px 12px'},`Ostatni ruch: ${ago(v.last)}. Skarbiec działa od ${new Date(v.since).toLocaleDateString('pl')}.`)))}

function settings(v){const set=x=>api('vault/set',{Rate:V.rate_bps,Paused:V.paused,...x});
 const act=(f,m)=>async()=>{try{await f();toast(m);await tick();acts()}catch(e){e.out||toast(e.message,true)}};
 const box=h('div'),acts=()=>box.replaceChildren(h('div.acts',{},
   btn(V.paused?'Wznów':'Wstrzymaj',act(()=>set({Paused:!V.paused}),V.paused?'Skarbiec znowu działa.':'Skarbiec wstrzymany.'),V.paused?'.pri':''),
   V.leaving?btn('Jednak zostaję',act(()=>api('vault/leave',{On:false}),'Super! Sieć już o tym wie.'),'.pri')
    :btn('Chcę zakończyć',()=>modal('Zakończyć współpracę?',h('div',{},h('p',{},'Skarbiec przestanie przyjmować nowe dane, a właściciel sieci dostanie wiadomość i przeniesie resztę na inne dyski. Zostaw program włączony, aż licznik kawałków spadnie do zera.'),h('p',{},'Możesz to cofnąć w każdej chwili.')),'Zakończ współpracę',async()=>{await api('vault/leave',{On:true});await tick();acts()},true),'.bad'),
   btn(V.manual?'Zezwól na aktualizacje':'Wyłącz zdalne aktualizacje',V.manual?act(()=>api('vault/manual',{On:false}),'Właściciel sieci może znowu aktualizować program.'):()=>modal('Wyłączyć zdalne aktualizacje?',h('p',{},'Właściciel sieci nie zaktualizuje już tego programu za Ciebie. Poprawki bezpieczeństwa trzeba będzie instalować ręcznie, poleceniem z instrukcji.'),'Wyłącz',async()=>{await api('vault/manual',{On:true});await tick();acts()})),
   btn('Nowe zaproszenie',()=>modal('Nowe zaproszenie',h('div',{},h('p',{},'Przydaje się, gdy właściciel sieci zmienił serwery albo ponownie Cię zaprasza. Dane i ustawienia zostają.'),field('Zaproszenie',inp('t','',{required:true,placeholder:'jcg1.…'}))),'Połącz',async d=>{await api('vault/token',{Token:d.get('t')});toast('Połączono. Serwery odezwą się w kilka sekund.')})),
   btn('Zmień hasło',()=>modal('Zmiana hasła',h('div',{},field('Obecne hasło',inp('o','',{type:'password',autocomplete:'current-password',required:true})),field('Nowe hasło',inp('n','',{type:'password',autocomplete:'new-password',required:true,minlength:10}),'Co najmniej 10 znaków.'),field('Powtórz nowe hasło',inp('n2','',{type:'password',autocomplete:'new-password',required:true}))),'Zmień hasło',async d=>{if(d.get('n')!==d.get('n2'))throw new Error('Nowe hasła się różnią.');await api('vault/pass',{Old:d.get('o'),New:d.get('n')});toast('Hasło zmienione.')}))));
 const f=h('form',{onsubmit:async e=>{e.preventDefault();const d=new FormData(f);await act(()=>set({Rate:Math.round((+d.get('r')||0)*MB)}),'Zapisano.')()}},
  field('Limit prędkości (MB/s)',inp('r',v.rate_bps?+(v.rate_bps/MB).toFixed(2):'',{type:'number',min:.1,step:'any'}),'Wspólny dla wysyłania i pobierania na wszystkich dyskach. Puste = bez limitu.'),h('button.pri',{type:'submit'},'Zapisz'));
 acts();return card('Ustawienia',h('div.b',{},f,box))}

const about=v=>card('Co tu właściwie leży?',h('div.b',{},
 h('p',{},'Zaszyfrowane kawałki plików, bez nazw i bez klucza. Klucz nigdy nie trafia na ten komputer, więc ani Ty, ani nikt, kto przejmie ten dysk, ich nie odczyta. Z tego samego powodu ten panel nie pokaże, co to za pliki.'),
 h('p',{},'Druga strona też niczego nie zobaczy: sieć może zapisywać, czytać i usuwać tylko wewnątrz folderu junk-cloud-skarbiec na każdym z dysków i nie ma dostępu do reszty komputera.'),
 h('p',{},'Program sam łączy się na zewnątrz przez port 443. Na routerze nic nie trzeba otwierać. Właściciel sieci widzi adres IP tego komputera, zajęte miejsce i wersję programu.'),
 h('p',{},'Właściciel sieci może zdalnie zaktualizować ten program, ale tylko do nowszego wydania z podpisem autora. Niczego innego tu nie uruchomi. Możesz to wyłączyć w ustawieniach.'),
 h('p.hint',{},'Nie zmieniaj ani nie usuwaj plików w tych folderach, dopóki sieć z nich korzysta. Wersja programu: '+v.version+'.')));

async function tick(){clearTimeout(timer);try{V=await api('vault');if(!shell)build();if(String(getSelection())==='')live(V);$('.lost')?.remove()}
 catch(e){if(e.out)return;if(!shell)app.replaceChildren(h('div.login',{},h('div',{},h('div',{html:mascot('off')}),h('p',{},e.message))));else if(!$('.lost'))$('main').prepend(h('div.note.err.lost',{role:'alert'},e.message))}
 clearTimeout(timer);timer=setTimeout(tick,document.hidden?15000:3000)}
function build(){shell={face:h('section.card.mascot'),stats:h('div')};
 const wiz=/770$/.test(location.port)&&h('div.note',{},h('p',{},h('b',{},'Skarbiec działa.'),' Panel będzie później pod adresem ',h('span.mono',{},'http://127.0.0.1:7772'),' na tym komputerze, a także pod adresem z sieci domowej, jeśli był zaznaczony.'),
  btn('Zakończ instalator',async e=>{e.target.disabled=true;await fetch('setup/done',{method:'POST',headers:{'X-JC':'1'}}).catch(()=>{});clearTimeout(timer);app.replaceChildren(h('div.login',{},h('div',{},h('div',{html:mascot('ok')}),h('h1',{},'Gotowe, dziękujemy!'),h('p',{},'Możesz zamknąć tę kartę. Na Linuksie program działa w tle i uruchamia się razem z komputerem. Na Macu zostaw otwarte okno terminala.'))))},'.pri'));
 app.replaceChildren(h('header',{},h('div.logo',{},h('img',{src:'icon.svg',alt:''}),'Skarbiec: '+V.name),h('span.sp'),btn('Wyloguj',async()=>{await api('logout',{}).catch(()=>{});login()},'.who')),
  h('main',{style:'margin:0 auto'},wiz,h('div.dash',{},h('div',{},shell.face),h('div',{},shell.stats,settings(V),about(V)))))}
const start=()=>{shell=null;tick()};
document.addEventListener('visibilitychange',()=>{if(!document.hidden&&shell)tick()});
start();
