// Settings window for the onedriver extension.
//
// Sync and thumbnail options belong to onedriver itself and are read and
// written over D-Bus (they apply even without this extension). Options about
// the top-bar indicator are stored in the extension's GSettings.

import Adw from 'gi://Adw';
import Gio from 'gi://Gio';
import GLib from 'gi://GLib';
import Gtk from 'gi://Gtk';

import {ExtensionPreferences} from 'resource:///org/gnome/Shell/Extensions/js/extensions/prefs.js';

const BUS_NAME = 'io.github.onedriver.Sync';
const OBJ_PATH = '/io/github/onedriver/Sync';
const IFACE = 'io.github.onedriver.Sync1';

// onedriver settings shown in the window: key -> row definition
const DAEMON_SWITCHES = [
    {
        group: 'thumbs',
        key: 'cloudThumbnails',
        title: 'Use OneDrive thumbnails',
        subtitle: 'For files that aren’t on this device, show the thumbnail OneDrive already made instead of downloading the file',
    },
    {
        group: 'thumbs',
        key: 'blockThumbnailers',
        title: 'Don’t download files just to make thumbnails',
        subtitle: 'Thumbnail tools get OneDrive’s thumbnail, or a file-type icon if there is none',
    },
    {
        group: 'thumbs',
        key: 'embeddedPreviews',
        title: 'Clip Studio and Blender previews',
        subtitle: 'Show the preview saved inside .clip and .blend files. For files that aren’t on this device, only the part holding the preview is downloaded',
    },
];

export default class OneDriverPreferences extends ExtensionPreferences {
    fillPreferencesWindow(window) {
        const settings = this.getSettings();
        const bus = Gio.DBus.session;
        const rows = new Map(); // daemon key -> row
        let updating = false;

        window.set_default_size(640, 720);
        const page = new Adw.PreferencesPage({
            title: 'OneDrive',
            icon_name: 'folder-remote-symbolic',
        });
        window.add(page);

        // status row, shown when onedriver isn't running
        const statusGroup = new Adw.PreferencesGroup();
        const statusRow = new Adw.ActionRow({
            title: 'onedriver isn’t running',
            subtitle: 'Sync and thumbnail settings can be changed once a OneDrive folder is mounted.',
        });
        statusRow.add_prefix(new Gtk.Image({icon_name: 'dialog-warning-symbolic'}));
        statusGroup.add(statusRow);
        page.add(statusGroup);

        const groups = {
            thumbs: new Adw.PreferencesGroup({
                title: 'Thumbnails',
                description: 'Showing a thumbnail normally means reading the file, which for OneDrive files means downloading all of it.',
            }),
            sync: new Adw.PreferencesGroup({
                title: 'Kept on This Device',
                description: 'Folders set to “Always Keep on This Device” download new and changed files automatically.',
            }),
        };
        page.add(groups.thumbs);
        page.add(groups.sync);

        // storage: cache usage and clearing
        const storage = new Adw.PreferencesGroup({
            title: 'Storage',
            description: 'Space onedriver uses on this device. Cleared items are fetched again from OneDrive when needed.',
        });
        const storageRows = {};
        const addStorageRow = (key, title, button, confirm) => {
            const row = new Adw.ActionRow({title, subtitle: 'Calculating\u2026'});
            const btn = new Gtk.Button({label: button, valign: Gtk.Align.CENTER});
            if (confirm)
                btn.add_css_class('destructive-action');
            btn.connect('clicked', () => {
                if (!confirm) {
                    clearCache(key, btn);
                    return;
                }
                const dialog = new Adw.AlertDialog({heading: confirm.heading, body: confirm.body});
                dialog.add_response('cancel', 'Cancel');
                dialog.add_response('clear', button);
                dialog.set_response_appearance('clear', Adw.ResponseAppearance.DESTRUCTIVE);
                dialog.set_default_response('cancel');
                dialog.choose(window, null, (d, res) => {
                    if (d.choose_finish(res) === 'clear')
                        clearCache(key, btn);
                });
            });
            row.add_suffix(btn);
            storage.add(row);
            storageRows[key] = row;
        };
        addStorageRow('downloads', 'Downloaded files', 'Free Up Space', {
            heading: 'Free up space?',
            body: 'Downloaded files are removed from this device and stay in OneDrive. ' +
                'Files in folders set to \u201cAlways Keep on This Device\u201d, files that are open, ' +
                'and files with changes not yet uploaded are kept.',
        });
        addStorageRow('thumbnails', 'Thumbnails', 'Clear', null);
        addStorageRow('listings', 'Folder listings', 'Refresh', null);
        storageRows.listings.subtitle = 'Lists every folder from OneDrive again the next time it\u2019s opened';
        page.add(storage);

        const plural = (n, word) => `${n} ${word}${n === 1 ? '' : 's'}`;
        const refreshUsage = () => {
            bus.call(BUS_NAME, OBJ_PATH, IFACE, 'GetCacheUsage', null, null,
                Gio.DBusCallFlags.NO_AUTO_START, 30000, null, (b, res) => {
                    let u;
                    try {
                        u = b.call_finish(res).deepUnpack().map(Number);
                    } catch (e) {
                        return;
                    }
                    const [down, downN, kept, keptN, thumbs, thumbsN] = u;
                    storageRows.downloads.subtitle = `${GLib.format_size(down)} in ${plural(downN, 'file')}` +
                        (keptN ? ` \u00b7 ${GLib.format_size(kept)} kept on this device` : '');
                    storageRows.thumbnails.subtitle = `${GLib.format_size(thumbs)} in ${plural(thumbsN, 'image')}`;
                });
        };
        const clearCache = (key, btn) => {
            btn.sensitive = false;
            bus.call(BUS_NAME, OBJ_PATH, IFACE, 'ClearCache', new GLib.Variant('(s)', [key]), null,
                Gio.DBusCallFlags.NO_AUTO_START, -1, null, (b, res) => {
                    btn.sensitive = true;
                    let title;
                    try {
                        const [freed] = b.call_finish(res).deepUnpack();
                        title = key === 'listings'
                            ? 'Folder listings will be refreshed'
                            : `Freed ${GLib.format_size(Number(freed))}`;
                    } catch (e) {
                        title = 'Couldn\u2019t clear the cache';
                    }
                    window.add_toast(new Adw.Toast({title}));
                    refreshUsage();
                });
        };

        const setDaemon = (key, variant) => {
            if (updating)
                return;
            bus.call(BUS_NAME, OBJ_PATH, IFACE, 'SetSetting',
                new GLib.Variant('(sv)', [key, variant]), null,
                Gio.DBusCallFlags.NO_AUTO_START, 3000, null, (b, res) => {
                    try {
                        b.call_finish(res);
                    } catch (e) {
                        logError(e, `onedriver: could not change ${key}`);
                    }
                });
        };

        for (const def of DAEMON_SWITCHES) {
            const row = new Adw.SwitchRow({title: def.title, subtitle: def.subtitle});
            row.connect('notify::active', () =>
                setDaemon(def.key, GLib.Variant.new_boolean(row.active)));
            groups[def.group].add(row);
            rows.set(def.key, row);
        }

        const pinRow = new Adw.SpinRow({
            title: 'Check for new files every',
            subtitle: 'Minutes. Changes OneDrive reports are picked up right away regardless.',
            adjustment: new Gtk.Adjustment({lower: 1, upper: 1440, step_increment: 1, page_increment: 15}),
        });
        pinRow.connect('notify::value', () =>
            setDaemon('pinCheckMinutes', GLib.Variant.new_int32(pinRow.value)));
        groups.sync.add(pinRow);
        rows.set('pinCheckMinutes', pinRow);

        // extension settings
        const cardGroup = new Adw.PreferencesGroup({
            title: 'Download Progress',
            description: 'When a program opens a file that isn’t on this device, it waits while the file downloads.',
        });
        const cardRow = new Adw.SwitchRow({
            title: 'Show download progress',
            subtitle: 'A card under the top bar with progress and a Cancel button',
        });
        settings.bind('show-download-card', cardRow, 'active', Gio.SettingsBindFlags.DEFAULT);
        cardGroup.add(cardRow);
        const delayRow = new Adw.SpinRow({
            title: 'Show after',
            subtitle: 'Milliseconds. Quicker downloads never show the card.',
            adjustment: new Gtk.Adjustment({lower: 0, upper: 10000, step_increment: 100, page_increment: 500}),
        });
        settings.bind('download-card-delay', delayRow, 'value', Gio.SettingsBindFlags.DEFAULT);
        cardRow.bind_property('active', delayRow, 'sensitive', 0x2 /* SYNC_CREATE */);
        cardGroup.add(delayRow);
        page.add(cardGroup);

        // daemon state
        const apply = values => {
            updating = true;
            for (const [key, row] of rows) {
                if (!(key in values))
                    continue;
                if (row instanceof Adw.SwitchRow)
                    row.active = values[key];
                else
                    row.value = values[key];
            }
            updating = false;
        };
        const setRunning = running => {
            statusGroup.visible = !running;
            groups.thumbs.sensitive = running;
            groups.sync.sensitive = running;
            storage.sensitive = running;
            if (running)
                refreshUsage();
        };
        setRunning(false);

        const watchId = Gio.bus_watch_name_on_connection(bus, BUS_NAME,
            Gio.BusNameWatcherFlags.NONE,
            () => {
                bus.call(BUS_NAME, OBJ_PATH, IFACE, 'GetSettings', null, null,
                    Gio.DBusCallFlags.NO_AUTO_START, 3000, null, (b, res) => {
                        try {
                            const [values] = b.call_finish(res).recursiveUnpack();
                            apply(values);
                            setRunning(true);
                        } catch (e) {
                            // older onedriver without settings support
                            setRunning(false);
                        }
                    });
            },
            () => setRunning(false));
        const sigId = bus.signal_subscribe(null, IFACE, 'SettingsChanged', OBJ_PATH, null,
            Gio.DBusSignalFlags.NONE, (_c, _s, _p, _i, _n, params) => {
                const [values] = params.recursiveUnpack();
                apply(values);
            });

        window.connect('close-request', () => {
            Gio.bus_unwatch_name(watchId);
            bus.signal_unsubscribe(sigId);
            return false;
        });
    }
}
