# Velox privacy notice

Velox Download Manager uses a browser extension and a desktop app to download files you choose. Neither component sends download history to a Velox server. There is no Velox sign-in, advertising or analytics.

## What happens when you download

Automatic handling is off on fresh installations. When you enable it, the extension checks new downloads and passes eligible HTTP and HTTPS downloads to the desktop app on this computer. You can also choose **Download with Velox** from a link's context menu. The extension leaves private-window downloads in the browser.

- The desktop app receives the file address, filename, available source page or referrer, browser identification and cookies for the download address. This lets the site recognize a signed-in download. The app contacts the download site and follows its redirects. The site receives normal request information, including your IP address.
- To replace an expired link, Velox can open the original page and compare a new download with the waiting file. It may check the source tab, opener or active tab and compare site addresses and filenames. The extension stores temporary matching details in browser session storage. Matching stops after 30 minutes or when canceled.
- Desktop notifications may display filenames. Anyone who can see your screen may see them.

## Local data and controls

Velox saves settings, addresses (which can contain private query parameters), filenames, paths, progress and other download details in `state.json`. By default this is in `~/.config/velox-dm` on Linux or `%APPDATA%\velox-dm` on Windows. This folder can also contain diagnostic logs and `api.token`, a key for access to the local app. Do not share this folder. The dashboard keeps its key for the tab's session.

The desktop app keeps captured cookie and authorization headers in memory, not in saved history. You may need a new link after restarting. Downloaded files and unfinished `.dlmpart` files are stored in the selected download folder. The extension stores preferences such as its local connection address and theme in the browser.

- Turn off **Use Velox for browser downloads** to stop automatic handling. Explicit downloads and requests to replace a link are separate actions.
- Remove individual history entries or clear finished and canceled downloads from the dashboard. Removing unfinished entries discards partial files. Keeping a finished file is the default.
- For a complete local reset, remove the extension, stop the desktop app, and delete its settings folder. This removes all saved progress and keys. Remove any remaining downloads or partial files separately.

Velox uses download information only to manage and recover your downloads. It does not sell your data, use it for advertising or send it to an analytics service.

Questions? Contact the [project maintainer through GitHub Issues](https://github.com/Geek-Cheth/Velox-Download-Manager/issues/new/choose). Do not post private links, cookies, access keys or download logs publicly.
