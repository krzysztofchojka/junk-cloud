// Wspólne dla strony linku i zakładki Pliki: zapytania o pliki, podgląd na cały
// ekran i kolejka wysyłania.
import {h} from './doc.js?v=V';
import * as net from './net.js?v=V';

export const wait=ms=>new Promise(r=>setTimeout(r,ms));
export const ext=n=>(n.match(/\.([^.\/]+)$/)?.[1]||'').toLowerCase();
export const kind=n=>/^(jpe?g|png|gif|webp|avif|heic|heif|bmp)$/.test(ext(n))?'img':/^(mp4|m4v|mov|webm|mkv)$/.test(ext(n))?'video':/^(mp3|m4a|ogg|opus|wav|flac)$/.test(ext(n))?'audio':'';
export const btn=(t,f,c='',a={})=>h('button'+c,{type:'button',onclick:f,...a},t);
export class Fail extends Error{constructor(m,status){super(m);this.status=status}}
const PART=8388608,TEXT=524288;

export async function base(){if(!net.cloud)return location.origin;const n=net.current()||await net.choose();if(!n)throw new Fail('Serwery teraz nie odpowiadają. Spróbuj za chwilę.',0);return n.s3}

// makeApi: operacje na plikach pod adresem root. token() daje przepustkę,
// a ready(true) próbuje zdobyć nową; zwraca false, gdy się nie da.
export function makeApi(root,token,ready=async()=>false){
 let origin='';
 const addr=(b,op,q={})=>{const p=new URLSearchParams(q);if(token())p.set('t',token());const s=String(p);return b+root+(op?'/'+op:'')+(s?'?'+s:'')};
 const f={
  // adres obrazków i pobierania; ważny po call() albo open()
  url:(op,q)=>addr(origin,op,q),
  async open(){await ready();origin=await base()},
  // b: trzymaj się tego serwera (wysyłka w częściach).
  async call(op,q,opt={},b){
   let renewed=false,last='';
   for(let i=0;;i++){
    await ready();const at=b||await base(),n=net.current();let r;
    try{r=await fetch(addr(at,op,q),{credentials:'omit',cache:'no-store',...opt})}catch{r=null}
    if(opt.signal?.aborted)throw new Fail('Anulowane.',-1);
    const j=r&&await r.json().catch(()=>null);
    if(r?.ok&&j){if(j.error)throw new Fail(j.error,422);origin=at;return j} // błąd po długiej pracy przychodzi już z kodem 200
    if(r&&!r.ok&&r.status<500){
     if(r.status===401&&!renewed&&await ready(true)){renewed=true;continue}
     throw new Fail(j?.error||'Błąd '+r.status,r.status)}
    last=j?.error||last;
    if(i>=3)throw new Fail(last||'Brak połączenia z serwerem.',0);
    if(!b&&net.cloud)net.failed(n);
    await wait(600*2**i)}},
  // XHR, bo fetch nie pokazuje postępu wysyłania.
  async put(b,op,q,blob,prog,signal){await ready();
   try{return await new Promise((ok,no)=>{const x=new XMLHttpRequest(),stop=()=>x.abort();x.open('PUT',addr(b,op,q));x.upload.onprogress=e=>prog(e.loaded);x.timeout=600000;
    signal?.addEventListener('abort',stop);x.onloadend=()=>signal?.removeEventListener('abort',stop);x.onabort=()=>no(new Fail('Anulowane.',-1));
    x.onload=()=>{let j={};try{j=JSON.parse(x.responseText)}catch{/* proxy */}x.status<300?ok(j):no(new Fail(j.error||(x.status===413?'Proxy przed serwerem nie przyjmuje takich dużych plików (413).':'Błąd '+x.status),x.status))};x.onerror=x.ontimeout=()=>no(new Fail('Przerwane połączenie.',0));x.send(blob)})}
   catch(e){if(e.status===401&&await ready(true))e.status=0;throw e}}};
 return f}

// ---- podgląd na cały ekran ----
let box=null,at=null;
export const viewing=()=>!!box;
export function closeBox(){if(!box)return;box.remove();box=null;document.body.classList.toggle('lock',!!document.querySelector('.modal'))}
const nope=t=>h('p.muted',{},t);
async function showText(see,src){
 try{const r=await fetch(src,{credentials:'omit',cache:'no-store'});if(!r.ok)throw 0;
  const rd=r.body.getReader(),got=[];let n=0,end=false;while(n<TEXT){const x=await rd.read();if(x.done){end=true;break}got.push(x.value);n+=x.value.length}if(!end)rd.cancel().catch(()=>{});
  const all=new Uint8Array(await new Blob(got).arrayBuffer()).slice(0,TEXT);
  if(all.subarray(0,8192).includes(0))return see.replaceChildren(nope('Tego formatu nie da się tu podejrzeć. Pobierz plik.'));
  let t;try{t=new TextDecoder('utf-8',{fatal:true}).decode(all,{stream:true})}catch{t=new TextDecoder('windows-1250').decode(all)}
  see.replaceChildren(h('pre',{tabindex:0},t||'(pusty plik)',!end&&'\n\n… to tylko początek pliku, pobierz całość'))
 }catch{see.replaceChildren(nope('Nie udało się wczytać podglądu.'))}}

// openBox pokazuje x z listy l; pliki to {name,path,size,v}. text: pokaż treść,
// gdy to nie obraz ani film. save: własne pobieranie zamiast zwykłego odnośnika.
export function openBox(f,x,l,{size,text,save}={}){
 const k=kind(x.name);if(k==='audio'||!l.includes(x))l=[x];
 const i=l.indexOf(x),step=d=>l[i+d]&&openBox(f,l[i+d],l,{size,text,save});closeBox();at=step;
 const src=f.url('file',{path:x.path}),see=h('div.see');
 if(k==='img'){const small=/^(jpe?g|png|gif)$/.test(ext(x.name))&&h('img',{src:f.url('thumb',{path:x.path,v:x.v||''}),alt:'',style:'width:100%;height:100%;filter:blur(6px)',onerror:()=>small.remove()});
  const big=h('img',{src,alt:x.name,onload:()=>small&&small.remove(),onerror:()=>{see.querySelectorAll('img').forEach(i=>i.remove());see.append(nope('Ta przeglądarka nie pokaże tego formatu. Pobierz plik.'))}});if(small)see.append(small);see.append(big)}
 else if(k)see.append(h(k,{src,controls:true,autoplay:true,playsinline:true,onerror:()=>see.append(nope('Ta przeglądarka nie odtworzy tego formatu. Pobierz plik.'))}));
 else if(text){see.append(nope('Wczytuję…'));showText(see,src)}
 if(i>0)see.append(btn('‹',()=>step(-1),'.go.l',{'aria-label':'Poprzedni'}));if(i<l.length-1)see.append(btn('›',()=>step(1),'.go.r',{'aria-label':'Następny'}));
 let sx=0,sy=0;const zoomed=()=>(window.visualViewport?.scale||1)>1.05;
 box=h('div.box',{role:'dialog','aria-modal':'true','aria-label':x.name,ontouchstart:e=>{sx=e.touches.length===1?e.touches[0].clientX:NaN;sy=e.touches[0].clientY},ontouchend:e=>{const t=e.changedTouches[0],dx=t.clientX-sx;if(k&&!zoomed()&&Math.abs(dx)>60&&Math.abs(dx)>2*Math.abs(t.clientY-sy))step(dx<0?1:-1)}},
  h('div.bar1',{},h('b',{},x.name),h('span.muted.num',{},size(x.size)),save?btn('Pobierz',()=>save(x)):h('a.btn',{href:f.url('file',{path:x.path,dl:1}),download:x.name},'Pobierz'),btn('✕',closeBox,'.x',{'aria-label':'Zamknij'})),see);
 document.body.append(box);document.body.classList.add('lock');box.querySelector('.x').focus();
 const n=l[i+1];if(n&&kind(n.name)==='img')new Image().src=f.url('file',{path:n.path})}
addEventListener('keydown',e=>{if(!box)return;if(e.key==='Escape')closeBox();if(e.key==='ArrowLeft')at(-1);if(e.key==='ArrowRight')at(1)});

// ---- kolejka ----
// Błędy sieci, serwera i zajętej nazwy ponawiamy; odmowy nie.
async function retry(f,j){for(let i=0;;i++)try{return await f()}catch(e){if(j.ac.signal.aborted||i>=7||e.status&&e.status<500&&e.status!==409&&e.status!==429)throw e;j.say('Ponawiam…');await wait(Math.min(20000,800*2**i))}}
async function send(j){const f=j.file,a=j.api,total=f.size,signal=j.ac.signal,more=j.over?{over:1}:{};let b=await base();
 if(total<=PART)return retry(async()=>{const n=net.current();try{return await a.put(b,'put',{path:j.path,size:total,...more},f,j.prog,signal)}catch(e){if(!e.status&&net.cloud){net.failed(n);b=await base()}throw e}},j);
 const {id:up}=await retry(()=>a.call('start',{path:j.path,size:total,...more},{method:'POST',signal},b),j),done=[],n=Math.ceil(total/PART);let i=0;
 const line=async()=>{while(i<n){const k=i++;await retry(()=>a.put(b,'part',{id:up,n:k+1},f.slice(k*PART,(k+1)*PART),x=>{done[k]=x;j.prog(done.reduce((s,x)=>s+(x||0),0))},signal),j)}};
 try{await Promise.all([line(),line(),line()]);j.say('Kończę…');return await retry(()=>a.call('finish',{id:up,size:total,...more},{method:'POST'},b),j)}
 catch(e){i=n;a.call('abort',{id:up},{method:'POST'},b).catch(()=>{});throw e}}

// makeQueue: thanks to dopisek po udanej wysyłce, changed(busy) woła po każdym pliku.
export function makeQueue({thanks='',changed=()=>{}}={}){
 const jobs=[],ups=h('div.ups',{'aria-live':'polite'}),sum=h('p.muted');let running=0,lock=null;
 const busy=()=>jobs.some(j=>j.state==='run'||j.state==='wait');
 addEventListener('beforeunload',e=>{if(busy())e.preventDefault()});
 // Nowa kolejka nie wlicza plików z poprzedniej, już skończonej.
 const fresh=()=>{if(!busy())for(let i=jobs.length;i--;)if(jobs[i].state!=='err')jobs.splice(i,1)};
 function total(){const l=jobs.filter(j=>j.file&&j.state!=='off'),ok=l.filter(j=>j.state==='ok').length,bad=l.filter(j=>j.state==='err').length;sum.textContent=!l.length?busy()?'Nie zamykaj tej karty.':'':busy()?`Wysłano ${ok} z ${l.length}. Nie zamykaj tej karty.`:bad?`Wysłano ${ok}, nie udało się: ${bad}.`:`Gotowe, wysłano: ${ok}.${thanks}`}
 // push dodaje zadanie {name,size,run} albo plik {name,file,path,api}; stop: można je przerwać.
 function push(o){
  const bar=h('i'),st=h('span.st.num',{},'czeka'),again=btn('Ponów',()=>{j.ac=new AbortController();j.state='wait';again.hidden=true;row.classList.remove('err');st.textContent='czeka';pump()});again.hidden=true;
  const stop=o.stop&&btn('Anuluj',()=>{if(j.state==='run')j.ac.abort();else{j.state='off';row.remove();total()}});
  const row=h('div.up',{},h('span.nm',{},o.name),h('span',{},st,' ',again,' ',stop),h('div.bar',{},bar));
  const j={run:send,...o,state:'wait',ac:new AbortController(),say:t=>{st.textContent=t},prog:n=>{const p=j.size?Math.min(100,n/j.size*100):0;bar.style.width=p+'%';st.textContent=Math.floor(p)+'%'}};
  j.size??=o.file?.size;
  j.end=(e,r)=>{if(e&&j.ac.signal.aborted){j.state='off';row.remove()}else if(e){j.state='err';row.classList.add('err');st.textContent=e.message;again.hidden=false}else{j.state='ok';row.remove();j.done?.(r)}total()};
  jobs.push(j);ups.append(row);if(o.refuse){j.end(new Fail(o.refuse));again.hidden=true}}
 function add(l){fresh();l.forEach(push);total();pump()}
 async function pump(){if(!lock&&busy()&&navigator.wakeLock)navigator.wakeLock.request('screen').then(l=>{lock=l;l.addEventListener('release',()=>{lock=null})}).catch(()=>{});
  while(running<3){const j=jobs.find(j=>j.state==='wait');if(!j)break;j.state='run';running++;
   j.run(j).then(r=>j.end(null,r),e=>j.end(e)).finally(()=>{running--;changed(busy());pump()})}
  if(!busy()&&lock)lock.release()}
 return{el:[ups,sum],add,busy}}

// dropped zwraca pliki z przeciągnięcia, z podfolderami: [{file,rel}].
export async function dropped(dt){
 const o=[],walk=async(e,p)=>{if(e.isFile)o.push({file:await new Promise((ok,no)=>e.file(ok,no)),rel:p+e.name});
  else{const r=e.createReader();for(;;){const l=await new Promise((ok,no)=>r.readEntries(ok,no));if(!l.length)break;for(const x of l)await walk(x,p+e.name+'/')}}};
 const all=[...dt.items].filter(x=>x.kind==='file').map(x=>[x.webkitGetAsEntry?.(),x.getAsFile()]); // lista znika po pierwszym await
 for(const[e,f]of all)if(e)await walk(e,'');else if(f)o.push({file:f,rel:f.name});
 return o}
