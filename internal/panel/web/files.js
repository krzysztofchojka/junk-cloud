// Zakładka Pliki: przeglądanie bucketu, podgląd, pobieranie, wysyłanie i ZIP.
import {h} from './doc.js?v=V';
import {makeApi,makeQueue,openBox,viewing,dropped,kind,ext} from './transfer.js?v=V';

// ui: funkcje i stan panelu z app.js.
export function makeFiles(ui){
 const {api,state,own,modal,toast,btn,table,tr,field,inp,chk,sel,size,when,pl,pname,draw}=ui;
 const path={b:'',p:''};
 let box=null,items=[],after='',seq=0,later;
 const marked=new Set(),bin=btn('Usuń zaznaczone',()=>run(()=>remove(client(path.b),[...marked])),'.bad');
 const count=()=>{bin.hidden=!marked.size;bin.textContent=`Usuń zaznaczone (${marked.size})`};

 // ---- przepustki ----
 // Treść plików idzie prosto z adresu S3, bez ciasteczka, z przepustką w adresie.
 const clients={};
 function client(b){return clients[b]??=(()=>{let tok='',exp=0,asking=null;
  return makeApi('/-/v1/browse/'+b,()=>tok,force=>{if(!force&&Date.now()<exp-3600000)return false;
   return asking??=api('files/ticket',{Bucket:b}).then(r=>{tok=r.token;exp=Date.now()+r.seconds*1000;return true}).finally(()=>{asking=null})})})()}
 const forget=()=>{for(const k in clients)delete clients[k]};
 const run=async f=>{try{await f()}catch(e){toast(e.message,true)}};

 // ---- lista ----
 const queue=makeQueue({changed:busy=>{clearTimeout(later);later=setTimeout(()=>box?.isConnected&&!viewing()&&load(),busy?4000:300)}});
 const enter=p=>{path.p=p;marked.clear();draw()};
 const link=(t,f)=>h('a',{href:'#pliki',style:'color:var(--accent)',onclick:e=>{e.preventDefault();f()}},t);
 async function load(more){
  const at=box,s=++seq,{b,p}=path;
  try{const r=await api('objects?'+new URLSearchParams({bucket:b,prefix:p,...more?{after}:{}}));if(s!==seq||at!==box)return;
   items=(more?items:[]).concat(r.items.filter(o=>o.name));after=r.after;show(r.more)}
  catch(e){if(s===seq&&at===box)at.replaceChildren(h('div.empty',{},e.message))}}
 function copies(o){return state().buckets.find(x=>x.name===path.b)?.mirror.map(s=>{const n=s.reduce((a,id)=>a+(o.copies?.[id]||0),0),ok=n>=o.chunks,id=s.find(id=>o.copies?.[id])||s[0];
  return h('span.tag',{style:ok?'':'color:var(--amber);border-color:var(--amber)'},pname(id)+(ok?'':` ${n}/${o.chunks}`))})}
 const mark=(p,name)=>h('input',{type:'checkbox','aria-label':'Zaznacz '+name,checked:marked.has(p),onchange:e=>{e.target.checked?marked.add(p):marked.delete(p);count()}});
 const cell=(f,o,a)=>f?h('div.pickable',{},mark(path.p+o.name,o.name),a):a;
 const del=(f,o)=>btn('Usuń',()=>run(()=>remove(f,[path.p+o.name])),'.bad',{'aria-label':'Usuń '+o.name});
 function show(more){const f=own()&&client(path.b);
  box.replaceChildren(table(['Nazwa','>Rozmiar','Zmieniono','Kopie',''],items.map(o=>o.dir
   ?tr(cell(f,o,link(o.name,()=>enter(path.p+o.name))),'','','',f?h('div.act',{},btn('Pobierz ZIP',()=>save(f,'zip',path.p+o.name)),del(f,o)):'')
   :tr(f?cell(f,o,link(o.name,()=>look(f,o))):h('span.mono',{},o.name),{r:size(o.size)},when(o.mtime),copies(o),f?h('div.act',{},ext(o.name)==='zip'&&btn('Rozpakuj',()=>run(()=>unzip(f,path.p+o.name))),btn('Pobierz',()=>save(f,'file',path.p+o.name)),del(f,o)):'')),
   own()?'Pusto w tym folderze. Przeciągnij tu pliki albo użyj przycisku Wyślij pliki.':'Pusto w tym folderze.','.files'),more?h('p',{style:'text-align:center;margin:12px'},btn('Pokaż więcej',e=>{e.currentTarget.disabled=true;load(true)})):'')}

 // ---- podgląd i pobieranie ----
 function look(f,o){run(async()=>{
  const tab=ext(o.name)==='pdf'&&open('','_blank'); // po oczekiwaniu przeglądarka blokuje nowe karty
  try{await f.open()}catch(e){tab&&tab.close();throw e}
  if(tab){tab.opener=null;tab.location=f.url('file',{path:path.p+o.name});return}
  const p=path.p,all=items.filter(x=>!x.dir).map(x=>({name:x.name,size:x.size,v:x.mtime,path:p+x.name})),x=all.find(x=>x.name===o.name);
  openBox(f,x,all.filter(x=>/^(img|video)$/.test(kind(x.name))),{size,text:true,save:x=>save(f,'file',x.path)})})}
 // Najpierw pytamy, czy się uda: odpowiedź z błędem zastąpiłaby cały panel.
 const save=(f,op,p)=>run(async()=>{await f.open();const a=f.url(op,{path:p,dl:1}),r=await fetch(a,{method:'HEAD',credentials:'omit',cache:'no-store'}).catch(()=>null);
  if(!r?.ok)throw new Error(!r?'Brak połączenia z serwerem.':r.status===404?'Tego już nie ma. Odśwież listę.':r.status===401?'Dostęp wygasł. Odśwież stronę.':r.status===503?'Serwer jest zajęty albo dysk nie odpowiada. Spróbuj za chwilę.':'Błąd '+r.status);
  h('a',{href:a,download:''}).click()});

 // ---- wysyłanie ----
 const tidy=p=>p.split(/[\/\\]/).map(x=>x.replace(/[\x00-\x1f\x7f]/g,'_')).filter(x=>x&&x!=='.'&&x!=='..').join('/');
 const clash=async(f,paths)=>paths.length?(await f.call('clash',{},{method:'POST',body:JSON.stringify({Paths:paths})})).clash:[];
 const radio=(name,v,on,t,s,extra)=>h('label.opt',{},h('input',{type:'radio',name,value:v,checked:on}),h('span',{style:'flex:1;min-width:0'},h('b',{},t),s&&h('small',{},s),extra));
 async function send(list){if(!list.length)return;const {b,p}={...path},f=client(b),l=list.map(x=>({file:x.file,path:p+tidy(x.rel)}));
  const taken=new Set(await clash(f,l.map(x=>x.path)));
  const go=mode=>queue.add(l.filter(x=>mode!=='skip'||!taken.has(x.path)).map(x=>({api:f,file:x.file,path:x.path,name:x.path.slice(p.length),stop:true,over:mode==='over'&&taken.has(x.path),
   done:r=>{if(l.length===1&&ext(x.path)==='zip'&&r?.name)zipSent(f,b,r.name)}})));
  if(!taken.size)return go('');
  modal(taken.size===1?'Taki plik już tu jest':pl(taken.size,'plik już tu jest','pliki już tu są','plików już tu jest'),h('div',{},
   h('p.mono',{},[...taken].slice(0,5).map(x=>h('div',{},x)),taken.size>5&&`… i ${taken.size-5} więcej`),
   h('div.opts',{},radio('m','keep',true,'Zostaw oba','Nowy dostanie dopisek „(2)”.'),radio('m','over',false,'Zastąp','Treść dotychczasowych plików przepadnie.'),radio('m','skip',false,'Pomiń','Wyślij tylko te, których tu nie ma.'))),'Wyślij',async d=>{go(d.get('m'))})}
 function zipSent(f,b,p){if(document.querySelector('.modal')||viewing()||!box?.isConnected||path.b!==b)return toast('Archiwum wysłane. Rozpakujesz je przyciskiem przy pliku.');run(()=>unzip(f,p))}
 const pick=folder=>{const i=h('input',{type:'file',multiple:true,webkitdirectory:folder,onchange:()=>run(()=>send([...i.files].map(x=>({file:x,rel:x.webkitRelativePath||x.name}))))});i.click()};
 const mkdir=()=>modal('Nowy folder',field('Nazwa',inp('n','',{required:true,maxlength:200})),'Utwórz',async d=>{const n=tidy(d.get('n'));if(!n)throw new Error('Podaj nazwę.');await client(path.b).call('folder',{path:path.p+n},{method:'POST'});path.p+=n+'/'});
 // Przeciąganie na całą zakładkę; nasłuch jest jeden, a widok rysuje się wiele razy.
 let deep=0;const has=e=>box?.isConnected&&own()&&path.b&&!document.querySelector('.modal')&&[...e.dataTransfer?.types||[]].includes('Files');
 addEventListener('dragenter',e=>{if(has(e)){deep++;box.classList.add('over')}});
 addEventListener('dragleave',e=>{if(has(e)&&--deep<=0){deep=0;box.classList.remove('over')}});
 addEventListener('dragover',e=>{if(has(e))e.preventDefault()});
 addEventListener('drop',e=>{if(!has(e))return;e.preventDefault();deep=0;box.classList.remove('over');run(async()=>send(await dropped(e.dataTransfer)))});

 // ---- usuwanie ----
 async function remove(f,paths){
  const body=JSON.stringify({Paths:paths}),n=await f.call('measure',{},{method:'POST',body}),last=x=>x.replace(/\/$/,'').split('/').pop()+(x.endsWith('/')?'/':''),dirs=paths.some(x=>x.endsWith('/'));
  modal(paths.length===1?`Usunąć ${last(paths[0])}?`:`Usunąć ${pl(paths.length,'pozycję','pozycje','pozycji')}?`,h('div',{},
   paths.length>1&&h('p.mono',{},paths.slice(0,6).map(x=>h('div',{},last(x))),paths.length>6&&`… i ${paths.length-6} więcej`),
   h('p',{},n.files?[dirs?'Razem z zawartością folderów zniknie ':'Zniknie ',h('b',{},pl(n.files,'plik','pliki','plików')+', '+size(n.bytes)),'.']:'Nie ma w środku żadnych plików.'),
   h('p',{},'Tego nie cofniesz w panelu.')),'Usuń',async()=>{
   let from=0,gone=0,again={};marked.clear();count();
   queue.add([{name:'Usuwam '+(paths.length===1?last(paths[0]):pl(paths.length,'pozycję','pozycje','pozycji')),size:n.files,stop:true,run:async j=>{
    for(;;){const r=await f.call('remove',{from,...again},{method:'POST',body,signal:j.ac.signal});from=r.next;gone+=r.files;again={again:1};j.prog(gone);if(r.done)return}},
    done:()=>toast(gone?`Usunięto ${pl(gone,'plik','pliki','plików')}.`:'Usunięto.')}])})}

 // ---- rozpakowywanie ----
 const JUNK=n=>n.startsWith('__MACOSX/')||/(^|\/)(\.DS_Store|thumbs\.db|desktop\.ini)$/i.test(n); // jak zipJunk na serwerze
 const WHY={path:'z niebezpieczną albo złą nazwą',pass:'zaszyfrowane hasłem',method:'w nieobsługiwanej kompresji'};
 function grow(l){const root={dirs:new Map(),files:[],n:0,size:0};for(const x of l){let d=root;const s=x.n.split('/'),f=s.pop();d.n++;d.size+=x.s;for(const k of s){if(!d.dirs.has(k))d.dirs.set(k,{dirs:new Map(),files:[],n:0,size:0});d=d.dirs.get(k);d.n++;d.size+=x.s}d.files.push([f,x.s])}return root}
 // Wnętrze folderu powstaje dopiero po rozwinięciu, bo archiwum może mieć tysiące plików.
 function branch(name,d,open,fresh){const in_=h('div');let made=false;const fill=()=>{if(!made){made=true;in_.append(...inside(d))}};if(open)fill();
  return h('details',{open,ontoggle:fill},h('summary',{},h('span'+(fresh?'.new':''),{},name+'/'),h('span.muted.num',{},`  ${pl(d.n,'plik','pliki','plików')}, ${size(d.size)}`)),in_)}
 function inside(d,open,fresh){const cut=(l,f)=>[...l.slice(0,200).map(f),...l.length>200?[h('div.muted',{},`… i ${l.length-200} więcej`)]:[]];
  return[...cut([...d.dirs],([k,x])=>branch(k,x,open,fresh)),...cut(d.files,([n,s])=>h('div.leaf',{},h('span'+(fresh?'.new':''),{},n),h('span.muted.num',{},size(s))))]}

 async function unzip(f,p){
  const wait=toast('Czytam archiwum…'),info=await f.call('zipinfo',{path:p}).finally(()=>wait?.remove?.()),b=path.b;
  const here=p.slice(0,p.lastIndexOf('/')+1),zip=p.slice(here.length),bad=info.items.filter(x=>x.w),fine=info.items.filter(x=>!x.w),junk=fine.filter(x=>JUNK(x.n)),real=fine.filter(x=>!JUNK(x.n));
  if(!fine.length)throw new Error(bad.length?'Nie ma tu czego rozpakować: '+[...new Set(bad.map(x=>WHY[x.w]))].join(', ')+'.':'To archiwum jest puste.');
  const base=real.length?real:fine,top=base[0].n.split('/')[0],one=base.every(x=>x.n.startsWith(top+'/')),g=grow(base);
  const name=inp('dir',zip.replace(/\.zip$/i,'')||'archiwum',{type:'text',maxlength:200,'aria-label':'Nazwa nowego folderu'});
  const strip=one&&chk('strip',`Pomiń folder „${top}” z archiwum i weź samą jego zawartość`,false),tree=h('div.tree'),hit=h('div');
  const say=one?h('p',{},'Wszystko w archiwum leży w jednym folderze ',h('b',{},top+'/'),'.')
   :h('p',{},'W archiwum nie ma wspólnego folderu. Leży w nim luzem: ',h('b',{},[g.dirs.size&&pl(g.dirs.size,'folder','foldery','folderów'),g.files.length&&pl(g.files.length,'plik','pliki','plików')].filter(Boolean).join(' i ')),'.');
  let form,seen='',last=null,timer;
  // plan liczy, co i pod jaką nazwą powstanie; to samo robi serwer.
  const plan=()=>{const d=new FormData(form),sub=d.get('to')==='new'?tidy(name.value):'',s=one&&d.has('strip')?top:'',l=d.has('junk')?real:fine;
   return{d,sub,to:here+(sub?sub+'/':''),strip:s,junk:d.has('junk'),l:s?l.map(x=>x.n.startsWith(s+'/')?{...x,n:x.n.slice(s.length+1)}:x):l}};
  const key=q=>JSON.stringify([q.to,q.strip,q.junk]);
  async function check(q){const k=key(q);if(last?.k!==k)last={k,r:clash(f,q.l.map(x=>q.to+x.n))};const r=await last.r.catch(e=>{last=null;throw e});if(key(plan())!==k)return r;
   if(seen!==k){seen=k;hit.replaceChildren(...!r.length?[]:[h('div.note.warn',{},h('b',{},pl(r.length,'plik już tu jest','pliki już tu są','plików już tu jest')),h('div.mono',{},r.slice(0,3).join(', ')+(r.length>3?'…':''))),
    h('div.opts',{},radio('over','',true,'Pomiń je','Zostają dotychczasowe.'),radio('over','1',false,'Zastąp','Dotychczasowa treść przepadnie.'))])}return r}
  function redraw(){const q=plan(),t=grow(q.l),where=b+'/'+here;name.disabled=q.d.get('to')!=='new';
   tree.replaceChildren(h('div.muted',{},where),...q.sub?[branch(q.sub,t,true,true)]:inside(t,false,true));
   clearTimeout(timer);timer=setTimeout(()=>check(q).catch(()=>{}),350)}
  const body=h('div',{},h('p.muted',{},`${pl(fine.length,'plik','pliki','plików')}, po rozpakowaniu ${size(fine.reduce((a,x)=>a+x.s,0))}`),say,
   h('div.opts',{},radio('to','new',!one,'Do nowego folderu','',name),radio('to','here',one,'Prosto do obecnego folderu',one?`Powstanie tu folder „${top}”, chyba że go pominiesz.`:g.dirs.size+g.files.length>1?'Zawartość wymiesza się z tym, co już tu jest.':'')),
   strip,junk.length>0&&real.length>0&&chk('junk',`Pomiń śmieci systemowe (${junk.length}): __MACOSX, .DS_Store, Thumbs.db`,true),
   h('b',{},'Tak będzie po rozpakowaniu'),tree,hit,
   bad.length>0&&h('div.note.warn',{},Object.keys(WHY).map(w=>[w,bad.filter(x=>x.w===w)]).filter(x=>x[1].length).map(([w,l])=>h('div',{},`Pominę ${pl(l.length,'plik','pliki','plików')} ${WHY[w]}, np. `,h('span.mono',{},l[0].n)))),
   chk('drop','Usuń archiwum po udanym rozpakowaniu',false));
  const m=modal('Rozpakuj '+zip,body,'Rozpakuj',async d=>{
   const q=plan();if(d.get('to')==='new'&&!q.sub)throw new Error('Podaj nazwę folderu.');
   const old=seen,r=await check(q);if(r.length&&old!==key(q))throw new Error('Część plików już tu jest. Wybierz, co z nimi zrobić.');
   const ends=[];let sum=0;for(const x of info.items)ends.push(sum+=x.w||q.junk&&JUNK(x.n)?0:x.s);
   const args={path:p,v:info.v,to:q.to,...q.strip?{strip:q.strip}:{},...q.junk?{junk:1}:{},...d.get('over')?{over:1}:{}},drop=d.has('drop');
   let from=0,files=0,skipped=0;
   queue.add([{name:`Rozpakowuję ${zip} → ${q.sub||path.p&&here||b}/`.replace(/\/\/$/,'/'),size:sum,stop:true,run:async j=>{j.prog(from?ends[from-1]:0);
    for(;;){const r=await f.call('unzip',{...args,from},{method:'POST',signal:j.ac.signal});files+=r.files;skipped+=r.skipped;from=r.next;if(from)j.prog(ends[from-1]);if(r.done)break}
    if(drop&&!skipped)await f.call('delete',{path:p,v:info.v},{method:'POST'})},
    done:()=>toast(`Rozpakowano ${pl(files,'plik','pliki','plików')}${skipped?`, pominięto ${skipped}`:''}.${drop&&skipped?' Archiwum zostaje, bo nie wszystko z niego wyszło.':''}`)}])});
  form=m.f;
  form.addEventListener('change',e=>{if(e.target.name==='to'&&strip)strip.querySelector('input').checked=e.target.value==='new';if(e.target.name!=='over'&&e.target.name!=='drop')redraw()});
  name.addEventListener('input',redraw);redraw()}

 // ---- widok ----
 function view(){const S=state();if(!S.buckets.some(b=>b.name===path.b)){path.b=(S.buckets.find(b=>ui.isFav(b.name))||S.buckets[0])?.name||'';path.p=''}
  box=h('section.card',{},h('div.empty',{},path.b?'Wczytuję…':'Najpierw utwórz bucket.'));if(path.b)load();
  count();const parts=path.p.split('/').filter(Boolean),mine=own()&&!!path.b;
  return[h('div.top',{},h('h1',{},'Pliki'),h('span.sp'),h('div.wide',{},sel('b',S.buckets.map(b=>[b.name,b.name]),path.b,{'aria-label':'Bucket',onchange:e=>{path.b=e.target.value;enter('')}}))),
   h('p.crumb',{},link(path.b,()=>enter('')),parts.map((x,i)=>[' / ',link(x,()=>enter(parts.slice(0,i+1).join('/')+'/'))])),
   mine&&h('div.fbar',{},btn('Wyślij pliki',()=>pick(false),'.pri'),btn('Wyślij folder',()=>pick(true)),btn('Nowy folder',mkdir),btn('Pobierz ten folder (ZIP)',()=>save(client(path.b),'zip',path.p)),btn('Udostępnij linkiem',()=>ui.linkForm(null,path.b,path.p)),bin),
   mine&&h('div.queue',{},queue.el),box]}
 return{view,busy:queue.busy,forget,show:b=>{path.b=b;path.p='';marked.clear()}}}
