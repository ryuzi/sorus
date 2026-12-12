#!/usr/bin/env python3
"""settings.theme に残った旧テーマ ID を、今の標準テーマ ID に一度だけ置き換える使い捨てのスクリプト。

標準テーマは blog・site・docs・magazine・portfolio・shop の6種になり、SORUS 本体は旧テーマ ID を読み替えない
（カタログに無い ID は既定の blog として表示する）。以前の版で旧テーマを選んでいた DB は、このスクリプトを一度だけ
実行して新しい ID にする。

    minimal・modern  -> blog
    mono・tech       -> docs
    editorial・news  -> magazine
    portal           -> site

使い方（SORUS を終了してから実行する。Python 3 の標準ライブラリだけで動く）:

    python3 scripts/migrate_legacy_themes.py --dry-run <DB またはデータのフォルダ> ...
    python3 scripts/migrate_legacy_themes.py <DB またはデータのフォルダ> ...

フォルダを渡すと、その中の database.db と、2つ目からのサイトの sites/*/database.db を対象にする。
変えるのは settings の key = 'theme' の1行だけで、旧テーマ ID のときだけ書き換える。何度実行しても結果は同じ
（2回目からは「変更なし」）。--dry-run は書き換えずに、変わる内容だけを表示する。PC の DB と公開サーバーの DB の
両方で実行する。
"""

from __future__ import annotations

import argparse
import sqlite3
import sys
from dataclasses import dataclass
from pathlib import Path

# LEGACY_THEMES は旧テーマ ID と、置き換える今の標準テーマ ID。
LEGACY_THEMES: dict[str, str] = {
    "minimal": "blog",
    "modern": "blog",
    "mono": "docs",
    "tech": "docs",
    "editorial": "magazine",
    "news": "magazine",
    "portal": "site",
}

# DATABASE_NAME はサイトのフォルダの中の DB のファイル名（internal/desktop の SitePathsIn と同じ）。
DATABASE_NAME = "database.db"

# BUSY_TIMEOUT_SECONDS は、ほかの接続が DB をロックしているときに待つ秒数。
BUSY_TIMEOUT_SECONDS = 10.0


class MigrationError(Exception):
    """利用者に理由をそのまま伝える失敗（DB が無い・SORUS の DB ではない など）。"""


@dataclass(frozen=True)
class Result:
    """1つの DB の結果。old は今の値（theme の行が無ければ None）、new は置き換えた（置き換える）値。"""

    path: Path
    old: str | None
    new: str | None

    @property
    def changed(self) -> bool:
        return self.new is not None


def find_databases(target: Path) -> list[Path]:
    """target が DB のファイルならそれを、フォルダならその中のサイトの DB（database.db と sites/*/database.db）を返す。"""
    if target.is_file():
        return [target]
    if not target.is_dir():
        raise MigrationError(f"{target}: ファイルもフォルダも見つかりません")
    found = [target / DATABASE_NAME] if (target / DATABASE_NAME).is_file() else []
    found += sorted(p for p in (target / "sites").glob(f"*/{DATABASE_NAME}") if p.is_file())
    if not found:
        raise MigrationError(f"{target}: このフォルダに SORUS のデータベース（{DATABASE_NAME}）が見つかりません")
    return found


def migrate_database(path: Path, dry_run: bool = False) -> Result:
    """path の DB の settings.theme が旧テーマ ID なら、今の標準テーマ ID に置き換える。dry_run なら書き換えない。

    DB は既存のファイルだけを開き（無いファイルを新しく作らない）、dry_run では読み取り専用で開く。
    読み取りと書き換えは1つのトランザクションで行い、値が旧テーマ ID のままのときだけ書き換える。
    """
    if not path.is_file():
        raise MigrationError(f"{path}: データベースが見つかりません")
    mode = "ro" if dry_run else "rw"
    try:
        conn = sqlite3.connect(f"{path.resolve().as_uri()}?mode={mode}", uri=True,
                               timeout=BUSY_TIMEOUT_SECONDS, isolation_level=None)
    except sqlite3.Error as e:
        raise MigrationError(f"{path}: データベースを開けません（{e}）") from e
    try:
        try:
            # 書き込みのロックを先に取り、読んだ値と書き換える値の間にほかの接続が割り込まないようにする。
            conn.execute("BEGIN" if dry_run else "BEGIN IMMEDIATE")
            if conn.execute("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'settings'").fetchone() is None:
                raise MigrationError(f"{path}: SORUS のデータベースではありません（settings の表がありません）")
            row = conn.execute("SELECT value FROM settings WHERE key = 'theme'").fetchone()
            old = None if row is None else row[0]
            new = LEGACY_THEMES.get(old) if old is not None else None
            if new is not None and not dry_run:
                conn.execute(
                    "UPDATE settings SET value = ?, updated_at = CURRENT_TIMESTAMP WHERE key = 'theme' AND value = ?",
                    (new, old))
            conn.execute("COMMIT")
        except BaseException:
            if conn.in_transaction:
                conn.execute("ROLLBACK")
            raise
    except sqlite3.Error as e:
        raise MigrationError(f"{path}: 変換できませんでした（{e}）") from e
    finally:
        conn.close()
    return Result(path=path, old=old, new=new)


def describe(result: Result, dry_run: bool) -> str:
    """result を1行の報告にする。"""
    if result.changed:
        verb = "置き換えます（--dry-run のため書き換えていません）" if dry_run else "置き換えました"
        return f"{result.path}: テーマ {result.old} を {result.new} に{verb}"
    if result.old is None:
        return f"{result.path}: テーマの設定がありません（変更なし）"
    return f"{result.path}: テーマ {result.old} は今の ID です（変更なし）"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="settings.theme に残った旧テーマ ID（minimal・modern・mono・tech・editorial・news・portal）を、"
                    "今の標準テーマ ID に一度だけ置き換えます。SORUS を終了してから実行してください。")
    parser.add_argument("targets", nargs="+", metavar="PATH",
                        help="SORUS のデータベース（database.db）か、それを含むデータのフォルダ")
    parser.add_argument("--dry-run", action="store_true", help="書き換えずに、変わる内容だけを表示する")
    args = parser.parse_args(argv)

    failed = False
    for target in args.targets:
        try:
            paths = find_databases(Path(target))
        except MigrationError as e:
            print(e, file=sys.stderr)
            failed = True
            continue
        for path in paths:
            try:
                print(describe(migrate_database(path, args.dry_run), args.dry_run))
            except MigrationError as e:
                print(e, file=sys.stderr)
                failed = True
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
