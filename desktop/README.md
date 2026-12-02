# onedriver desktop integration (GNOME)

This fork adds OneDrive-for-Windows-style integration to onedriver on GNOME.

- **Sync status badges** in Files (Nautilus): online only, downloaded, always
  kept on this device, waiting to download, syncing, error. Folders show the combined status of the
  contents onedriver knows about.
- **Right-click actions:** *Always Keep on This Device* (downloads now, and
  keeps new files in that folder downloaded), *Stop Keeping on This Device*,
  *Free Up Space*.
- **Top-bar indicator** (GNOME Shell extension): what's syncing (live, with
  progress bars), files waiting to download (three shown, the rest behind
  *Show more*), recent activity and errors, in a scrollable menu. Click an
  entry to show it in Files.
- **Thumbnails without downloads:** folders get OneDrive's own thumbnails
  written into GNOME's thumbnail cache, and thumbnail tools are stopped from
  downloading whole files. Clip Studio (`.clip`) and Blender (`.blend`) files
  show the preview saved inside them; for files not on this device only the
  part holding it is downloaded (the last few MB of a `.clip`, the first
  256 KB of a `.blend`).
- **Settings window** (top-bar menu → *Settings*): thumbnail behaviour, how
  often kept folders are checked, the download card, and storage: space used
  by downloaded files and thumbnails, with *Free Up Space* (everything except
  kept, open or unsynced files), *Clear* thumbnails and *Refresh* folder
  listings.
- **Download card:** when a program opens a file that isn't downloaded yet and
  the download takes more than half a second, a small card appears under the
  top bar with the program, progress, time left and a Cancel button. Cancelling
  makes the program's open fail with "Operation canceled". Background readers
  (thumbnailers, the indexer, Files itself) never show the card.
- **Cloud folder icon** on the mount folder and on its sidebar bookmark.

It also fixes performance problems in onedriver itself:

- `statfs` made a round trip to Microsoft Graph (~1 s) on every call. Files
  calls it a lot, so browsing ran below 1 fps. Quota info is now cached for 60 s
  and refreshed in the background.
- Every `open()` re-hashed the whole cached file (2+ s for a 350 MB video)
  while holding the inode lock, which also blocked `stat()` on that file. Files
  opens files repeatedly to sniff their MIME type. Verified content is now
  remembered (by size, mtime and hash), and the record survives restarts.
- Folder listings survive restarts: onedriver resumes change tracking where it
  stopped and catches up on remote changes, instead of listing every folder
  from the server again (a 2,000-item folder: 33 s → 0.09 s after a restart).
  If the saved change link has expired, it falls back to listing on demand.
- Listings request 1,000 items per page with only the fields onedriver uses
  (about 4x faster for big folders), and opening a folder lists its subfolders
  in parallel, since file managers count each subfolder's items before
  showing badges.
- Downloads stream to disk instead of buffering 10 MB chunks in memory, skip a
  metadata round trip before starting, resume after a dropped connection, and
  only time out when stalled (no data for 60 s) rather than after 60 s total.

## Build and install

```sh
desktop/build.sh        # builds ./onedriver in a Fedora container (podman)
desktop/install.sh      # installs for the current user and restarts mounts
desktop/install.sh --uninstall
```

`install.sh` points the `onedriver@.service` user units at
`~/.local/bin/onedriver-desktop`. It also adds `OneDrive` to the GNOME indexer's
ignored directories, because indexing opens (and so downloads) every file. Log
out and back in once to load the top-bar extension (GNOME on Wayland only finds
new extensions at login).

Requirements: GNOME 49–51, Files with `nautilus-python` 4.x.

## How it fits together

```
onedriver (Go) ── D-Bus io.github.onedriver.Sync ──┬── Files extension (Python)
                                                    └── Shell extension (GJS)
```

D-Bus API: bus name `io.github.onedriver.Sync`, object
`/io/github/onedriver/Sync`, interface `io.github.onedriver.Sync1`. All paths
are absolute and under the mountpoint.

| Member | Signature | Notes |
|---|---|---|
| `GetMountpoint()` | `→ s` | canonical mount path (symlinks resolved) |
| `GetStatus(as paths)` | `→ as` | `cloud`, `local`, `pinned`, `syncing`, `error`, or `""` if not cached. Answered from memory, never touches the network |
| `GetChildrenStatus(s dir)` | `→ (as names, as statuses)` | every cached child in one call; Files uses it the first time a folder is shown |
| `GetItemInfo(s path)` | `→ (s status, b pinned, b pinned_by_parent)` | for menus |
| `Pin(s path)` / `Unpin(s path)` | | pins persist in onedriver's database |
| `FreeSpace(s path)` | `→ t bytes` | skips open files and files with pending uploads |
| `GetActivity()` | `→ (b online, a(sssx) active, a(sssx) recent)` | entries are (path, kind, detail, unix time) |
| `GetTransfers()` | `→ (a(sssutttb), u queued)` | in-flight transfers: (path, kind, program, pid, bytes done, bytes total, elapsed ms, foreground), then up to 500 queued downloads (kind `queued`), plus the full queue length. foreground means a program is blocked opening the file. Upload byte counts aren't tracked |
| `CancelTransfer(s path)` | `→ b` | cancels a download |
| `StatusChanged(as paths)` | signal | changed paths plus their ancestors, at most twice a second |
| `TransfersChanged()` | signal | a transfer started or finished, or the queue changed (sent immediately; poll `GetTransfers` for progress) |
| `GetSettings()` | `→ a{sv}` | `cloudThumbnails` b, `blockThumbnailers` b, `embeddedPreviews` b, `pinCheckMinutes` i |
| `SetSetting(s key, v value)` | | saved in onedriver's database |
| `SettingsChanged(a{sv})` | signal | after `SetSetting` |
| `GetCacheUsage()` | `→ (t, t, t, t, t, t)` | downloaded bytes/files, kept bytes/files, thumbnail bytes/files |
| `ClearCache(s what)` | `→ t bytes` | `downloads` (not kept/open/unsynced), `thumbnails`, `listings` |

Go side: `fs/sync_status.go` (status, pins, queue, activity),
`fs/thumbnails.go` and `fs/thumbs_embedded.go` (thumbnail cache seeding),
`fs/desktop_settings.go`, `fs/content_verify.go`,
`fs/drive_cache.go`, `cmd/onedriver/dbus.go`.

## Notes

- Files has no API for header-bar buttons or sidebar icons. The sidebar cloud
  is set by finding the bookmark's `NautilusSidebarRow` and setting its
  `start-icon`. If a Files update changes that, it quietly falls back to the
  plain folder icon.
- The Files extension answers status requests from a local cache. The first
  time a folder is shown it fetches all of that folder's statuses in one quick
  blocking call (about 5–10 ms), so the first draw already has badges. Later
  changes arrive through `StatusChanged` and are fetched in the background. The async
  `update_file_info_full` handoff didn't work reliably through nautilus-python
  and stalled Files' per-directory extension queue.
- Thumbnails: when a folder is listed, onedriver writes PNGs into
  `~/.cache/thumbnails/{normal,large,x-large}` in the freedesktop format, for
  both `/home/...` and `/var/home/...` spellings of the path. A thumbnail tool
  that opens a file that isn't downloaded anyway (detected by process name,
  or by being sandboxed by bwrap under Files) waits for onedriver's
  thumbnail, then gets an I/O error instead of the file. Downloaded files are
  left to the normal thumbnail tools, except `.clip`/`.blend`, which GNOME
  has none for.
- Opening a file no longer downloads it. Small reads (GIO sniffing the first
  4 KB of every `.png` to work out its type, file manager plugins such as
  rom-properties reading headers) are served with HTTP range requests in
  128 KB blocks. The whole file is downloaded once a program reads straight
  through past the first block, or has read more than 1 MB by range. When a
  folder is listed, the first block of files GIO will sniff is fetched in
  parallel. Opening for writing still downloads first. onedriver's debug log
  includes `pid` and `comm` on every `Open`.
- Icons: emblems and tray icons are original flat designs with a uniform 2 px
  stroke. The folder icons use the Adwaita folder and its
  `weather-overcast-symbolic` cloud (CC-BY-SA 3.0, GNOME Project).
