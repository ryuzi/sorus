# SORUS 基本 CSS の振る舞いと出現状態

この文書は、テーマ作者が SORUS 本体の基本 CSS（`static/css/public.css`）を前提にテーマを設計するための実務資料である。第1部では「テーマが何もしなくてもどう表示されるか」と「テーマ側で変えるときに壊しやすい点」を要約する。第2部では、テンプレートとサーバー側の分岐から導ける出現状態をコンポーネントごとに列挙する。

正の情報源は、同じリポジトリにある次のファイルである。

- 基本 CSS: `static/css/public.css`
- 公開テンプレート: `templates/public/` 配下
- テーマ仕様: `docs/theme_development_spec.md`（公開クラスは §5）
- 出現条件の補助: `internal/server/handlers_public.go`、`internal/server/site_structure.go`、`internal/server/doc_nav.go`、`internal/markdown/gallery.go`、`static/js/public.js`、`static/js/justified_gallery.js`、`static/js/static-search.js`

この文書で「公開クラス」とは、原則としてテーマ仕様 §5 に載っているクラスを指す。テンプレートや基本 CSS には、テーマから選べない内部用の修飾クラス・状態クラスも出る。それらは状態表で「非公開」と明記する。非公開クラスを前提にテーマを組むのではなく、「基本 CSS がその状態をどう扱うか」を知るために載せる。

ヘッダーのドロップダウン系（`.nav-toggle`、`.has-submenu`、`.submenu-toggle`、`.site-submenu` など9クラス）とフッターサイトマップ系（`.footer-sitemap` など5クラス）は、基本 CSS のコメントでもテーマ仕様 §5 のセレクタ表でも「テーマが変えてよい公開クラス」である。両者の一致は契約テスト（TestSpecPublicClassesIncludeNavAndSitemap）で担保されている。

---

# 第1部 振る舞いの要約

## 1. 仕組み

### 1.1 読み込み順とカスケード

公開ページでは、`templates/public/layout.html` が基本 CSS の後にテーマ CSS を読み込む。

```html
<link rel="stylesheet" href=".../css/public.css">
<link rel="stylesheet" href="...テーマ CSS...">
```

基本 CSS は全体が `@layer sorus-base` の中にある。テーマ CSS はレイヤー外に置かれるため、テーマ側の通常規則は、詳細度が基本 CSS より低くても優先される。これは便利であると同時に危険である。テーマが `.card { display: ... }` のような構造宣言を何気なく再宣言すると、基本 CSS が状態ごとに用意した `flex`、`grid`、行・列の切り替えまでまとめて上書きする。

基本方針は次のとおりである。

- 基本 CSS のレイアウト構造は「すでに完成している土台」として扱う。
- テーマでは色、書体、余白、罫、角丸、影、背景などの見た目を足す。
- `display`、`flex-direction`、`grid-template-columns`、`position`、`overflow` などを変える場合は、その部品の全状態（画像なし、list、magazine、ドキュメント表示、モバイルなど）を確認する。
- 基本 CSS の `!important` はテーマ側でも常には勝てない。代表例は、640px 以下でページネーション番号を隠す指定と、タブの `[hidden]` を隠す指定である。

### 1.2 トークンの既定値

基本 CSS の `:root` には、下表の19個の共通トークンと §12 の4個のフッター用トークンに既定値がある。テーマがトークンを定義すると、その値が基本 CSS の既定値を置き換える。テーマが一部を省略すると、省略分だけ基本 CSS の既定値が残る。

| トークン | 明るい既定値 | 暗い既定値（OS がダークのときの基本 CSS） |
|---|---:|---:|
| `--bg` | `#ffffff` | `#0f172a` |
| `--surface` | `#f8fafc` | `#1e293b` |
| `--fg` | `#1e293b` | `#e2e8f0` |
| `--muted` | `#64748b` | `#94a3b8` |
| `--border` | `#e2e8f0` | `#334155` |
| `--accent` | `#4338ca` | `#a5b4fc` |
| `--accent-fg` | `#ffffff` | `#0f172a` |
| `--accent-soft` | `#eef2ff` | `#1e1b4b` |
| `--mark` | `#fef08a` | `#854d0e` |
| `--code-bg` | `#0f172a` | `#020617` |
| `--code-fg` | `#e2e8f0` | `#e2e8f0` |
| `--font-body` | `system-ui, -apple-system, "Hiragino Sans", "Hiragino Kaku Gothic ProN", "Noto Sans JP", Meiryo, sans-serif` | 同じ |
| `--font-heading` | `var(--font-body)` | 同じ |
| `--font-mono` | `ui-monospace, "SFMono-Regular", Menlo, Consolas, "Liberation Mono", monospace` | 同じ |
| `--radius` | `8px` | 同じ |
| `--radius-lg` | `12px` | 同じ |
| `--content-width` | `1080px` | 同じ |
| `--prose-width` | `760px` | 同じ |
| `--shadow` | `0 1px 3px rgb(15 23 42 / .08)` | 同じ |

ダーク側で基本 CSS が差し替えるのは色11トークンだけである。書体、角丸、幅、影は差し替えない。

### 1.3 ダークモードと `color_scheme`

- ブラウザ UI などに効く配色宣言は、`<meta name="color-scheme">` に `theme.json` の `color_scheme` が入ることで決まる。基本 CSS は `color-scheme` プロパティを持たない。
- 基本 CSS 自身にも `@media (prefers-color-scheme: dark)` があり、トークンの暗い既定値を持つ。
- テーマが `:root` で19トークンを定義すると、そのレイヤー外の値が基本 CSS の明暗どちらの既定値にも優先する。したがって、明るいテーマだけを作る場合でも、19トークンを省略すると OS がダークのときに基本 CSS の暗い値が混ざりうる。
- テーマがダーク用の `@media (prefers-color-scheme: dark)` を書けば、それは OS の設定で発動する。`theme.json` の `color_scheme` は CSS メディアクエリの発動条件ではない。

### 1.4 基本 CSS が参照する追加の変数

19トークンのほかに、基本 CSS は次の変数を参照する。これらはテーマ仕様の必須トークンではないが、基本 CSS の差し替え点として知っておく価値がある。

| 変数 | 既定・出所 | 用途 |
|---|---|---|
| `--site-header-sticky-h` | JavaScript が実測して設定。未設定時の fallback は場所ごとに `0px`、`3.5rem`、`4rem` | sticky な目次・サイドバーの上位置、見出しの `scroll-margin-top` |
| `--site-nav-bg` | 未設定なら JavaScript がメニューの背景色を入れる。CSS の fallback は `var(--bg)` | PC の浮動サブメニューの背景 |
| `--site-submenu-shadow` | fallback は `0 10px 30px rgb(15 23 42 / .14)` | 浮動サブメニューの影 |
| `--doc-sidebar-width` | `.doc-layout` 上の局所定義が `clamp(220px, 19vw, 272px)`。ヘッダー側は同値の fallback を別に持つ | ドキュメント表示のサイドバー列幅。両方を揃えて変えるなら `:root` で定義する |
| `--doc-layout-width` | fallback は `max(var(--content-width), 1280px)` | 1024px 以上でドキュメント表示のときの main とヘッダーの最大幅 |
| `--gallery-gap` | `.photo-gallery` で `12px`、並べ方ごとに上書き | ギャラリーの間隔 |
| `--gallery-row-height` | justified で 170px、640px 以上で 210px、960px 以上で 240px | justified の行高 |
| `--callout-note` など5変数 | note は fallback が `var(--accent)`、他は固定色 | コールアウト種類別の色 |
| `--cms-lightbox-dim` | fallback は `1` | ライトボックス背景の濃さ。ただし `.cms-lightbox*` はテーマの変更対象外 |

### 1.5 主なブレークポイントと条件

| 条件 | 主な影響 |
|---|---|
| `min-width: 480px` | masonry ギャラリーが2列になる |
| `min-width: 560px` | 本文カードがちょうど4枚のとき 2×2 になる |
| `max-width: 560px` | doc-cta のボタン欄が全幅になり、ボタンが横幅いっぱいになる |
| `min-width: 640px` | list 一覧が横並びになる。justified ギャラリーの行高が上がる |
| `max-width: 640px` | ページネーション番号と省略記号が消える。doc-pager が1列になる。検索モーダルが全画面になる |
| `min-width: 768px` | centered ヘッダーが縦積みになる。split ヒーローが2列になる。magazine 先頭カードが全幅になる。masonry が3列になる |
| `max-width: 767.98px` | JavaScript 有効時のモバイルヘッダー（トグルで開閉）が成立する。split ヒーローは縦積みに戻る |
| `min-width: 960px` | justified ギャラリーの間隔と行高が上がる |
| `min-width: 1024px` | 記事目次が右列 sticky になる。ドキュメント表示がサイドバー＋本文の grid になる |
| `prefers-reduced-motion: reduce` | 多くの transition が無効化され、ホバー移動なども止まる |
| `hover: none` | コードコピーボタンが常時表示になる。検索ショートカットが消える |
| `pointer: coarse` | 検索ショートカットが消える。ライトボックスの前後ボタンが下端へ移る |
| `@media print` | `.doc-sidebar`、`.doc-pager`、`.code-block-toolbar`、`.search-modal` が表示されない |
| `@supports (color: color-mix(...))` | コールアウト、doc-card、doc-cta、ドキュメント現在地などの色が混色で再計算される |
| `@supports (mask-image: none) or (-webkit-mask-image: none)` | コールアウトのアイコンが出る。非対応環境ではアイコン自体が出ない |

テーマが独自のブレークポイントを足しても、基本 CSS の上記切り替えは残る。特に 640px、768px、1024px の境界は、テーマ側の見た目と基本構造がずれる事故が起きやすい。

## 2. 全体と共通部品

### テーマが何もしなくてもこうなる

- 全要素が `box-sizing: border-box` になる。
- `html` と `body` は横方向のあふれを `overflow-x: clip` で抑える。`body` は余白なし、`background: var(--bg)`、`color: var(--fg)`、行間 1.8、書体は `--font-body`。
- リンクの既定色は `--accent`。画像は `max-width: 100%`、`height: auto`。
- `.container` は幅100%、最大幅 `--content-width`、中央寄せ、左右 padding 16px。
- `main.container` は上 padding 24px、下 padding 48px、最小高さ `60vh`。
- `.page-title` は見出し書体、1.6rem、行間1.4、下余白16px。
- `.lead` は `--muted` で、上余白が `-8px` と負である。カテゴリ説明など、見出し直下に置かれる前提の値である。
- `.empty` は `--muted` のみ。箱や余白は付かない。
- `.meta` は `--muted`、0.85rem、上余白6px。
- `.badge` は inline-block、左右 padding 10px、半径999px、`--accent-soft` 地、`--accent` 文字、0.78rem、太さ600のピルである。
- パンくずは横並びの flex で、区切りは `›`。リンクも現在地も `--muted` 系である。

### テーマ側で変えるときの注意

- `.container` の最大幅は通常 `--content-width` で変える。ヘッダー内側（`.header-inner`）も同じ値に従う。例外はドキュメント表示で、1024px 以上では `--doc-layout-width` が使われる（ドキュメント表示の節を参照）。
- `.badge` のピル既定は多くの場所に出る。四角いデザインでは、カード、記事ヘッダー、検索結果、関連記事の各文脈で半径と地色を確認する。
- `.lead` の負の上余白は、見出しの余白設計を変えると衝突しやすい。
- 背景の模様やグラデーションを `body` 単独セレクタで付けることはできない。対象は `main.container`、`.site-header`、`.site-footer` などの公開クラス側で考える。

## 3. ヘッダー

### 3.1 共通

#### テーマが何もしなくてもこうなる

- `.site-header` は下罫1pxと `--bg` の背景を持つ。
- `.header-inner` は flex、折り返しあり、上下中央、両端寄せ、gap 12px、上下 padding 14px。
- `.header-inner` は `.container` を兼ねるので、最大幅は `--content-width`、左右は auto 余白で中央に置かれる。題字と検索は本文の柱と同じ幅に揃う。
- `.site-title` は見出し書体、1.35rem、太さ800、`--fg`。
- `.search-form` は flex、gap 6px、`flex: 1 1 200px`、最大幅420px。入力欄は `--surface` 地、罫と `--radius`。ボタンは `--accent` 地、`--accent-fg` 文字、太さ600。
- 翻訳がある場合だけ、検索フォームと言語スイッチャーを `.header-tools` が包む。`.header-tools` は flex、右寄せ、`flex: 1 1 auto`。
- 言語スイッチャーはピル型の外枠を持ち、現在言語は `--accent` 地、利用可能言語は `--muted`、利用不可言語は薄く表示され操作できない。
- ナビゲーションは、サイト構成メニューがある場合はそれを優先し、無い場合にカテゴリ一覧を使う。どちらも無ければ `.category-nav` 自体が出ない。
- `.category-nav` は上罫1px。内側の `ul` は flex、gap 4px、上下 padding 6px、横スクロール可能。リンクは block、padding 4px 10px、半径999px、`--muted`、0.9rem、改行なし。
- カテゴリリンクの hover と現在地（`a[aria-current="page"]`）は `--accent-soft` 地＋ `--accent` 文字。
- サイト構成メニューのリンクはカテゴリリンクより優先され、`--fg`、太さ600になる。

#### テーマ側で変えるときの注意

- 題字と検索の幅は `--content-width` に従うので、本文の柱に揃えるためのテーマ側の指定は要らない。ヘッダーだけ幅を変えたいときは、`.site-header .header-inner` に `max-width` を指定する。
- `.category-nav a` のピル既定は強い。四角いナビにする場合は、通常時だけでなく hover と `aria-current="page"` の地色・半径も合わせて直す。
- 検索ボタン（`.search-form button`）は `white-space: nowrap` と `flex: none` を持つので、狭い形態でも文字が潰れたり縦に割れたりしない。ボタンの幅は文字数と padding で決まる。
- ヘッダーを sticky にするのはテーマ側の判断だが、基本 CSS は JavaScript が設定する `--site-header-sticky-h` を目次、サイドバー、見出しのスクロール余白で参照する。sticky 化した場合は実測値が入る前提と合わせて確認する。

### 3.2 ドロップダウンとモバイルメニュー

- JavaScript が有効な場合、`.category-nav` に `.is-enhanced`（CSS コメント上の状態）が付き、サブメニューの開閉はボタンと `aria-expanded` が担う。
- JavaScript が無い、または効かない場合、`.category-nav:not(.is-enhanced)` のサブメニューは hover と focus-within で開く。
- 768px 以上では、サブメニューは親項目の下に絶対配置で浮く。幅は内容幅、最小13rem、最大は `min(22rem, 100vw - 32px)`、z-index は40。末尾側の項目では右寄せに反転する。背景は `--site-nav-bg`、影は `--site-submenu-shadow` で差し替えられる。
- 767.98px 以下で、サイト構成メニューがあり JavaScript が有効になると、ヘッダーに `.is-nav-ready` が付く。閉じている間は検索フォームと `.category-nav` が表示されず、題字とメニューボタンだけの1行になる。開くと `.is-nav-open` が付き、検索とメニューが order 3 で全幅に現れ、メニューは縦積みになる。カテゴリだけのナビにはトグル自体が出ず、この開閉にはならない。
- JavaScript が無い場合はトグル自体が表示されず、検索もメニューも常時表示される。
- 640px 以下で `.is-nav-ready` でない場合、ヘッダー直下の検索フォームと `.header-tools` は全幅になる。

### 3.3 ヘッダー3形態

| 形態 | クラス | 基本の振る舞い |
|---|---|---|
| inline | 追加クラスなし | 共通の flex 行。題字、検索（または `.header-tools`）、メニューボタンの順に並ぶ |
| centered | `.site-header--centered` | 全体が中央寄せで、ナビも中央寄せ。768px 以上では `.header-inner` が縦積みになり、題字1.6rem、検索は `flex: none`、`.header-tools` は全幅中央。767.98px 以下でモバイルメニューが有効なときは題字とメニューが左寄せに戻る |
| minimal | `.site-header--minimal` | 下罫の色が透明、内側 padding 上下10px、題字1.15rem・太さ700、検索フォーム最大幅260px、カテゴリナビの上罫なし |

centered では、768px 以上で `.search-form` が `flex: none` になるため、縦積みの `.header-inner` の中でも検索フォームは内容の高さのままである。

## 4. フロントヒーロー

フロントヒーローは、固定ページをトップにしたときの `front.html` でのみ出る。固定ページをトップにしない通常トップでは、ヒーロー節を設定しても出力されない。

### テーマが何もしなくてもこうなる

- `.front-hero` の共通土台は、最大幅 `min(var(--prose-width), 100%)`、中央寄せ、下余白32px。
- 先頭の `.hero` は上余白0。タイトルは `.article-title` を使い、この文脈では下余白12px。
- `.hero` は上下余白20px。`.hero img` は block、幅100%、角丸 `--radius-lg`。基本 CSS はヒーロー画像に aspect-ratio を付けない。
- `.front-hero-actions` は flex、折り返しあり、gap 12px、上余白20px。
- 主ボタン `.front-hero-btn` は inline-flex、最小高さ44px、padding `0.6em 1.4em`、`--accent` 地、`--accent-fg` 文字、`--accent` の罫、`--radius`、影、太さ650。
- 副ボタン `.front-hero-btn--secondary` は `--surface` 地、`--fg` 文字、`--border` の罫で、hover で `--accent-soft` 地＋ `--accent` 文字になる。
- `.front-hero-btn`、`.front-hero-btn--secondary`、`.front-hero-actions` は現在のテーマ仕様 §5 で公開クラスである。

### 3形態の違い

| 形態 | 画像なし | 画像あり |
|---|---|---|
| stacked（追加クラスなし） | 常に本文幅。画像の代わりは出ない | 常に本文幅。画像、タイトル、本文、ボタンの縦積み |
| centered（`.front-hero--centered`） | 最大幅 `--prose-width`、下余白40px、中央寄せ | 同じく中央寄せ。ただし prose 内の箇条書き、番号リスト、コード、表、引用は左寄せに戻る。ボタン行は中央寄せ |
| split（`.front-hero--split`） | 最大幅は一度 `--content-width` になるが、`:not(:has(> .hero))` で `--prose-width` に戻り、上下 padding 28px、中央寄せになる | 767.98px 以下では最大幅 `--content-width` の縦積み。768px 以上でだけ2列 grid（1.05fr / 1fr、列間36px）になり、タイトル・本文・ボタンが左列、画像が右列で3行分を占める |

### テーマ側で変えるときの注意

- 全幅の表紙にしたい場合、stacked の `max-width: min(var(--prose-width), 100%)` をテーマ側で明示的に解く必要がある。画像だけを大きくしても外枠は本文幅のままである。
- split は「画像がある場合の2列」であり、画像が無いと centered に近い姿へ変わる。画像なし状態を別デザインとして確認する。
- ヒーロー画像の比率は基本 CSS では固定されない。テーマが aspect-ratio や object-fit を付ける場合は、縦長・正方形・極端な横長と、`is-contain` が付く画像（後述）を確認する。

## 5. フロントセクションと通常トップ

### テーマが何もしなくてもこうなる

- フロントセクションは設定順に描かれる。種類は hero、cards、gallery、article_list の4つ。同種が複数ある場合は、ID に出現回数の接尾辞が付く。
- cards 節は、解決できた固定ページカードが1件も無いと節自体が出ない。
- gallery 節は、セクションにタグがあり、かつそのタグの画像が1件以上あるときだけ出る。
- article_list 節は、後述の `ShowNews` 条件を満たすときだけ `.front-news` が出る。新着は表示中の言語の記事だけで、最大6件である（言語の条件は記事一覧ページと同じ。言語が空の記事は日本語）。
- 固定ページをトップにしない通常トップ（`index.html`）では、hero 節と cards 節は出力されない。描かれるのは gallery 節と article_list 節だけである。
- 通常トップでフロントセクションが article_list 1つだけの場合は SimpleListing になり、節の枠組みなしで見出し（設定文言、無ければ「新着記事」／「Latest Articles」）、カード一覧、ページネーションだけが出る。

### フロントカード節

- `.front-cards` は grid。列は `repeat(auto-fit, minmax(max(200px, calc((100% - 60px) / 4)), 1fr))`、gap 20px、下余白40px。
- `.front-card` は flex の縦積み、罫、`--radius-lg`、overflow hidden、`--surface` 地、影。
- `.front-card-media img` は 16:9、cover、上寄り25%。
- `.front-card-body` は padding 14px 16px 16px。タイトルは1.1remで `overflow-wrap: anywhere`。抜粋は3行で切り取られる。
- `.front-card-index` の規則は基本 CSS にあるが、現行テンプレートはこの要素を出力しない。テーマの設計対象にはならない。

### テーマ側で変えるときの注意

- 「トップに節を設定したのに出ない」は CSS の問題とは限らない。hero / cards は通常トップではテンプレート自体が出力しない。gallery は画像0件で消え、cards は解決できるページ0件で消える。
- フロントの新着節と通常トップの一覧は、どちらも後述の記事カードとページネーションを使う。片方だけを見てカードを設計しない。

## 6. 一覧と記事カード

### 6.1 共通

#### テーマが何もしなくてもこうなる

- `.card-grid` は grid、`repeat(auto-fill, minmax(280px, 1fr))`、gap 20px、行方向は stretch。
- `.card` は flex の縦積み、高さ100%、罫、`--radius-lg`、overflow hidden、`--bg` 地、影。hover では罫の色だけが `--accent` に変わる。
- 画像がある場合、`.card-media img` は block、幅100%、16:9、cover、上寄り25%。比率はアンカーではなく img 側にある。
- 画像が無い場合のプレースホルダは、`.card-media.is-placeholder` の空アンカーで、block、幅100%、16:9、背景は `--accent-soft`。テーマのトークンに追従するので、ダークテーマや独自配色でも浮かない。
- `.card-body` は flex の縦積み、`flex: 1 1 auto`、padding 14px 16px 16px。
- `.card-title` は1.1rem、行間1.5、上余白6px。行数制限はない。長いタイトルは切り取られず、カードが伸びる。
- `.card-excerpt` は `--muted`、0.92rem、3行で切り取られる。
- `.card .meta` は `margin-top: auto` と上 padding 10px を持ち、同じ行のカードでは日付・著者が下端に揃う。

#### テーマ側で変えるときの注意

- `.card` の `display: flex` や `flex-direction: column` を再宣言すると、list の横並び、magazine 先頭の grid、画像なし用の規則がまとめて壊れやすい。構造は基本 CSS に任せ、色・罫・影・余白を足すのが安全である。
- `.card-body` が flex の縦積みであるため、直下の `.badge` は flex item として横幅いっぱいに伸びうる。ピルの自然な幅に戻すなら、テーマ側で `.card .badge { align-self: flex-start; }` が要る。
- 比率は img 側にある。テーマが `.card-media` だけに aspect-ratio を付けると、list 形態の固定幅メディアや magazine 先頭の `height: 100%` と競合しうる。
- プレースホルダの地色は `--accent-soft` で変わる。3種のカード（記事カード、フロントカード、関連記事）で同じ色になる。別の色にしたいときは `.card-media.is-placeholder`、`.front-card-media.is-placeholder`、`.related-article-media.is-placeholder` の `background` を指定する。

### 6.2 一覧3形態

| 形態 | クラス | 基本の振る舞い |
|---|---|---|
| grid | 追加クラスなし | 280px を下限に自動で列が増える。通常のカード |
| list | `.card-grid--list` | 1列、gap 16px。640px 以上で `.card` が横並びになり、メディアは幅240px固定、画像は高さ100%。プレースホルダは高さ100%、最小高さ150px |
| magazine | `.card-grid--magazine` | gap 24px。先頭カードのタイトルだけ1.4rem。768px 以上で先頭カードが全幅になり、メディア要素がある場合だけ2列 grid（1.2fr / 1fr）になる。メディアは高さ100%・最小高さ240px、本文は padding 24px・縦中央、抜粋は4行 |

magazine の先頭カードでも、画像表示がオフで `.card-media` 自体が無い場合は2列 grid にならない。全幅の1列カードとして残り、タイトルだけが大きくなる。

## 7. 記事・固定ページ・本文

### 7.1 外枠とヘッダー

- `.article` と `.page` はどちらも最大幅 `--prose-width`、中央寄せ。
- `.article-title` は1.9rem、行間1.45、上余白8px、`overflow-wrap: anywhere`。
- 記事には、カテゴリがある場合だけ `.badge` のリンクが出る。日付は常に出る。著者は著者名があり、かつサイトの著者表示設定が有効な場合だけ出る。
- 固定ページのヘッダーはタイトルだけである。バッジ、日付、著者の meta は出ない。
- 記事には独立したリード文の要素はない。`.lead` が出るのはカテゴリ説明だけであり、記事の導入は prose の本文そのものである。
- 記事末尾の `.article-back-nav` は常に出るが、基本 CSS に専用規則はない。通常のリンク色で表示される。固定ページには戻るリンクも関連記事も出ない。

### 7.2 アイキャッチ

記事の `.hero` は、アイキャッチ画像があり、本文 HTML に画像が1つも無く、かつアイキャッチ自体が本文に含まれていない場合だけ、prose の先頭に出る。本文に画像がある記事では、アイキャッチがあってもヒーローは出ない。

アップロード画像の縦横比が 2.2 より大きい、または 1.45 より小さい場合、img に `is-contain`（非公開）が付き、全体を収める表示になる。このとき padding は 12px、背景色は `var(--surface)` で配色に追従する。

### 7.3 目次と article-layout

- 目次は、本文の見出しが2件以上ある場合だけ出る。見出しが0件または1件では `.article-layout` も `.toc` も出ず、prose が直接置かれる。
- 目次ありの場合、DOM では目次が本文より前にあり、1024px 未満では `.article-layout` が flex の縦積みで、目次が上、本文が下になる。
- `.toc` は余白、padding 14px 18px、罫、`--radius-lg`、`--surface` 地、0.92rem の箱である。`<details>` で開閉し、summary に矢印が付く。
- 目次のリンクは `--fg` 色で下線なし、hover で `--accent` 色＋下線になる。公開側のスクリプトは、いま読んでいる見出しのリンクに `aria-current="location"` を付け、`.toc a[aria-current="location"]` は `--accent-soft` 地、`--accent` 文字、下線（`text-underline-offset: .2em`）になる。スクリプトが動かない環境では付かず、通常のリンクのまま。
- 階層は `.toc-level-2` から `.toc-level-6` まで出うる。level 2 は太字とカウンタ「1. 」、level 3 は字下げ＋左罫＋「1.1 」、level 4 はさらに字下げ＋「1.1.1 」、level 5 と 6 は字下げのみで番号は付かない。
- 1024px 以上では、目次を持つ `.article` / `.page` の最大幅が `--content-width` に広がり、`.article-layout` は本文 1fr＋目次 280px の grid になる。目次は右列に移り、sticky で内部スクロールする。prose 自体は最大幅 `--prose-width` に戻る。
- 1024px 以上では、details の中身は閉じていても強制的に表示され、summary は操作できず矢印も消える。モバイル前提の開閉デザインは PC では効かない。

### 7.4 prose の既定

- `.prose` は1.05rem、行間1.95、`overflow-wrap: anywhere`。
- h2 は1.4remで下罫2px、h3 は1.2rem。h2〜h4 には sticky ヘッダー分の `scroll-margin-top` がある。
- 段落、リスト、引用、コードブロック、表は下余白 `1.2em`。
- 引用は左罫4px＋ `--muted`。行内コードは `--surface` 地。コードブロックは `--code-bg` / `--code-fg` で横スクロールする。
- 表は block 表示で横スクロールする。セル内は通常の折り返しに戻され、長い語でセルが1文字幅に潰れない。セル内のリンクとコードだけは途中で折れる。
- 書誌情報 `.scholarly-meta` は、DOI・掲載誌・学会・共著者のいずれかがある場合だけ出る。罫と `--surface` 地の箱で、項目名は幅6.5em固定、`--muted`。

### テーマ側で変えるときの注意

- `.toc` を「本文中にある箱」としてだけ設計すると、1024px 以上で右列 sticky の別部品になる事実を見落とす。両方の姿を確認する。
- 記事の幅は、目次なしでは `--prose-width`、目次ありの広い画面では外枠が `--content-width` に広がる。`.article` の最大幅だけを固定すると、目次レイアウトと衝突しうる。
- アイキャッチは「記事に画像があるか」ではなく「本文に画像が無いか」で決まる。本文に写真を1枚入れた途端、ヒーローが消える。

## 8. ドキュメント表示

ドキュメント表示は、テーマの layout で `doc_nav: true` または `front_sidebar: true` のときだけ作られる。一般テーマでは、固定ページに親子階層があっても、メニューに子項目があっても出ない。

### テーマが何もしなくてもこうなる

- 1024px 未満では `.doc-layout` は flex の縦積み。サイドバーは本文の上に置かれ、罫・角丸・`--surface` 地を持つ開閉パネルになる。summary は最小高さ44px。サーバーは `<details open>` で出すが、JavaScript 有効時は狭い画面で初期状態が閉じられる。JavaScript が無い場合は開いたまま読める。
- 1024px 以上では `main.container:has(> .doc-layout)` の最大幅が `--doc-layout-width`（fallback は `max(var(--content-width), 1280px)`）に広がる。
- 同じ幅では `body:has(.doc-layout)` により、ヘッダー内側まで grid に再構成される。題字はサイドバー列、検索や `.header-tools` は本文列の右端に幅 `min(340px, 100%)` で置かれ、カテゴリナビの内側も同じ最大幅になる。
- centered ヘッダーは例外で、ドキュメント表示でも flex の縦積み中央寄せに戻り、検索は最大幅420px。minimal の検索は最大幅260pxのままである。
- 1024px 以上の `.doc-layout` は、サイドバー列（`--doc-sidebar-width`、既定は `clamp(220px, 19vw, 272px)`）＋本文列の grid で、列間は `clamp(28px, 3vw, 48px)`。
- サイドバーは sticky で内部スクロールし、箱の見た目（罫・背景）は消え、summary は表示されなくなる。
- `.doc-main` 直下の記事・固定ページは左寄せになり、目次付きの場合は外枠の最大幅制限が外れる。内側の目次列は `clamp(180px, 15vw, 240px)` に狭まる。
- サイドバーのリンクは既定で `--muted`、左に2pxの透明な罫を持つ。現在地は `--accent-soft` 地（color-mix 対応環境では `--accent` 8%混色が上書き）、`--accent` 文字、太字、左罫 `--accent`。
- 全体目次で子を持つ項目は `.doc-sidebar-group` の details になる。現在ページを含むグループの summary には地色が付き、その中の現在リンク自身は背景が透明になる。
- `.doc-pager` は2列 grid、上罫、上の余白40px。リンクは罫・角丸・padding を持つ箱で、ラベルに矢印が疑似要素で付く。「次へ」だけの場合もリンクは2列目に置かれ、左列が空く。640px 以下では1列になり、この配置は解ける。
- 印刷時はサイドバーとページャーが表示されない。

### テーマ側で変えるときの注意

- ドキュメント表示は「サイドバーが増える」だけではない。main の最大幅、ヘッダーの列構成、記事の最大幅、目次列幅まで変わる。テーマが main や `.header-inner` の幅を固定すると、この再構成と衝突する。
- 幅の調整は、まず `--doc-layout-width` と `--doc-sidebar-width` で行う。これらは19トークン外だが、基本 CSS が参照する差し替え点である。`--doc-sidebar-width` の既定は `.doc-layout` の局所定義とヘッダー側の fallback が別々に同値を持つため、サイドバー列とヘッダーの題字列を揃えたまま変えるなら `:root` で定義する。
- サイドバーの現在地は、リンク本体、グループ summary、見出しリンクで地色の付き方が異なる。1箇所だけ直すと現在地の見え方がばらつく。

## 9. 検索

### 9.1 検索ページ

- `.search-form-large` は `.search-form` に重なり、最大幅なし、下余白20pxになる。入力欄とボタンはヘッダーの検索フォームと同じ基本スタイルを使う。
- 結果見出し `.result-count` は `--muted`。結果は `.search-hits` のリストで、各 `.search-hit` は上下 padding 16pxと下罫を持つ。
- `.snippet` は `--muted`、0.92rem。一致箇所の `mark` は `--mark` 地、padding 0 1px、角丸2px。
- ライブ検索の取得中は、結果領域に `.search-results-loading`（JavaScript の状態クラス、非公開）が付き、opacity が0.55になる。
- 検索ページの入力欄は autofocus される。ブラウザ既定のフォーカス輪郭が大きな箱に見えることがあるため、フォーカス表現は入力欄とボタンで分けて設計する。

### 9.2 検索モーダルとライトボックス

検索モーダル `.search-modal` と画像ライトボックス `.cms-lightbox` は、テーマ仕様 §5 の公開クラス表には載っていない共通部品である。特に `.cms-lightbox*` は仕様で「変えないでください」と明記されている。ここでは状態の把握に必要な範囲だけを記す。

- 検索モーダルは全ページのレイアウトに常駐し、閉じた状態では表示されない。開くのは Cmd+K / Ctrl+K などの JavaScript 操作である。
- 開いたモーダルは幅 `min(640px, 100vw - 32px)`、上から10vh。背景は半透明＋ blur 3px。開いている間は `html:has(.search-modal[open])` でページ側のスクロールが止まる。
- 640px 以下ではモーダルが全画面になり、フッターが消える。hover できない環境や640px以下では Esc の案内が消え、×アイコンが出る。
- 選択中の結果は `[aria-selected="true"]` で `--accent-soft` 地になる。
- ライトボックスは全画面 dialog で、背景は濃色＋ blur 8px。開いている間はページ側のスクロールが止まる。640px 以下や粗いポインタでは前後ボタンが下端に移る。

## 10. ギャラリー

### テーマが何もしなくてもこうなる

- `.photo-gallery` は `--gallery-gap`（既定12px）と `--gallery-row-height` を持つ。基本 CSS のコメントでは、この2変数はテーマが上書きしてよいとされている。
- `.gallery-item` は relative、overflow hidden、カーソルは zoom-in。focus-visible で `--accent` の outline 3px が付く。
- キャプションの扱いは並べ方で変わる。justified では写真の下端に重なり、hover または focus-visible のときだけ現れる。masonry と cards では写真の下に常時出る。

| 並べ方 | クラス | 基本の振る舞い |
|---|---|---|
| justified | `.gallery-layout-justified` | 既定。flex の折り返し。gap は6px（960px 以上で8px）、行高は170px（640px 以上で210px、960px 以上で240px）。JavaScript が並べ終えると `.is-justified`（非公開の状態）が付き、各項目は固定幅になる。hover で画像が1.03倍 |
| masonry | `.gallery-layout-masonry`、互換用に `.masonry-grid` も併記 | CSS Columns。列数は1列→480px 以上で2列→768px 以上で3列。項目は分割されず、hover で少し浮く |
| cards | `.gallery-layout-cards` | grid、最小列幅220px、gap 24px。各項目は container query を使う額縁カードで、画像は contain、最大高さは `min(125cqw, 62vh, 26rem)`、キャプションは下に中央寄せ |

- 「もっと見る」がある場合、`.gallery-more` は中央寄せの flex。`.gallery-count` はピル型。`.gallery-more-button` はピル型ボタンで最小高さ44px、疑似要素の下向き矢印を持ち、無効時は cursor が progress で opacity 0.6。
- まだ表示していない項目は `hidden` 属性を持ち、`.photo-gallery .gallery-item[hidden]` が `display: none !important` で隠す。
- 年絞り込みの `.gallery-year-pill` はピル型ボタンで、選択中は `.is-active` または `aria-pressed="true"` で `--accent-soft` 地＋ `--accent` 文字になる。読み込み中は `.photo-gallery[aria-busy="true"]` が opacity 0.55。
- フロントのギャラリー節の「すべて見る」は `.front-gallery-more a`（非公開）で、ピル型ボタン状、最小高さ44px、hover で矢印が右へ3px動く。
- `prefers-reduced-motion: reduce` では、ギャラリーの transition とホバー移動が無効化される。

### テーマ側で変えるときの注意

- justified は JavaScript の計算結果（`.is-justified` 後の固定幅）に依存する。テーマが `.gallery-item` の flex や幅を強く上書きすると、並べ終わった後の行が崩れる。
- ギャラリーの写真はカード一覧と違い、基本は切り抜かず元の縦横比で扱う。justified の CSS だけの予備表示では行を埋めるためにわずかに切り抜かれることがある。
- ピル型の部品がここにもある。`.gallery-count`、`.gallery-more-button`、`.gallery-year-pill`、`.front-gallery-more a` は、角の設計を統一するときに漏れやすい。

## 11. 本文の部品

### 11.1 コールアウト

- `.callout` は下余白 `1.2em`、padding、罫、左罫4px、`--radius`、`--surface` 地の箱。
- 種類色は `--callout-color` で決まる。既定は note が `--accent`、tip が `#1f883d`、important が `#8250df`、warning が `#bf8700`、caution が `#cf222e`。
- テーマは `:root` の `--callout-note`、`--callout-tip`、`--callout-important`、`--callout-warning`、`--callout-caution` で種類色を差し替えられる。19トークン外の公認変数である。
- color-mix 対応環境では、枠・背景・見出し色が種類色との混色で再計算される。非対応環境では `--surface` 地のままである。
- アイコンは mask 対応環境でのみ見出し前に出る。非対応では出ない。塗りつぶしの四角にはならない。

### 11.2 本文カード、CTA、FAQ、タブ

- `.doc-cards` は grid、最小列幅210px、gap 16px。ちょうど4枚のときだけ、560px 以上で2列×2行になる特殊規則がある。
- `.doc-card` は `--surface` 地の箱。リンクを含む場合だけ hover で浮く。最後の段落の最後のリンクには右向き矢印が付く。
- `.doc-cta` は flex の横並びで `--accent-soft` 地。color-mix 対応環境ではグラデーション地に変わる。actions の最初のリンクだけが主ボタン（`--accent` 地）になり、残りは副ボタン（`--bg` 地＋罫）。560px 以下では actions が全幅になり、リンクも横幅いっぱいに伸びる。
- ボタンの色は `.doc-cta-actions` のカスタムプロパティで変えられる。主ボタンは `--doc-cta-primary-bg`・`--doc-cta-primary-fg`・`--doc-cta-primary-border`（既定は `--accent`・`--accent-fg`・`--accent`）、副ボタンは `--doc-cta-secondary-bg`・`--doc-cta-secondary-fg`・`--doc-cta-secondary-border`（既定は `--bg`・`--fg`・`--border`）。主ボタンの hover の地色は、主の地色を `--fg` へ寄せた混色になる。
- `.doc-faq` は罫と角丸を持つ箱で、項目間は上罫で区切る。質問は summary で最小高さ48px、矢印付き。開いた項目は質問が `--accent` 色になり矢印が回転する。
- `.doc-tabs` は罫と角丸を持つ箱。タブ列は横スクロール可能で、下線は inset shadow で描く。選択中は `[aria-selected="true"]` で下罫と文字が `--accent`。
- タブは JavaScript が無い状態では全パネルが `.doc-tab-title` 付きで縦に並ぶ。JavaScript が有効になると `.is-ready` が付き、パネル間の罫が消え、非選択パネルが `hidden` で隠れる。
- `[hidden]` のタブ列・パネル・見出しは `display: none !important` で隠れる。テーマが display を指定しても、隠れたタブは表示に戻らない。

### 11.3 コード、数式、Mermaid、動画

- JavaScript は `.prose pre` を `.code-block` で包み、右上に言語表示とコピーボタン（`.code-block-toolbar`、いずれも非公開） を足す。コピーボタンは通常 opacity 0 で、hover、focus、成功、失敗のときに現れる。hover できない環境では常時表示。
- コピー成功時は緑系、失敗時は赤系の固定色になる。ボタンの地色は color-mix 対応環境で `--code-fg` と `--code-bg` の混色になる。
- `.prose .math-display` は block、横スクロール、中央寄せ。
- Mermaid は、描画前の `pre.mermaid` が `--surface` 地＋罫の控えめな枠になり、描画後は `.is-rendered` で消えて、直後の `.mermaid-diagram` に図が入る。
- 基本 CSS は Mermaid の SVG 内ラベルに対して `text-wrap-style: auto !important` などを強制する。テーマ側の text-wrap 指定が図のラベルを壊さないための保護である。
- 動画は `.video-figure` で幅100%、角丸 `--radius`、キャプションは中央寄せの `--muted`。

### 11.4 添付ファイル

- `.attachments` は上の余白40px、上罫2px。記事と固定ページの両方に出うる。
- `.attachment-card a` は grid（種類チップ＋本文）、罫、`--radius-lg`、`--surface` 地。種類チップは2行分の高さで `--accent` 地。
- hover と focus-visible で罫が `--accent`、地が `--accent-soft` になる。

## 12. フッター

フッター帯の色は `:root` の4トークンで決まる。テーマが帯の背景を変えるときは、帯の上で読めるように文字と境界線の色も合わせて指定する。

| トークン | 既定値 | 用途 |
|---|---|---|
| `--site-footer-bg` | `transparent` | フッター帯の背景 |
| `--site-footer-fg` | `var(--fg)` | 通常のフッターリンク、サイトマップの見出しとそのリンク、現在地のリンク、hover 時のサイトマップリンク、focus-visible の輪郭 |
| `--site-footer-muted` | `var(--muted)` | フッターの補助テキスト、サイトマップの通常のリンク |
| `--site-footer-border` | `var(--border)` | フッターの上罫とサイトマップの下罫 |

- `.site-footer` は上罫付きで文字サイズ 0.85rem。内側の `.container` は flex の両端寄せ、上下 padding 18px。段落の余白は0。
- サイトマップがある場合、フッター上部に下罫付きの `.footer-sitemap` が出る。内側は最小列幅10.5remの grid、gap 24px 32px、最大幅 `--content-width`、padding 28px 16px。見出しは見出し書体で0.82rem。
- サイトマップのリンクは hover 時に下線が付く。フッター全体のリンクは focus-visible 時に幅2px、オフセット2pxの輪郭が付く。
- フッターサイトマップ系の公開クラスはテーマ仕様 §5 のセレクタ表に掲載している。

## 13. ページネーション

- `.pagination` は flex、折り返しあり、中央寄せ、gap 8px、上の余白32px。
- リンク、無効な span、現在の番号は共通の寸法で、padding 6px 14px、罫、`--radius`。
- 現在の番号はリンクではなく span で、`--accent` 地＋ `--accent-fg` 文字＋太字になる。
- 無効な前へ・次へは `--muted`、opacity 0.5。
- 番号は等幅数字で最小幅2.5em。末尾に `.page-status`（現在 / 総数）が常に出る。
- 640px 以下では番号と省略記号が `display: none !important` で消え、「← 前へ 現在/総数 次へ →」の1行になる。テーマが `.pagination a` に display を指定しても番号は戻らない。

## 14. 地雷リスト

テーマ制作で実際に踏んだもの、または基本 CSS とテンプレートの組み合わせから踏むことが裏取りできるものを、影響の大きい順に並べる。

1. **フロントヒーローは本文幅に縛られる。** stacked の `.front-hero` は `max-width: min(var(--prose-width), 100%)`。全幅の表紙は、テーマ側で外枠の最大幅と余白を明示的に解かないと作れない。split の画像なし状態が centered 化する点も同枠である。
2. **レイヤーの優先順位と構造の再宣言。** テーマ規則は基本 CSS に詳細度なしで勝つ。`.card` の display や flex 方向、`.doc-layout` の grid、`.article-layout` の構造を再宣言すると、list / magazine / 画像なし / ドキュメント表示などの状態がまとめて壊れる。基本の構造を前提に、見た目だけを足す。
3. **ドキュメント表示ではヘッダーの幅が変わる。** 通常ページの `.header-inner` は `--content-width` に従う。1024px 以上でドキュメント表示があると、`body:has(.doc-layout)` がヘッダーと main の幅・列構成を作り替える。
4. **「画像なし」には3つの異なる状態がある。** 設定オフ（メディア要素自体が無く、非公開の `--no-media` が付く）、設定オン＋アイキャッチなし（`.is-placeholder` の空アンカーが出る）、設定オン＋画像あり。`:has()` の判定、magazine 先頭の2列化、要素の数え方は状態ごとに変わる。混同すると、画像なし用に書いた規則がプレースホルダにも、あるいはその逆にも効く。
5. **プレースホルダの色は `--accent-soft`。** `.is-placeholder` の背景は `--accent-soft` に従う。画像がある場合は img が覆う。`--accent-soft` はピルやナビの現在地の地色と共通なので、プレースホルダだけ変えたいときは3種のカードのメディア領域に地色を指定する。
6. **ピル既定が多い。** `.badge`、`.category-nav a`、言語スイッチャー、カテゴリフィルタ、年フィルタ、`.gallery-count`、`.gallery-more-button`、`.gallery-year-pill`、`.front-gallery-more a` が軒並み半径999px＋ `--accent-soft` 地である。四角いデザインでは、各部品の通常時・hover・現在地まで含めて半径と地色を殺す必要がある。
7. **カード内のバッジが伸びる。** `.card-body` が flex の縦積みのため、`.card .badge` が横幅いっぱいに伸びうる。`align-self: flex-start` が要る。関連記事では body が flex ではないため同じ問題は起きない。
8. **目次の出現条件と PC での強制展開。** 見出しが1件だけでは目次は出ない。1024px 以上では目次が右列 sticky になり、details の開閉は無効化される。`.toc` を本文中の箱としてだけ設計すると PC で外れる。
9. **ドキュメント表示の幅は非トークン変数で決まる。** `--doc-layout-width` と `--doc-sidebar-width` は19トークン外だが基本 CSS が参照する。逆に、テーマが main や `.header-inner` の最大幅を固定すると、1024px 以上の再構成と衝突する。
10. **ページネーション番号はモバイルで戻せない。** 640px 以下では番号と省略記号が `display: none !important`。現在の番号はそもそもリンクではない。
11. **タブの hidden は戻せない。** `[hidden]` のタブ列・パネル・見出しは `display: none !important`。テーマが display を上書きすると JavaScript の状態遷移が壊れる。仕様 §5 でも、hidden を display で表示し直すなと明記されている。
12. **検索ページの大入力欄のフォーカス。** autofocus されるため、ブラウザ既定の outline が箱のように見えることがある。入力欄のフォーカスは下線の色変化などで設計し、outline はリンクとボタンにだけ付ける。フォーカス規則は素の要素セレクタが使えないため、公開クラスの配下に限定して書く必要がある。
13. **minimal ヘッダーの検索フォームは細い。** 検索フォームの最大幅が260pxなので、入力欄は狭くなる。ボタンは `white-space: nowrap; flex: none` で幅が保たれ、狭くなるのは入力欄の側である。
14. **ダーク時の既定値の混入。** テーマが定義しなかったトークンは、基本 CSS のダーク既定に落ちる。19トークン全定義が原則である理由の1つである。
15. **比率の付け場所が部品で違う。** カードでは比率は img 側（16:9）にあり、プレースホルダだけはアンカー側にある。ヒーロー画像には比率自体がない。ギャラリーは原則として元の縦横比を保つ。「メディア要素に aspect-ratio を付ける」を一律の作法にすると、どれかの状態と競合する。
16. **ヒーローボタンは公開クラスである。** `.front-hero-btn`、`.front-hero-btn--secondary`、`.front-hero-actions` は仕様 §5 の公開クラスで、テーマが見た目を決められる。
17. **CSS だけにある部品がある。** `.front-card-index` は基本 CSS に規則があるが、現行テンプレートは出力しない。CSS に規則があることは、要素が出ることの保証ではない。
18. **専用規則のないクラスがある。** `.article-back-nav` はテンプレートに出るが、基本 CSS に専用規則はない。逆に、見た目が付いているように見えても、それは通常のリンク色などの一般規則である。

---

# 第2部 出現状態の完全列挙

この部の表は、現行テンプレート（`templates/public/`）の分岐と、サーバー側でデータを用意する条件から導いたものである。

読み方:

- 「付くクラス・属性」の列で、テーマ仕様 §5 に載っていないものには「非公開」と付ける。非公開のものは、テーマから選ぶためではなく、基本 CSS の振る舞いを理解するために載せる。
- JavaScript が後から付ける状態には「JS状態」と付ける。
- 「基本 CSS の振る舞い」は、テーマが何もしない場合の既定である。
- テンプレートが要素自体を出さない状態では、その旨を明記する。要素が無い状態にテーマの規則は当たらない。

## 1. ヘッダーとナビゲーション

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| inline ヘッダー | `layout.header_style` が `inline`、または未指定 | `.site-header`（形態クラスなし） | flex 行、題字1.35rem、検索最大幅420px |
| centered ヘッダー | `header_style: centered` | `.site-header--centered` | 中央寄せ。768px 以上で縦積み、題字1.6rem、検索は `flex: none` |
| minimal ヘッダー | `header_style: minimal` | `.site-header--minimal` | 下罫透明、題字1.15rem、検索最大幅260px、ナビ上罫なし |
| 翻訳なし | 表示中ページに翻訳データが無い | `.header-tools` は出ない。検索フォームが `.header-inner` の直接の子になる | 検索は `flex: 1 1 200px`、最大幅420px |
| 翻訳あり | 翻訳データがある | `.header-tools`（非公開）が検索フォームと言語スイッチャーを包む | 右寄せの flex。検索と言語スイッチャーが横に並ぶ |
| 現在言語 | 翻訳一覧のうち表示中言語 | `.lang-switcher-current`（非公開） | `--accent` 地のピル |
| 切替可能な言語 | 翻訳が利用可能 | `.lang-switcher-link`（非公開） | `--muted` のピル。hover で `--fg`＋罫色の地 |
| 切替できない言語 | 言語はあるが翻訳が利用できない | `.lang-switcher-disabled`（非公開） | 薄く表示、opacity 0.6、cursor は not-allowed |
| サイト構成メニュー | サイト構成のメニュー項目が1件以上ある | `.category-nav`、内側 ul に `.site-menu` | カテゴリ一覧より優先される。リンクは `--fg`、太さ600 |
| カテゴリナビ | メニューが無く、カテゴリが1件以上ある | `.category-nav`（ul に `.site-menu` は付かない） | リンクは `--muted` のピル |
| ナビなし | メニューもカテゴリも0件 | `.category-nav` 自体が出ない | ヘッダーは題字と検索だけになる |
| 現在地の項目 | 表示中ページがその項目に一致 | `a[aria-current="page"]` | `--accent-soft` 地＋ `--accent` 文字 |
| 現在地でない | どの項目にも一致しない | `aria-current` は付かない | 通常色のまま。現在地用の規則は当たらない |
| 子項目のある項目 | メニュー項目に子項目がある | `.has-submenu`（CSS コメントでは変更可、§5 表は未掲載） | 親リンク＋開閉ボタン、または見出し自体がボタンになる |
| 現在ページを含む親 | 子項目のどれかが現在地 | `.is-current-parent`（同上） | 見出し型の開閉ボタンの文字と地が現在地色になる |
| サブメニュー閉 | 既定 | `.site-submenu`（同上） | `display: none` |
| サブメニュー開（JS） | 開閉ボタン操作 | `.submenu-toggle[aria-expanded="true"]`、親に `.is-open`（JS状態） | サブメニューが表示される。矢印が回転する |
| サブメニュー開（JSなし） | hover または focus-within | `.category-nav:not(.is-enhanced)` 配下 | サブメニューが表示される |
| モバイル・閉 | 767.98px 以下、サイト構成メニューがあり、JS 有効、未操作 | ヘッダーに `.is-nav-ready`（JS状態） | 検索とナビが消え、題字とトグルだけの1行 |
| モバイル・開 | トグル操作 | ヘッダーに `.is-nav-open`（JS状態） | 検索とメニューが全幅で現れ、メニューは縦積み |
| モバイル・カテゴリのみ | 767.98px 以下、メニューが無くカテゴリだけがある | トグル自体が出ない | 検索もカテゴリナビも常時表示され、開閉にはならない |
| JSなしのモバイル | JavaScript が無い、または効かない | `.is-nav-ready` は付かない。トグルは表示されない | 検索もメニューも常時表示 |
| sticky ヘッダー | テーマがヘッダーを固定し、JS が高さを測った | ヘッダーに `.is-sticky`（JS状態） | 開いたモバイルメニューに最大高さと内部スクロールが付く。目次等の sticky 位置が `--site-header-sticky-h` で下がる |

## 2. 記事カード（一覧カード）

対象は `partials/article_card.html`。記事一覧、カテゴリページ、通常トップ、フロントの新着節で共通に使われる。

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| 画像あり | サイト設定で記事カード画像を表示し、記事にアイキャッチがある | `<a class="card-media"><img></a>` | img が16:9、cover、上寄り25% |
| 画像なし（プレースホルダ） | 画像を表示する設定で、記事にアイキャッチが無い | `.card-media.is-placeholder`（`.is-placeholder` は非公開）。中身のないアンカー | アンカーが16:9、`--accent-soft` 地 |
| 画像を表示しない | サイト設定で記事カード画像を表示しない | `.card.card--no-media`（`.card--no-media` は非公開）。`.card-media` 要素自体が出ない | カード地が `--surface`、body の padding が 18px 16px 16px、抜粋は5行 |
| メディア要素なし（汎用規則） | 上記を含む、`.card-media` を持たないカード全般 | `.card:not(:has(.card-media))` で一致 | 地が `--surface`、body 上 padding 18px、タイトル1.18rem、抜粋5行・行間1.6 |
| カテゴリあり | 記事にカテゴリがある | `.badge`（リンク） | ピル。ただし `.card-body` の flex item として横幅いっぱいに伸びうる |
| カテゴリなし | 記事にカテゴリが無い | `.badge` 要素自体が出ない | タイトルが body の先頭になる |
| 抜粋あり | 記事に抜粋がある | `.card-excerpt` | `--muted`、3行で切り取り（状態により4行・5行） |
| 抜粋なし | 記事に抜粋が無い | `.card-excerpt` 要素自体が出ない | meta が本文直下に来るが、`margin-top: auto` で下端揃えは維持される |
| 著者あり | 著者名があり、サイトの著者表示設定が有効 | `.meta` 内に著者名（専用クラスなし） | 日付の後に「・著者名」 |
| 著者なし | 著者名が無い、または著者表示設定が無効（サーバー側で著者名が消される） | 著者の span 自体が出ない | meta は日付だけ |
| 長いタイトル | タイトルの文字数が多い | 追加クラスなし | タイトルに切り取りはなく、カードが縦に伸びる。行内のカードは高さが揃い、meta は下端に付く |
| grid 形態 | `layout.article_list` が `grid`、または未指定 | `.card-grid` | 280px 下限の自動列 |
| list 形態・640px 未満 | `article_list: list` | `.card-grid--list` | 1列。通常の縦積みカード |
| list 形態・640px 以上 | 同上 | `.card-grid--list` | カードが横並び。メディア幅240px固定、画像は高さ100%。画像なしカードはメディア要素が無いため本文だけが全幅になる |
| magazine 形態・通常カード | `article_list: magazine` の2件目以降 | `.card-grid--magazine` | gap 24pxの通常カード |
| magazine 先頭・メディアあり | magazine の先頭カードに `.card-media` がある（画像あり・プレースホルダのどちらも含む） | 先頭カードに `:has(.card-media)` が一致 | 768px 以上で全幅＋2列 grid。メディアは高さ100%・最小240px、本文は padding 24px・縦中央、抜粋4行、タイトル1.4rem |
| magazine 先頭・メディアなし | magazine の先頭カードで画像表示がオフ | `.card--no-media`（非公開） | 768px 以上でも2列 grid にはならず、全幅の1列カード。タイトルだけ1.4rem、地は `--surface` |

カテゴリを指定したフロント／通常トップの article_list 節のカードにも、記事カードの画像を表示しない設定（`show_article_card_images`）と著者表示オフが効く。記事カードは `publicPage.ArticleCard` が設定を付けて渡すため、全セクションのカードへ同じ設定が届く（回帰テスト: TestApplyCardDisplaySettingsOnArticleTagSections）。

## 3. フロントカード（固定ページのカード節）

対象は `front.html` の cards 節。カードは記事ではなく固定ページである。

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| 節ごと出ない | 設定したページが1件も解決できない（未公開・不存在・トップページ自身のみ） | `.front-cards` 自体が出ない | 何も表示されない |
| 画像あり | サイト設定でフロントカード画像を表示し、ページにアイキャッチがある | `.front-card-media` に img | img が16:9、cover、上寄り25% |
| 画像なし（プレースホルダ） | 画像を表示する設定で、ページにアイキャッチが無い | `.front-card-media.is-placeholder`（`.is-placeholder` は非公開） | 16:9、`--accent-soft` 地 |
| 画像を表示しない | サイト設定でフロントカード画像を表示しない | `.front-card.front-card--no-media`（`.front-card--no-media` は非公開）。メディア要素自体が出ない | カード上端に3pxの `--accent` 罫が付く |
| 抜粋あり | ページに説明文が用意できる | `.front-card-excerpt` | `--muted`、3行で切り取り |
| 抜粋なし | 説明文が空 | `.front-card-excerpt` 要素自体が出ない | body はタイトルだけになる |
| 通し番号 | 現行テンプレートでは常に出ない | `.front-card-index` は CSS にだけ存在する | 描画されない。テーマで番号を出す前提にはできない |

## 4. フロントヒーロー

### 4.1 形態×画像

| 形態 | 画像 | 条件 | 基本 CSS の振る舞い |
|---|---|---|---|
| stacked | なし | フロントページにアイキャッチが無い | 最大幅は本文幅。`<figure class="hero">` 自体が出ない |
| stacked | あり | フロントページにアイキャッチがある | 本文幅の中で、画像→タイトル→本文→ボタンの縦積み |
| centered | なし | 同上 | 最大幅は本文幅、中央寄せ、下余白40px |
| centered | あり | 同上 | 中央寄せ。prose 内のリスト・コード・表・引用は左寄せに戻る |
| split | なし | 同上 | `:not(:has(> .hero))` が一致し、最大幅は本文幅、上下 padding 28px、中央寄せに変わる |
| split | あり・768px 未満 | 同上 | 最大幅は `--content-width` のまま縦積み。2列にはならない |
| split | あり・768px 以上 | 同上 | `:has(> .hero)` で2列 grid。タイトル・本文・ボタンが左列、画像が右列で3行分 |

### 4.2 ボタン

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| ボタンなし | 主リンク・副リンクのどちらも未設定 | `.front-hero-actions` 自体が出ない | 本文の下にボタン行は無い |
| 主だけ | 主リンクだけ設定 | `.front-hero-btn` | `--accent` 地の主ボタン。文言が空なら既定文言（日本語「詳しく見る」／英語「Learn more」） |
| 副だけ | 副リンクだけ設定 | `.front-hero-btn.front-hero-btn--secondary` | actions の先頭に来ても副ボタンの見た目（`--surface` 地）になる。主ボタン化はしない |
| 主＋副 | 両方設定 | 主、副の順 | gap 12pxで横並び。幅が足りなければ折り返す |

## 5. フロントセクション

| 節 | 出る条件 | 出ない条件 | 備考 |
|---|---|---|---|
| hero 節 | 固定ページをトップにした `front.html` で、節が設定されている | 通常トップ（`index.html`）では常に出ない | 形態と画像・ボタンの状態は前節の表のとおり |
| cards 節 | 解決できた固定ページが1件以上ある | 0件では節自体が出ない | カードの状態は「3. フロントカード」の表のとおり |
| gallery 節 | セクションにタグがあり、そのタグの画像が1件以上ある | タグ未設定、または画像0件では節自体が出ない | 見出しは設定文言、無ければ「フォトギャラリー」／「Photo Gallery」。「すべて見る」リンクはリンク URL がある場合だけ出る（`.front-gallery-more`、非公開） |
| article_list 節（フロント） | `ShowNews` が真：新着記事が1件以上ある、またはメニューに記事一覧の項目がある | どちらも無い場合は節自体が出ない | 見出しは設定文言、無ければ「新着記事」／「Latest Articles」。節が出れば「記事一覧へ」のリンク（`.front-news-more`）は常に出る |
| article_list 節・新着0件 | メニューに記事一覧の項目があるが、新着が0件 | — | `.empty` の案内文と「記事一覧へ」リンクだけが出る。カードグリッドは出ない |
| article_list 節・新着あり | 新着が1件以上 | — | 最大6件の記事カード。カテゴリ指定がある節ではそのカテゴリの新着最大6件に差し替わる |
| 通常トップの SimpleListing | 固定ページをトップにせず、フロントセクションが article_list 1つだけ | — | 節の枠組みなしで、見出し＋カード一覧＋ページネーション。記事0件では `.empty` のみ |
| 通常トップの複合表示 | 固定ページをトップにせず、セクションが複数または gallery を含む | hero 節と cards 節は出力されない | article_list 節はページ送り付きの一覧として描かれる。見出しは設定文言、無ければ「新着記事」／「Latest Articles」 |

## 6. 記事・固定ページ

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| 記事のアイキャッチ表示 | アイキャッチがあり、本文 HTML に画像が無く、アイキャッチ自体も本文に含まれていない | prose の先頭に `<figure class="hero">` | 上下余白20px、img は幅100%・角丸 `--radius-lg` |
| アイキャッチはあるが表示しない | 本文に画像がある、またはアイキャッチが本文に含まれている（サイズ違いの URL も同一視される） | `.hero` は出ない | アイキャッチはカードや OG 画像には使われても、本文上には出ない |
| アイキャッチなし | 記事にアイキャッチが無い | `.hero` は出ない | タイトルの次が本文になる |
| 図版向きのアイキャッチ | アップロード画像の縦横比が 2.2 より大、または 1.45 より小 | img に `is-contain`（非公開） | 全体を収める表示、padding 12px、背景色 `var(--surface)` |
| 目次なし | 本文の見出しが0件または1件 | `.article-layout`、`.toc` ともに出ない | prose が `.article` / `.page` の直下に置かれる |
| 目次あり・1024px 未満 | 見出しが2件以上 | `.article-layout`、`.toc.toc-sidebar`、`.toc-collapsible`（`<details open>`） | 目次が本文の上の箱。開閉できる |
| 目次あり・1024px 以上 | 同上 | 同上 | 外枠が `--content-width` に広がり、目次は右列 sticky。中身は強制表示、summary は操作不可 |
| 目次の階層 | 見出しレベル2〜6 | `.toc-level-2`〜`.toc-level-6` | level 2〜4 はカウンタ番号付き、level 5・6 は番号なし。字下げはレベルごとに深くなる |
| 目次の現在地 | スクロール位置の見出しに対応するリンクがある | `.toc a[aria-current="location"]`（スクリプトが付け外す） | `--accent-soft` 地、`--accent` 文字、下線。スクリプトが動かない環境では付かない |
| リード文 | 記事テンプレートには無い | `.lead` は記事では出ない | 導入は prose の本文そのもの。`.lead` はカテゴリ説明専用に近い |
| カテゴリあり（記事） | 記事にカテゴリがある | ヘッダーに `.badge`（リンク） | ピル。カード内と違い、flex item ではないため伸びない |
| 著者あり（記事） | 著者名があり、著者表示設定が有効 | `.meta` 内に `.author` | 日付の後に「文: 著者名」／「By: 著者名」 |
| 著者なし（記事） | 著者名が無い、または設定が無効 | `.author` を含む span 自体が出ない | meta は日付だけ |
| 書誌情報あり | DOI・掲載誌・学会・共著者のいずれかがある | `.scholarly-meta` | 罫＋ `--surface` 地の箱。出る行は値がある項目だけ |
| 書誌情報なし | 4項目すべて空 | `.scholarly-meta` 自体が出ない | ヘッダーは通常の形になる |
| 戻るリンク | 記事では常に出る | `.article-back-nav`（§5 表には未掲載） | 基本 CSS に専用規則はなく、通常のリンクとして表示される |
| 固定ページの相違 | 固定ページ全般 | `.page` | ヘッダーはタイトルだけ。パンくずに祖先ページが挟まる。関連記事と戻るリンクは無い。目次・添付・ページャーの条件は記事と同じ |

### 6.1 添付ファイル

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| 添付あり | 添付が1件以上ある（記事・固定ページ共通） | `.attachments`、`.attachment-cards`、`.attachment-card` | 上の余白40px、上罫2px。カードは種類チップ付きの grid |
| 添付なし | 添付が0件 | `.attachments` 自体が出ない | 何も表示されない |

### 6.2 関連記事

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| 関連記事なし | 関連記事が0件 | `.related-articles` 自体が出ない | 何も表示されない |
| 画像あり | サイト設定で関連記事カード画像を表示し、記事にアイキャッチがある | `.related-article-media` に img | img が16:9、cover、上寄り25% |
| 画像なし（プレースホルダ） | 画像を表示する設定で、アイキャッチが無い | `.related-article-media.is-placeholder`（`.is-placeholder` は非公開） | 16:9、`--accent-soft` 地 |
| 画像を表示しない | サイト設定で関連記事カード画像を表示しない | `.related-article-card--no-media`（非公開）。メディア要素自体が出ない | カード上端に3pxの `--accent` 罫 |
| カテゴリあり | 関連記事にカテゴリがある | `.related-article-meta` 内に `.badge`（span、リンクではない） | ピル。body が flex ではないため伸びない |
| 抜粋なし | 関連記事の抜粋が空 | `<p>` 要素自体は常に出力される（記事カードとの違い） | 空の段落になる。3行切り取りの規則は当たるが、見える文字はない |
| カード全体の操作 | 常時 | カード全体が1つのリンク | hover と focus-visible で outline 2px `--accent` |

## 7. ドキュメント表示

### 7.1 サイドバーが作られる条件

大前提として、テーマの layout が `doc_nav: true` または `front_sidebar: true` でなければ、以下のどれも作られない。

| 作られ方 | 出る条件 | 内容 |
|---|---|---|
| 固定ページの親子階層 | 表示中の固定ページが親を持つ、または公開中の子ページを持つ。メニュー由来より優先される | 最上位の祖先が見出しになり、一覧はその直接の子。入れ子は表示中ページとその祖先の枝だけ開かれる。親が下書き・ゴミ箱・別言語の場合は、そこが最上位になる。深さ上限は16 |
| サイト構成メニュー | 子項目を持つ最上位項目のうち、表示中ページを含む最初のセクション | 見出しはセクション名。一覧は子項目を設定順に並べる |
| 全体目次 | `front_sidebar: true` のとき、トップと固定ページ | 公開固定ページ全体の階層。トップページ自身は一覧から除かれる。表示できるページが1件も無ければサイドバー自体が出ない |
| 作られない | 上記のどれにも当てはまらない | `.doc-layout` で包まれず、通常の1列表示になる |

### 7.2 サイドバーの状態

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| モバイル表示 | 1024px 未満 | `.doc-sidebar`、`.doc-sidebar-collapsible`（サーバー出力は `<details open>`）、`.doc-sidebar-summary` | 本文の上に開閉パネル。JavaScript 有効時は初期状態が閉じられ、無い場合は開いたまま。summary の文言は、全体目次では「このサイトのページ」、セクション別では「このセクションのページ」（英語も対応文言に変わる） |
| PC 表示 | 1024px 以上 | 同上 | 左列に sticky。パネルの罫・背景は消え、summary は表示されない |
| 見出しが現在地 | ルート（またはセクション親）自身を表示中 | `.doc-sidebar-title a[aria-current="page"]` | `--accent-soft` 地（color-mix では8%混色）、`--accent` 文字、太字 |
| 見出しに URL がない | 親がリンクを持たない見出しだけの項目 | `.doc-sidebar-title`（リンクなし） | 通常の見出し文字 |
| リンクが現在地 | 一覧のリンクが表示中ページ | `a[aria-current="page"]` | `--accent-soft` 地、`--accent` 文字、太字、左罫 `--accent` |
| 入れ子の現在地 | 現在地が子孫側のリンク | 同上 | 左罫は付くが、地色の扱いは階層位置で一部異なる |
| グループ閉 | 全体目次で、子を持つ項目が現在地を含まない | `.doc-sidebar-group`（`<details>`、open なし） | 子一覧は隠れる |
| グループ開 | 現在地を含む、現在地の祖先である、または現在地自身が子を持つ | `.doc-sidebar-group` に `open` | 子一覧が開く。summary に矢印が出る |
| グループ親が現在地 | グループの親リンク自体が現在地 | summary に `:has(> a[aria-current="page"])` が一致 | summary に地色が付く。中の現在リンク自身は背景が透明になる |
| 外部リンク項目 | メニューセクション内の外部リンク | 通常のリンクとして一覧に出る | サイドバーには並ぶが、ページャーの前後計算からは飛ばされる |

### 7.3 ページャー

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| ページャーなし | DocNav が無い、または前後どちらも無い | `.doc-pager` 自体が出ない | 何も表示されない |
| 前のみ | 前のページだけがある | `.doc-pager-link.doc-pager-prev` | 2列 grid の1列目に置かれる |
| 次のみ | 次のページだけがある | `.doc-pager-link.doc-pager-next` | 2列 grid の2列目に置かれ、左列が空く。右寄せ。640px 以下では1列の自動配置に戻る |
| 前＋次 | 両方ある | prev、next の順 | 左右に分かれる |
| 前後の決まり方 | 階層ではルートからの深さ優先の並び、メニューでは「親（リンクがある場合）＋子」の並び | — | 外部リンクと、現在ページを指す重複項目は飛ばされる |

## 8. 検索

### 8.1 検索ページ（サーバー検索）

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| クエリ空 | 検索語が空 | `.empty` の案内文のみ | 件数・結果・ページネーションは出ない |
| ヒットあり | 検索語があり、1件以上一致 | `.result-count`（`data-total` 属性付き）、`.search-hits`、`.search-hit` | 件数見出しは `--muted`。各結果は上下 padding 16px＋下罫 |
| ヒット内の強調 | タイトルや抜粋に一致箇所がある | `mark` | `--mark` 地 |
| ヒット内の meta | 結果の種別が固定ページでない場合だけ出る | `.meta`、カテゴリは span の `.badge` | カテゴリ、日付、著者（著者名があり設定が有効な場合）の順 |
| 0件 | 検索語があり、一致が0件 | `.result-count`（0件）と `.empty` | 「一致するページは見つかりませんでした」と別の言葉を試す案内のみ。ページネーションは出ない |
| ページ送り | 結果が2ページ以上（1ページ10件） | `.pagination` | 一覧と同じ規則 |
| 取得中 | ライブ検索の応答待ち | 結果領域に `.search-results-loading`（JS状態、非公開） | opacity 0.55 |

### 8.2 検索ページ（静的エクスポート）

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| 初期状態 | 静的エクスポートの検索ページを開いた直後（URL に検索語なし） | フォームに `data-static-search`（属性）。入力欄は空で描かれる | 結果領域は `.empty` の案内文だけ |
| URL に検索語あり | `?q=` 付きで開く | JavaScript が入力欄へ検索語を補い、自動で検索する | 下記の検索中・結果の状態へ進む |
| JavaScript なし | 同上 | `noscript` 内の `.empty` が追加で出る | 「JavaScript が必要です」の案内が出る |
| 検索中 | 検索インデックスの読み込み中 | 結果領域に `.search-results-loading`（JS状態、非公開） | opacity 0.55 |
| ヒットあり | JavaScript が検索インデックスを絞り込み、1件以上一致 | `.result-count`（`data-total` 属性は付かない）、`.search-hits`、`.search-hit`、`.card-title`、`.snippet` | サーバー検索と同じ基本スタイル。結果のタイトルは、一致した見出しがあれば「タイトル › 見出し」の形になり、一致語は `mark` で強調される。ただし snippet は最大1つ、meta は固定ページ以外でカテゴリと日付だけ（著者は出ない）、ページネーションは出ない |
| 0件 | 一致が0件 | `.result-count`（0件）と `.empty` | 「一致するページは見つかりませんでした」と別の言葉を試す案内のみ |
| 読み込み失敗 | 検索インデックスを取得できない | `.empty` | 「検索の準備ができませんでした」の案内になる |

### 8.3 検索モーダル

`.search-modal` は §5 の公開クラス表に載っていない共通部品である。テーマで変更する対象ではなく、状態の把握用に列挙する。

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| 閉 | 既定。全ページに常駐 | `<dialog class="search-modal">`（open なし） | 表示されない |
| 開 | Cmd+K / Ctrl+K、またはヘッダーのショートカット操作（JavaScript） | `dialog[open]` | 幅 `min(640px, 100vw - 32px)`、上から10vh、背景は blur。ページ側スクロールが止まる |
| 未入力 | 開いた直後、または検索語を消した | 状態文は `data-msg-idle` の文言 | 結果リストは空 |
| 検索中 | 検索語があり応答待ち | `.search-modal.is-loading`（JS状態） | 結果リストが opacity 0.55 |
| 結果あり | 1件以上一致 | `.search-modal-result`（JS生成、非公開）が最大8件＋「すべての結果を見る」 | 状態文は件数表示になる。先頭が初期選択される |
| 選択中 | キーボードまたはポインタで結果を選んでいる | `[aria-selected="true"]` | `--accent-soft` 地、タイトルが `--accent` |
| 0件 | 一致なし | 状態文は `data-msg-none` の文言 | 結果リストは空 |
| エラー | 取得に失敗 | 状態文は `data-msg-error` の文言 | 結果リストは空 |
| 狭い画面 | 640px 以下 | 同上 | 全画面化し、フッターが消える。Esc 案内の代わりに × アイコンが出る |
| JavaScript なし | JavaScript が無い、または dialog が使えない | モーダルは開かれない | ヘッダーの検索フォーム送信（検索ページ）が使われる |

## 9. 一覧とページネーション

### 9.1 一覧の状態

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| 記事0件（全体） | 公開記事が無い | `.empty` のみ | カードグリッドもページネーションも出ない |
| フィルタで0件 | 年またはカテゴリで絞り込み、一致が0件 | `.empty`（文言が全体0件とは違い、全記事へのリンクを含む） | 同上 |
| カテゴリ0件のページ | カテゴリに記事が無い | `.empty` のみ | 同上。カテゴリ説明がある場合は `.lead` が先に出る |
| カテゴリ説明あり | カテゴリに説明文がある | `.lead` | `--muted`、上余白 `-8px` |
| カテゴリ説明なし | 説明文が空 | `.lead` 自体が出ない | 見出しの次が一覧または `.empty` |
| 年フィルタあり | アーカイブ年が1件以上ある | `select.year-filter-select`、`.archive-years`（いずれも §5 表は未掲載、noscript 用） | セレクトは罫＋ `--radius`。noscript では年リンクがピル状に並ぶ |
| カテゴリフィルタあり | カテゴリが1件以上ある | `.category-filter-pills`（非公開）、各 `.category-filter-pill`（非公開） | ピル型。現在地は `.is-current` と `aria-current="page"` で `--accent-soft` 地 |
| フィルタなし | 年もカテゴリも無い | フィルタ UI 自体が出ない | 見出しの次が一覧になる |

### 9.2 ページネーションの状態

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| ページネーションなし | 総ページ数が1以下 | `<nav class="pagination">` 自体が出ない | 無効状態のボタンも出ない |
| 先頭ページ | 2ページ以上で現在が1ページ目 | 前へは `<span class="disabled page-prev">`、次へはリンク | 前へは `--muted`、opacity 0.5 |
| 中間ページ | 前後どちらにもページがある | 前へ・次へともリンク | 通常の罫＋ padding |
| 末尾ページ | 現在が最終ページ | 次へは `<span class="disabled page-next">` | 次へは `--muted`、opacity 0.5 |
| 現在の番号 | 常時（2ページ以上のとき） | `<span class="page-number" aria-current="page">` | `--accent` 地＋ `--accent-fg` 文字。リンクではない |
| 省略あり | 先頭・末尾・現在±2から離れた間がある | `.page-ellipsis`（非公開） | `…` が `--muted` で出る。1ページだけ離れる場合は省略されず、その番号が出る |
| 状態表示 | 常時（2ページ以上のとき） | `.page-status` | 「現在 / 総数」が末尾に出る |
| 狭い画面 | 640px 以下 | 同上 | 番号と省略記号が `display: none !important` で消え、前へ・状態・次への1行になる |

## 10. ギャラリー

ギャラリーは、本文中の `:::gallery` 記法と、フロントの gallery 節の2経路で出る。並べ方の状態は共通である。

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| 画像0件（本文ギャラリー） | ブロック内の画像が無い、またはタグの画像が0件 | `<figure class="photo-gallery">` 自体が出ない | 何も表示されない |
| 画像0件（フロント節） | タグの画像が0件 | 節自体が出ない | 見出しも「すべて見る」も出ない |
| justified | 並べ方未指定、または `justified` | `.photo-gallery.gallery-layout-justified` | flex の行揃え。行高は画面幅で 170px / 210px / 240px |
| justified・計算前 | JavaScript がまだ並べていない | `.is-justified` は付かない | CSS だけの予備表示。詰め物（`::after`）で最終行が左寄せになる |
| justified・計算後 | JavaScript が並べ終えた | `.is-justified`（JS状態、非公開） | 詰め物が消え、各項目は固定幅になる |
| masonry | 並べ方 `masonry` | `.gallery-layout-masonry` と `.masonry-grid` の両方 | CSS Columns で1列→2列→3列 |
| cards | 並べ方 `cards` | `.gallery-layout-cards` | 額縁カード。画像は contain、キャプションは下に中央寄せ |
| キャプションあり | 画像にキャプションがある | `.gallery-item` 内の `figcaption` | justified では hover / focus のときだけ下端に重なる。他の並べ方では下に常時表示 |
| キャプションなし | キャプションが空 | `figcaption` 自体が出ない | justified の重なりも出ない |
| 続きあり | タグギャラリーで、未指定の上限を超える枚数がある | 直後に `.gallery-more`、`.gallery-count`、`.gallery-more-button`（いずれも §5 のセレクタ表には未掲載） | 総枚数のピルと「もっと見る」ボタンが出る |
| 続き・未表示分 | 静的書き出し等で続きが DOM 内にある | 項目に `hidden` 属性 | `display: none !important` で隠れる |
| 続き・読み込み中 | 「もっと見る」操作中 | ボタンが `disabled` | cursor は progress、opacity 0.6 |
| 年絞り込みあり | `year_filter="true"` で、年タグのある写真がある | 直前に `.gallery-year-filter`、`.gallery-year-pill`（§5 表は未掲載） | ピルが並ぶ。初期選択は「すべて」 |
| 年絞り込み・選択中 | 年を選んだ | `.gallery-year-pill.is-active`、`aria-pressed="true"` | `--accent-soft` 地＋ `--accent` 文字 |
| 年絞り込み・読み込み中 | 絞り込みの取得中 | `.photo-gallery[aria-busy="true"]` | opacity 0.55 |
| 拡大表示 | ギャラリー項目などを操作 | `.cms-lightbox`（変更対象外） | 全画面の拡大表示。テーマ側では扱わない |

## 11. その他のページ状態

| 状態 | 出る条件 | 付くクラス・属性 | 基本 CSS の振る舞い |
|---|---|---|---|
| 404 | 存在しない URL | `main` 内に `.not-found` の節だけ | `.not-found` は中央寄せ、上下 padding 48px。見出しは `.page-title`。パンくずは出ない。ヘッダー・フッター・モーダルは通常と同じ |
| カテゴリ0件（ヘッダー） | サイトにカテゴリが無く、メニューも無い | `.category-nav` 自体が出ない | ヘッダーは題字と検索だけになる |
| カテゴリはあるが現在地なし | 表示中ページがどのカテゴリにも一致しない | `aria-current` は付かない | すべてのカテゴリリンクが通常色になる |
| 英語ページ | `lang="en"` のページ | `<html lang="en">` | 基本 CSS に `[lang]` や `:lang` のセレクタはなく、CSS の振る舞い自体は言語で分岐しない。変わるのは HTML 側である（次項） |
| テーマプレビュー | テーマの「プレビュー」で開いた公開ページ（カードの縮小表示では省略） | `.theme-preview-*`、`data-preview-close` | 上部のバーに「トップ」と「閉じる」、公開記事があれば「記事」が出る。バーのスタイルは `theme_preview.css` が持つ（テーマ開発仕様書 §5 の「上書きしないもの」） |

### 英語ページで変わるもの（HTML 側）

CSS ではなく、テンプレートとサーバー側で変わる点である。

- 文言が英語になる（Search、Home、Latest Articles、目次、関連記事など）。
- URL に `/en` の接頭辞が付く。
- 日付書式が「Jan 2, 2006」形式になる（日本語は「2006年1月2日」形式）。
- `og:locale` が `en_US` になる。サイト名が英語名の設定に切り替わる場合がある。
- 言語スイッチャーが出るのは翻訳データがある場合だけであり、状態は「現在言語／切替可能／切替不可」の3つである（「1. ヘッダーとナビゲーション」の表を参照）。

## 12. 裏取りの範囲

- この文書の状態は、テンプレートの分岐、基本 CSS の規則、サーバー側の条件分岐、公開 JavaScript の状態遷移のいずれかで裏取りしている。未確認のまま推測で書いた項目はない。
- 裏取りの根拠が CSS の規則だけにあり現行テンプレートで出力されないもの（`.front-card-index`）は、その旨を本文中に明記した。
- JavaScript が作る状態（モバイルメニュー、検索モーダル、静的検索の結果、justified ギャラリーの計算後など）は、サーバーが描く HTML の状態とは区別して「JS状態」「JS生成」と明記した。
