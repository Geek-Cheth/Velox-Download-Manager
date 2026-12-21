<p align="center"><img src="daemon/internal/ui/static/velox.svg" width="68" alt="" /></p>
<h1 align="center">Velox Download Manager</h1>
<p align="center">Pause large downloads, limit their speed and pick up where you left off.</p>
<p align="center"><strong>Windows &amp; Linux · x64</strong> &nbsp; / &nbsp; Chrome &amp; Brave</p>
<p align="center"><a href="https://github.com/Geek-Cheth/Velox-Download-Manager/releases/latest">Download</a> · <a href="#get-started">Setup</a> · <a href="PRIVACY.md">Privacy</a> · <a href="CONTRIBUTING.md">Contribute</a></p>

Velox runs on your computer. Drop a file link on the dashboard, or add the browser extension to manage downloads from your toolbar or side panel. No Velox account or cloud storage.

- **Take a break.** Pause a download and resume it later if the website supports it.
- **Keep bandwidth free.** Set a speed limit for one file or choose how many files download at once.
- **Recover an expired link.** Give Velox a new link to the same file without starting over on supported sites.
- **Stay in control.** Turn automatic handling off and right-click individual links to download with Velox.

## Get started

### Windows (recommended installer)

Download **[Velox-Setup.exe](https://github.com/Geek-Cheth/Velox-Download-Manager/releases/latest)** from the latest release and run it. No administrator privileges or PowerShell commands are required.

The installer automatically:
- Installs Velox and the unpacked extension to a permanent per-user folder (`%LOCALAPPDATA%\Programs\Velox`), immune to OneDrive Desktop/Downloads moves.
- Registers Chrome, Brave, and Edge Native Messaging (`com.velox.dlm`) automatically.
- Adds Start Menu and Desktop shortcuts plus a clean Windows Settings → Installed Apps uninstaller.
- Opens a guided browser setup page with 1-click copy buttons for adding the extension in Chrome or Brave.

### Standalone executable (Windows & Linux)

Prefer a portable single file? Download the desktop app for your computer and put it in a permanent folder. No installer or administrator privileges are required.

| System | Download | Open the dashboard | Connect the browser once |
| --- | --- | --- | --- |
| Windows x64 / ARM64 | [Windows app](https://github.com/Geek-Cheth/Velox-Download-Manager/releases/latest/download/dlm-windows-amd64.exe) | `.\dlm-windows-amd64.exe --open` | `.\dlm-windows-amd64.exe --install` |
| Linux x64 | [Linux app](https://github.com/Geek-Cheth/Velox-Download-Manager/releases/latest/download/dlm-linux-amd64) | `./dlm-linux-amd64 --open` | `./dlm-linux-amd64 --install` |

Open PowerShell or a terminal in that folder. On Linux, first run `chmod +x ./dlm-linux-amd64`. The Windows build is unsigned. Compare the file’s SHA-256 with [SHA256SUMS](https://github.com/Geek-Cheth/Velox-Download-Manager/releases/latest/download/SHA256SUMS) before running it. Use `Get-FileHash .\dlm-windows-amd64.exe` in PowerShell or `sha256sum ./dlm-linux-amd64` on Linux.

Run the dashboard command, select **Add download**, paste a direct file link and select **Start download**. Keep the terminal open while the app is running. The browser extension is optional.

![Velox dashboard showing active, paused and completed downloads](docs/images/dashboard.png)

### Connect Chrome or Brave

1. Run the browser connection command above. Velox registers the current executable with the browser. If you move the file, run the command again.
2. [Download the extension ZIP](https://github.com/Geek-Cheth/Velox-Download-Manager/releases/latest/download/velox-extension.zip) and extract it to a permanent folder. This is the unpacked version. The Chrome Web Store version is not yet available.
3. Visit `chrome://extensions` or `brave://extensions`, turn on **Developer mode**, choose **Load unpacked** and select the extracted folder containing `manifest.json`.
4. Pin Velox and open its toolbar menu. Choose **Dashboard** to launch the app. The browser can now start it automatically.
5. Right-click a link and choose **Download with Velox**. To handle eligible downloads automatically, enable **Use Velox for browser downloads**. This is off on fresh installations.

For handled downloads, the extension shares the link, filename, source information and matching site cookies with the desktop app on your computer. [Read the privacy notice](PRIVACY.md). If the app cannot accept the handoff, your browser keeps the download. Use the browser for one-time links and exports that require submitting a form. These can fail when the desktop app requests the file again.

<p align="center">
  <img src="docs/images/popup.png" width="420" alt="Velox toolbar popup in dark mode" />
  <img src="docs/images/panel-light.png" width="234" alt="Velox side panel in light mode" />
</p>

### Troubleshooting setup

If you see **Set up Velox**, copy the command in the extension and run it from the desktop app’s folder. Select **Start Velox**. To inspect the registration, replace `--install` with `--status` and keep the `--extension-id` argument. Check the entry for your browser. Sandboxed Linux browser packages such as Flatpak and Snap may block Native Messaging. Use the dashboard if your browser cannot start the app.

## Everyday use

**Expired link?** Select **Replace link** in the dashboard. Choose **Open page** and click the site's download button again, or paste a new direct link to the same file. If the file changed or the site doesn't support resuming, start a new download.

**Can't connect?** Open the dashboard from the extension or use `--open` above. If you moved the app, run the browser setup command again and reload the extension. To update, pause active transfers, close the browser and stop the old app with Ctrl+C in its terminal. If the browser started it in the background, use Task Manager on Windows or the system monitor on Linux to stop the Velox process. Replace the executable and reload the extension.

**Removing Velox?** Remove the browser extension and run the app with `--uninstall`. This removes the browser connection, not your downloads or saved history. See [local data](PRIVACY.md) to clear those separately.

## Technical reference

<details>
<summary>Desktop options and browser setup</summary>

The Go desktop app downloads supported files over up to 16 parallel connections (8 by default). The embedded dashboard is served at `http://127.0.0.1:6888`. Use `--open` to launch it with access to your downloads.

- `--host 127.0.0.1` — Loopback bind address (also accepts `localhost` and `::1`)
- `--port 6888` — HTTP/WebSocket port (default `6888`)
- `--dir /path/to/downloads` — Override default download folder
- `--config /path/to/state` — Override state/config directory (defaults to `~/.config/velox-dm` on Linux, `%APPDATA%\velox-dm` on Windows)
- `--open` — Open the dashboard and authenticate it in the default browser
- `--install` — Register the Native Messaging host (`com.velox.dlm`) for Chrome/Brave
- `--uninstall` — Remove the Native Messaging host registration
- `--status` — Print whether the Native Messaging host is currently registered
- `--extension-id <id>` — Allow-list a custom extension ID during `--install` (default allow-list uses the deterministic ID from the extension `"key"`)
- `--binary <path>` — Path of the `dlm` binary to record in the Native Messaging host manifest
- `--native-host` — Run in Chrome/Brave Native Messaging host mode (used by the browser; not for interactive use)

#### Extension ID

The [unpacked extension](extension/manifest.json) uses ID `jjdlcohoegcambfgdihjfgjkhlfejokk`. For a differently keyed build, pass its ID explicitly:

```bash
./scripts/install.sh --extension-id <your-extension-id>
# or: ./dist/dlm-linux-amd64 --install --extension-id <your-extension-id>
```

```powershell
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -ExtensionId <your-extension-id>
# or: .\dist\dlm-windows-amd64.exe --install --extension-id <your-extension-id>
```

Default Windows PowerShell execution policy may block `.ps1` scripts unless run with `-ExecutionPolicy Bypass`; calling `.\dist\dlm-windows-amd64.exe --install` directly does not require it.

Helper script options:

| Script | Flags |
|--------|--------|
| `scripts/install.sh` | `--install` (default), `--uninstall`, `--status`, `--build`, `--extension-id <id>`, `--binary <path>`, `-h` / `--help` |
| `scripts/install.ps1` | `-Uninstall`, `-Status`, `-ExtensionId <id>`, `-Binary <path>` |

</details>

<details>
<summary>Local API and builds</summary>

Local API clients send `Authorization: Bearer <token>`. Browser WebSocket clients offer the `velox` and `auth.<token>` subprotocols. For browser requests the daemon accepts its own origin and Chromium extension origins, and still requires the token. Native clients can authenticate without an `Origin` header.

```bash
./scripts/build.sh
```

This runs the Node.js UI and extension tests and `go test -race ./...`, then generates:
- `dist/dlm-linux-amd64`
- `dist/dlm-windows-amd64.exe`
- `dist/velox-extension.zip`

</details>

## Contributions and license

[Report a problem](https://github.com/Geek-Cheth/Velox-Download-Manager/issues/new/choose) or read [CONTRIBUTING.md](CONTRIBUTING.md) to run tests and submit a patch. Please use fictional filenames and remove private links from reports.

Copyright © 2026 Geek-Cheth and Velox contributors. Velox is free software licensed under the [GNU General Public License, version 3 only](LICENSE) (`GPL-3.0-only`). It is distributed without warranty. Each release includes links to the corresponding source code and build scripts.
