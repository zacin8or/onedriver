# onedriver desktop integration for GNOME Files (Nautilus).
#
# - Sync status emblems (cloud / local / always-kept / syncing / error)
# - Right-click: "Always keep on this device", "Stop keeping on this device",
#   "Free up space"
# - Cloud folder icon on the mountpoint, and on its sidebar bookmark
#
# Talks to onedriver's D-Bus service (io.github.onedriver.Sync). Status lookups
# are batched and asynchronous so they never block the Files UI thread.
#
# Install: copy to ~/.local/share/nautilus-python/extensions/ and run
# `nautilus -q`. Icons: desktop/icons/emblem-* -> ~/.local/share/icons/hicolor/scalable/emblems/,
# folder-onedriver*.svg -> ~/.local/share/icons/hicolor/scalable/places/ (symbolic too:
# hicolor does not index symbolic/places).

import os

import gi

gi.require_version("Nautilus", "4.1")
gi.require_version("Gtk", "4.0")
from gi.repository import Gio, GLib, GObject, Gtk, Nautilus

BUS_NAME = "io.github.onedriver.Sync"
OBJ_PATH = "/io/github/onedriver/Sync"
IFACE = "io.github.onedriver.Sync1"
CALL_TIMEOUT_MS = 3000
MENU_TIMEOUT_MS = 300  # menus are built synchronously; keep this short
MAX_MENU_FILES = 50
MAX_URI_CACHE = 50000
# First time a folder is shown, fetch all its children's statuses in one
# blocking call so the first paint already has emblems. Typically 5-10 ms;
# on timeout we fall back to background fetching.
DIR_PREFETCH_TIMEOUT_MS = 150
FOLDER_ICON = "folder-onedriver"
SIDEBAR_ICON = "folder-onedriver-symbolic"
SIDEBAR_CHECK_MS = 1000
# subtrees that can't contain the sidebar but can be huge (file views)
_SKIP_TYPES = ("NautilusFilesView", "NautilusGridView", "NautilusListView",
               "GtkGridView", "GtkListView", "GtkColumnView")


class OneDriverSync(GObject.GObject, Nautilus.InfoProvider, Nautilus.MenuProvider):
    def __init__(self):
        super().__init__()
        self.bus = Gio.bus_get_sync(Gio.BusType.SESSION, None)
        self.mounts = []  # mountpoint spellings, e.g. /var/home/u/OneDrive + /home/u/OneDrive
        # Status cache. Files asks for extension info one file at a time and
        # waits on each answer, and the async (IN_PROGRESS) handoff is
        # unreliable through nautilus-python, so update_file_info answers
        # synchronously from this cache and fetches misses in the background,
        # then invalidates the file so Files asks again.
        self.status = {}  # canonical path -> status ("" = unknown)
        self.wanted = set()  # paths to fetch in the next batch
        self.fetch_scheduled = False
        self.prefetched = set()  # folders whose children were bulk-fetched
        self.uris = {}  # canonical path -> uri Nautilus used, for invalidation
        self.bookmark_uris = set()  # file:// URIs of the mount, any spelling
        self.sidebars = {}  # id(window) -> (window, sidebar widget)
        self.sidebar_icon = Gio.ThemedIcon.new(SIDEBAR_ICON)
        self.sidebar_ok = True  # set False if this Files version won't cooperate
        self.sidebar_timer = 0
        self.early_uris = []  # local files seen before the mountpoint was known

        Gio.bus_watch_name_on_connection(
            self.bus, BUS_NAME, Gio.BusNameWatcherFlags.NONE,
            self._on_name_appeared, self._on_name_vanished,
        )
        self.bus.signal_subscribe(
            None, IFACE, "StatusChanged", OBJ_PATH, None,
            Gio.DBusSignalFlags.NONE, self._on_status_changed,
        )
        # Know the mountpoint before Files lists anything, if onedriver is up.
        reply = self._call_sync("GetMountpoint", None)
        if reply:
            self._set_mount(reply[0])

    # ---- daemon presence ----

    def _on_name_appeared(self, conn, name, owner):
        def done(bus, res):
            try:
                (mount,) = bus.call_finish(res).unpack()
            except GLib.Error:
                return
            self._set_mount(mount)

        self._call("GetMountpoint", None, done)

    def _set_mount(self, mount):
        # mounts[0] is the canonical spelling the daemon uses in signals.
        # Also accept /home/... when /home is a symlink to /var/home.
        # (realpath of the parent dirs only, never inside the mount)
        canonical = os.path.join(os.path.realpath(os.path.dirname(mount)),
                                 os.path.basename(mount))
        mounts = [canonical]
        for home in (os.path.expanduser("~"), "/home/" + os.path.basename(os.path.expanduser("~"))):
            real_home = os.path.realpath(home)
            if canonical.startswith(real_home + "/"):
                alias = home + canonical[len(real_home):]
                if alias not in mounts:
                    mounts.append(alias)
        changed = mounts != self.mounts
        self.mounts = mounts
        self.bookmark_uris = {Gio.File.new_for_path(m).get_uri() for m in mounts}
        if self.sidebar_ok and not self.sidebar_timer:
            self.sidebar_timer = GLib.timeout_add(SIDEBAR_CHECK_MS, self._sidebar_tick)
        self._sidebar_tick()
        self._ensure_folder_icon(mount)
        if changed:
            # files Files showed before we knew the mountpoint
            early, self.early_uris = self.early_uris, []
            for uri in early:
                Nautilus.FileInfo.create_for_uri(uri).invalidate_extension_info()
            self._invalidate_all()

    @staticmethod
    def _ensure_folder_icon(mount):
        # Give the mount folder the cloud folder icon unless the user already
        # picked a custom icon. Stored in GVfs metadata, not on the mount.
        f = Gio.File.new_for_path(mount)

        def got(f, res):
            try:
                info = f.query_info_finish(res)
            except GLib.Error:
                return
            if info.get_attribute_string("metadata::custom-icon"):
                return  # user's (or our) icon already set
            name = info.get_attribute_string("metadata::custom-icon-name")
            if name and name != FOLDER_ICON:
                return
            # Files only honours metadata::custom-icon (a file URI) for folders
            icon_path = None
            for d in [GLib.get_user_data_dir()] + list(GLib.get_system_data_dirs()):
                p = os.path.join(d, "icons/hicolor/scalable/places", FOLDER_ICON + ".svg")
                if os.path.exists(p):
                    icon_path = p
                    break
            if icon_path is None:
                return
            info = Gio.FileInfo()
            info.set_attribute_string("metadata::custom-icon",
                                      Gio.File.new_for_path(icon_path).get_uri())
            f.set_attributes_async(info, Gio.FileQueryInfoFlags.NONE,
                                   GLib.PRIORITY_LOW, None, lambda f, r: None)

        f.query_info_async("metadata::custom-icon-name,metadata::custom-icon",
                           Gio.FileQueryInfoFlags.NONE, GLib.PRIORITY_LOW, None, got)

    # ---- sidebar bookmark icon ----
    #
    # Files has no API for this: bookmarks always get a generic folder icon in
    # the sidebar. Its sidebar rows (NautilusSidebarRow) do have a writable
    # "start-icon" property, so we find the row for the mount and set it. If a
    # future Files version changes this, it silently does nothing.

    def _sidebar_tick(self):
        if not self.sidebar_ok:
            return GLib.SOURCE_REMOVE
        try:
            self._apply_sidebar_icons()
        except Exception as e:  # never let this break Files
            print("onedriver-sync: sidebar icon disabled:", e)
            self.sidebar_ok = False
            self.sidebar_timer = 0
            return GLib.SOURCE_REMOVE
        return GLib.SOURCE_CONTINUE

    def _apply_sidebar_icons(self):
        if not self.bookmark_uris:
            return
        toplevels = Gtk.Window.get_toplevels()
        live = set()
        for i in range(toplevels.get_n_items()):
            win = toplevels.get_item(i)
            live.add(id(win))
            cached = self.sidebars.get(id(win))
            sidebar = cached[1] if cached and cached[0] is win else None
            if sidebar is None or sidebar.get_root() is not win:
                sidebar = self._find(win, "NautilusSidebar")
                if sidebar is None:
                    continue
                self.sidebars[id(win)] = (win, sidebar)
            self._fix_rows(sidebar)
        for key in list(self.sidebars):
            if key not in live:
                del self.sidebars[key]

    def _find(self, widget, type_name):
        name = type(widget).__gtype__.name
        if name == type_name:
            return widget
        if name in _SKIP_TYPES:
            return None
        child = widget.get_first_child()
        while child is not None:
            found = self._find(child, type_name)
            if found is not None:
                return found
            child = child.get_next_sibling()
        return None

    def _fix_rows(self, widget):
        if type(widget).__gtype__.name == "NautilusSidebarRow":
            if widget.get_property("uri") in self.bookmark_uris:
                icon = widget.get_property("start-icon")
                if not (isinstance(icon, Gio.ThemedIcon) and SIDEBAR_ICON in icon.get_names()):
                    widget.set_property("start-icon", self.sidebar_icon)
            return
        child = widget.get_first_child()
        while child is not None:
            self._fix_rows(child)
            child = child.get_next_sibling()

    def _on_name_vanished(self, conn, name):
        had = bool(self.mounts)
        self.mounts = []
        self.status.clear()
        self.prefetched.clear()
        if had:
            self._invalidate_all()

    def _invalidate_all(self):
        self.status.clear()
        self.prefetched.clear()
        for uri in list(self.uris.values()):
            Nautilus.FileInfo.create_for_uri(uri).invalidate_extension_info()

    def _on_status_changed(self, conn, sender, path, iface, signal, params):
        (paths,) = params.unpack()
        stale = [p for p in paths if p in self.status]
        for p in stale:
            # keep showing the old emblem until the new status arrives
            self.wanted.add(p)
        if stale:
            self._schedule_fetch()

    # ---- helpers ----

    def _call(self, method, params, callback, timeout=CALL_TIMEOUT_MS):
        self.bus.call(
            BUS_NAME, OBJ_PATH, IFACE, method, params, None,
            Gio.DBusCallFlags.NO_AUTO_START, timeout, None, callback,
        )

    def _call_sync(self, method, params, timeout=MENU_TIMEOUT_MS):
        try:
            return self.bus.call_sync(
                BUS_NAME, OBJ_PATH, IFACE, method, params, None,
                Gio.DBusCallFlags.NO_AUTO_START, timeout, None,
            ).unpack()
        except GLib.Error:
            return None

    def _path_in_mount(self, file):
        # Pure string matching: this runs on the Files UI thread, and any
        # syscall on the FUSE mount (even lstat) can block on onedriver.
        if not self.mounts or file.get_uri_scheme() != "file":
            return None
        loc = file.get_location()
        path = loc.get_path() if loc else None
        if not path:
            return None
        canonical = self.mounts[0]
        for m in self.mounts:
            if path == m:
                return canonical
            if path.startswith(m + "/"):
                return canonical + path[len(m):]
        return None

    # ---- emblems ----

    def update_file_info(self, file):
        path = self._path_in_mount(file)
        if path is None:
            if not self.mounts and file.get_uri_scheme() == "file" \
                    and len(self.early_uris) < 5000:
                self.early_uris.append(file.get_uri())
            return
        if len(self.uris) > MAX_URI_CACHE:
            self.uris.clear()
            self.status.clear()
            self.prefetched.clear()
        self.uris[path] = file.get_uri()
        status = self.status.get(path)
        if status is None:
            # pass the folder as Files spells it (/home vs /var/home): onedriver
            # writes thumbnails for the spelling in use
            loc = file.get_location()
            shown = os.path.dirname(loc.get_path()) if loc else None
            self._prefetch_dir(os.path.dirname(path), shown)
            status = self.status.get(path)
        if status is None:
            self.wanted.add(path)
            self._schedule_fetch()
        elif status:
            file.add_emblem("emblem-onedriver-" + status)

    def _prefetch_dir(self, parent, shown=None):
        if parent in self.prefetched or not parent.startswith(self.mounts[0]):
            return
        self.prefetched.add(parent)  # once; later changes arrive via signals
        reply = self._call_sync("GetChildrenStatus", GLib.Variant("(s)", (shown or parent,)),
                                timeout=DIR_PREFETCH_TIMEOUT_MS)
        if not reply:
            return
        names, statuses = reply
        for name, st in zip(names, statuses):
            self.status[parent + "/" + name] = st

    def _schedule_fetch(self):
        if not self.fetch_scheduled:
            self.fetch_scheduled = True
            GLib.timeout_add(50, self._fetch)

    def _fetch(self):
        self.fetch_scheduled = False
        if not self.mounts or not self.wanted:
            self.wanted.clear()
            return GLib.SOURCE_REMOVE
        batch = list(self.wanted)
        self.wanted.clear()

        def done(bus, res):
            try:
                (statuses,) = bus.call_finish(res).unpack()
            except GLib.Error:
                return  # daemon gone; the name watcher resets state
            for p, st in zip(batch, statuses):
                if self.status.get(p) == st:
                    continue
                self.status[p] = st
                uri = self.uris.get(p)
                if uri:
                    Nautilus.FileInfo.create_for_uri(uri).invalidate_extension_info()

        self._call("GetStatus", GLib.Variant("(as)", (batch,)), done)
        return GLib.SOURCE_REMOVE

    # ---- context menu ----

    def get_file_items(self, files):
        paths = [self._path_in_mount(f) for f in files]
        if not files or any(p is None for p in paths) or len(paths) > MAX_MENU_FILES:
            return []
        return self._items(paths, "OneDriverSync::sel")

    def get_background_items(self, folder):
        path = self._path_in_mount(folder)
        if path is None:
            return []
        return self._items([path], "OneDriverSync::bg")

    def _items(self, paths, prefix):
        infos = []
        for p in paths:
            info = self._call_sync("GetItemInfo", GLib.Variant("(s)", (p,)))
            if info is None:
                return []  # daemon not responding; don't offer actions
            infos.append(info)  # (status, pinned_direct, pinned_inherited)

        items = []
        all_kept = all(inherited for _, _, inherited in infos)
        any_direct = any(direct for _, direct, _ in infos)
        only_inherited = all(inherited and not direct for _, direct, inherited in infos)

        if not all_kept:
            keep = Nautilus.MenuItem(
                name=prefix + "::keep",
                label="Always Keep on This Device",
                tip="Download now and keep available offline",
            )
            keep.connect("activate", self._run, "Pin", paths)
            items.append(keep)
        if any_direct:
            unkeep = Nautilus.MenuItem(
                name=prefix + "::unkeep",
                label="Stop Keeping on This Device",
                tip="Downloaded files stay until you free up space",
            )
            unkeep.connect("activate", self._run, "Unpin", paths)
            items.append(unkeep)

        has_local = any(s in ("local", "pinned", "syncing", "error") for s, _, _ in infos)
        free = Nautilus.MenuItem(
            name=prefix + "::free",
            label="Free Up Space",
            tip=(
                "A parent folder is set to always keep on this device"
                if only_inherited
                else "Remove downloaded copies; files stay available online"
            ),
            sensitive=has_local and not only_inherited,
        )
        free.connect("activate", self._run, "FreeSpace", paths)
        items.append(free)
        return items

    def _run(self, _item, method, paths):
        for p in paths:
            self._call(method, GLib.Variant("(s)", (p,)), self._ignore, timeout=-1)

    @staticmethod
    def _ignore(bus, res):
        try:
            bus.call_finish(res)
        except GLib.Error as e:
            print("onedriver-sync:", e.message)
