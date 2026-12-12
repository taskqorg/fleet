// Fleet service worker cleanup stub: removes legacy caches and unregisters itself.
self.addEventListener('install',()=>self.skipWaiting());
self.addEventListener('activate',e=>e.waitUntil(caches.keys().then(ks=>Promise.all(ks.filter(k=>k.startsWith('fleet-')).map(k=>caches.delete(k)))).then(()=>self.registration.unregister())));
