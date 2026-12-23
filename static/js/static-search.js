// 静的エクスポートしたサイトのサイト内検索。data-static-search に結果の表示先（CSS セレクタ）を持つ検索窓で、
// 書き出し時に作った検索用インデックス（表示先の data-index。既定 /search-index.json）を1回だけ読み、
// ブラウザの中で絞り込んで表示する。サーバーが無くても動くよう、外部のライブラリやビルドは使わない。
// 照合は大文字・小文字、全角・半角、ひらがな・カタカナの違いを無視した部分一致で、空白で区切った語をすべて含むものを出す。
// URL の ?q= を読み、ヘッダーの検索窓から送られた語でも結果を表示する。
// 照合の部品は window.sorusStaticSearch にも置き、Cmd+K のすばやい検索（public.js）が静的エクスポートのどのページからでも
// 同じ決まりで絞り込めるようにする（public.js は検索を開いたときにこのスクリプトを読み込む）。
(function () {
  "use strict";
  // 検索ページと Cmd+K の検索の両方で読み込まれても、部品とページの結び付けは1回だけにする。
  if (window.sorusStaticSearch) return;
  var DEBOUNCE_MS = 200;
  // SNIPPET_RUNES は結果に出す本文の抜き出しの最大文字数。
  var SNIPPET_RUNES = 120;
  // 省略符は NFKC で長さが変わらない形にして、一致箇所を強調できるようにする。
  var SNIPPET_ELLIPSIS = "...";
  // MAX_QUERY_RUNES は検索語の最大文字数（動的なサーバーの検索と同じ）。
  var MAX_QUERY_RUNES = 100;

  var pageLang = (document.documentElement.getAttribute("lang") || "ja").toLowerCase().split("-")[0];
  // loadings は検索用インデックスの URL ごとの読み込み（Promise）。
  var loadings = {};

  // normalize は照合用に文字の違いをならす。NFKC で全角英数・半角カナをそろえ、小文字にし、カタカナをひらがなにする。
  function normalize(s) {
    s = String(s || "");
    if (s.normalize) s = s.normalize("NFKC");
    s = s.toLowerCase();
    return s.replace(/[ァ-ヶ]/g, function (ch) {
      return String.fromCharCode(ch.charCodeAt(0) - 0x60);
    });
  }

  // terms は検索語を空白（全角を含む）で区切り、ならした語の配列にする。
  function terms(q) {
    return normalize(q).split(/\s+/).filter(function (t) { return t !== ""; });
  }

  // load は最初の検索時にインデックスを読み、ページと各セクションに照合用の文字列を付ける。
  function load(indexURL) {
    if (!loadings[indexURL]) {
      var loading = fetch(indexURL, { credentials: "same-origin" })
        .then(function (res) {
          if (!res.ok) throw new Error("search index: " + res.status);
          return res.json();
        })
        .then(function (data) {
          if (!data || !Array.isArray(data.articles)) throw new Error("invalid search index");
          var items = data.articles;
          items.forEach(function (it) {
            it._title = normalize(it.title);
            it._text = normalize(it.text);
            it._category = normalize(it.category_keyword || it.category);
            // 以前の書き出しのインデックスでも先頭サマリーを検索できる。
            it.sections = it.sections || [];
            it.sections.forEach(function (section) {
              section._heading = normalize(section.heading);
              section._text = normalize(section.text);
            });
          });
          return items;
        });
      loading.catch(function () { delete loadings[indexURL]; });
      loadings[indexURL] = loading;
    }
    return loadings[indexURL];
  }

  // find は、すべての語をサイト内の同じページに含む結果を、タイトルに一致したページから順に返す。
  // セクションは最も多くの語を含むものを選び、同数なら見出しに多く一致するものを優先する。
  function find(items, words, lang) {
    var wantLang = lang || pageLang;
    var inTitle = [];
    var inBody = [];
    items.forEach(function (it) {
      var itemLang = (it.lang || "ja").toLowerCase().split("-")[0];
      if (itemLang !== wantLang) return;
      var titleMatch = words.some(function (w) { return it._title.includes(w); });
      var matched = words.map(function (w) {
        return it._title.includes(w) || it._text.includes(w) || it._category.includes(w);
      });
      var best = null;
      var bestCount = 0;
      var bestHeadings = 0;
      it.sections.forEach(function (section) {
        var count = 0;
        var headingCount = 0;
        words.forEach(function (w, i) {
          var inHeading = section._heading.includes(w);
          if (inHeading || section._text.includes(w)) {
            matched[i] = true;
            count++;
          }
          if (inHeading) headingCount++;
        });
        if (count > bestCount || (count === bestCount && headingCount > bestHeadings)) {
          best = section;
          bestCount = count;
          bestHeadings = headingCount;
        }
      });
      if (!matched.every(Boolean)) return;
      var hit = it;
      if (best) {
        hit = Object.assign({}, it, {
          url: best.id ? it.url + "#" + encodeURIComponent(best.id) : it.url,
          heading: best.heading,
          text: best.text,
          _text: best._text
        });
      }
      (titleMatch ? inTitle : inBody).push(hit);
    });
    return inTitle.concat(inBody);
  }

  // appendHighlighted は text を parent に追加し、words に一致する箇所を <mark> で囲む。
  // ならした文字列と元の文字列の長さが違うとき（半角カナの濁点など）は、位置がずれるため囲まない。
  function appendHighlighted(parent, text, words) {
    var norm = normalize(text);
    if (norm.length !== text.length || words.length === 0) {
      parent.appendChild(document.createTextNode(text));
      return;
    }
    var marks = [];
    words.forEach(function (w) {
      var from = 0;
      var i;
      while ((i = norm.indexOf(w, from)) >= 0) {
        marks.push([i, i + w.length]);
        from = i + w.length;
      }
    });
    marks.sort(function (a, b) { return a[0] - b[0]; });
    var pos = 0;
    marks.forEach(function (m) {
      if (m[0] < pos) return;
      if (m[0] > pos) parent.appendChild(document.createTextNode(text.slice(pos, m[0])));
      var mark = document.createElement("mark");
      mark.textContent = text.slice(m[0], m[1]);
      parent.appendChild(mark);
      pos = m[1];
    });
    if (pos < text.length) parent.appendChild(document.createTextNode(text.slice(pos)));
  }

  // snippet は本文のうち最初に一致した語の前後を抜き出す。本文に一致が無ければ抜粋か本文の先頭を返す。
  function snippet(it, words) {
    var text = String(it.text || "");
    var first = -1;
    if (it._text.length === text.length) {
      words.forEach(function (w) {
        var i = it._text.indexOf(w);
        if (i >= 0 && (first < 0 || i < first)) first = i;
      });
    }
    if (first < 0) {
      var head = it.heading ? text : it.excerpt || text;
      return head.length > SNIPPET_RUNES ? head.slice(0, SNIPPET_RUNES) + SNIPPET_ELLIPSIS : head;
    }
    var start = Math.max(0, first - Math.floor(SNIPPET_RUNES / 3));
    var end = Math.min(text.length, start + SNIPPET_RUNES);
    return (start > 0 ? SNIPPET_ELLIPSIS : "") + text.slice(start, end) + (end < text.length ? SNIPPET_ELLIPSIS : "");
  }

  // formatDate は "2026-10-27T09:00:00+09:00" を "2026年10月27日"（英語ページは "Oct 27, 2026"）にする。
  function formatDate(iso) {
    var m = /^(\d{4})-(\d{2})-(\d{2})/.exec(iso || "");
    if (!m) return "";
    if (pageLang === "en") {
      var months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
      var mi = parseInt(m[2], 10) - 1;
      var mName = (mi >= 0 && mi < 12) ? months[mi] : m[2];
      return mName + " " + parseInt(m[3], 10) + ", " + m[1];
    }
    return m[1] + "年" + Number(m[2]) + "月" + Number(m[3]) + "日";
  }

  window.sorusStaticSearch = {
    MAX_QUERY_RUNES: MAX_QUERY_RUNES,
    normalize: normalize,
    terms: terms,
    load: load,
    find: find,
    snippet: snippet,
    appendHighlighted: appendHighlighted,
    formatDate: formatDate
  };

  // ここから下は静的エクスポートの検索ページ（search.html の form[data-static-search]）の結び付け。
  var form = document.querySelector("form[data-static-search]");
  if (!form) return;
  var target = document.querySelector(form.getAttribute("data-static-search"));
  var input = form.querySelector("input[name=q]");
  if (!target || !input) return;
  var indexURL = target.getAttribute("data-index") || "/search-index.json";
  var timer = null;
  var seq = 0;

  function el(tag, className, text) {
    var e = document.createElement(tag);
    if (className) e.className = className;
    if (text !== undefined) e.textContent = text;
    return e;
  }

  function showMessage(text) {
    target.textContent = "";
    target.appendChild(el("p", "empty", text));
  }

  function render(q, words, hits) {
    target.textContent = "";
    var countMsg = pageLang === "en" ? (hits.length + " results for \u201c" + q + "\u201d") : ("「" + q + "」の検索結果: " + hits.length + "件");
    target.appendChild(el("p", "result-count", countMsg)).setAttribute("role", "status");
    if (hits.length === 0) {
      var emptyMsg = pageLang === "en" ? "No matching pages found. Try different keywords." : "一致するページは見つかりませんでした。別の言葉で検索してみてください。";
      target.appendChild(el("p", "empty", emptyMsg));
      return;
    }
    var list = el("ol", "search-hits");
    hits.forEach(function (it) {
      var li = el("li", "search-hit");
      var h = el("h2", "card-title");
      var a = el("a");
      a.href = it.url;
      appendHighlighted(a, String(it.title || ""), words);
      if (it.heading) appendHighlighted(a, " › " + it.heading, words);
      h.appendChild(a);
      li.appendChild(h);
      var sn = snippet(it, words);
      if (sn) {
        var p = el("p", "snippet");
        appendHighlighted(p, sn, words);
        li.appendChild(p);
      }
      if (it.kind !== "page") {
        var meta = el("p", "meta");
        if (it.category) meta.appendChild(el("span", "badge", it.category));
        var date = formatDate(it.published);
        if (date) {
          if (it.category) meta.appendChild(document.createTextNode(" "));
          var time = el("time", "", date);
          time.setAttribute("datetime", it.published);
          meta.appendChild(time);
        }
        if (meta.childNodes.length > 0) li.appendChild(meta);
      }
      list.appendChild(li);
    });
    target.appendChild(list);
  }

  // run は q で検索して結果を表示し、URL の ?q= を合わせる（再読み込み・共有で同じ結果になる）。
  function run(q) {
    q = q.trim();
    if (q.length > MAX_QUERY_RUNES) q = q.slice(0, MAX_QUERY_RUNES);
    var mine = ++seq;
    history.replaceState(null, "", q ? "?q=" + encodeURIComponent(q) : location.pathname);
    document.querySelectorAll("form[role=search] input[name=q]").forEach(function (other) {
      if (other !== input) other.value = q;
    });
    var words = terms(q);
    if (words.length === 0) {
      target.classList.remove("search-results-loading");
      showMessage(pageLang === "en" ? "Enter keywords to search this site." : "キーワードを入力してサイト内を検索できます。");
      return;
    }
    target.classList.add("search-results-loading");
    load(indexURL)
      .then(function (items) {
        if (mine === seq) render(q, words, find(items, words));
      })
      .catch(function () {
        if (mine === seq) showMessage(pageLang === "en" ? "Search failed. Please try again." : "検索できませんでした。もう一度お試しください。");
      })
      .then(function () {
        if (mine === seq) target.classList.remove("search-results-loading");
      });
  }

  input.addEventListener("input", function () {
    clearTimeout(timer);
    timer = setTimeout(function () { run(input.value); }, DEBOUNCE_MS);
  });
  form.addEventListener("submit", function (ev) {
    ev.preventDefault();
    clearTimeout(timer);
    run(input.value);
  });

  var initial = new URLSearchParams(location.search).get("q") || "";
  input.value = initial;
  if (initial.trim() !== "") run(initial);
})();
