// Shows the notifications band3-party sends (notify.go) while the party's page is
// closed or the phone is locked, and opens the page when one is tapped. The page
// (band3's web/party.html) registers it.
"use strict";

self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (event) => event.waitUntil(self.clients.claim()));

const pages = () => self.clients.matchAll({type: "window", includeUncontrolled: true});

self.addEventListener("push", (event) => {
  let said = {};
  try { said = event.data.json(); } catch (e) {}
  event.waitUntil((async () => {
    // a browser takes the permission back for a push that shows nothing
    await self.registration.showNotification(said.title || "Rock Band song queue", {
      body: said.body || "", tag: said.tag || "party", renotify: true, requireInteraction: !!said.stay,
      icon: "/p/icon.png", badge: "/p/badge.png", vibrate: [200, 100, 200], data: {url: said.url || "/p/"},
    });
    // the page then knows they arrive
    for (const page of await pages()) page.postMessage({arrived: said.tag});
  })());
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const url = event.notification.data.url;
  event.waitUntil((async () => {
    for (const page of await pages()) {
      try {
        await page.focus();
        page.postMessage({open: url});  // in case it's another party's
        return;
      } catch (e) {}
    }
    await self.clients.openWindow(url);
  })());
});
