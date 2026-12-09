# Stage 10B Plan: Calm Header Search Button & Logical Sidebar Chapter Order (`../document.sorus`)

## Goal
Replace the bright primary-blue `.search-form button` in the header with a calm, restrained secondary/surface button matching OSS doc headers, and pass `sort_order` for top-level section hub pages in `push_to_sorus.py` so the left sidebar displays chapters in logical reading order instead of alphabetical by slug.

## Scope (`/mnt/d/Projects/document.sorus` only)
1. **`theme.css`**:
   - Style `.search-form button` with `border: 1px solid var(--border); background: var(--surface); color: var(--fg); font-weight: 600;` and subtle hover (`border-color: var(--accent); color: var(--accent); background: var(--accent-soft);`), removing the loud primary-CTA fill from the header search submit button.
2. **`content/tools/common.py` / `build_manifest.py` / `push_to_sorus.py` / `test_push_to_sorus.py`**:
   - Include `sort_order` on top-level section hub pages (`guide: 1, writing: 2, publishing: 3, management: 4, themes: 5, ops: 6, ref: 7`) when building `manifest.json` and pushing via `cms_save_draft` (without `parent_slug`).
   - Regenerate `content/manifest.json` and update `test_push_to_sorus.py`.
3. **Verification**:
   - `python3 content/tools/check_content.py`
   - `python3 -m unittest discover -s content/tools -v`
   - `ValidateThemeDir` / `checkThemeCSS` compliance
