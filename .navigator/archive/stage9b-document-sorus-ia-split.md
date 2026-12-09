# Stage 9B Plan: `../document.sorus` IA Restructuring & Empty Header Menu

## Goal
Eliminate the lone `GitHub` header link (`site_menu: []`) and split the oversized 31-page `guide` (`はじめる・使う`) section into 4 scannable, phase-based chapters (6–10 pages each), preserving every existing `/<slug>` URL and keeping all 327+ internal links intact.

## Scope (`/mnt/d/Projects/document.sorus` only)
1. **Empty `site_menu` (`content/tools/build_manifest.py`, `content/manifest.json`)**:
   - Set `menu = []` in `build_manifest.py` so the 2nd-row `.category-nav` bar is omitted (navigation lives cleanly in the unified left sidebar and footer).
2. **Split `01-guide` (31 child pages) into 4 phase-based sections (`content/tools/common.py`, `content/`)**:
   - Keep existing `slug` values (`guide-*`) on all child pages so zero existing URLs or internal links break.
   - `guide` (`01-guide`, `order: 1`, title `"はじめる"`): keep `01-guide/index.md` + 7 onboarding pages (`guide-overview`, `guide-quickstart`, `guide-install`, `guide-security-warnings`, `guide-first-launch`, `guide-launch-and-exit`, `guide-update-uninstall`).
   - `writing` (`01b-writing`, `order: 2`, title `"記事を書く・AI"`): create `01b-writing/index.md` (`slug: writing`) + move 6 pages (`writing.md`, `images-media.md`, `gallery.md`, `ai-assistant.md`, `translation.md`, `publish-schedule.md`) and update their `section: writing` + `order: 1..6`.
   - `publishing` (`01c-publishing`, `order: 3`, title `"公開する"`): create `01c-publishing/index.md` (`slug: publishing`) + move 8 pages (`publish-overview.md`, `publish-rental-server.md`, `publish-cloudflare-workers.md`, `publish-cloudflare-pages.md`, `publish-github-pages.md`, `publish-s3-folder.md`, `publish-cdn-analytics.md`, `publish-faq.md`) and update their `section: publishing` + `order: 1..8`.
   - `management` (`01d-management`, `order: 4`, title `"サイト管理・移行"`): create `01d-management/index.md` (`slug: management`) + move 10 pages (`admin-screen.md`, `login-password.md`, `roles-workflow.md`, `site-settings.md`, `appearance.md`, `users-team.md`, `backup-restore.md`, `multi-site.md`, `wordpress-migration.md`, `troubleshooting.md`) and update their `section: management` + `order: 1..10`.
   - Keep `themes` (`02-themes`, `order: 5`), `ops` (`03-operations`, `order: 6`), `ref` (`04-reference`, `order: 7`).
   - Update `01-guide/index.md` and `content/index.md` descriptions/cards if needed (e.g. `FRONT_CARDS = ["guide", "writing", "publishing", "management", "themes", "ops"]` or keeping 4 clean cards `["guide", "publishing", "themes", "ops"]` — max 6).
3. **Regenerate & Test (`content/tools/`)**:
   - Run `python3 content/tools/build_manifest.py` to regenerate `content/manifest.json`.
   - Update `content/tools/test_push_to_sorus.py` (for `menu == []` and updated section counts).
   - Verify `python3 content/tools/check_content.py` (0 broken links) and `python3 -m unittest discover -s content/tools -v` pass.
