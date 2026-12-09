# SORUS Docs (`../document.sorus`) の v0.7.0〜v0.9.1 追従更新

## 対象ファイル（`/mnt/d/Projects/document.sorus/content/`）
- `01b-writing/writing.md`
- `01b-writing/publish-schedule.md`
- `01b-writing/gallery.md`
- `01d-management/users-team.md`
- `01d-management/roles-workflow.md`
- `01d-management/admin-screen.md`
- `02-themes/theme-json.md`
- `03-operations/public-only-sync.md`
- （必要に応じ `04-reference/roles-permissions.md`, `04-reference/urls.md`, `manifest.json`）

## 方針
- `sorus` v0.7.0〜v0.9.1 で追加・刷新された機能・UI・用語を、非エンジニアの初心者が直感的に迷わず読めるやさしい日本語で `../document.sorus/content/` に反映する。
- `cd /mnt/d/Projects/document.sorus && python3 content/tools/check_content.py && python3 -m unittest discover -s content/tools -v` が全件通過すること。
