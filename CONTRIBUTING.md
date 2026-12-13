# Contributing to Velox

Start with a small, reproducible problem. For a feature or a change to how downloads are handled, describe the user experience in an issue first. Velox is released under the [GNU General Public License version 3](LICENSE). By submitting a contribution, you agree to license it under the same terms. Only submit work that you have permission to contribute.

## Development

Use Linux with Go 1.22 or newer, a C compiler for the race detector, Node.js 20+ and either `zip` or Python 3. No npm install or frontend compilation is required.

```sh
node --test tests/*.test.cjs
(cd daemon && go test -race ./... && go vet ./...)
./scripts/build.sh
```

The build regenerates both x64 desktop apps and the unpacked extension archive. Review the source before running any prebuilt executable. Use `--config`, `--dir` and a different `--port` to keep manual tests separate from your real downloads. Use a separate browser profile for extension testing.

| Area | Code |
| --- | --- |
| Queue, retries, saving and resuming | [`daemon/internal/engine`](daemon/internal/engine) |
| Local API and live progress | [`daemon/internal/server`](daemon/internal/server) |
| Dashboard | [`daemon/internal/ui/static`](daemon/internal/ui/static) |
| Desktop startup and browser connection | [`daemon/internal/nativehost`](daemon/internal/nativehost) |
| Browser handoff, popup and side panel | [`extension`](extension) |

## Before sending a change

- Keep fixes focused. Add a regression test using local fixtures or the mock Chromium harness.
- Check dark and light modes, keyboard navigation, long filenames, unavailable desktop app, and narrow side panels for UI changes.
- Never include keys, signed URLs, real cookies, local history, `.crx` files or personal screenshots. Use invented filenames and example domains.
- Describe what changed, how you tested it, and which operating systems you could not check. The [release checklist](docs/chrome-release.md) is for maintainers.
