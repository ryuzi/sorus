# Stage 10A Plan: Symmetrical Header Search & True 390px Mobile Overflow Fix (`sorus`)

## Goal
Fix the awkward mid-left desktop header search position by right-aligning `.header-tools` to the `--doc-layout-width` right edge (symmetrical with the brand on the left edge), and eliminate the 390px mobile horizontal overflow in `html`, `.header-tools`, and `.search-form`.

## Scope (`/mnt/d/Projects/sorus` only)
1. **`static/css/public.css` (`@layer sorus-base`)**:
   - Add `overflow-x: clip;` to `html` (alongside `body`) so the initial containing block never expands past `100vw`.
   - Add `min-width: 0; max-width: 100%;` to `.header-inner` and `.header-tools`.
   - At `@media (max-width: 640px)`: when `.site-header:not(.is-nav-ready)` (or `.header-tools` without `.nav-toggle`), wrap `.header-tools` onto a clean full-width row (`flex: 1 1 100%; max-width: 100%;`) and set `.search-form { max-width: none; width: 100%; }` so `390px` viewports never clip or overflow.
   - At `@media (min-width: 1024px)` for `body:has(.doc-layout) .site-header > .header-inner`:
     - Keep `max-width: var(--doc-layout-width, max(var(--content-width), 1280px))` so the left edge of `.site-title` aligns with `.doc-sidebar` and the right edge aligns with `.doc-main`.
     - Change `.header-tools` alignment to `justify-self: end; width: min(340px, 100%);` (symmetrical right-aligned search bar, no awkward mid-header gap).
2. **`internal/server/public_docs_ui_test.go`**:
   - Update `TestPublicDocsStyles` assertions for `justify-self: end` and `html { ... overflow-x: clip ... }` without relaxing any existing checks.
3. **Verification**: `./.navigator/verify.sh` exits 0.
