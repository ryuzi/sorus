# Stage 9A Plan: Header-Content Grid Alignment, Ghostty-Grade Sidebar & Mobile Overflow Fix (`sorus`)

## Goal
Align the header search input and brand mark onto the exact same 2-column grid as `.doc-layout` (`--doc-layout-width`, `--doc-sidebar-width`), refine the default `.doc-sidebar` styling in `static/css/public.css` to match top-tier OSS docs (removing heavy blue pills and tree-view borders), and eliminate the remaining 390px mobile horizontal overflow.

## Scope (`/mnt/d/Projects/sorus` only)
1. **`static/css/public.css` (`@layer sorus-base`)**:
   - **Desktop (`>= 1024px`) Header × Doc Layout Alignment**:
     - Introduce `--doc-sidebar-width: clamp(220px, 19vw, 272px);` on `.doc-layout` (`grid-template-columns: var(--doc-sidebar-width) minmax(0, 1fr);`).
     - When `body:has(.doc-layout)` at `@media (min-width: 1024px)`:
       - `.site-header > .header-inner` shares `max-width: var(--doc-layout-width, max(var(--content-width), 1280px))` and uses `display: grid; grid-template-columns: var(--doc-sidebar-width, clamp(220px, 19vw, 272px)) minmax(0, 1fr); column-gap: clamp(28px, 3vw, 48px); align-items: center;`.
       - `.site-header > .header-inner > .site-title` sits in column 1 (`justify-self: start`), aligning its left edge with `.doc-sidebar`.
       - `.site-header > .header-inner > .header-tools` sits in column 2 (`justify-self: start; width: min(440px, 100%);`), aligning the search input's left edge with `.doc-main`.
       - Ensure `.search-form` inside `.header-tools` stretches cleanly (`flex: 1 1 auto; width: 100%;`) and `.header-tools` keeps `gap: 12px;` if lang switcher is present.
   - **Ghostty-Grade `.doc-sidebar` Refinement**:
     - Remove the full-height left vertical border on root `.doc-sidebar-links` (keep clean spacing; use subtle `border-left: 1px solid var(--border)` only on nested `.doc-sidebar-sublinks`).
     - Replace heavy rounded accent fills on `.doc-sidebar-title a[aria-current="page"]` and `.doc-sidebar-links a[aria-current="page"]` with crisp accent text (`color: var(--accent); font-weight: 600;`) and a subtle tint (`background: color-mix(in srgb, var(--accent) 8%, transparent)` with `background: var(--accent-soft)` fallback) + subtle left accent bar on active sublinks (`border-left: 2px solid var(--accent);`).
   - **Mobile (`390px`) Horizontal Overflow Prevention**:
     - Add `overflow-x: clip;` on `body` (preserves `position: sticky` on desktop while preventing mobile horizontal overflow) and ensure `.doc-main`, `.prose`, `.doc-tabs`, `.doc-tab-panel`, `.doc-cta`, `.front-hero` stay within `max-width: 100%; min-width: 0;`.
2. **Tests (`internal/server/public_docs_ui_test.go`)**:
   - Update/add assertions in `TestPublicDocsStyles` verifying `body:has(.doc-layout)` header grid alignment, `--doc-sidebar-width`, and `overflow-x: clip` / sidebar styles, keeping all existing tests passing without relaxation.
3. **Verification**:
   - `./.navigator/verify.sh` exits 0.
