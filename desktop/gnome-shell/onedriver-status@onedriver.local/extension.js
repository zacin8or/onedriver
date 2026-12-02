// onedriver status indicator: top-bar icon with syncing / recent activity,
// plus a progress card when a program is waiting for a file to download.
// Talks to onedriver's D-Bus service (io.github.onedriver.Sync).

import Clutter from 'gi://Clutter';
import GObject from 'gi://GObject';
import GLib from 'gi://GLib';
import Gio from 'gi://Gio';
import Shell from 'gi://Shell';
import St from 'gi://St';

import {Extension} from 'resource:///org/gnome/shell/extensions/extension.js';
import * as Main from 'resource:///org/gnome/shell/ui/main.js';
import * as PanelMenu from 'resource:///org/gnome/shell/ui/panelMenu.js';
import * as PopupMenu from 'resource:///org/gnome/shell/ui/popupMenu.js';

const BUS_NAME = 'io.github.onedriver.Sync';
const OBJ_PATH = '/io/github/onedriver/Sync';
const IFACE = 'io.github.onedriver.Sync1';
const MAX_ACTIVE = 8;
const MAX_RECENT = 10;
const POLL_SECONDS = 20; // online/offline has no signal
const TRANSFER_POLL_MS = 150; // while anything is transferring
const QUEUE_PREVIEW = 3; // queued items shown before "Show more"
const QUEUE_EXPANDED_MAX = 100; // queued items listed when expanded
const BAR_WIDTH = 220;
const CARD_BAR_WIDTH = 270;

// Programs that read files in the background. Their downloads go in the menu
// list but never pop up the card.
const BACKGROUND = /thumbnail|glycin|localsearch|tracker|nautilus|gvfs|gst-|bwrap|ffmpeg|baloo|gnome-shell|xdg-desktop|gdk-pixbuf|totem-video|pool-/i;

const KIND = {
    upload: {icon: 'go-up-symbolic', verb: 'Uploaded', doing: 'Uploading'},
    download: {icon: 'go-down-symbolic', verb: 'Downloaded', doing: 'Downloading'},
    queued: {icon: 'content-loading-symbolic', doing: 'Waiting to download'},
    freed: {icon: 'edit-clear-symbolic', verb: 'Freed up space'},
    cancelled: {icon: 'process-stop-symbolic', verb: 'Download cancelled'},
    error: {icon: 'dialog-warning-symbolic', verb: 'Failed'},
};

function basename(p) {
    return GLib.path_get_basename(p);
}

function ago(unix) {
    const s = Math.max(0, Math.floor(Date.now() / 1000) - unix);
    if (s < 60)
        return 'just now';
    if (s < 3600)
        return `${Math.floor(s / 60)} min ago`;
    if (s < 86400)
        return `${Math.floor(s / 3600)} h ago`;
    return `${Math.floor(s / 86400)} d ago`;
}

function duration(sec) {
    sec = Math.ceil(sec);
    if (sec < 60)
        return `${sec} s`;
    if (sec < 3600)
        return `${Math.floor(sec / 60)} min ${sec % 60} s`;
    return `${Math.floor(sec / 3600)} h ${Math.floor(sec / 60) % 60} min`;
}

// One transfer as reported by GetTransfers.
function parseTransfer([path, kind, program, pid, done, total, elapsedMs, foreground]) {
    return {path, kind, program, pid, done, total, elapsedMs, foreground};
}

function sizeText(t) {
    if (t.kind !== 'download' || !t.total)
        return '';
    let text = `${GLib.format_size(t.done)} of ${GLib.format_size(t.total)}`;
    const secs = t.elapsedMs / 1000;
    if (secs > 1 && t.done > 0 && t.done < t.total) {
        const rate = t.done / secs;
        text += ` · ${duration((t.total - t.done) / rate)} left`;
    }
    return text;
}

function appForTransfer(t) {
    if (!t.pid)
        return null;
    const app = Shell.WindowTracker.get_default().get_app_from_pid(t.pid);
    return app && app.get_id() !== 'org.gnome.Nautilus.desktop' ? app : null;
}

function programName(t, app) {
    if (app)
        return app.get_name();
    return (t.program || 'A program').replace(/\.exe$/i, '');
}

function wantsCard(t) {
    if (t.kind !== 'download' || !t.foreground)
        return false;
    if (appForTransfer(t))
        return true;
    return !!t.program && !BACKGROUND.test(t.program);
}

const ProgressBar = GObject.registerClass(
class ProgressBar extends St.Widget {
    _init(width) {
        super._init({style_class: 'onedriver-bar', width, x_align: Clutter.ActorAlign.START});
        this._barWidth = width;
        this._fill = new St.Widget({style_class: 'onedriver-bar-fill'});
        this.add_child(this._fill);
    }

    setFraction(f) {
        if (f === null) {
            this._fill.add_style_class_name('onedriver-bar-unknown');
            this._fill.width = this._barWidth;
        } else {
            this._fill.remove_style_class_name('onedriver-bar-unknown');
            this._fill.width = Math.round(this._barWidth * Math.min(1, Math.max(0, f)));
        }
    }
});

function cancelButton(onClick) {
    const button = new St.Button({
        style_class: 'onedriver-cancel',
        child: new St.Icon({icon_name: 'window-close-symbolic', icon_size: 16}),
        y_align: Clutter.ActorAlign.CENTER,
        accessible_name: 'Cancel download',
    });
    button.connect('clicked', onClick);
    return button;
}

// Row in the menu's "Syncing" section.
const TransferItem = GObject.registerClass(
class TransferItem extends PopupMenu.PopupBaseMenuItem {
    _init(t, relDir, onCancel) {
        super._init({style_class: 'onedriver-activity-item'});
        this._relDir = relDir;
        this.add_child(new St.Icon({
            icon_name: KIND[t.kind]?.icon ?? 'emblem-synchronizing-symbolic',
            style_class: 'popup-menu-icon',
        }));
        const box = new St.BoxLayout({orientation: Clutter.Orientation.VERTICAL, x_expand: true, width: BAR_WIDTH, style_class: 'onedriver-rows'});
        box.add_child(new St.Label({text: basename(t.path), style_class: 'onedriver-title'}));
        this._bar = new ProgressBar(BAR_WIDTH);
        box.add_child(this._bar);
        this._sub = new St.Label({style_class: 'onedriver-subtitle'});
        box.add_child(this._sub);
        this.add_child(box);
        if (t.kind === 'download')
            this.add_child(cancelButton(onCancel));
        this.update(t);
    }

    update(t) {
        const doing = KIND[t.kind]?.doing ?? 'Syncing';
        const size = sizeText(t);
        this._sub.text = size ? `${doing} · ${size}` : `${doing} · ${this._relDir}`;
        this._bar.visible = t.kind === 'download';
        this._bar.setFraction(t.total ? t.done / t.total : null);
    }
});

// Row in the download card.
const CardRow = GObject.registerClass(
class CardRow extends St.BoxLayout {
    _init(t, onCancel) {
        super._init({style_class: 'onedriver-card-row'});
        const app = appForTransfer(t);
        let gicon = app?.get_icon();
        if (!gicon) {
            const [type] = Gio.content_type_guess(t.path, null);
            gicon = Gio.content_type_get_icon(type);
        }
        this._program = programName(t, app);
        this.add_child(new St.Icon({gicon, icon_size: 32, y_align: Clutter.ActorAlign.CENTER}));
        const box = new St.BoxLayout({orientation: Clutter.Orientation.VERTICAL, x_expand: true, width: CARD_BAR_WIDTH, style_class: 'onedriver-rows'});
        box.add_child(new St.Label({text: `Downloading ${basename(t.path)}`, style_class: 'onedriver-title'}));
        this._bar = new ProgressBar(CARD_BAR_WIDTH);
        box.add_child(this._bar);
        this._sub = new St.Label({style_class: 'onedriver-subtitle'});
        box.add_child(this._sub);
        this.add_child(box);
        this.add_child(cancelButton(onCancel));
        this.update(t);
    }

    update(t) {
        const size = sizeText(t);
        this._sub.text = size
            ? `${this._program} is waiting · ${size}`
            : `${this._program} is waiting`;
        this._bar.setFraction(t.total ? t.done / t.total : null);
    }
});

// Small card under the top bar listing downloads a program is blocked on.
const DownloadCard = GObject.registerClass(
class DownloadCard extends St.BoxLayout {
    _init(anchor, settings, onCancel) {
        super._init({
            style_class: 'onedriver-card',
            orientation: Clutter.Orientation.VERTICAL,
            visible: false,
            opacity: 0,
        });
        this._anchor = anchor;
        this._settings = settings;
        this._onCancel = onCancel;
        this._rows = new Map();
        Main.layoutManager.addTopChrome(this);
    }

    update(transfers) {
        const enabled = this._settings.get_boolean('show-download-card');
        const delay = this._settings.get_int('download-card-delay');
        const shown = enabled
            ? transfers.filter(t => wantsCard(t) && t.elapsedMs >= delay)
            : [];
        const keep = new Set(shown.map(t => t.path));
        for (const [path, row] of this._rows) {
            if (!keep.has(path)) {
                row.destroy();
                this._rows.delete(path);
            }
        }
        for (const t of shown) {
            const row = this._rows.get(t.path);
            if (row) {
                row.update(t);
            } else {
                const r = new CardRow(t, () => this._onCancel(t.path));
                this._rows.set(t.path, r);
                this.add_child(r);
            }
        }
        this._setShown(this._rows.size > 0);
    }

    _setShown(show) {
        if (show) {
            this._place();
            if (this._shown)
                return;
            this._shown = true;
            this.remove_all_transitions();
            this.show();
            this.ease({opacity: 255, duration: 150, mode: Clutter.AnimationMode.EASE_OUT_QUAD});
        } else if (this._shown) {
            this._shown = false;
            this.remove_all_transitions();
            this.ease({
                opacity: 0,
                duration: 200,
                mode: Clutter.AnimationMode.EASE_OUT_QUAD,
                onComplete: () => this.hide(),
            });
        }
    }

    _place() {
        const monitor = Main.layoutManager.primaryMonitor;
        if (!monitor)
            return;
        const [, natWidth] = this.get_preferred_width(-1);
        const [ax] = this._anchor.get_transformed_position();
        const center = ax + this._anchor.width / 2;
        const margin = 8;
        const x = Math.min(Math.max(center - natWidth / 2, monitor.x + margin),
            monitor.x + monitor.width - natWidth - margin);
        this.set_position(Math.round(x), monitor.y + Main.panel.height + margin);
    }

    destroy() {
        this._rows.clear();
        Main.layoutManager.removeChrome(this);
        super.destroy();
    }
});

// Menu row that runs a callback without closing the menu.
const ToggleItem = GObject.registerClass(
class ToggleItem extends PopupMenu.PopupBaseMenuItem {
    _init(text, onToggle) {
        super._init({style_class: 'onedriver-toggle'});
        this.label = new St.Label({text, x_expand: true});
        this.add_child(this.label);
        this._icon = new St.Icon({icon_name: 'pan-down-symbolic', style_class: 'popup-menu-icon'});
        this.add_child(this._icon);
        this._onToggle = onToggle;
    }

    setExpanded(expanded, text) {
        this.label.text = text;
        this._icon.icon_name = expanded ? 'pan-up-symbolic' : 'pan-down-symbolic';
    }

    activate(_event) {
        this._onToggle();
    }
});

const ActivityItem = GObject.registerClass(
class ActivityItem extends PopupMenu.PopupBaseMenuItem {
    _init(iconName, title, subtitle, isError) {
        super._init({style_class: 'onedriver-activity-item'});
        this.add_child(new St.Icon({
            icon_name: iconName,
            style_class: isError ? 'popup-menu-icon onedriver-error' : 'popup-menu-icon',
        }));
        const box = new St.BoxLayout({orientation: Clutter.Orientation.VERTICAL, x_expand: true});
        box.add_child(new St.Label({text: title, style_class: 'onedriver-title'}));
        box.add_child(new St.Label({text: subtitle, style_class: 'onedriver-subtitle'}));
        this.add_child(box);
    }
});

const Indicator = GObject.registerClass(
class Indicator extends PanelMenu.Button {
    _init(ext) {
        super._init(0.5, 'OneDrive');
        this._ext = ext;
        this._mount = null;
        this._running = false;
        this._online = true;
        this._recent = [];
        this._transfers = [];
        this._transferRows = new Map();
        this._refreshId = 0;
        this._transferPollId = 0;
        this._transferCallPending = false;

        this._icon = new St.Icon({style_class: 'system-status-icon'});
        this.add_child(this._icon);

        this._settings = ext.getSettings();
        this._queue = [];
        this._queueTotal = 0;
        this._queueExpanded = false;
        this._queueKey = '';

        // menu layout: header, scrolling list (Syncing, Waiting, Recent),
        // Open folder, Settings
        this._header = new PopupMenu.PopupMenuItem('', {reactive: false});
        this._header.label.add_style_class_name('onedriver-header');
        this.menu.addMenuItem(this._header);

        const scrollSection = new PopupMenu.PopupMenuSection();
        this.menu.addMenuItem(scrollSection);
        const list = new PopupMenu.PopupMenuSection();
        scrollSection.addMenuItem(list); // connects item signals to the menu
        scrollSection.box.remove_child(list.actor);
        this._scroll = new St.ScrollView({
            style_class: 'onedriver-scroll',
            hscrollbar_policy: St.PolicyType.NEVER,
            vscrollbar_policy: St.PolicyType.AUTOMATIC,
            overlay_scrollbars: true,
        });
        this._scroll.child = list.actor;
        scrollSection.box.add_child(this._scroll);

        this._activeSection = new PopupMenu.PopupMenuSection();
        list.addMenuItem(this._activeSection);
        this._queueSection = new PopupMenu.PopupMenuSection();
        list.addMenuItem(this._queueSection);
        this._recentSection = new PopupMenu.PopupMenuSection();
        list.addMenuItem(this._recentSection);
        this.menu.addMenuItem(new PopupMenu.PopupSeparatorMenuItem());
        this._openItem = new PopupMenu.PopupMenuItem('Open OneDrive Folder');
        this._openItem.connect('activate', () => {
            if (this._mount)
                Gio.AppInfo.launch_default_for_uri(
                    Gio.File.new_for_path(this._mount).get_uri(), null);
        });
        this.menu.addMenuItem(this._openItem);
        const prefsItem = new PopupMenu.PopupMenuItem('Settings');
        prefsItem.connect('activate', () => ext.openPreferences());
        this.menu.addMenuItem(prefsItem);

        this._card = new DownloadCard(this, this._settings, path => this._cancel(path));

        this.menu.connect('open-state-changed', (_m, open) => {
            if (open) {
                this._refresh();
                this._pollTransfers();
            }
        });

        this._bus = Gio.DBus.session;
        this._watchId = Gio.bus_watch_name_on_connection(
            this._bus, BUS_NAME, Gio.BusNameWatcherFlags.NONE,
            () => {
                this._running = true;
                this._call('GetMountpoint', null, v => {
                    [this._mount] = v;
                    this._refresh();
                    this._pollTransfers();
                });
            },
            () => {
                this._running = false;
                this._recent = [];
                this._setTransfers([], 0);
                this._renderRecent();
                this._updateHeader();
            });
        this._sigId = this._bus.signal_subscribe(
            null, IFACE, 'StatusChanged', OBJ_PATH, null,
            Gio.DBusSignalFlags.NONE, () => this._queueRefresh());
        this._transferSigId = this._bus.signal_subscribe(
            null, IFACE, 'TransfersChanged', OBJ_PATH, null,
            Gio.DBusSignalFlags.NONE, () => this._pollTransfers());
        this._pollId = GLib.timeout_add_seconds(GLib.PRIORITY_DEFAULT, POLL_SECONDS, () => {
            if (this._running)
                this._refresh();
            return GLib.SOURCE_CONTINUE;
        });
        this._updateHeader();
    }

    _setIcon(state) {
        if (state === this._iconState)
            return;
        this._iconState = state;
        this._icon.gicon = Gio.FileIcon.new(
            this._ext.dir.get_child('icons').get_child(`onedriver-${state}.svg`));
    }

    _call(method, params, cb, onError) {
        this._bus.call(BUS_NAME, OBJ_PATH, IFACE, method, params, null,
            Gio.DBusCallFlags.NO_AUTO_START, 3000, null, (bus, res) => {
                let value;
                try {
                    value = bus.call_finish(res).recursiveUnpack();
                } catch (e) {
                    // daemon went away mid-call; name watcher handles state
                    onError?.();
                    return;
                }
                cb(value);
            });
    }

    _queueRefresh() {
        if (this._refreshId)
            return;
        this._refreshId = GLib.timeout_add(GLib.PRIORITY_DEFAULT, 300, () => {
            this._refreshId = 0;
            this._refresh();
            return GLib.SOURCE_REMOVE;
        });
    }

    _refresh() {
        if (!this._running)
            return;
        this._call('GetActivity', null, ([online, _active, recent]) => {
            this._online = online;
            this._recent = recent;
            this._renderRecent();
            this._updateHeader();
        });
    }

    // Poll GetTransfers quickly while anything is in flight; stop when idle.
    _pollTransfers() {
        if (!this._running || this._transferCallPending)
            return;
        if (this._transferPollId) {
            GLib.source_remove(this._transferPollId);
            this._transferPollId = 0;
        }
        this._transferCallPending = true;
        this._call('GetTransfers', null, ([list, queued]) => {
            this._transferCallPending = false;
            this._setTransfers(list.map(parseTransfer), queued);
            if ((this._transfers.length || this._queueTotal) && this._running) {
                this._transferPollId = GLib.timeout_add(GLib.PRIORITY_DEFAULT, TRANSFER_POLL_MS, () => {
                    this._transferPollId = 0;
                    this._pollTransfers();
                    return GLib.SOURCE_REMOVE;
                });
            }
        }, () => {
            this._transferCallPending = false;
        });
    }

    _setTransfers(all, queueTotal) {
        const hadAny = this._transfers.length > 0;
        this._transfers = all.filter(t => t.kind !== 'queued');
        this._queue = all.filter(t => t.kind === 'queued');
        this._queueTotal = Math.max(queueTotal, this._queue.length);
        this._card.update(this._transfers);
        this._renderActive();
        this._renderQueue();
        this._updateHeader();
        if (hadAny && !this._transfers.length)
            this._queueRefresh(); // pick up "Downloaded" entries in Recent
    }

    _errors() {
        // recent is newest first: an error is unresolved if nothing newer
        // succeeded for the same path
        const errorPaths = new Set();
        this._recent.forEach(([p, k], i) => {
            if (k === 'error' && !this._recent.slice(0, i).some(([p2, k2]) => p2 === p && k2 !== 'error'))
                errorPaths.add(p);
        });
        return errorPaths.size;
    }

    _updateHeader() {
        const n = this._transfers.length;
        const errors = this._errors();
        let state, header;
        if (!this._running) {
            state = 'offline';
            header = 'onedriver is not running';
        } else if (!this._online) {
            state = 'offline';
            header = 'Offline. Changes will sync when you reconnect';
        } else if (n || this._queueTotal) {
            const q = this._queueTotal;
            state = 'syncing';
            header = n ? `Syncing ${n} item${n === 1 ? '' : 's'}` : '';
            if (q)
                header += n ? ` · ${q} waiting` : `${q} item${q === 1 ? '' : 's'} waiting to download`;
        } else if (errors) {
            state = 'error';
            header = `${errors} item${errors === 1 ? '' : 's'} couldn't sync`;
        } else {
            state = 'idle';
            header = 'Up to date';
        }
        this._setIcon(state);
        this._header.label.text = header;
        this._openItem.setSensitive(!!this._mount && this._running);
    }

    // Updates rows in place so the open menu doesn't flicker at 150 ms polls.
    _renderActive() {
        const shown = this._transfers.slice(0, MAX_ACTIVE);
        const keys = shown.map(t => `${t.kind}:${t.path}`);
        const same = keys.length === this._transferRows.size &&
            keys.every(k => this._transferRows.has(k)) &&
            this._activeOverflow === this._transfers.length - shown.length;
        if (same) {
            shown.forEach((t, i) => this._transferRows.get(keys[i]).update(t));
            return;
        }

        this._activeSection.removeAll();
        this._transferRows.clear();
        this._activeOverflow = this._transfers.length - shown.length;
        if (!shown.length)
            return;
        this._activeSection.addMenuItem(new PopupMenu.PopupSeparatorMenuItem('Syncing'));
        shown.forEach((t, i) => {
            const item = new TransferItem(t, this._relDir(t.path), () => this._cancel(t.path));
            item.connect('activate', () => this._showInFiles(t.path));
            this._transferRows.set(keys[i], item);
            this._activeSection.addMenuItem(item);
        });
        if (this._activeOverflow > 0)
            this._activeSection.addMenuItem(new PopupMenu.PopupMenuItem(
                `and ${this._activeOverflow} more…`, {reactive: false}));
    }

    // "Waiting to download": the first few queued files, the rest behind a
    // Show more toggle. Rebuilt only when what's visible changes.
    _renderQueue() {
        const limit = this._queueExpanded ? QUEUE_EXPANDED_MAX : QUEUE_PREVIEW;
        const shown = this._queue.slice(0, limit);
        const key = `${this._queueTotal}|${this._queueExpanded}|${shown.map(t => t.path).join('\n')}`;
        if (key === this._queueKey)
            return;
        this._queueKey = key;

        this._queueSection.removeAll();
        if (!this._queueTotal) {
            this._queueExpanded = false;
            return;
        }
        this._queueSection.addMenuItem(new PopupMenu.PopupSeparatorMenuItem(
            `Waiting to download (${this._queueTotal})`));
        for (const t of shown) {
            const size = t.total ? `${GLib.format_size(t.total)} · ` : '';
            const item = new ActivityItem('content-loading-symbolic', basename(t.path),
                `${size}${this._relDir(t.path)}`, false);
            item.connect('activate', () => this._showInFiles(t.path));
            this._queueSection.addMenuItem(item);
        }
        const hidden = this._queueTotal - shown.length;
        if (this._queueExpanded && hidden > 0) {
            this._queueSection.addMenuItem(new PopupMenu.PopupMenuItem(
                `and ${hidden} more…`, {reactive: false}));
        }
        if (this._queueTotal > QUEUE_PREVIEW) {
            const toggle = new ToggleItem('', () => {
                this._queueExpanded = !this._queueExpanded;
                this._renderQueue();
            });
            toggle.setExpanded(this._queueExpanded, this._queueExpanded
                ? 'Show fewer'
                : `Show ${this._queueTotal - QUEUE_PREVIEW} more`);
            this._queueSection.addMenuItem(toggle);
        }
    }

    _renderRecent() {
        this._recentSection.removeAll();
        if (!this._recent.length)
            return;
        this._recentSection.addMenuItem(new PopupMenu.PopupSeparatorMenuItem('Recent'));
        for (const [path, kind, detail, time] of this._recent.slice(0, MAX_RECENT)) {
            const k = KIND[kind] ?? {icon: 'emblem-default-symbolic', verb: kind};
            const sub = kind === 'error' && detail
                ? detail
                : `${k.verb} · ${ago(time)}`;
            const item = new ActivityItem(k.icon, basename(path) || 'OneDrive', sub, kind === 'error');
            item.connect('activate', () => this._showInFiles(path));
            this._recentSection.addMenuItem(item);
        }
    }

    _cancel(path) {
        this._call('CancelTransfer', new GLib.Variant('(s)', [path]), () => this._pollTransfers());
    }

    _relDir(path) {
        const dir = GLib.path_get_dirname(path);
        if (this._mount && dir.startsWith(this._mount))
            return `OneDrive${dir.slice(this._mount.length)}`;
        return dir;
    }

    _showInFiles(path) {
        const uri = Gio.File.new_for_path(path).get_uri();
        this._bus.call('org.freedesktop.FileManager1', '/org/freedesktop/FileManager1',
            'org.freedesktop.FileManager1', 'ShowItems',
            new GLib.Variant('(ass)', [[uri], '']), null,
            Gio.DBusCallFlags.NONE, -1, null, null);
    }

    destroy() {
        if (this._watchId)
            Gio.bus_unwatch_name(this._watchId);
        for (const id of [this._sigId, this._transferSigId]) {
            if (id)
                this._bus.signal_unsubscribe(id);
        }
        for (const id of [this._pollId, this._refreshId, this._transferPollId]) {
            if (id)
                GLib.source_remove(id);
        }
        this._watchId = this._sigId = this._transferSigId = 0;
        this._pollId = this._refreshId = this._transferPollId = 0;
        this._card?.destroy();
        this._card = null;
        super.destroy();
    }
});

export default class OneDriverStatusExtension extends Extension {
    enable() {
        this._indicator = new Indicator(this);
        Main.panel.addToStatusArea(this.uuid, this._indicator);
    }

    disable() {
        this._indicator?.destroy();
        this._indicator = null;
    }
}
