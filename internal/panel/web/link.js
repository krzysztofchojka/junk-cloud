// Strona linku: przeglądanie, pobieranie i dodawanie plików bez konta.
// Działa z Cloudflare (/s/…) i z każdego serwera (/-/s/…).
import {h} from './doc.js?v=V';
import {makeApi,makeQueue,openBox,closeBox,viewing,kind,ext,btn} from './transfer.js?v=V';

const $=s=>document.querySelector(s),app=$('#app');
const id=decodeURIComponent(location.pathname.split('/').filter(Boolean).pop()||'').split('-').pop();
const mem=(k,v)=>{try{return v===undefined?localStorage.getItem(k)||'':localStorage.setItem(k,v)}catch{return''}};
const size=n=>{if(!n)return'0 B';const i=Math.min(4,Math.floor(Math.log2(n)/10));return(n/2**(10*i)).toLocaleString('pl',{maximumFractionDigits:i>2?1:0})+' '+['B','KB','MB','GB','TB'][i]};
function toast(m,err){const t=h('div.toast'+(err?'.err':''),{},m);$('#toasts').append(t);setTimeout(()=>t.remove(),err?9000:4000)}

let info={},token=mem('jc-link-'+id),dir='',items=[],next='',seq=0;

const f=makeApi('/-/v1/link/'+id,()=>token),{call,url}=f;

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

const file=x=>({...x,path:full(x.name)});
const open=x=>{const l=media().map(file);openBox(f,l.find(y=>y.name===x.name)||file(x),l,{size})};

// ---- wysyłanie ----
let reload;
const queue=makeQueue({thanks:' Dziękujemy!',changed:busy=>{if(info.view){clearTimeout(reload);reload=setTimeout(()=>!viewing()&&load(),busy?4000:300)}}});
function add(list,sub){const who=(mem('jc-imie')||'').replace(/[\/\\\x00-\x1f]/g,' ').trim();
 queue.add([...list].map(file=>({api:f,file,name:file.name,path:[sub,who,file.name.replace(/[\/\\]/g,'_')].filter(x=>x&&x!=='.'&&x!=='..').join('/'),
  refuse:info.max&&file.size>info.max&&'Za duży: limit to '+size(info.max)})))}

function draw(){const pick=h('input',{type:'file',multiple:true,hidden:true,onchange:()=>{add(pick.files,info.view?dir:'');pick.value=''}});
 const drop=info.upload&&h('div.drop',{},btn('Dodaj zdjęcia lub pliki',()=>pick.click(),'.pri'),pick,h('input',{type:'text',placeholder:'Twoje imię (opcjonalnie)','aria-label':'Twoje imię; pliki trafią do folderu z tą nazwą',maxlength:60,value:mem('jc-imie'),autocomplete:'name',onchange:e=>mem('jc-imie',e.target.value)}),
  h('p.muted',{},info.view?'Możesz też przeciągnąć pliki na tę stronę.':'Wysłane pliki zobaczy tylko właściciel linku.'),queue.el);
 if(drop){let n=0;const has=e=>[...e.dataTransfer?.types||[]].includes('Files');
  addEventListener('dragenter',e=>{if(has(e)){n++;drop.classList.add('over')}});addEventListener('dragleave',e=>{if(has(e)&&--n<=0)drop.classList.remove('over')});
  addEventListener('dragover',e=>{if(has(e))e.preventDefault()});addEventListener('drop',e=>{if(!has(e))return;e.preventDefault();n=0;drop.classList.remove('over');add([...e.dataTransfer.items].filter(x=>x.kind==='file'&&!x.webkitGetAsEntry?.()?.isDirectory).map(x=>x.getAsFile()).filter(Boolean),info.view?dir:'')})}
 app.replaceChildren(h('div.lk',{},h('header',{},h('h1',{},info.title),info.view&&h('a.btn',{id:'zip',hidden:true},'Pobierz wszystko')),drop,info.view&&view))}
if(!id)note('Zły adres','Sprawdź, czy link skopiował się cały.');else{app.replaceChildren(h('div.login',{},h('p.muted',{},'Otwieram…')));start()}
