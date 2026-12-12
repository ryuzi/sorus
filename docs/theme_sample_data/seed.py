#!/usr/bin/env python3
"""テーマ開発用サンプルデータの投入スクリプト（ローカル開発環境専用）。

使い方: make dev で localhost:8080 を起動した状態で
    python3 docs/theme_sample_data/seed.py

メディアと記事・固定ページは管理画面の API 経由で作り、カテゴリ・親子関係・
公開日・トップページ設定は、一括で同じ状態を再現するために開発用 DB (local_dev.db)
へ直接書く（これらは管理画面からも設定できる）。冪等ではない。
"""
import http.cookiejar
import json
import mimetypes
import os
import re
import sqlite3
import sys
import urllib.request
import uuid

BASE = os.environ.get("SORUS_BASE", "http://localhost:8080")
ADMIN_USER = os.environ.get("SORUS_ADMIN_USER", "admin")
ADMIN_PASS = os.environ.get("SORUS_ADMIN_PASS", "dev-admin-pass")
HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, "..", ".."))
DB_PATH = os.path.join(REPO, "local_dev.db")

cj = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(cj))


def fetch(path, data=None, files=None):
    url = BASE + path
    if files is not None:
        boundary = "----seed" + uuid.uuid4().hex
        body = b""
        for name, value in (data or {}).items():
            body += f"--{boundary}\r\nContent-Disposition: form-data; name=\"{name}\"\r\n\r\n{value}\r\n".encode()
        for name, (filename, content) in files.items():
            ctype = mimetypes.guess_type(filename)[0] or "application/octet-stream"
            body += f"--{boundary}\r\nContent-Disposition: form-data; name=\"{name}\"; filename=\"{filename}\"\r\nContent-Type: {ctype}\r\n\r\n".encode() + content + b"\r\n"
        body += f"--{boundary}--\r\n".encode()
        req = urllib.request.Request(url, data=body, headers={"Content-Type": f"multipart/form-data; boundary={boundary}"})
    elif data is not None:
        boundary = "----seed" + uuid.uuid4().hex
        body = b""
        for name, value in data.items():
            body += f"--{boundary}\r\nContent-Disposition: form-data; name=\"{name}\"\r\n\r\n{value}\r\n".encode()
        body += f"--{boundary}--\r\n".encode()
        req = urllib.request.Request(url, data=body, headers={"Content-Type": f"multipart/form-data; boundary={boundary}"})
    else:
        req = urllib.request.Request(url)
    with opener.open(req) as resp:
        return resp.status, resp.read().decode("utf-8", "replace")


def csrf_from(html):
    m = re.search(r'name="_csrf" value="([^"]*)"', html)
    if not m:
        raise RuntimeError("CSRF token not found")
    return m.group(1)


def login():
    _, html = fetch("/admin/login")
    token = csrf_from(html)
    status, _ = fetch("/admin/login", data={"_csrf": token, "username": ADMIN_USER, "password": ADMIN_PASS})
    print(f"login: {status}")


def upload(filename):
    path = os.path.join(HERE, "media", filename)
    with open(path, "rb") as f:
        content = f.read()
    _, html = fetch("/admin/settings/theme")
    token = csrf_from(html)
    status, body = fetch("/admin/media/upload", data={"_csrf": token}, files={"file": (filename, content)})
    url = json.loads(body)["url"]
    print(f"upload {filename}: {status} -> {url}")
    return url


def create_article(token, *, title, slug, category_id, excerpt, image_url, body, kind="post", lang="ja"):
    data = {
        "_csrf": token, "title": title, "slug": slug, "category_id": str(category_id or ""),
        "excerpt": excerpt, "featured_image_url": image_url or "", "content_markdown": body,
        "action": "publish", "kind": kind, "lang": lang,
    }
    status, _ = fetch("/admin/articles/new", data=data)
    print(f"article {slug} ({kind}/{lang}): {status}")


BODIES = {
    "breakfast": """今朝は焼き鮭とご飯、豆腐とねぎの味噌汁。台所の窓から入る光が、テーブルの端だけ明るくしていた。

## 今日の献立

- 焼き鮭
- ご飯
- 豆腐とねぎの味噌汁
- 漬物と梅干し

食べ終わってから、お茶を淹れるまでの間に洗い物を済ませる。順番を決めておくと、朝が少しだけ楽になる。
""",
    "station": """雨の日の駅前は、傘の色だけが少し明るい。改札を出てから家までの十分間、濡れた路面に駅前の明かりがにじんでいました。

## 帰り道のメモ

駅前の自転車置き場は、雨の日ほど整然としている。みんな急いでいるのに、不思議とぶつからない。

> 濡れることを諦めると、雨の日は少し静かに見える。

明日も雨なら、少し遠回りして川沿いを歩いてみようと思います。
""",
    "desk": """机の上が片付かないのは、置き場所が決まっていない物が多いからだ、という当たり前の結論に至りました。

## 物の行き先を決める

| 物 | 行き先 |
|---|---|
| 読みかけの本 | 本棚の左端 |
| ケーブル類 | 引き出しの仕切り箱 |
| 書類 | 未処理トレイ |

## 作業ログ

机の写真を撮ってから片付けると、before / after が残って面白い。

```
$ ls ~/desk
cables/  books/  papers/  misc/
```

`misc` フォルダが増えたら負け、というルールにしています。
""",
    "dog": """散歩の速度は、だいたい時速3キロくらいだと思います。自転車では通り過ぎてしまう角の花壇も、歩くと毎回違う花が咲いていることに気づきます。

犬は信号の手前で必ず止まって、左と右を順番に見る。誰に教わったわけでもないのに、車が来る方向をちゃんと分かっているようです。

帰り道、商店街の八百屋で声をかけられて、試食のみかんをもらいました。歩く速度でしか起きないことが、毎日少しずつ積み重なっています。
""",
    "memo": """牛乳、卵、納豆、洗剤。今週の予定は水曜に歯医者、金曜に荷物の受け取り。

以上、短いメモです。
""",
    "books": """図書館で借りた三冊の感想をまとめておきます。

## 一冊目

静かな文章で、読み終わるのが惜しい本でした。

> 本は、読む人の速度に合わせてくれる唯一のメディアだと思う。

> [!NOTE]
> 返却期限は来週の火曜日です。

## 二冊目

途中の章が少し冗長でしたが、最後のまとめは見事でした。
""",
    "format": """書式の見本です。テーマの確認に使います。

## 大見出し（h2）

本文の段落です。**太字**と*斜体*と[リンク](#)と`インラインコード`を含みます。

### 中見出し（h3）

- 箇条書きの項目1
- 箇条書きの項目2
  - 入れ子の項目

#### 小見出し（h4）

1. 番号リスト1
2. 番号リスト2

| 列A | 列B |
|---|---|
| セル1 | セル2 |
| セル3 | セル4 |

```
コードブロックです。
複数行あります。
```

> 引用文です。引用文です。引用文です。

> [!NOTE]
> メモのコールアウトです。

> [!TIP]
> ヒントのコールアウトです。

> [!IMPORTANT]
> 重要のコールアウトです。

> [!WARNING]
> 警告のコールアウトです。

> [!CAUTION]
> 注意のコールアウトです。

---

区切りの後の段落です。
""",
    "english": """A walk in the rain has its own pace. The street was quiet, and the only sound was the dog's nails on the wet pavement.

## Notes

We took the long way home, past the station and the small park. Everything looked washed and new.

> Rain makes the familiar street feel like a different town.
""",
    "hero": """色と形の習作を静かに並べる場所です。テーマはモノクロに徹し、色は作品そのものに担わせます。
""",
    "guide_child": """このページはドキュメント表示の確認用です。

## 手順

1. まず準備をします。
2. 次に実行します。
3. 結果を確認します。

## 補足

サイドバーの現在地表示と、前後のページへのページャーを確認してください。
""",
}


def main():
    if not os.path.exists(DB_PATH):
        print(f"DB not found: {DB_PATH} (make dev を先に起動してください)", file=sys.stderr)
        sys.exit(1)
    login()
    media = {name: upload(f"{name}.webp") for name in ("breakfast", "station-rain", "desk", "dog-walk")}

    db = sqlite3.connect(DB_PATH)
    cats = {}
    for name, slug in (("日常", "nichijou"), ("作品", "works"), ("空カテゴリ", "empty-cat")):
        row = db.execute("SELECT id FROM categories WHERE slug=?", (slug,)).fetchone()
        if row:
            cats[slug] = row[0]
        else:
            cur = db.execute("INSERT INTO categories (name, slug) VALUES (?, ?)", (name, slug))
            cats[slug] = cur.lastrowid
    db.commit()
    print("categories:", cats)

    _, html = fetch("/admin/articles/new")
    token = csrf_from(html)
    n = cats["nichijou"]
    w = cats["works"]
    create_article(token, title="朝食の記録", slug="real-breakfast", category_id=n,
                   excerpt="今朝の食卓と、光の入り方についての短い記録。", image_url=media["breakfast"], body=BODIES["breakfast"])
    create_article(token, title="雨の駅前", slug="real-station", category_id=n,
                   excerpt="雨の日の駅前は、傘の色だけが少し明るい。", image_url=media["station-rain"], body=BODIES["station"])
    create_article(token, title="机の上が片付かない理由を考える", slug="real-desk", category_id=n,
                   excerpt="置き場所が決まっていない物が多い、という当たり前の結論。", image_url=media["desk"], body=BODIES["desk"])
    create_article(token, title="散歩の途中で考えたこと：犬と歩く速度でしか見えない景色についての長い長いメモ", slug="real-dog", category_id=n,
                   excerpt="歩く速度でしか起きないことが、毎日少しずつ積み重なっています。", image_url=media["dog-walk"], body=BODIES["dog"])
    create_article(token, title="買い物メモと今週の予定", slug="real-memo", category_id=n,
                   excerpt="写真なし、文章だけの記事。", image_url=None, body=BODIES["memo"])
    create_article(token, title="図書館で借りた本の感想（写真なし）", slug="real-books", category_id=n,
                   excerpt="借りた三冊の感想。写真はありません。", image_url=None, body=BODIES["books"])
    create_article(token, title="書式の見本", slug="format-sample", category_id=w,
                   excerpt="見出し・リスト・表・コード・コールアウトの体裁確認用。", image_url=media["station-rain"], body=BODIES["format"])
    create_article(token, title="A Walk in the Rain", slug="en-sample", category_id=n,
                   excerpt="An English article for language-state checks.", image_url=media["dog-walk"], body=BODIES["english"], lang="en")

    create_article(token, title="Works — 色と形の習作", slug="works-hero", category_id=None,
                   excerpt="", image_url=media["dog-walk"], body=BODIES["hero"], kind="page")
    create_article(token, title="ガイド", slug="guide", category_id=None,
                   excerpt="", image_url=None, body="ドキュメント表示の確認用ページです。", kind="page")
    for slug, title in (("guide-start", "はじめに"), ("guide-settings", "設定"), ("guide-api", "API")):
        create_article(token, title=title, slug=slug, category_id=None,
                       excerpt="", image_url=None, body=BODIES["guide_child"], kind="page")
    create_article(token, title="このサイトについて", slug="about", category_id=None,
                   excerpt="", image_url=None, body="子を持たない通常の固定ページです。", kind="page")

    guide_id = db.execute("SELECT id FROM articles WHERE slug='guide'").fetchone()[0]
    for i, slug in enumerate(("guide-start", "guide-settings", "guide-api"), start=1):
        db.execute("UPDATE articles SET parent_id=?, sort_order=? WHERE slug=?", (guide_id, i, slug))
    # 並び順は作成順に任せず、写真のある記事が一覧の先頭に来るよう公開日を固定する。
    for slug, day in (("real-dog", "2026-12-11"), ("real-breakfast", "2026-12-10"),
                      ("real-station", "2026-12-09"), ("real-desk", "2026-12-08"),
                      ("real-memo", "2026-12-07"), ("real-books", "2026-12-06"),
                      ("en-sample", "2026-12-05"), ("format-sample", "2026-12-04")):
        db.execute("UPDATE articles SET published_at=? WHERE slug=?",
                   (day + " 08:00:00.000000000+00:00", slug))
    sections = [
        {"type": "hero", "link_url": "/articles", "link_label": "作品を見る",
         "secondary_url": "/guide", "secondary_label": "ガイドを読む"},
        {"type": "article_list", "title": "新着記事"},
    ]
    db.execute("INSERT OR REPLACE INTO settings (key, value) VALUES ('front_page', 'works-hero')")
    db.execute("INSERT OR REPLACE INTO settings (key, value) VALUES ('front_sections', ?)", (json.dumps(sections, ensure_ascii=False),))
    db.commit()
    db.close()
    print("front page settings written. Done.")


if __name__ == "__main__":
    main()
