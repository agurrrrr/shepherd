// PWA shell + Web Push for task-complete notifications.
// Shepherd still needs a live daemon; we only cache the app shell for install.

const CACHE_NAME = 'shepherd-v3';

self.addEventListener('install', () => {
  self.skipWaiting();
});

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches.keys().then((names) =>
      Promise.all(names.filter((n) => n !== CACHE_NAME).map((n) => caches.delete(n)))
    )
  );
  self.clients.claim();
});

// Bundled pixel fonts (Galmuri11 alone is ~0.5MB, no unicode-range split).
// Vite fingerprints them under /_app/immutable/, so cache-first is safe and
// keeps the UI in its own typeface offline and on reload.
function isFontRequest(request) {
  if (request.method !== 'GET') return false;
  if (request.destination === 'font') return true;
  return /\.(woff2?|ttf)$/.test(new URL(request.url).pathname);
}

// Shown while the daemon is off. It retries by itself, so the app comes back
// as soon as the server answers.
function offlinePage() {
  const ko = (self.navigator.language || '').toLowerCase().startsWith('ko');
  const title = ko ? 'Shepherd 서버가 꺼져 있습니다' : 'The Shepherd server is off';
  const text = ko
    ? '메뉴에서 Shepherd를 열거나 실행 파일을 더블클릭하면 서버가 켜집니다. 터미널에서는 shepherd serve -d 를 실행하십시오. 서버가 켜지면 이 화면은 자동으로 바뀝니다.'
    : 'Open Shepherd from the app menu or double-click its file to start the server. In a terminal, run shepherd serve -d. This page reloads when the server is on.';
  return new Response(
    `<!doctype html><html lang="${ko ? 'ko' : 'en'}"><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>Shepherd</title>
<style>body{margin:0;min-height:100vh;display:grid;place-items:center;background:#0f0f11;color:#eee;font:16px/1.7 system-ui,sans-serif}main{max-width:34rem;padding:2rem}h1{font-size:1.4rem}p{color:#bbb}</style>
<main><h1>${title}</h1><p>${text}</p></main>
<script>setInterval(() => fetch('/api/health').then((r) => r.ok && location.reload()).catch(() => {}), 2000)</script></html>`,
    { status: 503, headers: { 'Content-Type': 'text/html; charset=utf-8' } }
  );
}

self.addEventListener('fetch', (event) => {
  if (event.request.mode === 'navigate') {
    event.respondWith(
      fetch(event.request).catch(() =>
        caches.match(event.request).then((r) => r || caches.match('/')).then((r) => r || offlinePage())
      )
    );
    return;
  }
  if (isFontRequest(event.request)) {
    event.respondWith(
      caches.open(CACHE_NAME).then((cache) =>
        cache.match(event.request).then(
          (hit) =>
            hit ||
            fetch(event.request).then((res) => {
              if (res.ok) cache.put(event.request, res.clone());
              return res;
            })
        )
      )
    );
  }
});

self.addEventListener('push', (event) => {
  let data = {
    title: 'Shepherd',
    body: '작업이 끝났습니다',
    url: '/',
    tag: 'shepherd'
  };
  try {
    if (event.data) {
      data = { ...data, ...event.data.json() };
    }
  } catch {
    try {
      const text = event.data && event.data.text();
      if (text) data.body = text;
    } catch {
      // keep defaults
    }
  }

  event.waitUntil(
    self.registration.showNotification(data.title || 'Shepherd', {
      body: data.body || '',
      icon: '/icon-192.png',
      badge: '/badge-96.png',
      tag: data.tag || 'shepherd',
      renotify: true,
      data: { url: data.url || '/' }
    })
  );
});

self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  const target = new URL(event.notification.data?.url || '/', self.location.origin).href;

  event.waitUntil(
    (async () => {
      const windows = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
      for (const client of windows) {
        if (client.url === target && 'focus' in client) {
          return client.focus();
        }
      }
      if (windows[0]) {
        if ('focus' in windows[0]) await windows[0].focus();
        if ('navigate' in windows[0]) return windows[0].navigate(target);
      }
      if (self.clients.openWindow) {
        return self.clients.openWindow(target);
      }
    })()
  );
});
