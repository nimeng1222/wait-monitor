# MiSans-Normal.ttf (vendored)

Source of truth for the CJK font embedded into the MJPEG public status image
(`api/public/mjpeg.go` via `go:embed`).

- File: `MiSans-Normal.ttf`, 8,201,144 bytes
- SHA-256: `13c51014d607517fcc8389a1ac68a0b53926e46bd4946462f47e7c0161fe629a`
- Source: `https://hyperos.mi.com/font-download/MiSans.zip` (entry
  `MiSans/ttf/MiSans-Normal.ttf`), downloaded 2026-10-05
- License: MiSans is published by Xiaomi and free for commercial use without
  separate authorization (per Xiaomi's official MiSans release terms). The
  upstream ZIP ships no license text file; if Xiaomi publishes one, add it here.
- Upgrade procedure: re-download the ZIP, verify the new file parses in
  `TestEmbeddedFontInitializes`, update the hash and date above.

Do not subset this font: the region column renders arbitrary user-provided
text, so any subset would produce missing-glyph tofu for characters outside
the subset.
