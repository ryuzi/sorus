package server

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// 静的エクスポートと公開ページの JavaScript（static/js/static-search.js・public.js）を Node.js で実際に動かして、
// 画面に出る振る舞いを確かめる。ブラウザの代わりに、必要な分だけの DOM（下の harness）を用意する。外部のライブラリは使わない。
// Node.js が無い環境では、見落とさないよう失敗にする（skip しない）。

// staticJSHarness は node で動かす試験の本体。引数は 試験の名前・static/js のパス。失敗は例外（終了コード 1）で伝える。
const staticJSHarness = `
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");
const assert = require("assert");
const [scenario, jsDir] = process.argv.slice(2);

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

const scenarios = { search: searchScenarios, toc: tocScenario };
scenarios[scenario]().then(() => console.log("ok " + scenario), (e) => { console.error(e && e.stack || e); process.exit(1); });
`

func runStaticJS(t *testing.T, scenario string) {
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
	cmd := exec.Command(node, harness, scenario, jsDir)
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
	runStaticJS(t, "search")
}

func TestStaticJSBehaviorPublicTOC(t *testing.T) {
	t.Parallel()
	runStaticJS(t, "toc")
}
