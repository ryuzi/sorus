# Stage 7 Plan: document.sorus Skill-Guided UI/UX Polish

## Context
Audit of `/mnt/d/Projects/document.sorus` against `web-design-guidelines`, `frontend-design`, and `modern-web-guidance` skills identified targeted CSS/typography/accessibility/responsive improvements in `theme.css` (without modifying `sorus` core or violating `checkThemeCSS` constraints).

## Scope (`/mnt/d/Projects/document.sorus/theme.css` only)
1. **Typography & Text Wrapping**
   - Add `text-wrap: balance;` to `.page-title`, `.article-title`, `.prose h2, .prose h3, .prose h4, .prose h5, .prose h6`, and `.front-card-title`.
   - Add `text-wrap: pretty;` to `.prose p, .prose li, .prose blockquote`.
   - Update `.front-hero--centered .article-title` `font-size` from `clamp(2rem, 3.6vw, 2.75rem)` to `clamp(1.75rem, 1.25rem + 2.2vw, 2.65rem)` so browser zoom (WCAG 1.4.4) scales reliably across intermediate viewports.
2. **Anchor Scroll Margin & Focus Visibility**
   - Add `scroll-margin-top: 2.5rem;` to `.prose h2, .prose h3, .prose h4, .prose h5, .prose h6`.
   - Add explicit `:focus-visible` outlines (`outline: 2px solid var(--document-sorus-focus);`) to `.site-title`, `.breadcrumb a`, and `.site-footer a`.
3. **Touch Responsiveness & Mobile Table Overflow**
   - Add `touch-action: manipulation;` to `.search-form button`, `.front-hero-btn`, and `.prose .doc-cta-actions a`.
   - Under `@media (max-width: 640px)`, set `.prose table { display: block; overflow-x: auto; }` and `.prose th { white-space: normal; }` to prevent page-level horizontal overflow on narrow viewports.
4. **Constraints & Verification**
   - Keep `theme.css` strictly compliant with `sorus` `checkThemeCSS` (no `@import`, no `@layer`, no external URLs, no bare element selectors, no `color-scheme` property).
   - Verify with:
     - `python3 content/tools/check_content.py`
     - `python3 -m unittest discover -s content/tools -v`
     - `sorus` `ValidateThemeDir` / `checkThemeCSS` check
