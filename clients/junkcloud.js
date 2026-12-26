// Wybór najszybszego serwera junk-cloud. Bez zależności: Node 18+, Deno, Bun
// i przeglądarka.
//
//   import {endpoints, rank} from './junkcloud.js';
//   const list = await endpoints('https://cloud.example.com', {bucket: 'filmy', key: ID, secret: SEKRET});
//   const best = await rank(list);        // [0] to najszybszy, .url to endpoint S3
//
// Sekretu nie wysyłaj do przeglądarki: endpoints() wołaj na swoim serwerze,
// a do strony przekaż samą listę. rank() nie potrzebuje klucza.

const basic = (key, secret) => ({Authorization: 'Basic ' + btoa(key + ':' + secret)});

export async function endpoints(base, {bucket = '', key, secret}) {
  const u = new URL('/-/v1/endpoints', base);
  if (bucket) u.searchParams.set('bucket', bucket);
  const r = await fetch(u, {headers: basic(key, secret), signal: AbortSignal.timeout(10000)});
  const j = await r.json();
  if (!r.ok) throw new Error(j.error);
  return j.endpoints;
}

// nodes pobiera publiczną listę serwerów, bez klucza. base to strona panelu na
// Cloudflare (/nodes.json) albo dowolny serwer (/-/v1/nodes).
export async function nodes(base) {
  for (const path of ['/nodes.json', '/-/v1/nodes']) {
    const r = await fetch(new URL(path, base), {signal: AbortSignal.timeout(10000)});
    const j = r.ok && await r.json().catch(() => null);
    if (j?.nodes) return j.nodes.map(n => ({...n, node: n.id, urls: {s3: [{url: n.s3, scope: 'public'}]}}));
  }
  throw new Error('brak listy serwerów pod ' + base);
}

async function once(url, node, ms) {
  const t = performance.now();
  const r = await fetch(url + '/-/ping', {cache: 'no-store', signal: AbortSignal.timeout(ms)});
  // Ten sam adres prywatny może w innej sieci należeć do kogoś obcego.
  if ((await r.json()).node !== node) throw new Error('inny serwer');
  return performance.now() - t;
}

async function speed(url, size, auth) {
  const t = performance.now();
  const r = await fetch(url + '/-/v1/speed?size=' + size, {headers: auth, signal: AbortSignal.timeout(20000)});
  if (!r.ok) throw new Error('HTTP ' + r.status);
  const n = (await r.arrayBuffer()).byteLength;
  return n / (performance.now() - t) * 1000;
}

// rank mierzy każdy adres i zwraca działające, od najlepszego:
// {name, node, url, ms, bps?, local_percent}. Jeden wpis na serwer.
// speedSize > 0 mierzy też pobieranie (wymaga key i secret) i sortuje po nim.
export async function rank(list, {timeout = 3000, tries = 3, speedSize = 0, key, secret} = {}) {
  const got = await Promise.all(list.map(async e => {
    const all = await Promise.allSettled((e.urls.s3 || []).map(async ({url}) => {
      await once(url, e.node, timeout); // pierwsze zapytanie zestawia połączenie
      let ms = Infinity;
      for (let i = 0; i < tries; i++) ms = Math.min(ms, await once(url, e.node, timeout));
      return {name: e.name, node: e.node, location: e.location, local_percent: e.local_percent, url, ms};
    }));
    return all.filter(x => x.status === 'fulfilled').map(x => x.value).sort((a, b) => a.ms - b.ms)[0];
  }));
  const ok = got.filter(Boolean).sort((a, b) => a.ms - b.ms);
  if (!speedSize) return ok;
  for (const x of ok) { // po kolei, żeby pomiary nie zabierały sobie łącza
    x.bps = await speed(x.url, speedSize, basic(key, secret)).catch(() => 0);
  }
  return ok.sort((a, b) => b.bps - a.bps);
}
