// Worker strony panelu. Pliki strony Cloudflare podaje sam, bez udziału tego
// kodu (za darmo i bez limitu). Worker obsługuje tylko:
//   /nodes.json   lista serwerów, zapamiętana w KV i odświeżana co 5 minut
//   /s/…          strona linku do plików
//   /-/…          publiczne API junk-cloud, przekazywane do działającego serwera
import seed from './seed.json';

const KEY = 'nodes';
const WRITE_EVERY = 6 * 3600e3; // bez zmian zapisuj rzadko: KV ma dzienny limit
const site = new URL(seed.site).hostname;

// Przyjmujemy tylko adresy HTTPS spod domeny strony. Przeglądarka wysyła tam
// hasło, więc pomyłka w adresach nie może skierować jej gdzie indziej.
const ours = u => {
  try {
    const x = new URL(u);
    return x.protocol === 'https:' && x.hostname.endsWith('.' + site);
  } catch {
    return false;
  }
};
const usable = l => (l || []).filter(n => n.id && ours(n.s3) && (!n.api || ours(n.api)));

const json = (x, status = 200, cache = 'no-store') => new Response(JSON.stringify(x), {
  status,
  headers: {'Content-Type': 'application/json', 'Cache-Control': cache, 'Access-Control-Allow-Origin': '*', 'X-Content-Type-Options': 'nosniff'},
});

async function known(env) {
  const x = await env.NODES.get(KEY, {type: 'json', cacheTtl: 60}).catch(() => null);
  return x?.nodes?.length ? x : seed;
}

async function ask(n) {
  try {
    const r = await fetch(n.s3 + '/-/v1/nodes', {signal: AbortSignal.timeout(8000)});
    const d = await r.json();
    return r.ok && Array.isArray(d.nodes) ? {from: n.id, nodes: usable(d.nodes), revoked: d.revoked || []} : null;
  } catch {
    return null;
  }
}

// merge składa odpowiedzi: o sobie najlepiej wie sam serwer, a odłączony
// znika, gdy powie o tym którykolwiek z pozostałych.
export function merge(answers) {
  const by = new Map(), gone = new Set(answers.flatMap(a => a.revoked));
  for (const a of answers) {
    for (const n of a.nodes) {
      const old = by.get(n.id);
      if (!old || a.from === n.id) by.set(n.id, {...n, online: n.online || !!old?.online});
      else old.online ||= n.online;
    }
  }
  return {
    nodes: [...by.values()].filter(n => !gone.has(n.id)).sort((a, b) => a.name < b.name ? -1 : 1),
    revoked: [...gone].sort(),
  };
}

async function refresh(env) {
  const old = await known(env);
  let got = (await Promise.all(old.nodes.map(ask))).filter(Boolean);
  if (!got.length) got = (await Promise.all(seed.nodes.map(ask))).filter(Boolean);
  const now = merge(got);
  if (!now.nodes.length) return; // nikt nie odpowiada: zostaje ostatnia znana lista
  const same = JSON.stringify([old.nodes, old.revoked]) === JSON.stringify([now.nodes, now.revoked]);
  if (same && Date.now() - Date.parse(old.updated || 0) < WRITE_EVERY) return;
  await env.NODES.put(KEY, JSON.stringify({site: seed.site, updated: new Date().toISOString(), ...now}));
}

// Aplikacje, które pytały dotąd ten adres o endpointy, działają dalej.
async function relay(req, env, url) {
  if (req.method === 'OPTIONS') {
    return new Response(null, {status: 204, headers: {'Access-Control-Allow-Origin': '*', 'Access-Control-Allow-Methods': 'GET', 'Access-Control-Allow-Headers': '*, Authorization', 'Access-Control-Max-Age': '3600'}});
  }
  if (req.method !== 'GET' || !/^\/-\/(ping|health|v1\/[a-z]+)$/.test(url.pathname)) return json({code: 'NotFound', error: 'Nie ma takiego adresu'}, 404);
  const headers = {};
  if (req.headers.has('Authorization')) headers.Authorization = req.headers.get('Authorization');
  const l = (await known(env)).nodes;
  for (const n of [...l].sort((a, b) => b.online - a.online)) {
    try {
      const r = await fetch(n.s3 + url.pathname + url.search, {headers, redirect: 'manual', signal: AbortSignal.timeout(8000)});
      if (r.status < 500) return r;
    } catch { /* następny */ }
  }
  return json({code: 'Unavailable', error: 'Żaden serwer nie odpowiada'}, 503);
}

export default {
  async fetch(req, env) {
    const url = new URL(req.url);
    if (url.pathname === '/nodes.json' || url.pathname === '/-/v1/nodes') return json(await known(env), 200, 'public, max-age=60');
    if (url.pathname.startsWith('/-/')) return relay(req, env, url);
    // Link do plików: każdy adres /s/… to ta sama strona, a dane bierze z serwera.
    if (url.pathname.startsWith('/s/')) return env.ASSETS.fetch(new Request(new URL('/link', url), {method: 'GET'}));
    return json({code: 'NotFound', error: 'Nie ma takiego adresu'}, 404);
  },
  async scheduled(_, env) {
    await refresh(env);
  },
};
