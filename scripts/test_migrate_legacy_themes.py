"""scripts/migrate_legacy_themes.py のテスト。実行: python3 -m unittest scripts/test_migrate_legacy_themes.py"""

from __future__ import annotations

import contextlib
import importlib.util
import io
import sqlite3
import sys
import tempfile
import unittest
from pathlib import Path

_SPEC = importlib.util.spec_from_file_location(
    "migrate_legacy_themes", Path(__file__).resolve().parent / "migrate_legacy_themes.py")
mlt = importlib.util.module_from_spec(_SPEC)
sys.modules[_SPEC.name] = mlt
_SPEC.loader.exec_module(mlt)

# SCHEMA は SORUS の settings の表（internal/database/migration.go の schemaV5 と同じ形）。
SCHEMA = """
CREATE TABLE settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
"""

OLD_TIMESTAMP = "2020-01-01 00:00:00"


def make_db(path: Path, theme: str | None, extra: dict[str, str] | None = None) -> Path:
    """path に settings の表を持つ DB を作り、theme（None なら行を作らない）とほかの設定 extra を入れる。"""
    path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(path)
    try:
        conn.executescript(SCHEMA)
        rows = dict(extra or {})
        if theme is not None:
            rows["theme"] = theme
        conn.executemany("INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)",
                         [(k, v, OLD_TIMESTAMP) for k, v in rows.items()])
        conn.commit()
    finally:
        conn.close()
    return path


def read_settings(path: Path) -> dict[str, tuple[str, str]]:
    conn = sqlite3.connect(path)
    try:
        return {k: (v, u) for k, v, u in conn.execute("SELECT key, value, updated_at FROM settings")}
    finally:
        conn.close()


def run_main(*argv: str) -> tuple[int, str, str]:
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        code = mlt.main(list(argv))
    return code, out.getvalue(), err.getvalue()


class MigrateDatabaseTest(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self._tmp.name)

    def tearDown(self):
        self._tmp.cleanup()

    def test_maps_every_legacy_theme(self):
        want = {"minimal": "blog", "modern": "blog", "mono": "docs", "tech": "docs",
                "editorial": "magazine", "news": "magazine", "portal": "site"}
        self.assertEqual(mlt.LEGACY_THEMES, want)
        for old, new in want.items():
            with self.subTest(old=old):
                db = make_db(self.dir / old / "database.db", old, {"site_name": "研究室"})
                result = mlt.migrate_database(db)
                self.assertEqual((result.old, result.new, result.changed), (old, new, True))
                settings = read_settings(db)
                self.assertEqual(settings["theme"][0], new)
                self.assertNotEqual(settings["theme"][1], OLD_TIMESTAMP, "updated_at should be refreshed")
                # theme 以外の設定には触れない。
                self.assertEqual(settings["site_name"], ("研究室", OLD_TIMESTAMP))

    def test_is_idempotent(self):
        db = make_db(self.dir / "database.db", "tech")
        self.assertTrue(mlt.migrate_database(db).changed)
        after_first = read_settings(db)
        second = mlt.migrate_database(db)
        self.assertEqual((second.old, second.new, second.changed), ("docs", None, False))
        self.assertEqual(read_settings(db), after_first, "the second run must not write anything")

    def test_leaves_current_and_unknown_themes_alone(self):
        for theme in ["blog", "site", "docs", "magazine", "portfolio", "shop", "my-custom", "Minimal", " minimal"]:
            with self.subTest(theme=theme):
                db = make_db(self.dir / f"t{abs(hash(theme))}" / "database.db", theme)
                before = read_settings(db)
                result = mlt.migrate_database(db)
                self.assertFalse(result.changed)
                self.assertEqual(result.old, theme)
                self.assertEqual(read_settings(db), before)

    def test_missing_theme_row_is_not_created(self):
        db = make_db(self.dir / "database.db", None, {"site_name": "x"})
        result = mlt.migrate_database(db)
        self.assertEqual((result.old, result.new), (None, None))
        self.assertNotIn("theme", read_settings(db))

    def test_dry_run_does_not_write(self):
        db = make_db(self.dir / "database.db", "portal")
        before = read_settings(db)
        result = mlt.migrate_database(db, dry_run=True)
        self.assertEqual((result.old, result.new, result.changed), ("portal", "site", True))
        self.assertEqual(read_settings(db), before)

    def test_missing_file_is_an_error_and_not_created(self):
        missing = self.dir / "nope.db"
        with self.assertRaises(mlt.MigrationError):
            mlt.migrate_database(missing)
        self.assertFalse(missing.exists())

    def test_non_sorus_database_is_an_error(self):
        db = self.dir / "other.db"
        conn = sqlite3.connect(db)
        conn.execute("CREATE TABLE notes (body TEXT)")
        conn.commit()
        conn.close()
        with self.assertRaisesRegex(mlt.MigrationError, "settings"):
            mlt.migrate_database(db)

    def test_waits_for_and_does_not_override_a_concurrent_writer(self):
        db = make_db(self.dir / "database.db", "news")
        # ほかの接続が書き込み中（ロックを持つ）あいだは、待ちきれなければ失敗して何も書かない。
        holder = sqlite3.connect(db, isolation_level=None)
        holder.execute("BEGIN IMMEDIATE")
        original = mlt.BUSY_TIMEOUT_SECONDS
        mlt.BUSY_TIMEOUT_SECONDS = 0.1
        try:
            with self.assertRaises(mlt.MigrationError):
                mlt.migrate_database(db)
        finally:
            mlt.BUSY_TIMEOUT_SECONDS = original
            holder.execute("ROLLBACK")
            holder.close()
        self.assertEqual(read_settings(db)["theme"][0], "news")
        self.assertEqual(mlt.migrate_database(db).new, "magazine")


class FindDatabasesTest(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self._tmp.name)

    def tearDown(self):
        self._tmp.cleanup()

    def test_data_folder_includes_every_site(self):
        first = make_db(self.dir / "database.db", "minimal")
        second = make_db(self.dir / "sites" / "b" / "database.db", "blog")
        third = make_db(self.dir / "sites" / "a" / "database.db", "editorial")
        (self.dir / "sites" / "empty").mkdir()
        self.assertEqual(mlt.find_databases(self.dir), [first, third, second])

    def test_file_is_used_as_is(self):
        db = make_db(self.dir / "custom-name.db", "blog")
        self.assertEqual(mlt.find_databases(db), [db])

    def test_folder_without_database_is_an_error(self):
        with self.assertRaises(mlt.MigrationError):
            mlt.find_databases(self.dir)
        with self.assertRaises(mlt.MigrationError):
            mlt.find_databases(self.dir / "missing")


class MainTest(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self._tmp.name)

    def tearDown(self):
        self._tmp.cleanup()

    def test_dry_run_then_apply_then_rerun(self):
        first = make_db(self.dir / "database.db", "mono")
        second = make_db(self.dir / "sites" / "x" / "database.db", "shop")

        code, out, err = run_main("--dry-run", str(self.dir))
        self.assertEqual((code, err), (0, ""))
        self.assertIn(f"{first}: テーマ mono を docs に置き換えます（--dry-run のため書き換えていません）", out)
        self.assertIn(f"{second}: テーマ shop は今の ID です（変更なし）", out)
        self.assertEqual(read_settings(first)["theme"][0], "mono")

        code, out, err = run_main(str(self.dir))
        self.assertEqual((code, err), (0, ""))
        self.assertIn(f"{first}: テーマ mono を docs に置き換えました", out)
        self.assertEqual(read_settings(first)["theme"][0], "docs")
        self.assertEqual(read_settings(second)["theme"][0], "shop")

        code, out, _ = run_main(str(first))
        self.assertEqual(code, 0)
        self.assertIn(f"{first}: テーマ docs は今の ID です（変更なし）", out)

    def test_reports_failures_but_migrates_the_rest(self):
        good = make_db(self.dir / "good.db", "modern")
        code, out, err = run_main(str(self.dir / "missing.db"), str(good))
        self.assertEqual(code, 1)
        self.assertIn("missing.db", err)
        self.assertIn(f"{good}: テーマ modern を blog に置き換えました", out)
        self.assertEqual(read_settings(good)["theme"][0], "blog")

    def test_requires_a_path(self):
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as cm:
            mlt.main([])
        self.assertEqual(cm.exception.code, 2)


if __name__ == "__main__":
    unittest.main()
