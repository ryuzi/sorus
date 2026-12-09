# Stage 8 Plan: World-Class OSS Documentation Design Polish (`../document.sorus`)

## Goal
Eliminate AI-template visual clichés ("SaaS-card kit" thick accent top bars, bounce/lift hover animations, heavy drop shadows, centered marketing hero floating above left-aligned docs, boxed right-hand TOC) and elevate `../document.sorus` to the editorial clarity and restraint of top-tier OSS documentation sites (Ghostty Docs, VitePress, Astro Starlight, Stripe Docs).

## Design Principles (`frontend-design` + `web-design-guidelines`)
1. **Single Left Reading Axis**: Switch `theme.json` `layout.hero_layout` from `"centered"` to `"stacked"`, so the hero logo (`sorus-logo.svg`), title, lead copy, primary actions, and all prose/tabs/cards below share one disciplined left-aligned reading column inside `.doc-main`.
2. **Hairline Restraint Over SaaS Card Kit**:
   - Remove `.front-card--no-media { border-top: 3px solid var(--accent); }` thick accent bars.
   - Remove `transform: translateY(...)` hover bounce and heavy drop shadows on `.front-card:hover` and `.front-hero-btn:hover`. Use crisp `border-color` and subtle surface/tint transitions instead.
   - Use crisp `1px solid var(--border)` hairlines and restrained radii (`--radius: 6px; --radius-lg: 8px; --shadow: none;`).
3. **Editorial Right-Side TOC**: Style `.toc` with a clean left hairline (`border: 0; border-left: 1px solid var(--border); border-radius: 0; background: transparent; padding: 4px 0 4px 16px;`) instead of a heavy rounded grey card.
4. **Dark-Mode Code & Scrollbar Polish**: Add `scrollbar-color: var(--border) transparent;` on `.prose pre` and refine `--document-sorus-code-border` in dark mode (`#2b3442`) so code blocks integrate cleanly without bright default scrollbars.

## Scope (`/mnt/d/Projects/document.sorus` only)
- `theme.json`: Set `"hero_layout": "stacked"`.
- `theme.css`:
  - Replace `.front-hero--centered` hero logo/typography/action rules with left-aligned `.front-hero` rules (displaying `sorus-logo.svg` left-aligned at `width: min(240px, 100%); aspect-ratio: 600 / 250; margin: 0 0 20px; border-radius: var(--radius);` above `.front-hero .article-title`, `max-width: 62ch` on lead paragraphs).
  - Remove `.front-card--no-media` 3px top border, remove `translateY` hover lifts, flatten `--shadow: none` / hairline borders, refine `.toc` to left-hairline editorial style, and add `scrollbar-color: var(--border) transparent;` on `.prose pre`.
  - Preserve all `checkThemeCSS` rules (no `@import`, no `@layer`, no external URLs, no bare element selectors, no `color-scheme` property) and all Stage 7 accessibility/typography rules (`text-wrap`, `scroll-margin-top`, `:focus-visible`, `touch-action`, mobile table overflow).
- Verification:
  - `python3 content/tools/check_content.py`
  - `python3 -m unittest discover -s content/tools -v`
  - `sorus` `ValidateThemeDir` / `checkThemeCSS` validation
  - Live screenshot inspection (desktop dark, desktop light, mobile)
