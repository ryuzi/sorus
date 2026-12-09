# Stage 11 Plan: Mobile Header Search Wrap Without `.header-tools` (`sorus`)

## Root Cause
When a site has no alternate translations (`.Translations` empty), `templates/public/layout.html` renders `<form class="search-form">` directly inside `.header-inner` without a `.header-tools` wrapper. In `static/css/public.css` at `@media (max-width: 640px)`, `.site-header:not(.is-nav-ready) .search-form` set `width: 100%; max-width: none;` but did not override `flex: 1 1 200px` (`flex-basis: 200px`), so the search form remained cramped on the same flex row as `.site-title` on narrow mobile screens.

## Scope (`/mnt/d/Projects/sorus` only)
1. **`static/css/public.css` (`@layer sorus-base`)**:
   - Inside `@media (max-width: 640px)`:
     - Set `.site-header:not(.is-nav-ready) .header-inner > .search-form, .site-header:not(.is-nav-ready) .header-tools { flex: 1 1 100%; max-width: 100%; }`
     - Keep `.site-header:not(.is-nav-ready) .search-form { max-width: none; width: 100%; }`
2. **`internal/server/public_docs_ui_test.go`**:
   - Assert the updated mobile `.search-form` wrapping rule in `TestPublicDocsStyles`.
3. **Verification**:
   - `./.navigator/verify.sh` exits 0.
   - True `390×844` mobile screenshot via CDP `Emulation.setDeviceMetricsOverride` confirming zero horizontal overflow (`scrollWidth <= 390`) and clean stacked header.
