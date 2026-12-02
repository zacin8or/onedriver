# onedriver desktop integration (GNOME)

This fork adds OneDrive-for-Windows-style integration to onedriver on GNOME.

- **Sync status badges** in Files (Nautilus): online only, downloaded, always
  kept on this device, syncing, error. Folders show the combined status of the
  contents onedriver knows about.
- **Right-click actions:** *Always Keep on This Device* (downloads now, and
  keeps new files in that folder downloaded), *Stop Keeping on This Device*,
  *Free Up Space*.
- **Top-bar indicator** (GNOME Shell extension): what's syncing (live, with
  progress bars), recent activity and errors. Click an entry to show it in
  Files.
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
| `GetTransfers()` | `→ a(sssutttb)` | in-flight transfers: (path, kind, program, pid, bytes done, bytes total, elapsed ms, foreground). foreground means a program is blocked opening the file. Upload byte counts aren't tracked |
| `CancelTransfer(s path)` | `→ b` | cancels a download |
| `StatusChanged(as paths)` | signal | changed paths plus their ancestors, at most twice a second |
| `TransfersChanged()` | signal | a transfer started or finished (sent immediately; poll `GetTransfers` for progress) |

Go side: `fs/sync_status.go` (status, pins, activity), `fs/content_verify.go`,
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
- onedriver downloads a whole file whenever anything opens it. Anything that
  reads file contents (indexers, thumbnailers, MIME sniffing of files with
  unknown extensions) will download those files. onedriver's debug log now
  includes `pid` and `comm` on every `Open`, so you can see which program did it.
- Icons: emblems and tray icons are original flat designs with a uniform 2 px
  stroke. The folder icons use the Adwaita folder and its
  `weather-overcast-symbolic` cloud (CC-BY-SA 3.0, GNOME Project).
