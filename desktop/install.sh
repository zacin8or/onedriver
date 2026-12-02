#!/usr/bin/env bash
# Install (or remove) the onedriver desktop integration for the current user.
#
#   desktop/install.sh            install ./onedriver + all desktop pieces
#   desktop/install.sh --uninstall
#
# Installs:
#   ~/.local/bin/onedriver-desktop                       patched onedriver
#   ~/.config/systemd/user/onedriver@.service.d/desktop.conf  run it for mounts
#   ~/.local/share/nautilus-python/extensions/onedriver_sync.py
#   ~/.local/share/gnome-shell/extensions/onedriver-status@onedriver.local/
#   ~/.local/share/icons/hicolor/scalable/{emblems,places}/...onedriver*.svg
# and keeps the GNOME indexer (localsearch) out of folders named "OneDrive",
# since indexing opens - and therefore downloads - every file.
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"
data="${XDG_DATA_HOME:-$HOME/.local/share}"
conf="${XDG_CONFIG_HOME:-$HOME/.config}"
bin="$HOME/.local/bin/onedriver-desktop"
dropin="$conf/systemd/user/onedriver@.service.d/desktop.conf"
nautilus_ext="$data/nautilus-python/extensions/onedriver_sync.py"
shell_uuid="onedriver-status@onedriver.local"
shell_ext="$data/gnome-shell/extensions/$shell_uuid"
icons="$data/icons/hicolor/scalable"

restart_mounts() {
    systemctl --user daemon-reload
    for unit in $(systemctl --user list-units --plain --no-legend 'onedriver@*.service' | awk '{print $1}'); do
        echo "Restarting $unit"
        systemctl --user restart "$unit"
    done
}

shell_ext_enabled() {
    local cur
    cur="$(gsettings get org.gnome.shell enabled-extensions)"
    if [ "$1" = on ]; then
        [[ "$cur" == *"'$shell_uuid'"* ]] && return
        [[ "$cur" == "@as []" || "$cur" == "[]" ]] && cur="['$shell_uuid']" || cur="${cur%]}, '$shell_uuid']"
    else
        cur="$(sed -e "s/, '$shell_uuid'//; s/'$shell_uuid', //; s/'$shell_uuid'//" <<<"$cur")"
    fi
    gsettings set org.gnome.shell enabled-extensions "$cur"
}

if [ "${1:-}" = "--uninstall" ]; then
    rm -f "$bin" "$dropin" "$nautilus_ext"
    rm -rf "$shell_ext"
    rm -f "$icons"/emblems/emblem-onedriver-*.svg "$icons"/places/folder-onedriver*.svg
    shell_ext_enabled off || true
    restart_mounts
    command -v nautilus >/dev/null && nautilus -q 2>/dev/null || true
    echo "Uninstalled. Mounts now use the system onedriver."
    exit 0
fi

[ -x "$repo/onedriver" ] || { echo "No ./onedriver binary; run desktop/build.sh first." >&2; exit 1; }

install -Dm755 "$repo/onedriver" "$bin"
install -Dm644 /dev/stdin "$dropin" <<EOF
# onedriver with desktop integration (from $repo)
[Service]
ExecStart=
ExecStart=%h/.local/bin/onedriver-desktop %f
EOF

install -Dm644 "$repo/desktop/nautilus/onedriver_sync.py" "$nautilus_ext"
rm -rf "$shell_ext" && mkdir -p "$(dirname "$shell_ext")"
cp -r "$repo/desktop/gnome-shell/$shell_uuid" "$shell_ext"
glib-compile-schemas "$shell_ext/schemas"
install -d "$icons/emblems" "$icons/places"
install -m644 "$repo"/desktop/icons/emblem-onedriver-*.svg "$icons/emblems/"
# symbolic icon goes in scalable/places too: hicolor doesn't index symbolic/places
install -m644 "$repo"/desktop/icons/folder-onedriver*.svg "$icons/places/"

# keep the indexer out of OneDrive (it would download everything)
ign="$(gsettings get org.freedesktop.Tracker3.Miner.Files ignored-directories 2>/dev/null || true)"
if [ -n "$ign" ] && [[ "$ign" != *"'OneDrive'"* ]]; then
    gsettings set org.freedesktop.Tracker3.Miner.Files ignored-directories "${ign%]}, 'OneDrive']"
fi

shell_ext_enabled on || true
restart_mounts
command -v nautilus >/dev/null && nautilus -q 2>/dev/null || true

echo "Installed. Log out and back in once to load the top-bar indicator."
