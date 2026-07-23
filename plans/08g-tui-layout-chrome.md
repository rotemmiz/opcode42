# Plan 08g — TUI layout & chrome placement (session geometry)

> **Status:** implemented (this PR)  
> **Parent:** `plans/08f-tui-input-presentation-map.md` §L (geometry) + §II.3.d–e (composer / sidebar)  
> **Trigger:** side-by-side screenshots of the same live session (Opcode42 vs opencode 1.18.x).  
> User-reported deltas: (1) information placement, (2) input-bar height, (3) margins.

## Goal

Match **opencode’s session chrome geometry and information placement**, not pixel-identical branding.

**Non-goals:** wordmark / theme-name parity; keymap expansion; new sidebar plugins beyond spacing; pixel-diff % gate (opencode ref set still absent — goldens remain the gate).

## Root cause (from shots + source)

| Delta | Cause |
|---|---|
| Input bar looks short | Opcode42: textarea-only composer (`height≥1`) + **separate** `statusBarView` row with mode/model. opencode: mode line **inside** the elevated prompt box + hint row under the accent foot (`prompt/index.tsx:1355-1675`) → empty prompt is ~5 rows tall. |
| Mode/model “in the wrong place” | Mode chip lives in `statusBarView` (bottom strip). opencode puts `agent · model provider · variant` in the composer mode line. |
| Hints / usage | `ctrl+p commands` (+ usage) sit on Opcode42’s status strip; opencode puts them on the prompt hint row (usage XOR `tab agents`, always `ctrl+p`). |
| Margins / density | Sidebar uses `Padding(0,1)` + loose `\n\n` after title; opencode sidebar is `padding 1/2` with denser section rhythm. Stream gutter (`streamGutter=2`) already matches §L — keep it; tighten sidebar + composer internal padding to `paddingTop=1, paddingLeft/Right=2`. |

## Work items

### G1 — Composer chrome (height + placement)

Restructure `composerView()` to mirror opencode’s prompt stack:

1. Elevated surface (`BgElev`) + left accent border  
2. `Padding(1, 2, 0, 2)` around body  
3. Textarea (`min` 1 row)  
4. Mode line: `Build|… · <model> <provider> · <variant>` / `Shell` / `auto` chip when armed  
5. Accent foot decoration (optional `╹` / `▀` row — keep simple if lipgloss-limited)  
6. Hint row: busy/interrupt left; right = `usageChip` **or** `tab agents`, always `ctrl+p commands` (shell: `esc exit shell mode`)

`buildFooter`: **drop** the separate `statusBarView` under the composer on the session path (mode/hints now live in the composer). Keep `statusBarView` as a thin helper only if splash/tests still need a one-line strip — prefer updating callers to the new composer rows.

**Growth cap:** `maxComposerRows` default → `max(6, height/3)` (opencode `prompt/index.tsx:1340`); `prompt.max_height` still overrides via `composerMaxRows`.

### G2 — Sidebar density / margins

- `Padding(1, 2)` on the sidebar panel (was `(0, 1)`).  
- Tighter title→section spacing (single blank line, not double-heavy).  
- Keep width `42`, sections CONTEXT / LSP / TASKS, footer cwd+version.

### G3 — Stream margins

- Keep `streamGutter = 2` (already §L / plan 18).  
- Confirm footer layer stays gutter-aligned with the stream (no extra inset).  
- No change to message `\n\n` joining unless shots still look too airy after G1–G2 (defer).

### G4 — Tests / goldens

- Update composer / chrome unit tests for mode+hint location.  
- Refresh `TestCanvas_Golden*` (and any footer-height assumptions).  
- Add a focused test: empty session composer height ≥ mode+textarea+hint (≥3 content rows besides decoration).

## Acceptance

- Empty session composer is **visually tall** (mode line inside box + hint row), not a one-line strip + separate status bar.  
- Mode/model not duplicated on a second bottom strip.  
- Sidebar padding denser / closer to opencode.  
- `go test ./internal/tui/…` green; goldens updated intentionally.

## Out of scope (follow-ups)

- MCP sidebar plugin block; modified-files plugin.  
- Generating opencode VHS refs + `compare.sh` pixel %.  
- Home splash redesign beyond inheriting the new `composerView`.
