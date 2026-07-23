# Plan 08i — TUI immersive previews (images, files, presence)

> **Status:** draft (not in active build order)  
> **Parent:** `plans/08-client-tui.md`  
> **Depends on:** `plans/08e-tui-finish-line.md` §E2 (images shipped as opt-in),  
> `plans/08f-tui-input-presentation-map.md` (mouse / selection / paste),  
> `plans/08g-tui-layout-chrome.md` + `plans/08h-session-chrome-polish.md` (geometry + surfaces)  
> **Trigger:** dogfood ask for picture/file previews and more immersive session UX after chrome polish.

## Scope

Make the Go TUI feel more immersive **without new daemon endpoints**: picture preview,
file peek, tool-stage surfaces, and related presence options. Client-only except a small
shared preview helper that Android can mirror later (plan 07 `FilePartView` / Coil).

**In:** harden §E2 images; peek pane + lightbox; path/`@`/tool-card peeks; optional stage,
presence, cinema, multi-pane, sound.

**Out:** GUI editors, PDF raster product, voice, FCM, inventing wire APIs when
`GET /file/content` + `FilePart` data URLs already suffice.

## Links

- **Wire (frozen):** `/Users/rotemmiz/git/opencode/packages/sdk/openapi.json`
  - `GET /file/content` (`operationId: file.read`) — required query `path`; optional
    `directory` / `workspace`
  - `GET /file/status` — workspace file list/status
  - `GET /find/file` (`FindFiles`) — fuzzy paths (`query`, optional `dirs`/`type`/`limit`)
  - `FilePart` — `mime`, `filename?`, `url` (typically `data:<mime>;base64,…`)
- **Generated Go:** `sdk/go/gen/client.gen.go` — `FileRead` / `FileReadParams`,
  `FileContent{Type: text|binary, Content, Encoding?, MimeType?, Diff?, Patch?}`,
  `FindFiles` / `FindFilesParams`
- **Code today:** `internal/tui/image.go`, `render.go`, `model.go` (`view.images`,
  `pendingFiles`, `--sixel`), `slash.go` (`@`), `diff.go` / `diffsplit.go`, `canvas.go`,
  `theme/theme.go` (`Styles.On`)
- **Android target:** `plans/07-client-mobile.md` (`FilePartView` + Coil + zoom)

## Ground rules

1. **Capability-probe hard gate.** Never emit Sixel / iTerm2 / Kitty graphics unless
   images (or peek-image) is on **and** a probe succeeds. Garbage on unsupported terms = P0
   (08e non-negotiable; restated in `image.go` package comment).
2. **Graphics ≠ text scroll.** Prefer a **fixed peek / lightbox layer** for large images;
   inline thumbs stay small and row-budgeted.
3. **Wire-compat.** Only existing parts + `/file/content` (+ `/find/file` for pickers).
   UI-only divergences → `conformance/known-divergences.json`.
4. **Remote-safe.** Peek paths go through the daemon — TUI must not `os.ReadFile` workspace
   paths when attached remotely.
5. **Theme-agnostic surfaces.** New panes use `Styles.On(BgElev|BgPanel|Bg)` (no stream-bg slabs).
6. **One PR per workstream** (§A–§G). No mega-PR.
7. **No fabricated perf claims.** Measure decode/frame cost before “smooth.”

---

## Baseline vs gap

| Capability | State | Where |
|---|---|---|
| Image `FilePart` → Sixel / iTerm2 / placeholder | Opt-in `ctrl+x i` | `image.go`, `render.go` |
| `--sixel` force capability | Yes | `model.go` |
| Clipboard image → `pendingFiles` chips | Yes | paste path |
| Non-image file chips | Chip only (no peek) | `fileChip` |
| `@` mention autocomplete | Paths only | `slash.go` |
| Diff + split | Yes | `diff.go`, `diffsplit.go` |
| PTY `/terminal` | Yes | PTY pane |
| Sticky modal hover (no list scroll) | Yes | `modalListOff` |
| Peek pane / lightbox / tool stage / cinema / map | **Missing** | — |

---

## Product catalog

| ID | Option | One-liner |
|---|---|---|
| P1 | Picture preview | Inline/pane thumbs for `image/*` parts + paste attachments |
| P2 | Image lightbox | Near-full zoom; `esc` back |
| P3 | File peek | Syntax-highlighted head (+ line hint from tools) |
| P4 | Tool-card expand | Read/Edit/Bash → snippet/diff in-card or peek |
| P5 | `@` side preview | Picker + adjacent peek (defer `/files` unless needed) |
| P6 | Tool stage | Live mini-panel while tool runs |
| P7 | Session map | Turn/subagent graph → scroll-to |
| P8 | Ambient presence | Stream border/status pulse; optional thinking rail |
| P9 | Ghost cursor | Pulse first changed line in peek after Edit |
| P10 | Cinema mode | Hide chrome; center stream; optional film-strip |
| P11 | Multi-pane | `chat \| peek \| pty` presets |
| P12 | Sound | Optional BEL on permission / done / error |
| P13 | Shared preview | Go helper/schema Android can mirror |

---

## Sequencing

| Phase | WS | Options | Why |
|---|---|---|---|
| 0 | **A** Harden E2 | P1 foundation | Trust images before building panes on them |
| 1 | **B** Peek + lightbox | P2, P3 core | Unlocks all other peeks |
| 2 | **C** Chat + picker | P4, P5 | Daily-use integration |
| 3 | **D** Stage + ghost | P6, P9 | Immersion during agent work |
| 4 | **E** Presence + cinema | P8, P10 | Polish; no new data plane |
| 5 | **F** Layout + map | P11, P7 | Needs stable pane API |
| 6 | **G** Sound + shared | P12, P13 | Optional / cross-client |

Do not start F until peek geometry, focus, and hit-testing are stable.

---

## Workstream A — Harden inline images (P1)

**Goal.** `ctrl+x i` reliable on WezTerm / iTerm / Kitty-via-Sixel; never corrupts other terms.

### A1. Capability matrix
Probe order (emit only after `view.images`):

1. **iTerm2** — `TERM_PROGRAM=iTerm.app` (also usable on WezTerm which speaks OSC 1337)
2. **Kitty graphics** — `KITTY_WINDOW_ID` or `TERM_PROGRAM` ∈ {kitty, WezTerm, ghostty} **as a
   Phase-A follow-up** (see decisions); until then Kitty/WezTerm may use Sixel/`--sixel`
3. **Sixel** — `TERM` / `OPCODE42_SIXEL` / `--sixel`

Tests: images off → placeholder only; decode fail → placeholder; **no ESC** in placeholder.

### A2. Downscale + row budget
- Decode → resize to max ~480px wide (or width-in-cells × assumed cell px).
- Inline graphic **row budget ≤ 12** (configurable constant); larger images open in lightbox (B)
  instead of blowing the stream.

### A3. Layout contract
- Reserve blank rows under inline graphics when the protocol reports height; if reservation is
  unreliable on a terminal, keep default **images off** and route to peek/lightbox.
- Document tmux / Apple Terminal as placeholder-only in known-divergences if needed.

### A4. Pending attachments
Keep composer chips; focusing a chip opens peek/lightbox (B) — one encoder path.

**Exit:** manual WezTerm + iTerm checklist; unit tests for probe/placeholder/budget.

---

## Workstream B — Peek pane + lightbox (P2, P3)

**Goal.** One reusable preview surface on the canvas — not ad-hoc string splicing.

### B1. Preview model (value type)

```text
previewKind = none | text | image | meta | error

preview {
  kind, title, subtitle
  text          // capped plain / pre-highlighted lines
  imageURL      // data: or empty (bytes held separately after fetch)
  path          // workspace path when from /file/content
  source        // part id | path | pending index
  lineHint      // optional 1-based focus line
  scroll
}
```

Hard caps: **64 KiB** / **200 lines** text; decompress-bomb max pixels on decode.
Share decode/resize with `image.go` (extract helpers; no new deps unless Kitty encoder needs one —
prefer in-package).

### B2. Wire: `GET /file/content`

```text
FileRead(ctx, &FileReadParams{Path: path, Directory?: …})
→ FileContent
    type: "text" | "binary"
    content: string
    encoding?: "base64"   // binary
    mimeType?: string
    diff? / patch?        // optional; nice for Edit peeks later
```

- `type=text` → peek text (chroma via existing markdown/syntax path if cheap; else plain + faint).
- `type=binary` + `mimeType` image/* + base64 → decode → image peek.
- Else → `kind=meta` (mime, size estimate from content length).
- Errors → `kind=error` subtitle; never panic.

`GET /find/file` is for pickers (C), not the peek fetch itself.

### B3. Geometry
- Default **right peek** (~40% or 36–48 cols); **bottom split** when width < 100.
- Canvas Z: stream `0`, peek `5`, modal `20`.
- All nested text: `Styles.On(BgElev)`.

### B4. Open / close / focus (keyboard-complete)
| Key / action | Behavior |
|---|---|
| `ctrl+x p` | Toggle peek focus / open empty peek help |
| `enter` on image/file chip | Open peek (image → may promote to lightbox) |
| `esc` | Close lightbox first; else unfocus/close peek if focused |
| click path/image | Open peek (when mouse capture on) |
| wheel in peek | Scroll text / zoom step in lightbox (debounced re-encode) |

KV: last layout `peek_layout=right|bottom`.

### B5. Lightbox
Same model, near-full terminal, dim underlay. `+/-` or wheel → zoom steps; `esc` → peek or stream.

**Exit:** synthetic FilePart + `/file/content` path; lightbox round-trip; surface-ink assertion
on peek (no stream-bg slabs).

---

## Workstream C — Chat + picker (P4, P5)

### C1. Activatable paths in stream
Hit-test path chips / tool headers (same pattern as `modalRowAtY` / `acRowAtY`).
`enter`/click → `previewOpenPath(path, lineHint)`.

### C2. Tool-card expand
- **Read** → peek text (or inline first N lines).
- **Edit/Write** → narrow unified hunk (reuse diff helpers) or `FileContent.patch` when present.
- Expand state keyed by part id (UI-only).

### C3. `@` side preview
While `ac.mode == acMention`, peek `ac.files[ac.sel]` with **50–100ms debounce**.
Image → thumb; text → head; other binary → meta.

### C4. `/files` slash
**Defer.** Only add if C3 is insufficient. Backing API would be `FindFiles`.

**Exit:** `@` arrowing updates peek; tool expand shows snippet; ctrl+p sticky-hover unchanged.

---

## Workstream D — Tool stage + ghost (P6, P9)

### D1. Stage
Latest in-flight tool drives bottom/peek strip: bash → last N stdout lines; edit → path +
condensed hunk; read → waiting/first lines. Auto-hide on idle; pin with `ctrl+x s`.

### D2. Ghost cursor
On Edit complete, if peek path matches, amber/`SelBg` pulse on first changed line (~800ms) via
anim tick; no-op if `--no-anim` or peek closed.

**Exit:** clears on idle; ghost only for matching path.

---

## Workstream E — Presence + cinema (P8, P10)

### E1. Ambient presence
Streaming → subtle stream-border or status pulse (respect `--no-anim`). Optional dim thinking
rail (does not replace reasoning fold).

### E2. Cinema (`ctrl+x c`)
Hide sidebar + tasks; widen stream; keep scroll stickiness rules. Optional film-strip of turn
markers — ship chrome-hide first; strip later if hit-testing stays cheap.

**Exit:** toggle restores exact prior chrome layout.

---

## Workstream F — Multi-pane + map (P11, P7)

### F1. Presets
`chat`, `chat|peek`, `chat|peek|pty`; focus cycle `ctrl+x w`. Persist in KV. Compose existing PTY.

### F2. Session map (stretch)
Nodes from store messages + subagent metadata; click → `scrollToMessage`. Default off;
palette / `/map`.

**Exit:** three presets survive resize; map optional.

---

## Workstream G — Sound + shared contract (P12, P13)

### G1. Sound
KV `sound_enabled` default **false**. BEL (document OSC later if standardized) on: permission
asked, question asked, turn complete, stream error — never per-token.

### G2. Shared preview
Extract `internal/preview` (decode, resize, excerpt, mime sniff). Document struct for Android
Coil caps. Schema + Go tests only in this WS.

---

## Cross-cutting

| Concern | Rule |
|---|---|
| Mouse vs selection | Keep “Enable terminal text selection” (disables capture). Peek 100% keyboard. |
| Perf | Debounce fetches; cache last N path excerpts + image encodings; fetch via `tea.Cmd`. |
| Security | Daemon-only path reads; max decode dimensions. |
| Reduced motion | `--no-anim` kills pulses/ghost/cinema motion. |
| Tests | Probe/placeholder; caps; keymap precedence; no stream-bg slabs; `@` debounce races. |
| Manual matrix | WezTerm, iTerm2, Apple Terminal (placeholder), tmux (document). |

---

## First PR slices (when scheduled)

1. **08i-A** — Harden `image.go` (downscale + row budget + tests); no new chrome.
2. **08i-B1** — Preview model + right peek **text-only** via `FileRead` + file chip.
3. **08i-B2** — Image in peek + lightbox (reuse encoders).

Defer F/G until B is loved in dogfood.

---

## Decisions

| Date | Decision | Rationale |
|---|---|---|
| 2026-07-24 | Draft 08i; not in build order yet | Capture options without blocking polish PRs |
| 2026-07-24 | Prefer **peek/lightbox** over richer inline sixel as default UX | Layout reliability |
| 2026-07-24 | Reuse `/file/content` + FilePart data URLs only | Wire-compat; no new endpoints |
| 2026-07-24 | **Keep `view.images` default off** after harden | Safe on unknown terminals; help advertises peek |
| 2026-07-24 | **One global peek** (not per-tool stack) | Simpler focus/Z; tools open/replace peek |
| 2026-07-24 | **Defer Kitty protocol** to A-follow-up; Sixel/iTerm first | Already implemented; Kitty is better fidelity but new encoder surface |
| 2026-07-24 | **Defer `/files`** until `@`+peek dogfood | Avoid duplicate pickers |
| 2026-07-24 | Shared `internal/preview` **after** B1 works in TUI | Avoid premature abstraction |

---

## Open questions (remaining)

1. Exact chroma path for peek text — reuse tool/diff highlighter vs plain+faint for v1?
2. Should lightbox zoom re-encode every step or cache 2–3 sizes?
3. When Android Coil viewer lands, who owns maxPx constants — this package or mobile plan 15?

---

## Appendix A — Option → workstream

| Option | WS | Priority |
|---|---|---|
| P1 | A (+ B thumbs) | P0 |
| P2 | B5 | P0 after peek |
| P3 | B + C | P0 |
| P4 | C2 | P1 |
| P5 | C3 | P1 |
| P6 | D1 | P2 |
| P7 | F2 | P3 |
| P8 | E1 | P2 |
| P9 | D2 | P2 |
| P10 | E2 | P2 |
| P11 | F1 | P3 |
| P12 | G1 | P3 |
| P13 | G2 | P2 (schema after B) |

## Appendix B — Keybind sketch (additive)

| Bind | Action | WS |
|---|---|---|
| `ctrl+x i` | Toggle inline images (existing) | A |
| `ctrl+x j` | Peek open/toggle (from context) | B |
| `ctrl+x z` | Cinema mode | E |
| `ctrl+x S` | Pin/unpin tool stage | D |
| `ctrl+x I` | Sound flag (extra; BEL already on permission) | G |
| `enter` / click | Open peek from chip/path | B/C |
| `esc` | Lightbox → peek → close | B |

> **Throwaway note (2026-07-24):** `ctrl+x p/s/c/w` are taken (palette/status/compact/stash),
> so the prototype uses **j / z / S / I** instead of the earlier p/s/c/w sketch.

Register in help / which-key when each WS ships; avoid colliding with 08f H-map binds.
