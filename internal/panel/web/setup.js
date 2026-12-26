// Pierwsza część kreatora: założenie serwera. Dalej prowadzi panel (#kreator).
import {h} from './doc.js?v=V';
import {mascot} from './mascot.js?v=V';

const app=document.getElementById('app');
const post=async(p,b)=>{const r=await fetch(p,{method:'POST',headers:{'X-JC':'1','Content-Type':'application/json'},body:JSON.stringify(b)});const j=await r.json();if(!r.ok)throw new Error(j.error);return j};
const field=(l,el,hint)=>h('label.f',{},h('span',{},l),el,hint&&h('small',{},hint));
const inp=(name,a={})=>h('input',{name,autocomplete:'off',...a});
const show=(...x)=>app.replaceChildren(h('div.login.wiz',{},h('div',{},x)));

const info=await (await fetch('setup/info')).json();
let mode='join',vault=false;
const ips=info.ips.filter(i=>i.scope==='private');

function form(){
 const err=h('p',{role:'alert',style:'color:var(--danger)'}),go=h('button.pri',{type:'submit'}),box=h('div'),code=field('Kod 2FA',inp('code',{autocomplete:'one-time-code',inputmode:'numeric'}),'Z aplikacji w telefonie.');code.hidden=true;
 const draw=()=>{go.textContent=({join:'Dołącz do sieci',new:'Załóż sieć',guest:'Udostępnij dysk'})[mode];
  box.replaceChildren(...mode==='join'?[
   field('Adres panelu sieci',inp('where',{required:true,placeholder:'https://cloud.example.com'}),'Adres wspólnej strony, panelu dowolnego serwera albo jednorazowy token.'),
   field('Konto administratora',inp('user',{autocomplete:'username'})),field('Hasło',inp('auth',{type:'password',autocomplete:'current-password'}),'Konto musi mieć 2FA. Przy tokenie zostaw oba pola puste.'),code]
  :mode==='guest'?[h('div.note',{},'Znajomy dostanie miejsce na zaszyfrowane kawałki swoich plików. Nie zobaczy reszty tego komputera, a Ty nie zobaczysz, co przechowujesz. Na routerze nic nie ustawiasz. Znajomy może zdalnie zaktualizować ten program, tylko do podpisanego wydania, a Ty możesz to wyłączyć w panelu.'),
   field('Zaproszenie od znajomego',inp('token',{required:true,placeholder:'jcg1.…'}),'Działa raz, przez tydzień.'),
   field('Folder na dane',inp('path',{required:true,value:info.path}),h('span',{},'Pełna ścieżka na dysku, który udostępniasz. Na Linuksie program musi mieć prawo zapisu: ',h('span.mono',{},'sudo chown junkcloud: /mnt/dysk'))),
   field('Ile miejsca oddajesz (GB)',inp('quota',{type:'number',required:true,min:1,step:'any',value:100}),'Można to zmienić w każdej chwili.'),
   field('Hasło do panelu skarbca',inp('pass',{type:'password',required:true,minlength:10,autocomplete:'new-password'}),'Co najmniej 10 znaków. Chroni lokalną stronę ze statystykami i limitami.'),field('Powtórz hasło',inp('pass2',{type:'password',required:true,autocomplete:'new-password'}))]
  :[field('Hasło konta admin',inp('pass',{type:'password',required:true,minlength:10,autocomplete:'new-password'}),'Co najmniej 10 znaków.'),field('Powtórz hasło',inp('pass2',{type:'password',required:true,autocomplete:'new-password'})),
   field('Domena sieci (opcjonalnie)',inp('site',{placeholder:'cloud.example.com'}),'Wspólny adres panelu, np. cloud.twojadomena.pl. Serwery dostaną jej poddomeny, np. abc0.cloud.example.com, a panel będzie działał z internetu. Bez domeny panel działa tylko w sieci lokalnej lub VPN.')])};
 const tab=(k,l,s)=>h('label.opt',{},h('input',{type:'radio',name:'mode',value:k,checked:mode===k,onchange:()=>{mode=k;draw()}}),h('span',{},h('b',{},l),h('small',{},s)));
 const f=h('form',{onsubmit:async e=>{e.preventDefault();if(go.disabled)return;const d=new FormData(f),g=k=>d.get(k)||'';err.textContent='';
   if(mode!=='join'&&g('pass')!==g('pass2')){err.textContent='Hasła się różnią.';return}
   go.disabled=true;try{const r=await post('setup/net',{Name:g('name'),Mode:mode,Pass:g('pass'),Site:g('site'),Where:g('where'),User:g('user'),Auth:g('auth'),Code:g('code'),Token:g('token'),Path:g('path'),Quota:Math.round((+g('quota')||0)*2**30),IPs:d.getAll('ip')});
    if(r.need_code){code.hidden=false;code.querySelector('input').focus()}else return start(mode==='guest')}catch(x){err.textContent=x.message}go.disabled=false}},
  field('Nazwa tego komputera',inp('name',{value:info.host,required:true})),
  h('div.opts',{},tab('join','Dołącz do istniejącej sieci','Konta, buckety, klucze i dyski sieciowe pobiorą się same.'),tab('new','Załóż nową sieć','Ten serwer będzie pierwszy albo jedyny.'),tab('guest','Udostępnij dysk znajomemu','Mam zaproszenie i chcę oddać trochę miejsca cudzej sieci. Bez dostępu do jej danych.')),box,
  ips.length>0&&h('details',{open:true},h('summary',{},'Dostęp w sieci lokalnej i VPN'),h('p.hint',{},'Na zaznaczonych adresach usługi będą działać bez szyfrowania. Zaznacz, jeśli chcesz używać serwera w domu lub przez VPN albo gdy reverse proxy stoi na innej maszynie.'),
   ips.map(i=>h('label.c',{},h('input',{type:'checkbox',name:'ip',value:i.ip,checked:i.vpn}),i.ip,h('span.muted',{},' '+i.iface+(i.vpn?' (VPN)':''))))),err,go);
 draw();show(h('div',{html:mascot('ok')}),h('h1',{},'Nowy serwer junk-cloud'),f)}

async function start(guest){const msg=h('p',{},'Uruchamiam usługę…');show(h('div',{html:mascot('sync')}),h('h1',{},guest?'Skarbiec założony':'Serwer założony'),msg);const t=Date.now();
 for(;;){await new Promise(r=>setTimeout(r,1000));
  try{const r=await fetch('api/ready',{cache:'no-store'}),j=await r.json();if(r.ok&&j.ready){vault=j.guest;break}if(r.ok)msg.textContent='Pobieram konta i ustawienia z sieci…'}catch{/* jeszcze wstaje */}
  if(Date.now()-t>90000)msg.textContent='Trwa to dłużej niż zwykle. Zajrzyj w terminalu: journalctl -u junk-cloud'}
 location.href=vault?'/':'/#kreator';location.reload()}

info.ready?start():form();
