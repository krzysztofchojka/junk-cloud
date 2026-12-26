// Wspólne dla panelu i publicznej strony docs/.
const file=p=>new URL(p,import.meta.url).href;
export function h(tag,a,...kids){const [t,...cl]=tag.split('.');const e=document.createElement(t||'div');if(cl.length)e.className=cl.join(' ');
 for(const[k,v]of Object.entries(a||{})){if(k.startsWith('on'))e.addEventListener(k.slice(2),v);else if(k==='html')e.innerHTML=v;else if(v===true)e.setAttribute(k,'');else if(v!==false&&v!=null)e.setAttribute(k,v)}
 for(const k of kids.flat(9))if(k!=null&&k!==false)e.append(k.nodeType?k:document.createTextNode(k));return e}
// mały czytnik Markdown: tyle, ile używa docs/api.md
const inline=t=>{const o=[];let i=0;for(const m of t.matchAll(/`([^`]+)`|\*\*([^*]+)\*\*|\[([^\]]+)\]\(([^)]+)\)/g)){o.push(t.slice(i,m.index));o.push(m[1]?h('code',{},m[1]):m[2]?h('b',{},m[2]):h('a',{href:m[4].endsWith('junkcloud.js')?file('docs/junkcloud.js'):m[4],download:m[4].endsWith('.js')},m[3]));i=m.index+m[0].length}o.push(t.slice(i));return o};
function markdown(src){const L=src.split('\n'),o=[];for(let i=0;i<L.length;i++){const l=L[i];let m;
 if(l.startsWith('```')){const b=[];while(++i<L.length&&!L[i].startsWith('```'))b.push(L[i]);const t=b.join('\n');o.push(h('div.code',{},h('pre',{},t),navigator.clipboard&&h('button',{type:'button',onclick:e=>{const b=e.currentTarget;navigator.clipboard.writeText(t).then(()=>{b.textContent='Skopiowane';setTimeout(()=>b.textContent='Kopiuj',2000)})}},'Kopiuj')))}
 else if(m=l.match(/^(#+) (.*)/))o.push(h('h'+m[1].length,{},inline(m[2])));
 else if(l[0]==='|'){const r=[];for(;L[i]?.[0]==='|';i++)r.push(L[i].slice(1,-1).split('|').map(x=>x.trim()));i--;o.push(h('div.scroll',{},h('table',{},h('thead',{},h('tr',{},r[0].map(x=>h('th',{},x)))),h('tbody',{},r.slice(2).map(x=>h('tr',{},x.map(y=>h('td',{},inline(y)))))))))}
 else if(l.startsWith('- ')){const r=[];for(;L[i]?.startsWith('- ');i++)r.push(h('li',{},inline(L[i].slice(2))));i--;o.push(h('ul',{},r))}
 else if(l.trim())o.push(h('p',{},inline(l)))}return o}
export function showDoc(box){box.replaceChildren('Wczytuję…');fetch(file('docs/api.md')).then(r=>{if(!r.ok)throw 0;return r.text()}).then(t=>box.replaceChildren(...markdown(t.replaceAll('https://cloud.example.com',location.origin)).slice(1))).catch(()=>box.replaceChildren('Nie udało się wczytać dokumentacji.'))}
