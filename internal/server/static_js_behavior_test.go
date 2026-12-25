package server

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
)

// 静的エクスポートと公開ページの JavaScript（static/js/static-search.js・public.js）と、設定の重なりを選ぶ画面（remote_sync.js）を
// Node.js で実際に動かして、画面に出る振る舞いを確かめる。ブラウザの代わりに、必要な分だけの DOM（下の harness）を用意する。外部のライブラリは使わない。
// Node.js が無い環境では、見落とさないよう失敗にする（skip しない）。

// staticJSHarness は node で動かす試験の本体。引数は 試験の名前・static/js のパス。失敗は例外（終了コード 1）で伝える。
const staticJSHarness = `
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");
const assert = require("assert");
const [scenario, jsDir, dataFile] = process.argv.slice(2);

class El {
  constructor(tag) {
    this.tag = tag; this.children = []; this.attrs = {}; this.className = ""; this.text = ""; this.listeners = {};
    this.focusCalls = 0; this.top = 0; this.hash = ""; this.href = "";
    const cls = new Set();
    this.classList = { add: (c) => cls.add(c), remove: (c) => cls.delete(c), contains: (c) => cls.has(c) };
  }
  set textContent(v) { this.children = []; this.text = String(v); }
  get childNodes() { return this.children; }
  get textContent() { return this.text + this.children.map((c) => c.textContent).join(""); }
  appendChild(c) { this.children.push(c); return c; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null; }
  removeAttribute(k) { delete this.attrs[k]; }
  addEventListener(type, fn) { (this.listeners[type] = this.listeners[type] || []).push(fn); }
  getClientRects() { return [{}]; }
  getBoundingClientRect() { return { top: this.top, bottom: this.top + 40 }; }
  focus() { this.focusCalls++; }
  all(tag) {
    let out = [];
    this.children.forEach((c) => { if (c.tag === tag) out.push(c); if (c.all) out = out.concat(c.all(tag)); });
    return out;
  }
}
const textNode = (t) => { const n = new El("#text"); n.text = t; return n; };

function newContext(extra) {
  const ctx = {
    console, setTimeout, clearTimeout, URLSearchParams, Promise, Object, Array, String, Math, parseFloat, parseInt,
    decodeURIComponent, encodeURIComponent, JSON, Number,
    navigator: { platform: "Linux" },
    history: { replaceState() {} },
    MutationObserver: class { observe() {} },
  };
  Object.assign(ctx, extra);
  vm.createContext(ctx);
  vm.runInContext("var window = globalThis;", ctx);
  return ctx;
}
const load = (ctx, file) => vm.runInContext(fs.readFileSync(path.join(jsDir, file), "utf8"), ctx, { filename: file });
const tick = (ms) => new Promise((r) => setTimeout(r, ms || 30));

// ---- static-search.js ----
const filler = (n) => "あいうえお".repeat(Math.ceil(n / 5)).slice(0, n);
const section = (id, heading, text) => ({ id, heading, text });
function article(title, url, sections, lang) {
  // 本文 Text は先頭 2000 文字まで。それ以降の語はセクションにしか無い（export.go の searchTextRunes）。
  const full = sections.map((s) => s.text).join("\n");
  return { title, url, kind: "post", lang: lang || "ja", published: "2026-10-27T09:00:00+09:00", text: full.slice(0, 2000), sections };
}
const index = {
  articles: [
    article("公開の手順", "/docs/a/", [
      section("intro", "はじめに", filler(2100)),
      section("deploy-step", "反映の手順", "ここでは Deploy の手順を説明します。"),
      section("hook-step", "通知の設定", "完了の通知は Hook で受け取ります。"),
    ]),
    article("連携ガイド", "/docs/b/", [
      section("intro", "概要", filler(2100)),
      section("deploy-hook", "Deploy Hook", "Deploy Hook を使うと、外部から反映を始められます。"),
    ]),
    article("日本語と英語", "/docs/c/", [
      section("top", "先頭", filler(2200)),
      section("pub", "公開", "公開の流れは次のとおりです。"),
      section("wh", "連携", "Webhook で外部のサービスへ知らせます。"),
    ]),
    article("無関係", "/docs/d/", [section("only", "別の話", filler(2100) + "天気の話")]),
    article("English only", "/en/docs/e/", [section("x", "X", "Deploy Hook in English page")], "en"),
  ],
};

function mountSearch(query, fetchImpl) {
  const form = new El("form"), input = new El("input"), target = new El("div");
  form.attrs["data-static-search"] = "#results";
  target.attrs["data-index"] = "/search-index.json";
  form.querySelector = (sel) => (sel === "input[name=q]" ? input : null);
  const document = {
    documentElement: new El("html"),
    querySelector: (sel) => (sel === "form[data-static-search]" ? form : sel === "#results" ? target : null),
    querySelectorAll: () => [],
    createElement: (t) => new El(t),
    createTextNode: textNode,
  };
  document.documentElement.attrs.lang = "ja";
  const ctx = newContext({ document, location: { search: "?q=" + encodeURIComponent(query), pathname: "/search/" }, fetch: fetchImpl });
  load(ctx, "static-search.js");
  return { ctx, target, hits: () => target.all("a").map((a) => a.href) };
}
const okFetch = (url) => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(JSON.parse(JSON.stringify(index))) });

async function searchScenarios() {
  // 前提: 2,000 文字より後の語は本文 Text には無く、セクションだけにある。
  index.articles.slice(0, 3).forEach((a) => {
    assert.ok(!/deploy|hook|webhook/i.test(a.text), a.title + ": the keyword must not be in the first 2000 characters");
  });

  // 1. 複数語が別々のセクションにあっても、記事がヒットし、語を含むセクションのアンカー（#id）付きのリンクを返す。
  let m = mountSearch("Deploy Hook", okFetch);
  await tick();
  assert.deepStrictEqual(m.hits(), ["/docs/a/#deploy-step", "/docs/b/#deploy-hook"],
    "Deploy Hook: words split across sections still match, and each hit links to its section: got " + m.hits());
  assert.ok(!m.target.textContent.includes("見つかりませんでした"));

  // 2. 日本語＋英語の複数語（全角・大文字小文字の違いも無視）。
  m = mountSearch("公開　ＷＥＢＨＯＯＫ", okFetch);
  await tick();
  assert.deepStrictEqual(m.hits().filter((h) => h.startsWith("/docs/c/")), ["/docs/c/#pub"],
    "ja+en multi words: got " + m.hits());

  // 3. 他の言語のページ・語を含まないページは出ない。
  m = mountSearch("Deploy Hook", okFetch);
  await tick();
  assert.ok(m.hits().every((h) => !h.startsWith("/en/") && !h.startsWith("/docs/d/")), "got " + m.hits());

  // 4. 一致が無いときだけ「見つかりませんでした」を出す。
  m = mountSearch("存在しない語句zzz", okFetch);
  await tick();
  assert.ok(m.target.textContent.includes("一致するページは見つかりませんでした"), m.target.textContent);

  // 5. 読み込みに失敗したときは「該当なし」と断定せず、エラーを出す（HTTP エラーも通信の失敗も）。
  for (const failing of [
    () => Promise.resolve({ ok: false, status: 500, json: () => Promise.resolve({}) }),
    () => Promise.reject(new Error("network down")),
    () => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({ nope: true }) }),
  ]) {
    m = mountSearch("Deploy Hook", failing);
    await tick();
    const text = m.target.textContent;
    assert.ok(text.includes("検索できませんでした"), "error message expected, got: " + text);
    assert.ok(!text.includes("見つかりませんでした"), "must not claim no results on a load failure: " + text);
    assert.ok(!text.includes("件"), "must not show a result count on a load failure: " + text);
    assert.strictEqual(m.hits().length, 0);
  }
}

// ---- public.js ----
async function tocScenario() {
  const headings = {};
  const links = [];
  const toc = new El("nav");
  ["h1", "h2", "h3"].forEach((id, i) => {
    const h = new El("h2");
    h.top = [-300, 20, 700][i];
    headings[id] = h;
    const a = new El("a");
    a.hash = "#" + id;
    a.attrs.href = "#" + id;
    links.push(a);
  });
  toc.querySelectorAll = (sel) => (sel === 'a[href^="#"]' ? links : []);

  let queued = null;
  const winListeners = {};
  const docListeners = {};
  const document = {
    documentElement: new El("html"),
    scrollingElement: { scrollHeight: 5000 },
    activeElement: null,
    querySelector: () => null,
    querySelectorAll: (sel) => (sel === ".toc" ? [toc] : []),
    getElementById: (id) => headings[id] || null,
    addEventListener: (t, fn) => { (docListeners[t] = docListeners[t] || []).push(fn); },
  };
  document.documentElement.attrs.lang = "ja";
  class FakeMutationObserver { observe() {} }
  const ctx = newContext({
    document, location: { hash: "" }, MutationObserver: FakeMutationObserver,
    scrollY: 0, innerHeight: 800,
    getComputedStyle: () => ({ getPropertyValue: () => "" }),
    requestAnimationFrame: (fn) => { queued = fn; return 1; },
    addEventListener: (t, fn) => { (winListeners[t] = winListeners[t] || []).push(fn); },
  });
  load(ctx, "public.js");
  const flush = () => { const fn = queued; queued = null; assert.ok(fn, "a frame must be scheduled"); fn(); };
  const current = () => links.filter((a) => a.getAttribute("aria-current") !== null);
  const expectCurrent = (want, label) => {
    const cur = current();
    assert.strictEqual(cur.length, 1, label + ": exactly one link has aria-current, got " + cur.length);
    assert.strictEqual(cur[0], links[want], label + ": wrong link is current");
    assert.strictEqual(cur[0].getAttribute("aria-current"), "location", label);
  };

  // 最初の位置: 2 つ目の見出しが画面の上の線を越えた現在位置。
  flush();
  expectCurrent(1, "initial");

  // スクロールすると、現在位置の見出しのリンクへ移り、前のリンクからは外れる。
  headings.h1.top = -900; headings.h2.top = -400; headings.h3.top = 10;
  assert.ok(winListeners.scroll && winListeners.scroll.length, "scroll listener must be registered");
  winListeners.scroll.forEach((fn) => fn());
  flush();
  expectCurrent(2, "after scroll down");
  assert.strictEqual(links[1].getAttribute("aria-current"), null, "previous link must lose aria-current");

  // 上へ戻すと元のリンクへ戻る。
  headings.h1.top = -300; headings.h2.top = 20; headings.h3.top = 700;
  winListeners.scroll.forEach((fn) => fn());
  flush();
  expectCurrent(1, "after scroll up");
  assert.strictEqual(links[2].getAttribute("aria-current"), null);

  // 目次の追随はフォーカスを奪わない。
  assert.strictEqual(document.activeElement, null);
  [...links, ...Object.values(headings)].forEach((e) => assert.strictEqual(e.focusCalls, 0, "focus() must not be called"));
}

// ---- remote_sync.js: 設定の重なりを選ぶ画面 ----
// dataFile は、サーバーが描いた管理画面の #settings-conflict-modal を [タグ, 属性, 子] の木にしたもの。
// raw なら部品だけを作り、remote_sync.js は動かさない。
function conflictPage(raw) {
  const byID = {};
  const build = ([tag, attrs, children]) => {
    const e = new El(tag);
    Object.assign(e.attrs, attrs);
    e.hidden = "hidden" in attrs;
    if (tag === "input") { e.value = attrs.value; e.checked = "checked" in attrs; e.name = ""; }
    children.forEach((c) => {
      const child = typeof c === "string" ? textNode(c) : build(c);
      e.children.push(child);
    });
    if (attrs.id) byID[attrs.id] = e;
    e.walk = (visit) => { e.children.forEach((c) => { if (c.walk) { visit(c); c.walk(visit); } }); };
    e.querySelectorAll = (sel) => {
      const m = sel.match(/^([a-z]*)(?:\[([a-z-]+)(?:="([^"]*)")?\])?$/);
      assert.ok(m, "unsupported selector " + sel);
      const found = [];
      e.walk((c) => {
        if ((!m[1] || c.tag === m[1]) && (!m[2] || c.getAttribute(m[2]) !== null && (m[3] === undefined || c.getAttribute(m[2]) === m[3]))) found.push(c);
      });
      return found;
    };
    e.querySelector = (sel) => e.querySelectorAll(sel)[0] || null;
    if (tag === "template") e.content = { cloneNode: () => build(["fragment", {}, children]) };
    return e;
  };
  const dialog = build(JSON.parse(fs.readFileSync(dataFile, "utf8")));
  dialog.showModal = () => { dialog.open = true; };
  dialog.close = (value) => {
    if (!dialog.open) return;
    dialog.open = false;
    if (value !== undefined) dialog.returnValue = value;
    const fns = dialog.listeners.close || [];
    dialog.listeners.close = [];
    fns.forEach((fn) => fn());
  };
  const button = new El("button"), result = new El("p"), banner = new El("div");
  button.text = "公開サーバーへ反映する";
  const settings = new El("p"), articles = build(["p", {}, [["a", {}, []], ["span", {}, []]]]);
  Object.assign(byID, { "remote-push-settings": button, "remote-push-result": result, "remote-dirty-banner": banner,
    "remote-dirty-items": settings, "remote-dirty-articles": articles });

  const sent = [], toasts = [], replies = [];
  const page = { dirty: false, reloaded: 0 };
  const document = {
    getElementById: (id) => byID[id] || null,
    querySelector: (sel) => (sel.startsWith("form[data-dirty-guard]") && page.dirty ? new El("form") : null),
    querySelectorAll: () => [],
    addEventListener() {},
    createElement: (t) => new El(t),
  };
  const items = () => byID["settings-conflict-items"].children;
  const parts = {
    dialog, button, result, items,
    byID: (id) => byID[id], set: (id, e) => { byID[id] = e; },
    pick: (i, side) => items()[i].querySelectorAll('input[type="radio"]').forEach((r) => { r.checked = r.value === side; }),
  };
  if (raw) return parts;
  const ctx = newContext({
    document, location: { pathname: "/admin/settings/general" }, cmsClearReflectErrors() {},
    sorus: {
      el: () => new El("span"), fmtDate: String, toast: (m, kind) => toasts.push([m, kind]),
      reopenWith: (message, kind) => { page.reloaded++; page.flash = { message, kind }; },
      remoteDirty: { add() { settings.hidden = false; }, clear() { settings.hidden = true; } },
      postJSON: (url, body) => {
        assert.strictEqual(url, "/admin/remote/settings/push");
        const choices = body.get("choices");
        sent.push(choices ? JSON.parse(choices) : null);
        return Promise.resolve(replies.shift());
      },
    },
  });
  load(ctx, "remote_sync.js");
  return Object.assign(page, parts, {
    sent, toasts,
    push: async (reply) => { replies.push(reply); button.listeners.click.forEach((fn) => fn()); await tick(); },
    apply: async (reply) => { replies.push(reply); dialog.close("apply"); await tick(); },
    radio: (i, side) => items()[i].querySelectorAll('input[type="radio"]').find((r) => r.value === side),
    text: (i, side) => items()[i].querySelector('[data-conflict-text="' + side + '"]').textContent,
  });
}

const conflict = (key, label, server, local, more) => Object.assign({ key, label, server: { text: server }, local: { text: local }, seen: "s-" + server, mine: "m-" + local }, more);
const asked = (...conflicts) => ({ ok: false, status: 409, data: { message: "まだ何も反映していません", conflicts } });
const pushed = { ok: true, status: 200, data: { message: "反映しました" } };

async function settingsConflictScenario() {
  // 重なりが無ければ、何も尋ねずに反映する。
  let p = conflictPage();
  await p.push(pushed);
  assert.deepStrictEqual(p.sent, [null]);
  assert.ok(!p.dialog.open);
  assert.strictEqual(p.result.textContent, "反映しました");

  // 重なった項目だけを並べ、初めはどちらも選ばない（どちらかを選んでおくと、そのまま押したときに片方の内容が黙って消える）。
  p = conflictPage();
  const name = conflict("site_name", "サイト名", "A の名前", "B の名前");
  const image = conflict("site_og_image", "共有画像", "", "", { note: "細かな違い", icon: true, server: { text: "公開中", image: "data:a" }, local: { text: "この PC" } });
  await p.push(asked(name, image));
  assert.ok(p.dialog.open);
  assert.strictEqual(p.items().length, 2);
  assert.deepStrictEqual([p.text(0, "server"), p.text(0, "local")], ["A の名前", "B の名前"]);
  assert.strictEqual(p.items()[0].querySelector("[data-conflict-label]").textContent, "サイト名");
  const nothingChosen = () => {
    p.items().forEach((item) => item.querySelectorAll('input[type="radio"]').forEach((r) => {
      assert.ok(!r.checked, "nothing may be chosen in advance");
      assert.strictEqual(r.getAttribute("required"), "", "the browser must ask for a choice in each item");
    }));
    const form = p.dialog.querySelector("form"), button = p.byID("settings-conflict-apply");
    assert.ok(form.getAttribute("novalidate") === null && button.getAttribute("formnovalidate") === null, "the browser must check the choices");
    assert.ok(button.getAttribute("type") === "submit" && button.getAttribute("disabled") === null);
    assert.strictEqual(p.byID("settings-conflict-cancel").getAttribute("type"), "button", "leaving must not ask for the choices");
  };
  nothingChosen();
  assert.notStrictEqual(p.radio(0, "server").name, p.radio(1, "server").name, "each item is its own group");
  assert.strictEqual(p.radio(0, "server").name, p.radio(0, "local").name);
  assert.ok(p.items()[0].querySelector("[data-conflict-note]").hidden);
  assert.strictEqual(p.items()[1].querySelector("[data-conflict-note]").textContent, "細かな違い");
  const img = (side) => p.items()[1].querySelector('[data-conflict-image="' + side + '"]');
  assert.ok(!img("server").hidden && img("server").src === "data:a" && img("local").hidden);
  assert.strictEqual(img("server").className, "settings-conflict-icon", "a favicon is shown small");
  assert.ok(p.byID("settings-conflict-again").hidden);
  assert.strictEqual(p.radio(0, "server").focusCalls, 1, "the first choice must get the focus");
  assert.ok(!p.button.disabled, "the button must work again after closing");

  // 選んでいる間にさらに変わったら、変わった項目だけをもう一度尋ね、ほかの項目は選んだ結果のまま送る。
  p.pick(0, "server");
  p.pick(1, "local");
  const changed = conflict("site_name", "サイト名", "C の名前", "B の名前");
  await p.apply(asked(changed));
  assert.deepStrictEqual(p.sent[1], [
    { key: "site_name", seen: "s-A の名前", mine: "m-B の名前", keep: true },
    { key: "site_og_image", seen: "s-", mine: "m-", keep: false },
  ]);
  assert.ok(p.dialog.open && p.items().length === 1 && !p.byID("settings-conflict-again").hidden);
  nothingChosen();
  p.pick(0, "local");
  await p.apply(pushed);
  assert.deepStrictEqual(p.sent[2], [
    { key: "site_og_image", seen: "s-", mine: "m-", keep: false },
    { key: "site_name", seen: "s-C の名前", mine: "m-B の名前", keep: false },
  ]);
  assert.strictEqual(p.result.textContent, "反映しました");
  assert.strictEqual(p.reloaded, 0, "nothing on this PC changed");

  // やめたら（取り消しのボタン・Esc）何も送らず、まだ反映していないことを残す。
  for (const cancel of [(p) => p.byID("settings-conflict-cancel").onclick(), (p) => p.dialog.close()]) {
    p = conflictPage();
    await p.push(asked(name));
    cancel(p);
    await tick();
    assert.strictEqual(p.sent.length, 1);
    assert.strictEqual(p.result.textContent, "まだ何も反映していません");
    assert.ok(p.button.focusCalls === 1 && !p.button.disabled, "the focus must go back to the button");
  }

  // 公開サーバーの内容を選んだら、前の値の残る設定の画面を開き直す。保存していない入力があれば開き直さない。
  for (const dirty of [false, true]) {
    p = conflictPage();
    p.dirty = dirty;
    await p.push(asked(name));
    p.pick(0, "server");
    await p.apply(pushed);
    assert.strictEqual(p.reloaded, dirty ? 0 : 1);
    if (!dirty) assert.strictEqual(p.flash.message, "反映しました");
  }

  // ボタンは、押せば送れるものが残っているあいだだけ出す。食い違いを選ぶのを待つ記事だけなら、記事へのリンクだけを残す。
  for (const [settings, retryable, shown] of [[[], false, false], [[], true, true], [["media"], false, true]]) {
    p = conflictPage();
    await p.push({ ok: true, status: 200, data: { message: "反映しました", dirty_settings: settings,
      dirty_articles: { count: 1, retryable, text: "1 件の記事", href: "/admin", articles: { a: { reason: "", choice: retryable ? "" : "version" } } } } });
    assert.strictEqual(!p.button.hidden, shown, "unsent settings " + settings + ", retryable article " + retryable);
    assert.ok(!p.byID("remote-dirty-articles").hidden);
  }
}

// ---- sorus_common.js: 未反映のバナー ----
// 画像を元に戻したら、バナーの項目を外す。ほかに未反映が無ければバナーごと隠し、送り直せる記事があるときだけボタンを残す。
async function dirtyBannerScenario() {
  const open = (keys, articles, retryable) => {
    const byID = {}, heading = new El("span"), items = new El("p");
    ["remote-dirty-banner", "remote-push-settings", "remote-push-result", "remote-dirty-articles"].forEach((id) => { byID[id] = new El("div"); });
    byID["remote-dirty-items"] = items;
    items.appendChild(heading);
    items.setAttribute("data-remote-dirty", "");
    items.setAttribute("data-remote-dirty-sep", "・");
    items.removeChild = (c) => items.children.splice(items.children.indexOf(c), 1);
    items.querySelector = (sel) => items.children.find((c) => {
      const key = c.getAttribute("data-remote-dirty-item");
      return key !== null && (sel === "[data-remote-dirty-item]" || sel === '[data-remote-dirty-item="' + key + '"]');
    }) || null;
    Object.defineProperty(items, "firstElementChild", { get: () => items.children[0] });
    Object.defineProperty(heading, "nextSibling", { get: () => items.children[1] });
    byID["remote-dirty-articles"].hidden = !articles;
    if (retryable) byID["remote-push-settings"].setAttribute("data-retryable", "");
    items.hidden = byID["remote-dirty-banner"].hidden = true;
    const ctx = newContext({
      document: { getElementById: (id) => byID[id] || null, querySelector: () => null, createElement: (t) => new El(t), createTextNode: textNode },
      location: {}, sessionStorage: { getItem: () => null },
    });
    load(ctx, "sorus_common.js");
    keys.forEach((k) => ctx.sorus.remoteDirty.add(k));
    return { dirty: ctx.sorus.remoteDirty, items, banner: byID["remote-dirty-banner"], button: byID["remote-push-settings"], text: () => items.textContent.trim() };
  };
  let b = open(["general", "media"]);
  assert.ok(!b.banner.hidden && b.text() === "general・media");
  b.dirty.remove("theme");
  assert.strictEqual(b.text(), "general・media", "an item that is not there changes nothing");
  b.dirty.remove("media");
  assert.ok(!b.banner.hidden && !b.button.hidden && b.text() === "general");
  b.dirty.remove("general");
  assert.ok(b.banner.hidden && b.button.hidden);
  b.dirty.add("media");
  assert.ok(!b.banner.hidden && !b.button.hidden && b.text() === "media", "it comes back when an image changes again");
  for (const retryable of [false, true]) {
    b = open(["media"], true, retryable);
    b.dirty.remove("media");
    assert.ok(!b.banner.hidden && b.items.hidden, "the articles stay in the banner");
    assert.strictEqual(b.button.hidden, !retryable);
  }
}

// ---- sorus_common.js: 通知を残して開き直す ----
// 開き直した画面は、反映のボタンが無くなり remote_sync.js を読み込まないことがある。どの画面でも、1度だけ通知が出る。
async function reopenScenario() {
  const store = {}, toasts = [], opened = [];
  const open = () => {
    const ctx = newContext({
      document: { getElementById: () => null, querySelector: () => null },
      location: { reload: () => opened.push("reload"), assign: (url) => opened.push(url) },
      sessionStorage: { getItem: (k) => store[k] || null, setItem: (k, v) => { store[k] = v; }, removeItem: (k) => { delete store[k]; } },
      cmsToast: (message, kind) => toasts.push([message, kind]),
    });
    load(ctx, "sorus_common.js");
    return ctx.window.sorus;
  };
  open().reopenWith("反映しました", "success");
  assert.deepStrictEqual([opened, toasts], [["reload"], []], "the message must wait for the next screen");
  open();
  assert.deepStrictEqual(toasts, [["反映しました", "success"]]);
  open().reopenWith("失敗しました", "error", "/admin/articles/1/edit");
  assert.strictEqual(opened[1], "/admin/articles/1/edit");
  assert.strictEqual(toasts.length, 1, "the message must be shown only once");
  open();
  assert.deepStrictEqual(toasts[1], ["失敗しました", "error"]);
}

// ---- admin.js・remote_sync.js・reflect.js: 反映し直すときの、前の失敗の通知 ----
async function reflectErrorsScenario() {
  const container = new El("div"), button = new El("button"), listeners = {}, replies = [];
  const byID = { "toast-container": container, "remote-push-settings": button, "remote-push-result": new El("p"), "remote-dirty-banner": new El("div") };
  const document = {
    getElementById: (id) => byID[id] || null,
    querySelector: () => null,
    querySelectorAll: (sel) => (sel === "#toast-container [data-reflect-error]" ? container.children.filter((c) => c.getAttribute("data-reflect-error") !== null) : []),
    addEventListener: (type, fn) => { (listeners[type] = listeners[type] || []).push(fn); },
    createElement: (t) => { const e = new El(t); e.remove = () => { container.children = container.children.filter((c) => c !== e); }; return e; },
  };
  const ctx = newContext({ document, location: { pathname: "/admin/settings/general" }, sessionStorage: { getItem: () => null, removeItem() {} },
    addEventListener() {}, requestAnimationFrame: (fn) => fn() });
  ["admin.js", "sorus_common.js", "remote_sync.js"].forEach((f) => load(ctx, f));
  const before = (listeners.submit || []).length;
  load(ctx, "reflect.js");
  const reflectSubmit = listeners.submit.slice(before);
  ctx.sorus.postJSON = () => replies.shift();
  const answer = (ok, message) => Promise.resolve({ ok, status: ok ? 200 : 502, data: { message } });
  const result = byID["remote-push-result"];
  const shown = () => container.children.filter((c) => !c.classList.contains("is-hidden")).map((c) => c.children[0].textContent);
  const push = async (reply) => { replies.push(reply); button.listeners.click.forEach((fn) => fn()); await tick(); };

  // 反映と関係の無い赤い通知は、押し直しても残す。ボタンの結果は、ボタンのあるバナーにだけ出し、読み上げる。
  ctx.cmsToast("画像を送れませんでした", "error");
  ctx.cmsToast("前の反映の失敗", "reflect-error");
  await push(answer(false, "接続できませんでした"));
  assert.deepStrictEqual([shown(), result.textContent], [["画像を送れませんでした"], "接続できませんでした"]);
  assert.strictEqual(result.getAttribute("role"), "alert");
  // 前の失敗は、結果を待たずに、押し直した時点で消す。
  await push(new Promise(() => {}));
  assert.deepStrictEqual([shown(), result.textContent], [["画像を送れませんでした"], ""]);
  await push(answer(true, "反映しました"));
  assert.deepStrictEqual([shown(), result.textContent], [["画像を送れませんでした"], "反映しました"]);
  assert.strictEqual(result.getAttribute("role"), "status");

  // 公開先の「サイトに反映」も同じ。
  const submit = async (reply) => {
    replies.push(reply);
    reflectSubmit.forEach((fn) => fn({ preventDefault() {}, target: { matches: () => true, action: "/admin/publish/run" } }));
    await tick();
  };
  await submit(answer(false, "始められませんでした"));
  assert.ok(shown().includes("始められませんでした"));
  await submit(new Promise(() => {}));
  assert.ok(!shown().includes("始められませんでした"));
}

// ---- remote_sync.js: 裏で続く記事の送信 ----
// 送っている間は進み具合を読み続け、送り終えたら結果をバナーにだけ出す。断られたら（送れる人でなくなった）、読むのをやめる。
async function followSendScenario() {
  const progress = { ok: true, status: 200, data: { running: true, percent: 50, text: "1 / 2 件", failed: false } };
  const open = async (replies, scheduleHidden = true) => {
    const byID = {}, toasts = [];
    ["remote-dirty-banner", "remote-push-settings", "remote-push-result", "remote-dirty-articles", "remote-send", "remote-send-text", "remote-article-warning", "schedule-banner"].forEach((id) => { byID[id] = new El("div"); });
    const link = new El("a"), bar = new El("div"), reason = new El("p");
    byID["remote-dirty-articles"].querySelector = () => link;
    // 予約した記事の編集画面。scheduleHidden は、届いていないため「自動で公開されます」を隠して開いたか。
    const warning = byID["remote-article-warning"];
    warning.setAttribute("data-remote-article-warning", "a1");
    warning.querySelector = () => reason;
    warning.querySelectorAll = () => [];
    byID["schedule-banner"].hidden = scheduleHidden;
    bar.style = {}; bar.parentNode = new El("div");
    byID["remote-send-bar"] = bar;
    byID["remote-send"].hasAttribute = () => false;
    let reads = 0;
    const ctx = newContext({
      document: { getElementById: (id) => byID[id] || null, querySelector: () => null, querySelectorAll: () => [], addEventListener() {} },
      location: { pathname: "/admin" }, cmsClearReflectErrors() {}, setTimeout: (fn, wait) => { if (reads < replies.length) setTimeout(fn, 0); return wait; },
      sorus: { el: () => new El("span"), fmtDate: String, toast: (m) => toasts.push(m), remoteDirty: { add() {}, clear() {} },
        postJSON: () => Promise.resolve({ ok: true, status: 200, data: { message: "", dirty_settings: [], sending: progress.data } }),
        requestJSON: () => Promise.resolve(replies[reads++]) },
    });
    load(ctx, "remote_sync.js");
    byID["remote-push-settings"].listeners.click.forEach((fn) => fn());
    await tick();
    return { byID, toasts, reads: () => reads };
  };
  const done = { ok: true, status: 200, data: { running: false, percent: 100, failed: false, message: "2 件を反映しました", dirty_articles: noArticles } };
  let p = await open([progress, done]);
  assert.deepStrictEqual([p.reads(), p.toasts, p.byID["remote-push-result"].textContent], [2, [], "2 件を反映しました"]);
  assert.ok(p.byID["remote-send"].hidden && p.byID["remote-push-settings"].hidden && !p.byID["remote-dirty-banner"].hidden);
  // 届いたのは、予約の取り消し・ゴミ箱への移動かもしれない。隠して開いた「自動で公開されます」は、開き直すまで出さない。
  assert.ok(p.byID["remote-article-warning"].hidden && p.byID["schedule-banner"].hidden, "what arrived may have cancelled the schedule");
  p = await open([progress, done], false);
  assert.ok(!p.byID["schedule-banner"].hidden, "the schedule had already arrived");

  const refused = { count: 1, retryable: true, text: "1 件が未反映", href: "/admin", articles: { a1: { reason: "編集中のため送れませんでした", choice: "" } } };
  p = await open([progress, { ok: true, status: 200, data: { running: false, percent: 100, failed: true, message: "反映できませんでした", dirty_articles: refused } }], false);
  assert.ok(!p.byID["remote-article-warning"].hidden && p.byID["schedule-banner"].hidden, "the schedule has not arrived");

  p = await open([progress, { ok: false, status: 403, data: { message: "送れません" } }, progress]);
  assert.strictEqual(p.reads(), 2, "it must stop asking after it was refused");
  assert.ok(p.byID["remote-send"].hidden && !p.byID["remote-push-settings"].disabled);
}

// ---- remote_sync.js: 公開サーバーとの違いを確認する ----
// ボタンは、公開サーバーの内容を読んで違いの画面を開くだけで、記事を送らない（送るのは、違いの画面で上書きを選んだとき）。
// 公開サーバーに記事が無いと分かったら、編集画面を開き直す（開くと、もう一度公開するか・公開をやめるかを選べる）。
async function reviewDifferenceScenario() {
  const conflict = { ok: false, status: 409, data: { code: "conflict", message: "変わっています", rows: [] } };
  const missing = { ok: false, status: 404, data: { code: "article_not_found", message: "ありません" } };
  const open = async (action, replies) => {
    const review = new El("button"), modal = new El("dialog"), parts = {}, asked = [], reopened = [];
    review.setAttribute("data-remote-review", "a1");
    review.setAttribute("data-remote-review-action", action);
    modal.querySelector = (sel) => (parts[sel] = parts[sel] || Object.assign(new El("button"), { cloneNode() { return this; }, replaceWith() {}, classList: { toggle() {} } }));
    modal.showModal = () => { modal.open = true; };
    const ctx = newContext({
      document: { getElementById: (id) => (id === "remote-conflict-modal" ? modal : null), querySelectorAll: () => [], addEventListener() {},
        querySelector: (sel) => (sel === "[data-remote-review]" ? review : null) },
      location: { pathname: "/admin/articles/a1/edit" }, cmsClearReflectErrors() {},
      sorusConfirm: () => Promise.resolve(true),
      sorus: { el: () => new El("span"), fmtDate: String, toast: (m) => assert.fail(m), remoteDirty: { add() {}, clear() {} }, diffTable() {},
        reopenWith: (message, kind) => reopened.push([message, kind]),
        postJSON: (url) => { asked.push(url); return Promise.resolve(replies.shift()); } },
    });
    load(ctx, "remote_sync.js");
    review.listeners.click.forEach((fn) => fn());
    await tick();
    return { review, modal, parts, asked, reopened, press: async (sel) => { parts[sel].listeners.click.forEach((fn) => fn()); await tick(); } };
  };
  const pull = "/admin/remote/pending/a1/pull-latest";
  for (const action of ["publish", "review-takedown"]) {
    const p = await open(action, [conflict]);
    assert.deepStrictEqual(p.asked, [pull], "it must only read the publish server");
    assert.ok(p.modal.open && !p.review.disabled);
    assert.strictEqual(!!p.parts["[data-remote-conflict-overwrite]"].hidden, action !== "publish");
    assert.deepStrictEqual(p.reopened, []);
  }
  let p = await open("publish", [missing]);
  assert.ok(!p.modal.open);
  assert.deepStrictEqual(p.reopened, [["ありません", "error"]], "the article is gone: the editor must offer the other choices");
  for (const [sel, url] of [["[data-remote-conflict-pull]", pull], ["[data-remote-conflict-overwrite]", "/admin/remote/articles/a1/publish"]]) {
    p = await open("publish", [conflict, missing]);
    await p.press(sel);
    assert.deepStrictEqual(p.asked, [pull, url]);
    assert.deepStrictEqual(p.reopened, [["ありません", "error"]], sel + ": the article was removed while the difference was shown");
  }
}

// ---- admin.js: モーダルを開いている間の通知 ----
// モーダルの外は inert で幕の下になるため、通知の入れ物はいちばん手前に開いたモーダルの中にいなければ、押せず読み上げられない。
async function toastModalScenario() {
  // appendChild は本物の DOM と同じく、前の親から移す。
  class Node extends El {
    appendChild(c) {
      if (c.parentNode) c.parentNode.children = c.parentNode.children.filter((x) => x !== c);
      c.parentNode = this;
      return super.appendChild(c);
    }
    remove() { this.parentNode.children = this.parentNode.children.filter((x) => x !== this); this.parentNode = null; }
  }
  const body = new Node("body"), container = new Node("div"), observers = [];
  // ページ内の順は first が先。後から開いたものが手前になることを、second → first の順にも開いて確かめる。
  const first = new Node("dialog"), second = new Node("dialog");
  [first, second, container].forEach((n) => body.appendChild(n));
  const attached = (n) => !!n && (n === body || attached(n.parentNode));
  const find = (n, id) => (n.id === id ? n : n.children.reduce((hit, c) => hit || (c.children ? find(c, id) : null), null));
  container.id = "toast-container";
  const document = {
    body, documentElement: body,
    getElementById: (id) => find(body, id),
    querySelector: () => null,
    querySelectorAll: (sel) => (sel === "dialog:modal" ? [first, second].filter((d) => d.modal && attached(d)) : []),
    addEventListener() {},
    createElement: (t) => new Node(t),
  };
  [first, second].forEach((d) => { d.matches = (sel) => sel === ":modal" && !!d.modal; });
  class FakeMutationObserver {
    constructor(fn) { this.fn = fn; }
    observe(target, opts) {
      assert.ok(opts.subtree && opts.attributeFilter.includes("open"), "must watch dialogs opening and closing");
      observers.push(this.fn);
    }
  }
  const ctx = newContext({ document, MutationObserver: FakeMutationObserver, location: { pathname: "/admin/media" },
    addEventListener() {}, requestAnimationFrame: (fn) => fn() });
  load(ctx, "admin.js");
  const setModal = (d, open) => { d.modal = open; observers.forEach((fn) => fn([])); };
  const texts = () => container.children.map((c) => c.children[0].textContent);
  const press = (toast, label) => {
    const b = toast.all("button").find((x) => x.textContent === label || x.getAttribute("aria-label") === label);
    b.listeners.click.forEach((fn) => fn());
  };

  // 通知が出ているところへモーダルが開いても、通知はモーダルの中へ来る。
  ctx.cmsToast("前からの通知", "error");
  setModal(second, true);
  assert.strictEqual(container.parentNode, second, "the toasts must move into the open modal");
  // 開いている間の新しい通知も同じ入れ物に出て、中のボタンと「×」が使える。
  let undone = 0;
  const saved = ctx.cmsToast("保存できませんでした", "error", { label: "元に戻す", onClick: () => undone++ });
  assert.strictEqual(saved.parentNode, container);
  // 2枚目が重なったら、ページ内の順ではなく、後から開いた手前のモーダルへ移す。閉じたら下のモーダルへ戻る。
  setModal(first, true);
  assert.strictEqual(container.parentNode, first, "the modal opened last is on top");
  setModal(first, false);
  assert.strictEqual(container.parentNode, second);
  // 全部閉じたら元の場所へ戻り、出ていた通知は残る。
  setModal(second, false);
  assert.strictEqual(container.parentNode, body);
  assert.deepStrictEqual(texts(), ["前からの通知", "保存できませんでした"]);
  press(saved, "元に戻す");
  assert.strictEqual(undone, 1);
  press(container.children[0], "js_close");
  assert.ok(container.children[0].classList.contains("is-hidden"));
  // 閉じてすぐ画面から外されるモーダルでも、入れ物は失われない。
  setModal(first, true);
  first.modal = false;
  first.remove();
  observers.forEach((fn) => fn([]));
  assert.strictEqual(container.parentNode, body);
  ctx.cmsToast("次の通知", "success");
  assert.ok(texts().includes("次の通知"));
  // 閉じた直後（開閉の通知が届く前）に出す通知も、足す前に入れ物を見える場所へ移す。閉じたモーダルの中の aria-live は読み上げられない
  // （画像の選択・ギャラリーの「挿入」は、閉じてから同じ処理の中で知らせる）。
  const addedIn = [];
  const append = container.appendChild.bind(container);
  container.appendChild = (c) => { addedIn.push(container.parentNode); return append(c); };
  body.appendChild(first);
  setModal(first, true);
  first.modal = false;
  ctx.cmsToast("本文に入れました", "success");
  assert.strictEqual(addedIn.pop(), body, "the toast must not be added inside a closed modal");
  // 開いた直後も同じ。
  second.modal = true;
  ctx.cmsToast("開いた直後の通知", "success");
  assert.strictEqual(addedIn.pop(), second, "the toast must be added inside the modal that just opened");
  setModal(second, false);
  // 閉じてすぐ外されたモーダルの中に入れ物があっても、通知は失われない。
  setModal(first, true);
  first.modal = false;
  first.remove();
  assert.ok(ctx.cmsToast("外した直後の通知", "success"), "the toast must not be lost");
  assert.strictEqual(addedIn.pop(), body);
}

// ---- admin.js・sorus_common.js・remote_sync.js: 保存した直後の自動の反映 ----
// 保存した後に開いた画面（data-flash-key="remote_sending"）と、画面を開き直さない保存（sorus.sendSaved）が、ボタンと同じ反映を1回だけ行う。
function savedScreen({ flash = "設定を保存しました", key = "remote_sending", error = false, path = "/admin/settings/general", waiting = false } = {}) {
  const base = conflictPage(true);
  const container = new El("div"), listeners = {}, store = {}, screen = { reloaded: 0, address: "" };
  Object.entries({ "data-flash": flash, "data-flash-key": key, "data-flash-error": String(error) }).forEach(([k, v]) => container.setAttribute(k, v));
  const items = new El("p"), heading = new El("span");
  items.appendChild(heading);
  items.setAttribute("data-remote-dirty", "general");
  items.removeChild = (c) => items.children.splice(items.children.indexOf(c), 1);
  items.querySelector = (sel) => items.children.find((c) => {
    const k = c.getAttribute("data-remote-dirty-item");
    return k !== null && (sel === "[data-remote-dirty-item]" || sel === '[data-remote-dirty-item="' + k + '"]');
  }) || null;
  Object.defineProperty(items, "firstElementChild", { get: () => items.children[0] });
  Object.defineProperty(heading, "nextSibling", { get: () => items.children[1] });
  const banner = base.byID("remote-dirty-banner");
  banner.hidden = true;
  banner.setAttribute("data-auto-send", "");
  base.result.hidden = true;
  base.set("remote-dirty-items", items);
  base.set("toast-container", container);
  const document = {
    getElementById: (id) => base.byID(id) || null,
    querySelector: (sel) => (sel === "[data-remote-waiting]" && waiting ? new El("span") : null),
    querySelectorAll: (sel) => (sel === "#toast-container [data-reflect-error]" ? container.children.filter((c) => c.getAttribute("data-reflect-error") !== null) : []),
    addEventListener: (type, fn) => { (listeners[type] = listeners[type] || []).push(fn); },
    createTextNode: textNode,
    createElement: (t) => { const e = new El(t); e.remove = () => { container.children = container.children.filter((c) => c !== e); }; return e; },
  };
  const dict = { js_pub_running: "反映中…", js_saved_then: "%s。%s" };
  const ctx = newContext({
    document, SORUS_I18N: dict, URL, addEventListener() {}, requestAnimationFrame: (fn) => fn(),
    location: { pathname: path, href: "http://localhost" + path + "?q=x&flash=settings_saved&reflect=remote_sending", reload: () => { screen.reloaded++; } },
    history: { replaceState: (a, b, url) => { screen.address = String(url); } },
    sessionStorage: { getItem: (k) => store[k] || null, setItem: (k, v) => { store[k] = v; }, removeItem: (k) => { delete store[k]; } },
  });
  ["admin.js", "sorus_common.js", "remote_sync.js"].forEach((f) => load(ctx, f));
  const replies = [], sent = [];
  ctx.sorus.postJSON = (url, body) => {
    assert.strictEqual(url, "/admin/remote/settings/push");
    sent.push(body.get("choices") ? JSON.parse(body.get("choices")) : null);
    return new Promise((resolve, reject) => replies.push({ resolve, reject }));
  };
  return Object.assign(screen, base, { sent, banner, store, ctx, items,
    open: async () => { listeners.DOMContentLoaded.forEach((fn) => fn()); await tick(); },
    // reply は、届いた順ではなく n 番目の反映に答える。
    reply: async (answer, n) => { replies[n === undefined ? replies.length - 1 : n].resolve(answer); await tick(); },
    lose: async () => { replies[replies.length - 1].reject(new Error("offline")); await tick(); },
    shown: () => container.children.filter((c) => !c.classList.contains("is-hidden")).map((c) => c.children[0].textContent),
  });
}
const noArticles = { count: 0, failed: 0, retryable: false, text: "", href: "", articles: {} };
const sentAll = { ok: true, status: 200, data: { message: "公開サーバーへ反映しました", dirty_settings: [], dirty_articles: noArticles } };
const failed = { ok: false, status: 502, data: { message: "接続できませんでした", dirty_settings: ["general"], dirty_articles: noArticles } };
const askedAgain = (...conflicts) => ({ ok: false, status: 409, data: { message: "選ぶ項目が 1 件あります", conflicts, dirty_settings: ["general"], dirty_articles: noArticles } });

async function autoSendScenario() {
  // 送っている間は1つの通知で伝え、終わったら結果に替わる。バナーは一度も出ない。
  let s = savedScreen();
  await s.open();
  assert.deepStrictEqual([s.sent, s.shown()], [[null], ["設定を保存しました。反映中…"]]);
  assert.ok(s.banner.hidden);
  assert.strictEqual(s.address, "http://localhost/admin/settings/general?q=x", "opening the screen again must not send again");
  await s.reply(sentAll);
  assert.deepStrictEqual(s.shown(), ["設定を保存しました。公開サーバーへ反映しました"]);
  assert.ok(s.banner.hidden && s.sent.length === 1);

  // 保存した直後でない画面・オフの画面では送らず、いつもの通知だけを出す。
  s = savedScreen({ key: "settings_saved" });
  await s.open();
  assert.deepStrictEqual([s.sent, s.shown()], [[], ["設定を保存しました"]]);
  assert.strictEqual(s.address, "http://localhost/admin/settings/general?q=x", "nothing to send now must not send something else later");

  // 赤い通知（接続テストの失敗など）は残し、反映は別に伝える。
  s = savedScreen({ flash: "接続テストの失敗", error: true });
  await s.open();
  assert.deepStrictEqual(s.shown(), ["接続テストの失敗", "反映中…"]);
  await s.reply(sentAll);
  assert.deepStrictEqual(s.shown(), ["接続テストの失敗", "公開サーバーへ反映しました"]);

  // 届かなかったら、保存はできたことを通知で、届かなかったことをバナーで伝え、バナーのボタンで送り直せる。この SORUS につながらないときも同じ。
  for (const fail of [(s) => s.reply(failed), (s) => s.lose()]) {
    s = savedScreen();
    await s.open();
    await fail(s);
    assert.deepStrictEqual(s.shown(), ["設定を保存しました"]);
    assert.ok(!s.banner.hidden && !s.button.hidden && !s.button.disabled && s.result.textContent && !s.items.hidden);
    s.button.listeners.click.forEach((fn) => fn());
    await s.reply(sentAll);
    assert.deepStrictEqual([s.sent.length, s.result.textContent], [2, "公開サーバーへ反映しました"]);
  }

  // 重なりは、その場で尋ねる。選べばそのまま届き、バナーは残らない。
  const name = conflict("site_name", "サイト名", "A の名前", "B の名前");
  for (const side of ["server", "local"]) {
    s = savedScreen({ path: "/admin/settings/categories" });
    await s.open();
    await s.reply(askedAgain(name));
    assert.ok(s.dialog.open && s.banner.hidden && s.shown().length === 0);
    s.pick(0, side);
    s.dialog.close("apply");
    await tick();
    assert.deepStrictEqual([s.sent[1][0].keep, s.banner.hidden, s.shown()], [side === "server", true, ["設定を保存しました。反映中…"]]);
    await s.reply(sentAll);
    const done = "設定を保存しました。公開サーバーへ反映しました";
    if (side === "server") assert.ok(s.reloaded === 1 && s.store["sorus-flash"].includes(done), "the screen must show the value of the server");
    else assert.ok(s.banner.hidden && s.shown()[0] === done);
  }
  // やめたら、保存できたことを伝え、バナーを残す。
  s = savedScreen();
  await s.open();
  await s.reply(askedAgain(name));
  s.dialog.close();
  await tick();
  assert.deepStrictEqual([s.sent.length, s.shown()], [1, ["設定を保存しました"]]);
  assert.ok(!s.banner.hidden && !s.button.hidden && s.result.textContent === "選ぶ項目が 1 件あります");

  // 「反映待ち」と書いてある画面は、届いたら開き直す。
  s = savedScreen({ path: "/admin/publish/headless", waiting: true });
  await s.open();
  await s.reply(sentAll);
  assert.strictEqual(s.reloaded, 1);

  // 画面を開き直さずに続けて保存したら、結果は最後の1つだけを出し、間でバナーを出さない。
  s = savedScreen({ key: "", flash: "" });
  await s.open();
  s.ctx.sorus.sendSaved("1枚目を保存しました");
  s.ctx.sorus.sendSaved("2枚目を保存しました");
  await s.reply({ ok: true, status: 200, data: { message: "公開サーバーへ反映しました", dirty_settings: ["media"], dirty_articles: noArticles } }, 0);
  assert.ok(s.banner.hidden && s.button.disabled);
  assert.deepStrictEqual(s.shown(), ["2枚目を保存しました。反映中…"]);
  await s.reply(sentAll, 1);
  assert.ok(s.banner.hidden && !s.button.disabled);
  assert.deepStrictEqual(s.shown(), ["2枚目を保存しました。公開サーバーへ反映しました"]);
}

const scenarios = { autoSend: autoSendScenario, search: searchScenarios, toc: tocScenario, settingsConflict: settingsConflictScenario, dirtyBanner: dirtyBannerScenario, reopen: reopenScenario, reflectErrors: reflectErrorsScenario, followSend: followSendScenario, reviewDifference: reviewDifferenceScenario, toastModal: toastModalScenario };
scenarios[scenario]().then(() => console.log("ok " + scenario), (e) => { console.error(e && e.stack || e); process.exit(1); });
`

// runStaticJS は試験 scenario を動かす。data は試験に渡す JSON（無ければ空）。
func runStaticJS(t *testing.T, scenario, data string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node が必要です（JavaScript の振る舞い試験）: %v", err)
	}
	dir := t.TempDir()
	harness := filepath.Join(dir, "harness.js")
	if err := os.WriteFile(harness, []byte(staticJSHarness), 0o600); err != nil {
		t.Fatal(err)
	}
	jsDir, err := filepath.Abs(filepath.Join("..", "..", "static", "js"))
	if err != nil {
		t.Fatal(err)
	}
	dataFile := filepath.Join(dir, "data.json")
	if err := os.WriteFile(dataFile, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, harness, scenario, jsDir, dataFile)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("node %s failed: %v\n%s", scenario, err, out.String())
		}
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("node %s timed out\n%s", scenario, out.String())
	}
}

func TestStaticJSBehaviorStaticSearch(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "search", "")
}

func TestStaticJSBehaviorPublicTOC(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "toc", "")
}

func TestStaticJSBehaviorDirtyBanner(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "dirtyBanner", "")
}

func TestStaticJSBehaviorReopenWithMessage(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "reopen", "")
}

// 反映に失敗した後で押し直したら、前の失敗の通知は残らない。
func TestStaticJSBehaviorReflectErrorsClearOnRetry(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "reflectErrors", "")
}

// 裏で続く記事の送信は、終わるまで進み具合を読み、結果をバナーにだけ出す。
func TestStaticJSBehaviorFollowSend(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "followSend", "")
}

// 食い違いの「公開サーバーとの違いを確認する」は、違いの画面を開くだけで、記事を送らない。
func TestStaticJSBehaviorReviewDifference(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "reviewDifference", "")
}

// モーダルを開いている間も、通知は手前に出て押せる。閉じた後も残る。
func TestStaticJSBehaviorToastAboveModal(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "toastModal", "")
}

// 重なりを選ぶ画面（サーバーが描いた本物の部品）で、項目ごとに選んで送り直せる。
func TestStaticJSBehaviorSettingsConflict(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "settingsConflict", settingsConflictDialog(t))
}

// 保存した直後に、ボタンと同じ反映を自動で1回だけ行い、進み具合・失敗・重なりをその場で伝える。
func TestStaticJSBehaviorAutoSend(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "autoSend", settingsConflictDialog(t))
}

// settingsConflictDialog は、サーバーが描いた #settings-conflict-modal を [タグ, 属性, 子] の木の JSON にして返す。
func settingsConflictDialog(t *testing.T) string {
	t.Helper()
	e, adm := newCategoryEnv(t)
	pushToServer(t, adm)
	changeSetting(t, e.local.server, "site_name", "この PC の名前")
	doc, err := html.Parse(strings.NewReader(adm.get("/admin/settings/general").Body))
	if err != nil {
		t.Fatal(err)
	}
	var dialog *html.Node
	for n := range doc.Descendants() {
		if n.Data == "dialog" && slices.Contains(n.Attr, html.Attribute{Key: "id", Val: "settings-conflict-modal"}) {
			dialog = n
		}
	}
	if dialog == nil {
		t.Fatal("the settings conflict dialog is not on the page")
	}
	var tree func(n *html.Node) any
	tree = func(n *html.Node) any {
		if n.Type != html.ElementNode {
			return n.Data
		}
		attrs, children := map[string]string{}, []any{}
		for _, a := range n.Attr {
			attrs[a.Key] = a.Val
		}
		for c := range n.ChildNodes() {
			children = append(children, tree(c))
		}
		return []any{n.Data, attrs, children}
	}
	return mustJSON(t, tree(dialog))
}
