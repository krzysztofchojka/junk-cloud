// Wspólne dla panelu i publicznej strony docs/.
const file=p=>new URL(p,import.meta.url).href;
export function h(tag,a,...kids){const [t,...cl]=tag.split('.');const e=document.createElement(t||'div');if(cl.length)e.className=cl.join(' ');
 for(const[k,v]of Object.entries(a||{})){if(k.startsWith('on'))e.addEventListener(k.slice(2),v);else if(k==='html')e.innerHTML=v;else if(v===true)e.setAttribute(k,'');else if(v!==false&&v!=null)e.setAttribute(k,v)}
 for(const k of kids.flat(9))if(k!=null&&k!==false)e.append(k.nodeType?k:document.createTextNode(k));return e}
// Kolorowanie składni: k słowo kluczowe, s tekst, c komentarz, n liczba, v zmienna, f funkcja.
const words = {
  js: 'import from export default const let var function async await return new class extends constructor this super if else for of in while do try catch finally throw typeof null undefined true false',
  php: 'require function return new class extends public private if else for foreach while as try catch throw int string array null true false use define echo',
  sql: 'select from where insert into values update set delete create table on conflict do nothing ignore and or not order by limit returning',
  sh: 'sudo curl sh export',
};
const str = `"(?:\\\\[^]|[^"\\\\])*"|'(?:\\\\[^]|[^'\\\\])*'`;
const rules = {
  js: {c: '//.*|/\\*[^]*?\\*/', s: str + '|`(?:\\\\[^]|[^`\\\\])*`|(?<=[(,=!?&|:]\\s*)/(?![/*])(?:\\\\.|\\[(?:\\\\.|[^\\]])*\\]|[^/\\n\\\\])+/[gimsuy]*'},
  php: {c: '//.*|/\\*[^]*?\\*/', s: str, v: '\\$\\w+'},
  sql: {c: '--.*', s: str, v: '\\$\\d+|\\?'},
  sh: {c: '(?<=^|\\s)#.*', s: str, v: '\\$\\w+|\\b[A-Z_]{3,}(?==)|(?<=\\s)--?[a-z][\\w-]*'},
  toml: {c: '#.*', s: str, k: '^\\[.*\\]', v: '^\\w+(?=\\s*=)'},
  json: {v: '"[^"\\n]*"(?=\\s*:)', s: str, k: '\\b(?:true|false|null)\\b'},
};
rules.powershell = {s: str, v: '\\$[\\w:]+|(?<=\\s)-[a-z]+'};
function paint(h, t, lang) {
  const r = rules[lang]; if (!r) return t;
  const all = {...r, k: r.k || words[lang] && `\\b(?:${words[lang].replace(/ /g, '|')})\\b`, n: '\\b\\d[\\d_.]*\\b', f: '\\b[A-Za-z_]\\w*(?=\\()'};
  const o = []; let i = 0;
  for (const m of t.matchAll(new RegExp(Object.entries(all).filter(x => x[1]).map(([k, v]) => `(?<${k}>${v})`).join('|'), 'gm'))) {
    if (!m[0]) continue;
    o.push(t.slice(i, m.index), h('span.x-' + Object.keys(m.groups).find(k => m.groups[k] !== undefined), {}, m[0]));
    i = m.index + m[0].length;
  }
  return [...o, t.slice(i)];
}
// Jak na GitHubie, żeby te same odnośniki działały w panelu, w repo i w pobranym pliku.
const slug=t=>t.toLowerCase().replace(/[^\p{L}\p{N}\s_-]/gu,'').trim().replace(/ /g,'-');
const jump=e=>{e.preventDefault();e.currentTarget.closest('.doc').querySelector('[id="d-'+e.currentTarget.getAttribute('href').slice(1)+'"]')?.scrollIntoView()};
// mały czytnik Markdown: tyle, ile używają docs/api.md i docs/awarie.md
const inline=t=>{const o=[];let i=0;for(const m of t.matchAll(/`([^`]+)`|\*\*([^*]+)\*\*|\[([^\]]+)\]\(([^)]+)\)/g)){o.push(t.slice(i,m.index));o.push(m[1]?h('code',{},m[1]):m[2]?h('b',{},m[2]):h('a',m[4][0]==='#'?{href:m[4],onclick:jump}:{href:m[4].endsWith('junkcloud.js')?file('docs/junkcloud.js'):m[4],download:m[4].endsWith('.js')},m[3]));i=m.index+m[0].length}o.push(t.slice(i));return o};
function markdown(src){const L=src.split('\n'),o=[];for(let i=0;i<L.length;i++){const l=L[i];let m;
 if(l.startsWith('```')){const b=[];while(++i<L.length&&!L[i].startsWith('```'))b.push(L[i]);const t=b.join('\n');o.push(h('div.code',{},h('pre',{},paint(h,t,l.slice(3))),navigator.clipboard&&h('button',{type:'button',onclick:e=>{const b=e.currentTarget;navigator.clipboard.writeText(t).then(()=>{b.textContent='Skopiowane';setTimeout(()=>b.textContent='Kopiuj',2000)})}},'Kopiuj')))}
 else if(m=l.match(/^(#+) (.*)/))o.push(h('h'+m[1].length,{id:'d-'+slug(m[2])},inline(m[2])));
 else if(l[0]==='|'){const r=[];for(;L[i]?.[0]==='|';i++)r.push(L[i].slice(1,-1).split('|').map(x=>x.trim()));i--;o.push(h('div.scroll',{},h('table',{},h('thead',{},h('tr',{},r[0].map(x=>h('th',{},x)))),h('tbody',{},r.slice(2).map(x=>h('tr',{},x.map(y=>h('td',{},inline(y)))))))))}
 else if(l.startsWith('- ')){const r=[];for(;L[i]?.startsWith('- ');i++)r.push(h('li',{},inline(L[i].slice(2))));i--;o.push(h('ul',{},r))}
 else if(/^\d+\. /.test(l)){const r=[];const n=parseInt(l);for(;/^\d+\. /.test(L[i]||'');i++)r.push(h('li',{},inline(L[i].replace(/^\d+\. /,''))));i--;o.push(h('ol',{start:n},r))}
 else if(l.trim())o.push(h('p',{},inline(l)))}return o}
// own: rozdział, którego nie ma w plikach strony: {load, name}.
export function showDoc(box,own){const load=own?.load||(()=>fetch(file('docs/api.md')).then(r=>{if(!r.ok)throw 0;return r.text()}));box.replaceChildren('Wczytuję…');
 load().then(t=>{if(!own)t=t.replaceAll('https://cloud.example.com',location.origin);const o=markdown(t).slice(1);
  const save=()=>{const u=URL.createObjectURL(new Blob([t],{type:'text/markdown;charset=utf-8'}));h('a',{href:u,download:own?.name||'junk-cloud-dokumentacja.md'}).click();setTimeout(()=>URL.revokeObjectURL(u),6e4)};
  box.replaceChildren(h('p',{},h('button',{type:'button',onclick:save},'Pobierz całość jako .md')),h('div.toc',{},o.filter(e=>e.tagName==='H2').map(e=>h('a',{href:'#'+e.id.slice(2),onclick:jump},e.textContent))),...o)}).catch(()=>box.replaceChildren('Nie udało się wczytać dokumentacji.'))}
