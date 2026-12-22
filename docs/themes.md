# zut themes

`zut` derives its default appearance from the controlling terminal. Custom themes are JSON overlays where every field is optional.

## Built-in choices

Select in `/settings` → **color theme**, or force for one process with `ZUT_THEME=dark|light` (unset or `auto` uses the saved setting):

- `auto` (default): follows terminal foreground/background, ANSI palette, color depth, and live light/dark scheme changes (DEC mode 2031 / OSC 11 fallback). Palette colors are sent as ANSI slot codes and follow the terminal palette live. Blended colors (dimmed text, diff and row tints) use the RGB values the terminal last reported, so they may keep the old palette until the next appearance change or a restart; terminals that do not report them keep fallback tints. Does not paint full-row backgrounds.
- `dark` / `light`: fixed palettes independent of terminal appearance.
- Custom theme: overlays `auto`; unspecified roles remain terminal-owned.

## File locations & live reload

- User themes: `$ZUT_HOME/themes/*.json`
- Extension themes: `<ext-dir>/theme.json` or `<ext-dir>/themes/theme.json` (under `$ZUT_HOME/extensions/` or `.zut/extensions/`)

The active custom theme file (max 1 MiB) is polled every 500 ms and hot-reloaded on valid edits.

## Schema

```json
{
  "name": "split-accent",
  "spinner_frames": ["◢", "◣", "◤", "◥"],
  "spinner_interval_ms": 120,
  "colors": {
    "dark": {
      "accent": 204,
      "syntax": {
        "keyword": "#f05b8d bold",
        "literal_string": "#58c760",
        "comment": "#a1a1a1 italic"
      }
    },
    "light": {
      "accent": 161
    }
  }
}
```

- Shared overrides can sit directly under `colors`; mode-specific overrides go under `colors.dark` / `colors.light`.
- `spinner_frames`: 1–64 non-empty strings; `spinner_interval_ms`: 10–10000.

### Color values & roles

Accepted color formats: `254` (xterm-256 index), `"#42454b"`, `{"mode":"256","index":254}`, `{"mode":"ansi","index":100}`, `{"mode":"rgb","r":66,"g":69,"b":75}`.

Roles: `fg`, `muted`, `accent`, `background` (paints full row when set), `user`, `user_bubble_bg`, `user_bubble_fg`, `search_line_bg`, `assistant`, `tool`, `tool_out`, `error`, `warning`, `spinner`, `thinking_max` (`thinkingMax`), `selection_bg`, `selection_fg`, `diff_add_bg`, `diff_del_bg`.

`syntax` accepts Chroma style entries (e.g. `keyword`, `literal_string`, `comment`).
