// Strona linku: przeglądanie, pobieranie i dodawanie plików bez konta.
// Działa z Cloudflare (/s/…) i z każdego serwera (/-/s/…).
import {h} from './doc.js?v=V';
import * as net from './net.js?v=V';

const $=s=>document.querySelector(s),app=$('#app');
const id=decodeURIComponent(location.pathname.split('/').filter(Boolean).pop()||'').split('-').pop();
const mem=(k,v)=>{try{return v===undefined?localStorage.getItem(k)||'':localStorage.setItem(k,v)}catch{return''}};
const wait=ms=>new Promise(r=>setTimeout(r,ms));
const size=n=>{if(!n)return'0 B';const i=Math.min(4,Math.floor(Math.log2(n)/10));return(n/2**(10*i)).toLocaleString('pl',{maximumFractionDigits:i>2?1:0})+' '+['B','KB','MB','GB','TB'][i]};
const ext=n=>(n.match(/\.([^.]+)$/)?.[1]||'').toLowerCase();
const kind=n=>/^(jpe?g|png|gif|webp|avif|heic|heif|bmp)$/.test(ext(n))?'img':/^(mp4|m4v|mov|webm|mkv)$/.test(ext(n))?'video':/^(mp3|m4a|ogg|opus|wav|flac)$/.test(ext(n))?'audio':'';
const btn=(t,f,c='',a={})=>h('button'+c,{type:'button',onclick:f,...a},t);
function toast(m,err){const t=h('div.toast'+(err?'.err':''),{},m);$('#toasts').append(t);setTimeout(()=>t.remove(),err?9000:4000)}

let info={},token=mem('jc-link-'+id),dir='',items=[],next='',seq=0;

class Fail extends Error{constructor(m,status){super(m);this.status=status}}
async function base(){if(!net.cloud)return location.origin;const n=net.current()||await net.choose();if(!n)throw new Fail('Serwery teraz nie odpowiadają. Spróbuj za chwilę.',0);return n.s3}
const addr=(b,op,q={})=>{const p=new URLSearchParams(q);if(token)p.set('t',token);const s=String(p);return b+'/-/v1/link/'+id+(op?'/'+op:'')+(s?'?'+s:'')};
let origin='';const url=(op,q)=>addr(origin,op,q); // adresy obrazków i pobierania

// call pyta serwer; b: trzymaj się tego serwera (wysyłka w częściach).
async function call(op,q,opt={},b){
 for(let i=0;;i++){
  const at=b||await base(),n=net.current();let r;
  try{r=await fetch(addr(at,op,q),{credentials:'omit',cache:'no-store',...opt})}catch{r=null}
  if(r&&r.status<500){const j=await r.json().catch(()=>({}));if(!r.ok)throw new Fail(j.error||'Błąd '+r.status,r.status);origin=at;return j}
  if(i>=3)throw new Fail('Brak połączenia z serwerem.',0);
  if(!b&&net.cloud)net.failed(n);
  await wait(600*2**i)}}

async function start(){
 try{info=await call('')}catch(e){return note(e.status===404?'Tego linku już nie ma':'Nie udało się otworzyć',e.message,e.status!==404)}
 document.title=info.title;
 if(info.locked)return ask();
 dir=decodeURIComponent(location.hash.slice(1));draw();if(info.view)load()}
const note=(t,m,again)=>app.replaceChildren(h('div.login',{},h('div',{role:'alert'},h('h1',{},t),h('p.muted',{},m),again&&btn('Spróbuj ponownie',start,'.pri'))));
function ask(){const er=h('p',{role:'alert',style:'color:var(--danger)'}),i=h('input',{type:'password',name:'p',required:true,autocomplete:'current-password'});
 const f=h('form',{onsubmit:async e=>{e.preventDefault();er.textContent='';try{token=(await call('open',{},{method:'POST',body:JSON.stringify({Pass:i.value})})).token;mem('jc-link-'+id,token);start()}catch(x){er.textContent=x.message}}},
  h('h1',{},info.title),h('label.f',{},h('span',{},'Hasło'),i),er,h('button.pri',{type:'submit'},'Otwórz'));
 app.replaceChildren(h('div.login',{},f));i.focus()}

// ---- przeglądanie ----
const view=h('div');
async function load(more){const s=++seq;if(!more){items=[];next='';view.replaceChildren(h('p.muted',{},'Wczytuję…'))}
 try{const r=await call('list',{path:dir,...more?{after:next}:{}});if(s!==seq)return;items=items.concat(r.items);next=r.next;show()}
 catch(e){if(s!==seq)return;if(e.status===401||e.status===404)return start();view.replaceChildren(h('p',{role:'alert'},e.message+' ',btn('Spróbuj ponownie',()=>load())))}}
const go=d=>{location.hash=d.split('/').map(encodeURIComponent).join('/')};
addEventListener('hashchange',()=>{if(!info.view||info.locked)return;const d=decodeURIComponent(location.hash.slice(1));if(d!==dir){dir=d;closeBox();load()}});
const full=n=>dir?dir+'/'+n:n;
const folder=()=>{const s=document.createElementNS('http://www.w3.org/2000/svg','svg');s.setAttribute('width',22);s.setAttribute('height',18);s.setAttribute('viewBox','0 0 22 18');const p=document.createElementNS(s.namespaceURI,'path');p.setAttribute('fill','currentColor');p.setAttribute('d','M2 0h6l2.500 3H20a2 2 0 0 1 2 2v11a2 2 0 0 1-2 2H2a2 2 0 0 1-2-2V2a2 2 0 0 1 2-2z');s.append(p);return s};
const media=()=>items.filter(x=>!x.dir&&kind(x.name)&&kind(x.name)!=='audio');
function tile(x){const e=ext(x.name),t=btn([],()=>open(x),'.tile',{title:x.name,'aria-label':'Otwórz '+x.name});
 const plain=()=>{t.classList.add('named');t.replaceChildren(h('span',{},kind(x.name)==='video'?'▶':e.toUpperCase()),h('span.cap',{},x.name))};
 const src=/^(jpe?g|png|gif)$/.test(e)?url('thumb',{path:full(x.name),v:x.v}):/^(webp|avif|bmp)$/.test(e)&&x.size<4e6?url('file',{path:full(x.name)}):'';
 if(src)t.append(h('img',{src,alt:'',loading:'lazy',decoding:'async',onerror:plain}),h('span.cap',{},x.name));else plain();return t}
function show(){const parts=dir.split('/').filter(Boolean),dirs=items.filter(x=>x.dir),m=media(),rest=items.filter(x=>!x.dir&&!m.includes(x)),files=items.length-dirs.length;
 view.replaceChildren(...[
  parts.length>0&&h('p.path',{},h('a',{href:'#'},'Początek'),parts.map((p,i)=>[' / ',i<parts.length-1?h('a',{href:'#'+parts.slice(0,i+1).map(encodeURIComponent).join('/')},p):p])),
  dirs.length>0&&h('div.dirs',{},dirs.map(x=>h('a',{href:'#'+full(x.name).split('/').map(encodeURIComponent).join('/')},folder(),h('span',{},x.name)))),
  m.length>0&&h('div.grid',{},m.map(tile)),
  rest.length>0&&h('div.list',{},rest.map(x=>h('div.file',{},h('span.ext',{},ext(x.name)||'plik'),
   h('a.nm',{href:url('file',{path:full(x.name)}),target:'_blank',rel:'noopener',onclick:e=>{if(kind(x.name)){e.preventDefault();open(x)}}},x.name),h('span.muted.num.d',{},new Date(x.mtime).toLocaleDateString('pl')),h('span.muted.num',{},size(x.size)),
   h('a.btn',{href:url('file',{path:full(x.name),dl:1}),download:x.name,'aria-label':'Pobierz '+x.name},'↓')))),
  !items.length&&h('div.empty',{},info.upload?'Jeszcze pusto. Dodaj pierwszy plik.':'Ten folder jest pusty.'),
  next&&h('p',{style:'text-align:center;margin-top:16px'},btn('Pokaż więcej',e=>{e.currentTarget.disabled=true;load(true)}))].filter(Boolean));
 const z=$('#zip');if(z){z.hidden=!items.length;z.href=url('zip',{path:dir});z.textContent=files&&!dirs.length?'Pobierz wszystko':'Pobierz folder'}}

// ---- podgląd na cały ekran ----
let box=null,at=null;
function closeBox(){if(!box)return;box.remove();box=null;document.body.classList.remove('lock')}
function open(x){const audio=kind(x.name)==='audio',l=audio?[x]:media(),i=l.indexOf(x),step=d=>l[i+d]&&open(l[i+d]);at=step;closeBox();
 const src=url('file',{path:full(x.name)}),see=h('div.see');
 if(kind(x.name)==='img'){const small=/^(jpe?g|png|gif)$/.test(ext(x.name))&&h('img',{src:url('thumb',{path:full(x.name),v:x.v}),alt:'',style:'width:100%;height:100%;filter:blur(6px)',onerror:()=>small.remove()});
  const big=h('img',{src,alt:x.name,onload:()=>small&&small.remove(),onerror:()=>{see.querySelectorAll('img').forEach(i=>i.remove());see.append(h('p.muted',{},'Ta przeglądarka nie pokaże tego formatu. Pobierz plik.'))}});if(small)see.append(small);see.append(big)}
 else see.append(h(audio?'audio':'video',{src,controls:true,autoplay:true,playsinline:true,onerror:()=>see.append(h('p.muted',{},'Ta przeglądarka nie odtworzy tego formatu. Pobierz plik.'))}));
 if(i>0)see.append(btn('‹',()=>step(-1),'.go.l',{'aria-label':'Poprzedni'}));if(i<l.length-1)see.append(btn('›',()=>step(1),'.go.r',{'aria-label':'Następny'}));
 let sx=0,sy=0;const zoomed=()=>(window.visualViewport?.scale||1)>1.05;
 box=h('div.box',{role:'dialog','aria-modal':'true','aria-label':x.name,ontouchstart:e=>{sx=e.touches.length===1?e.touches[0].clientX:NaN;sy=e.touches[0].clientY},ontouchend:e=>{const t=e.changedTouches[0],dx=t.clientX-sx;if(!zoomed()&&Math.abs(dx)>60&&Math.abs(dx)>2*Math.abs(t.clientY-sy))step(dx<0?1:-1)}},
  h('div.bar1',{},h('b',{},x.name),h('span.muted.num',{},size(x.size)),h('a.btn',{href:url('file',{path:full(x.name),dl:1}),download:x.name},'Pobierz'),btn('✕',closeBox,'.x',{'aria-label':'Zamknij'})),see);
 document.body.append(box);document.body.classList.add('lock');box.querySelector('.x').focus();
 const n=l[i+1];if(n&&kind(n.name)==='img')new Image().src=url('file',{path:full(n.name)})}
addEventListener('keydown',e=>{if(!box)return;if(e.key==='Escape')closeBox();if(e.key==='ArrowLeft')at(-1);if(e.key==='ArrowRight')at(1)});

// ---- wysyłanie ----
const jobs=[],ups=h('div.ups',{'aria-live':'polite'}),sum=h('p.muted');let running=0,lock=null,reload;
const busy=()=>jobs.some(j=>j.state==='run'||j.state==='wait');
addEventListener('beforeunload',e=>{if(busy())e.preventDefault()});
// XHR, bo fetch nie pokazuje postępu wysyłania.
const put=(b,op,q,blob,prog)=>new Promise((ok,no)=>{const x=new XMLHttpRequest();x.open('PUT',addr(b,op,q));x.upload.onprogress=e=>prog(e.loaded);x.timeout=600000;
 x.onload=()=>{let j={};try{j=JSON.parse(x.responseText)}catch{/* proxy */}x.status<300?ok(j):no(new Fail(j.error||'Błąd '+x.status,x.status))};x.onerror=x.ontimeout=()=>no(new Fail('Przerwane połączenie.',0));x.send(blob)});
// Błędy sieci, serwera i zajętej nazwy ponawiamy; odmowy nie.
async function retry(f,j){for(let i=0;;i++)try{return await f()}catch(e){if(i>=7||e.status&&e.status<500&&e.status!==409&&e.status!==429)throw e;j.say('Ponawiam…');await wait(Math.min(20000,800*2**i))}}
async function send(j){const f=j.file,total=f.size;let b=await base();const step=info.part||8388608;
 if(total<=step){await retry(async()=>{const n=net.current();try{await put(b,'put',{path:j.path,size:total},f,n=>j.prog(n))}catch(e){if(!e.status&&net.cloud){net.failed(n);b=await base()}throw e}},j);return}
 const {id:up}=await retry(()=>call('start',{path:j.path,size:total},{method:'POST'},b),j),done=[],n=Math.ceil(total/step);let i=0;
 const line=async()=>{while(i<n){const k=i++;await retry(()=>put(b,'part',{id:up,n:k+1},f.slice(k*step,(k+1)*step),x=>{done[k]=x;j.prog(done.reduce((a,x)=>a+(x||0),0))}),j)}};
 try{await Promise.all([line(),line(),line()]);j.say('Kończę…');await retry(()=>call('finish',{id:up,size:total},{method:'POST'},b),j)}
 catch(e){i=n;call('abort',{id:up},{method:'POST'},b).catch(()=>{});throw e}}
function add(list,sub){const who=(mem('jc-imie')||'').replace(/[\/\\\x00-\x1f]/g,' ').trim();
 for(const f of list){const path=[sub,who,f.name.replace(/[\/\\]/g,'_')].filter(x=>x&&x!=='.'&&x!=='..').join('/');
  const bar=h('i'),st=h('span.st.num',{},'czeka'),again=btn('Ponów',()=>{j.state='wait';again.hidden=true;row.classList.remove('err');st.textContent='czeka';pump()});again.hidden=true;
  const row=h('div.up',{},h('span.nm',{},f.name),h('span',{},st,' ',again),h('div.bar',{},bar));
  const j={file:f,path,state:'wait',sent:0,row,say:t=>{st.textContent=t},prog:n=>{j.sent=Math.min(n,f.size);const p=f.size?j.sent/f.size*100:0;bar.style.width=p+'%';st.textContent=Math.floor(p)+'%';total()}};
  j.end=e=>{if(e){j.state='err';row.classList.add('err');st.textContent=e.message;again.hidden=false}else{j.state='ok';row.remove()}total()};
  if(info.max&&f.size>info.max){ups.append(row);j.end(new Fail('Za duży: limit to '+size(info.max)));again.hidden=true;continue}
  jobs.push(j);ups.append(row)}
 total();pump()}
function total(){const ok=jobs.filter(j=>j.state==='ok').length,bad=jobs.filter(j=>j.state==='err').length;sum.textContent=!jobs.length?'':busy()?`Wysłano ${ok} z ${jobs.length}. Nie zamykaj tej karty.`:bad?`Wysłano ${ok}, nie udało się: ${bad}.`:`Gotowe, wysłano: ${ok}. Dziękujemy!`}
async function pump(){if(!lock&&busy()&&navigator.wakeLock)navigator.wakeLock.request('screen').then(l=>{lock=l;l.addEventListener('release',()=>{lock=null})}).catch(()=>{});
 while(running<3){const j=jobs.find(j=>j.state==='wait');if(!j)break;j.state='run';running++;
  send(j).then(()=>j.end(),e=>j.end(e)).finally(()=>{running--;if(info.view){clearTimeout(reload);reload=setTimeout(()=>!box&&load(),busy()?4000:300)}pump()})}
 if(!busy()&&lock)lock.release()}

function draw(){const pick=h('input',{type:'file',multiple:true,hidden:true,onchange:()=>{add(pick.files,info.view?dir:'');pick.value=''}});
 const drop=info.upload&&h('div.drop',{},btn('Dodaj zdjęcia lub pliki',()=>pick.click(),'.pri'),pick,h('input',{type:'text',placeholder:'Twoje imię (opcjonalnie)','aria-label':'Twoje imię; pliki trafią do folderu z tą nazwą',maxlength:60,value:mem('jc-imie'),autocomplete:'name',onchange:e=>mem('jc-imie',e.target.value)}),
  h('p.muted',{},info.view?'Możesz też przeciągnąć pliki na tę stronę.':'Wysłane pliki zobaczy tylko właściciel linku.'),ups,sum);
 if(drop){let n=0;const has=e=>[...e.dataTransfer?.types||[]].includes('Files');
  addEventListener('dragenter',e=>{if(has(e)){n++;drop.classList.add('over')}});addEventListener('dragleave',e=>{if(has(e)&&--n<=0)drop.classList.remove('over')});
  addEventListener('dragover',e=>{if(has(e))e.preventDefault()});addEventListener('drop',e=>{if(!has(e))return;e.preventDefault();n=0;drop.classList.remove('over');add([...e.dataTransfer.items].filter(x=>x.kind==='file'&&!x.webkitGetAsEntry?.()?.isDirectory).map(x=>x.getAsFile()).filter(Boolean),info.view?dir:'')})}
 app.replaceChildren(h('div.lk',{},h('header',{},h('h1',{},info.title),info.view&&h('a.btn',{id:'zip',hidden:true},'Pobierz wszystko')),drop,info.view&&view))}
if(!id)note('Zły adres','Sprawdź, czy link skopiował się cały.');else{app.replaceChildren(h('div.login',{},h('p.muted',{},'Otwieram…')));start()}
