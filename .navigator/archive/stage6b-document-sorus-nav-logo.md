# Stage 6B Plan: document.sorus Minimal Header Nav & Hero Logo

## Goal
Align `/mnt/d/Projects/document.sorus` with Stage 6A's unified collapsible sidebar (`front_sidebar: true`) by removing redundant chapter links from the global header menu and showcasing `sorus-logo.svg` in the top page hero.

## Scope (`/mnt/d/Projects/document.sorus` only)
1. **Minimal header menu (`site_menu`)**
   - `content/tools/build_manifest.py`: Keep only `[{"label": "GitHub", "type": "url", "url": GITHUB_URL}]` in `menu` (since all 4 documentation chapters and their child pages are now accessible via the unified collapsible sidebar on both `/` and subpages).
   - Regenerate `content/manifest.json` using `python3 content/tools/build_manifest.py`.
   - Update `content/tools/test_push_to_sorus.py` (and `test_check_content.py` if needed) to reflect the 1-item minimal header menu (`GitHub`).
2. **Hero logo (`sorus-logo.svg`)**
   - Copy `/mnt/d/Projects/sorus/docs/images/sorus-logo.svg` to `/mnt/d/Projects/document.sorus/assets/sorus-logo.svg`.
   - `theme.css`: Define `--document-sorus-hero-logo: url("assets/sorus-logo.svg");` and render it centered above `.front-hero--centered .article-title` via `.front-hero--centered .article-title::before` (`width: min(320px, 100%)`, `aspect-ratio: 600 / 250`, `border-radius: var(--radius-lg)`, subtle `box-shadow` / dark-mode border).
   - Keep `theme.css` strictly compliant with `sorus` theme CSS rules (no `@import`, no `@layer`, no external URLs, no bare element selectors, no `color-scheme` property).
3. **Verification**
   - `python3 /mnt/d/Projects/document.sorus/content/tools/check_content.py`
   - `python3 -m unittest discover -s /mnt/d/Projects/document.sorus/content/tools -v`
   - `theme.json` + `theme.css` + `assets/` pass `sorus` theme validation (`ValidateThemeDir`).
