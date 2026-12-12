const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const {setImmediate: settle} = require("node:timers/promises");
const test = require("node:test");
const vm = require("node:vm");

const worker = fs.readFileSync(path.join(__dirname, "../browser-extension/background.js"), "utf8");
const ref = "https://www.bilibili.com/video/BV1234567890";

function gate() {
  let open;
  const waiting = new Promise(resolve => { open = resolve; });
  return {waiting, open};
}

function browser({read, send} = {}) {
  let changed, message, session = "old";
  const sent = [];
  const chrome = {
    cookies: {
      onChanged: {addListener(listener) { changed = listener; }},
      getAllCookieStores: async () => [{id: "0", tabIds: [1]}],
      async get({name}) {
        const value = name === "SESSDATA" ? session : "";
        await read?.(name);
        return value ? {name, value} : null;
      }
    },
    tabs: {query: async () => []},
    runtime: {
      id: "test", onMessage: {addListener(listener) { message = listener; }},
      async sendNativeMessage(_, {action, cookie}) {
        sent.push([action, cookie]);
        await send?.(action);
        return {ok: true};
      }
    }
  };
  vm.runInNewContext(worker, {chrome, URL});
  return {
    sent,
    page(action) {
      const sender = {id: "test", frameId: 0, tab: {id: 1}, url: ref};
      if (action === "login") sender.url = "https://www.bilibili.com/?bilibridge_login=1";
      return new Promise(resolve => message({action, ref}, sender, resolve));
    },
    change(value, removed = false, cause = "explicit") {
      session = removed ? "" : value;
      const cookie = {name: "SESSDATA", storeId: "0", domain: ".bilibili.com", path: "/", value};
      changed({cookie, removed, cause});
    }
  };
}

for (const action of ["insert", "sync", "login", "play"]) {
  test("logout during the cookie read for " + action, async () => {
    const started = gate(), resume = gate();
    const b = browser({read(name) {
      if (name === "buvid4") { started.open(); return resume.waiting; }
    }});
    const response = action === "insert" ? b.change("old") : b.page(action);
    await started.waiting;
    b.change("old", true);
    await settle();
    assert.deepEqual(b.sent, [["logout", "SESSDATA=old"]]);
    resume.open();
    await response;
    await settle();
    const expected = [["logout", "SESSDATA=old"]];
    if (action === "play") expected.push(["play", ""]);
    assert.deepEqual(b.sent, expected);
  });
}

test("logout waits for a dispatched sync, but can run during playback", async () => {
  const sync = gate(), play = gate();
  const b = browser({send(action) {
    if (action === "sync") return sync.waiting;
    if (action === "play") return play.waiting;
  }});
  const syncing = b.page("sync"), playing = b.page("play");
  await settle();
  b.change("old", true);
  await settle();
  assert.equal(b.sent.length, 2);
  sync.open();
  await syncing;
  await settle();
  assert.deepEqual(b.sent[2], ["logout", "SESSDATA=old"]);
  play.open();
  await playing;
});

test("same-value refresh, replacement, and clearing a session", async () => {
  const b = browser();
  for (const [from, to] of [["old", "old"], ["old", "new"], ["new", ""]]) {
    b.change(from, true, "overwrite");
    b.change(to);
    await settle();
  }
  assert.deepEqual(b.sent, [
    ["sync", "SESSDATA=old"], ["logout", "SESSDATA=old"],
    ["sync", "SESSDATA=new"], ["logout", "SESSDATA=new"]
  ]);
});
