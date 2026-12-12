// The build prepends SHELL_CACHE, PRECACHE, WORKSPACES and the one-use update query key.
const shellPath = '/home';
const assets = new Set(PRECACHE.map(([path]) => path).filter(path => path !== shellPath));
const workspaces = new Set(WORKSPACES);

self.addEventListener('install', event => {
  event.waitUntil((async () => {
    const cache = await caches.open(SHELL_CACHE);
    // /home serves index.html. Verify the whole build before exposing it, including across a deployment or Access redirect.
    await cache.addAll(PRECACHE.map(([path, integrity]) => new Request(path, {
      integrity, redirect: 'error', cache: path === shellPath ? 'no-store' : 'default',
    })));
    await self.skipWaiting();
  })());
});

self.addEventListener('activate', event => {
  event.waitUntil((async () => {
    const keys = await caches.keys();
    await Promise.all(keys.filter(key => key.startsWith('fleet-') && key !== SHELL_CACHE).map(key => caches.delete(key)));
  })());
});

self.addEventListener('fetch', event => {
  const { request } = event;
  if (request.method !== 'GET') return;
  const url = new URL(request.url);
  if (url.origin !== self.location.origin) return;

  let key;
  if (request.mode === 'navigate' && request.destination === 'document' && workspaces.has(url.pathname.split('/')[1])) {
    if (url.searchParams.has('signin') || url.searchParams.has(UPDATE_QUERY)) return;
    key = shellPath;
  } else if (!url.search && assets.has(url.pathname) && !request.headers.has('Range')) {
    key = url.pathname;
  } else {
    return;
  }
  event.respondWith(caches.match(key, { cacheName: SHELL_CACHE }).catch(() => undefined)
    .then(response => response ?? fetch(request)));
});
