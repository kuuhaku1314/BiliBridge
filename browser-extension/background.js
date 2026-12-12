const hostName = "com.bilibridge.desktop";
const cookieURL = "https://api.bilibili.com/";
const names = ["SESSDATA", "buvid3", "buvid4"];
const videoPage = /^\/(video\/BV[0-9A-Za-z]{10}|bangumi\/play\/(ep|ss)[1-9][0-9]{0,18})\/?$/;
const liveRoomPage = /^\/[1-9][0-9]{0,18}\/?$/;
const qualities = new Set([6, 16, 32, 64, 74, 80, 112, 116, 120, 125, 126, 127]);
const codecs = new Set([7, 12, 13]);

function isLoginPage(page) {
  return page.origin === "https://www.bilibili.com" && page.pathname === "/" &&
    page.searchParams.get("bilibridge_login") === "1";
}

async function storeForTab(tabId) {
  const stores = await chrome.cookies.getAllCookieStores();
  const store = stores.find(entry => entry.tabIds.includes(tabId));
  if (!store) {
    throw new Error("无法定位当前标签页的 B 站登录会话");
  }
  return store.id;
}

async function readCookie(storeId) {
  // getAll filters parent-domain cookies by their canonical domain.
  // A named lookup uses the Bilibili API origin already in our permissions.
  const cookies = await Promise.all(names.map(name =>
    chrome.cookies.get({url: cookieURL, name, storeId})));
  return cookies.filter(cookie => cookie?.value && !cookie.partitionKey)
    .map(cookie => `${cookie.name}=${cookie.value}`).join("; ");
}

const accounts = new Map();

function accountForStore(storeId) {
  let account = accounts.get(storeId);
  if (!account) {
    account = {revision: 0, pending: Promise.resolve(), overwrites: new Map()};
    accounts.set(storeId, account);
  }
  return account;
}

// Native messages start separate processes. Wait for each account update to
// finish before sending the next one from this store.
function queueAccountUpdate(account, update) {
  const result = account.pending.then(update);
  account.pending = result.catch(() => {});
  return result;
}

async function hasLoginTab(storeId) {
  const [tabs, stores] = await Promise.all([
    chrome.tabs.query({url: "https://www.bilibili.com/*"}),
    chrome.cookies.getAllCookieStores()
  ]);
  const store = stores.find(entry => entry.id === storeId);
  return tabs.some(tab => store?.tabIds.includes(tab.id) && tab.url && isLoginPage(new URL(tab.url)));
}

async function syncAccount(storeId, action) {
  const account = accountForStore(storeId);
  const revision = account.revision;
  const cookie = await readCookie(storeId);
  // A cookie insertion can be the result of a login completed in-page.
  const nativeAction = action ?? (await hasLoginTab(storeId) ? "login" : "sync");
  return queueAccountUpdate(account, () => {
    if (revision !== account.revision) {
      return {ok: false, error: "B 站登录状态已变更"};
    }
    if (action !== "sync" && !cookie.startsWith("SESSDATA=")) {
      return {ok: false, error: "请先在网页中登录 B 站"};
    }
    return chrome.runtime.sendNativeMessage(hostName, {action: nativeAction, cookie});
  });
}

// Login can finish inside the current page without a navigation.
chrome.cookies.onChanged.addListener(({cookie, removed, cause}) => {
  if (cookie.name !== "SESSDATA" || cookie.partitionKey ||
      !["bilibili.com", "api.bilibili.com"].includes(cookie.domain.replace(/^\./, ""))) {
    return;
  }
  const account = accountForStore(cookie.storeId);
  account.revision++;
  const scope = cookie.domain + "/" + cookie.path;
  if (removed && cause === "overwrite") {
    // Chrome follows this removal with an insertion at the same domain/path.
    account.overwrites.set(scope, cookie.value);
    return;
  }
  const previous = (removed && cookie.value) || account.overwrites.get(scope);
  account.overwrites.delete(scope);
  if (previous && (removed || previous !== cookie.value)) {
    queueAccountUpdate(account, () =>
      chrome.runtime.sendNativeMessage(hostName, {action: "logout", cookie: `SESSDATA=${previous}`}));
  }
  if (!removed && cookie.value) {
    syncAccount(cookie.storeId).catch(() => {});
  }
});

chrome.runtime.onMessage.addListener((message, sender, sendResponse) => {
  if (sender.id !== chrome.runtime.id || sender.frameId !== 0 || !sender.tab || !sender.url ||
      !["play", "sync", "login"].includes(message.action)) {
    return false;
  }
  const senderPage = new URL(sender.url);
  let page = senderPage;
  if (message.action === "play") {
    // The sender URL can be stale after a same-document video switch.
    try {
      page = new URL(message.ref);
    } catch {
      return false;
    }
    if (page.origin !== senderPage.origin || page.username || page.password) {
      return false;
    }
  }
  if (message.action === "login" && !isLoginPage(page)) {
    return false;
  }
  const liveRoom = page.origin === "https://live.bilibili.com" && liveRoomPage.test(page.pathname);
  if (!liveRoom && (page.origin !== "https://www.bilibili.com" ||
      (message.action === "play" && !videoPage.test(page.pathname)))) {
    return false;
  }
  const ref = new URL(page.pathname, page.origin);
  const part = page.searchParams.get("p");
  if (!liveRoom && part && /^[1-9][0-9]{0,5}$/.test(part)) {
    ref.searchParams.set("p", part);
  }
  (async () => {
    try {
      const storeId = await storeForTab(sender.tab.id);
      if (message.action !== "play") {
        sendResponse(await syncAccount(storeId, message.action));
        return;
      }
      // Opening the player can take seconds. Only take a consistent cookie
      // snapshot here so playback never holds the account update queue.
      const account = accountForStore(storeId);
      let cookie, revision;
      do {
        revision = account.revision;
        cookie = await readCookie(storeId);
      } while (revision !== account.revision);
      const quality = message.quality;
      const validQuality = liveRoom ? Number.isInteger(quality) && quality > 0 && quality <= 30000 : qualities.has(quality);
      const block = message.action === "play" && !liveRoom ? message.danmakuBlock : undefined;
      const layout = message.action === "play" && !liveRoom ? message.danmakuLayout : undefined;
      sendResponse(await chrome.runtime.sendNativeMessage(hostName, {
        action: message.action,
        ref: ref.href,
        at: Number.isFinite(message.at) ? Math.max(0, message.at) : 0,
        quality: validQuality ? quality : 0,
        codec: codecs.has(message.codec) ? message.codec : 0,
        danmakuBlock: block ? {scroll: block.scroll === true, top: block.top === true, bottom: block.bottom === true} : undefined,
        danmakuLayout: layout ? {
          area: Number.isFinite(layout.area) && layout.area >= 0 && layout.area <= 100 ? Math.round(layout.area) : 0,
          fontScale: Number.isFinite(layout.fontScale) && layout.fontScale >= 0.5 && layout.fontScale <= 2 ? layout.fontScale : 0
        } : undefined,
        cookie
      }));
    } catch (error) {
      const detail = String(error.message || error);
      const missingHost = /native messaging host|specified native|receiving end/i.test(detail);
      sendResponse({ok: false, error: missingHost ? "请先打开 BiliBridge 托盘程序" : detail});
    }
  })();
  return true;
});
