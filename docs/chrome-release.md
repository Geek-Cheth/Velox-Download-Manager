# Chrome Web Store release checklist

The extension is a companion, not a standalone downloader. Do not submit it while the desktop download, setup guide or privacy notice is inaccessible to reviewers.

## Prepare a draft

1. Velox uses [GPL-3.0-only](../LICENSE). Verify that the matching source, build scripts and license are accessible from the public release.
2. Check the [developer dashboard](https://chrome.google.com/webstore/devconsole/) for an existing item. Use that item for updates, incrementing the `manifest.json` version. Only the owner should complete registration, pay fees, or accept agreements.
3. Run the [contributor checks](../CONTRIBUTING.md), then `python3 scripts/package-store.py`. Upload only `dist/velox-store.zip` as a draft. It omits the development key. Never upload signing keys, `.crx` files, executables, or the repository as the extension.
4. Record the **store-assigned extension ID**. It may differ from the development ID. Register it on both test machines with `dlm --install --extension-id STORE_ID`, using the actual executable and ID. Ensure the public installer allows the store ID and that the instructions match before release.
5. Publish the desktop builds, setup instructions, support contact and [privacy notice](../PRIVACY.md) at stable public URLs. Check them signed out. Test clean installation and updates on Windows and Linux. Verify pause, resume, speed limits, browser fallback, toolbar, side panel, and expired link replacement with test files.
6. Provide screenshots of the real extension with fictional filenames and no private data, a 128px icon, promotional assets required by the dashboard, and setup instructions for reviewers. Complete the data, distribution and account disclosures, then submit for review. Submission is not approval.

## Listing draft

**Name:** Velox Download Manager

**Summary:** Pause, resume and manage downloads in Chrome. Requires the Velox desktop app for Windows or Linux.

**Description:** Manage your downloads from the Chrome toolbar or side panel. Paste a link, pause a file, adjust its speed or replace an expired link. Resume support depends on the website. Velox runs on your computer and requires the free-standing desktop app for Windows or Linux x64. Install the app and connect it to Chrome before using the extension.

**Single purpose:** Send user-selected web downloads to the local Velox desktop app and manage their progress.

## Permissions and data

| Access | Why it is used |
| --- | --- |
| `downloads` | Receive file details and cancel Chrome's copy after the desktop app accepts a handoff. |
| `cookies`, HTTP and HTTPS sites | Support signed-in downloads from user-selected sites, identify the source of a replacement link and contact the local app. |
| `nativeMessaging` | Start and connect to the installed Velox app. |
| `storage` | Remember preferences and the temporary link-replacement context. |
| `contextMenus`, `sidePanel` | Offer a right-click action and a persistent download list. |
| `notifications`, `alarms` | Report download events and periodically check the desktop connection. |

Review the disclosure form against actual behavior. Account for URLs, page context, cookies, filenames and local history even though Velox has no hosted backend. All executable extension code is bundled locally.
