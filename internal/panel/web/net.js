// Z którym serwerem rozmawia panel. Strona podana przez serwer pyta tylko jego.
// Strona na Cloudflare (seed z listą serwerów) mierzy wszystkie, wybiera
// najszybszy i przechodzi na inny, gdy ten przestanie odpowiadać.
import {seed} from './site.js?v=V';

const here=new URL('.',import.meta.url).href;
export const cloud=!!seed;
export const file=p=>here+p;

const load=(k,v)=>{try{return JSON.parse(localStorage.getItem(k))??v}catch{return v}};
const save=(k,v)=>{try{localStorage.setItem(k,JSON.stringify(v))}catch{/* tryb prywatny */}};

// Lista: wbudowana w stronę, zapamiętana z ostatniej wizyty, z /nodes.json
// i od samego serwera. Późniejsze źródła poprawiają wcześniejsze.
const known=new Map();
function learn(d){if(!Array.isArray(d?.nodes))return;
 for(const n of d.nodes)if(n.id&&n.api&&n.s3)known.set(n.id,n);
 for(const id of d.revoked||[])known.delete(id)}
const remember=()=>save('jc-siec',{nodes:[...known.values()]});
if(cloud){learn(seed);learn(load('jc-siec'))}
const getList=(u,ms)=>fetch(u,{cache:'no-store',credentials:'omit',signal:AbortSignal.timeout(ms)}).then(r=>r.ok?r.json():null).then(d=>{learn(d);remember()}).catch(()=>{});

let cur=null,choosing=null,fixed=load('jc-panel','');
export const ms=new Map(); // id → opóźnienie albo null (nie odpowiada)
export const list=()=>[...known.values()].sort((a,b)=>a.name<b.name?-1:1);
export const current=()=>cur;
export const chosen=()=>fixed;

async function once(n,limit){const t=performance.now();const r=await fetch(n.s3+'/-/ping',{cache:'no-store',credentials:'omit',signal:AbortSignal.timeout(limit)});
 if((await r.json()).node!==n.id)throw new Error('inny serwer');return performance.now()-t}
// Pierwsze zapytanie zestawia połączenie, więc liczą się dopiero następne.
async function probe(n){try{await once(n,6000);ms.set(n.id,Math.min(await once(n,3000),await once(n,3000)));return n}catch{ms.set(n.id,null);return null}}

// Na wolne serwery czekamy najwyżej 300 ms dłużej niż na pierwszy, który odpowie.
const fastest=l=>new Promise(done=>{const ok=[];let left=l.length;if(!left)return done(null);
 const end=()=>done(ok.sort((a,b)=>ms.get(a.id)-ms.get(b.id))[0]||null);
 for(const n of l)probe(n).then(x=>{if(x&&ok.push(x)===1)setTimeout(end,300);if(!--left)end()})});

async function find(){
 const fresh=getList(file('nodes.json'),8000);
 const want=known.get(fixed);
 let n=want&&await probe(want);
 if(!n)n=await fastest(list());
 if(!n){await fresh;n=await fastest(list())} // wszystkie znane adresy mogły się zmienić
 cur=n;if(n)getList(n.s3+'/-/v1/nodes',8000);
 return n}
export const choose=()=>choosing??=find().finally(()=>{choosing=null});
export async function setServer(id){await choosing;fixed=id;save('jc-panel',id);cur=null;return choose()}
export const failed=n=>{if(cur===n)cur=null}; // następne zapytanie wybierze inny serwer
export const measure=()=>Promise.all(list().map(probe));

export class Down extends Error{constructor(){super('Żaden serwer nie odpowiada.');this.down=true}}
const dead=r=>r.status>=502&&r.status<=504; // odpowiada samo proxy, a serwer za nim nie

// send wysyła zapytanie do API panelu. again: można je bezpiecznie powtórzyć.
export async function send(path,opt,again){
 if(!cloud)return fetch(here+'api/'+path,opt);
 for(let i=0;;i++){
  const n=cur||await choose();if(!n)throw new Down();
  try{const r=await fetch(n.api+'api/'+path,{...opt,credentials:'include',...again?{signal:AbortSignal.timeout(20000)}:{}});if(!dead(r))return r}catch{/* brak połączenia */}
  if(cur===n)cur=null;
  const m=cur||await choose();if(!m)throw new Down();
  if(again&&i<2)continue;
  throw new Error(m===n?`Połączenie z serwerem ${n.name} zostało przerwane. Sprawdź, czy zmiana się zapisała.`:`Serwer ${n.name} przestał odpowiadać, panel przeszedł na ${m.name}. Sprawdź, czy zmiana się zapisała, i w razie potrzeby ją powtórz.`)}}

if(cloud)setInterval(()=>{if(cur&&!document.hidden)getList(cur.s3+'/-/v1/nodes',8000)},600000);
