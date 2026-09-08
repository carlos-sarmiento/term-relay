const CACHE = 'term-relay-shell-v2';

self.addEventListener('install', event => {
  event.waitUntil(caches.open(CACHE).then(cache => cache.addAll(['/','/favicon.svg','/manifest.webmanifest','/icon-192.png','/icon-512.png'])));
  self.skipWaiting();
});

self.addEventListener('activate', event => {
  event.waitUntil(self.clients.claim());
});

self.addEventListener('fetch', event => {
  if (event.request.method !== 'GET' || event.request.url.includes('/ws')) return;
  event.respondWith(fetch(event.request).catch(() => caches.match(event.request)));
});
