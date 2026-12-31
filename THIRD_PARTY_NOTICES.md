# Third-Party Notices

`ionmux` is licensed under the MIT License (see `LICENSE`) and bundles the following permissive open-source Go libraries in compiled releases:

## Direct Dependencies

### Charmbracelet (`bubbletea`, `bubbles`, `lipgloss`)
- Repositories:
  - https://github.com/charmbracelet/bubbletea
  - https://github.com/charmbracelet/bubbles
  - https://github.com/charmbracelet/lipgloss
- License: MIT License
- Copyright (c) Charmbracelet, Inc.

### `modernc.org/sqlite` (and `modernc.org/libc`, `mathutil`, `memory`)
- Repository: https://gitlab.com/cznic/sqlite
- License: BSD-3-Clause License (wrapping public-domain SQLite by D. Richard Hipp and contributors)
- Copyright (c) The SQLite Authors / modernc.org contributors

### `golang.org/x/sys`
- Repository: https://cs.opensource.google/go/x/sys
- License: BSD-3-Clause License
- Copyright (c) The Go Authors

## Indirect Dependencies

Transitive Go dependencies are pinned in `go.mod` and `go.sum` under permissive licenses (MIT, BSD-3-Clause, and Apache-2.0), including `golang.org/x/text`, `github.com/google/uuid`, `github.com/rivo/uniseg`, `github.com/mattn/go-runewidth`, `github.com/mattn/go-isatty`, and `github.com/muesli/termenv`.
