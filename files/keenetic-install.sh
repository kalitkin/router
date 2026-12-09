#!/bin/sh
# Keenetic VPN Installer
# Usage:  curl -s https://cdn.self-music.ru/packages/keenetic-install.sh | sh
# Requires: Entware installed (/opt), internet access
# Sources: cdn.self-music.ru (Moscow) -> self-music.online (Amsterdam) -> GitHub Release for vpnd

CDN="https://cdn.self-music.ru/packages/latest"
CDN_FB="https://self-music.online/packages/latest"
SCRIPTS="https://cdn.self-music.ru/packages/scripts"
SCRIPTS_FB="https://self-music.online/router/keenetic"
SCRIPTS_GH="https://raw.githubusercontent.com/kalitkin/router/main/files"
VPND_GH="https://github.com/kalitkin/router/releases/download/vpnd-1.3.0-r31"
LOG="/tmp/vpn-keenetic-install.log"

log() { printf '%s %s\n' "$(date '+%H:%M:%S')" "$*" | tee -a "$LOG"; }

# ── 1. Detect architecture ────────────────────────────────────────────────────

detect_arch() {
    EA=$(opkg print-architecture 2>/dev/null \
        | awk '$1=="arch" && $3>=10 {print $2}' \
        | grep -v '^all$\|^noarch$' | tail -1)
    case "$EA" in
        mipselsf|mipsel-*|mipsel_*) echo "mipsle-softfloat" ; return ;;
        mipssf|mips-*|mips_*)       echo "mips-softfloat"   ; return ;;
        aarch64*)                    echo "aarch64_generic"   ; return ;;
        armv7*)                      echo "armv7"             ; return ;;
        armv6*)                      echo "armv6"             ; return ;;
        armv5*)                      echo "armv5"             ; return ;;
    esac
    case "$(uname -m)" in
        aarch64) echo "aarch64_generic" ;;
        armv7l)  echo "armv7" ;;
        armv6l)  echo "armv6" ;;
        mips)    echo "mipsle-softfloat" ;;
        *)       echo "" ;;
    esac
}

ARCH=$(detect_arch)
if [ -z "$ARCH" ]; then
    log "ERROR: cannot detect architecture"
    log "  opkg print-architecture: $(opkg print-architecture 2>/dev/null | head -5)"
    log "  uname -m: $(uname -m)"
    exit 1
fi
log "Architecture: $ARCH"

# ── 2. Install required packages ──────────────────────────────────────────────

install_pkg() {
    if ! command -v "$2" > /dev/null 2>&1; then
        log "Installing $1..."
        opkg install "$1" > /dev/null 2>&1 || { log "ERROR: failed to install $1"; exit 1; }
    fi
}

install_pkg curl     curl
install_pkg iptables iptables

# ── 3. Directories ────────────────────────────────────────────────────────────

mkdir -p /opt/usr/bin /opt/usr/share
mkdir -p /opt/etc/vpn /opt/etc/sing-box /opt/etc/init.d /opt/etc/ndm/fs.d

# ── 3. Download vpnd ──────────────────────────────────────────────────────────

# hash_ok <binary> <sha256-file> — 0 if the sidecar exists and matches
hash_ok() {
    [ -f "$2" ] || return 1
    _want=$(cut -d' ' -f1 "$2")
    _got=$(sha256sum "$1" | cut -d' ' -f1)
    [ -n "$_want" ] && [ "$_want" = "$_got" ]
}

CURL="curl -sf --connect-timeout 10 --max-time 180 --retry 2"

# try_vpnd <base> — download $ARCH/vpnd (+sha256 if present) and verify
try_vpnd() {
    _base="$1"
    $CURL -o /opt/usr/bin/vpnd.new "$_base/$ARCH/vpnd" || return 1
    if $CURL -o /tmp/vpnd.sha256 "$_base/$ARCH/vpnd.sha256"; then
        if ! hash_ok /opt/usr/bin/vpnd.new /tmp/vpnd.sha256; then
            log "HASH MISMATCH: $_base/$ARCH/vpnd"
            rm -f /opt/usr/bin/vpnd.new
            return 1
        fi
        log "vpnd hash OK"
    fi
    chmod +x /opt/usr/bin/vpnd.new
    return 0
}

log "Downloading vpnd..."
# Prefer CDN (Moscow, reachable from RU), then Amsterdam main, then GitHub.
# The Amsterdam main may be blocked from RU; CDN vpnd may be stale but works.
if try_vpnd "$CDN"; then
    log "vpnd source: CDN"
elif try_vpnd "$CDN_FB"; then
    log "vpnd source: main"
elif $CURL -o /opt/usr/bin/vpnd.new "$VPND_GH/vpnd-$ARCH" \
     && $CURL -o /tmp/vpnd.sha256 "$VPND_GH/vpnd-$ARCH.sha256" \
     && hash_ok /opt/usr/bin/vpnd.new /tmp/vpnd.sha256; then
    log "vpnd source: GitHub Release"
    chmod +x /opt/usr/bin/vpnd.new
else
    log "ERROR: failed to download vpnd (tried CDN, main, GitHub)"
    exit 1
fi
mv /opt/usr/bin/vpnd.new /opt/usr/bin/vpnd
log "vpnd: $(ls -lh /opt/usr/bin/vpnd | awk '{print $5}')"

# ── 4. Download sing-box ──────────────────────────────────────────────────────

log "Downloading sing-box..."
SINGBOX_GZ=/opt/usr/share/sing-box.tar.gz

fetch_sg_gz() {
    $CURL -o "$SINGBOX_GZ.tmp" "$1/$ARCH/sing-box.tar.gz" && mv "$SINGBOX_GZ.tmp" "$SINGBOX_GZ"
}

# Prefer pre-compressed .tar.gz (much smaller download).
# If unavailable on both CDNs, download the full binary and compress locally.
if fetch_sg_gz "$CDN" || fetch_sg_gz "$CDN_FB"; then
    log "sing-box.tar.gz: $(ls -lh "$SINGBOX_GZ" | awk '{print $5}') (from CDN)"
else
    log "No .tar.gz on CDNs — downloading full binary (~58 MB)..."
    _ok=0
    for _b in "$CDN" "$CDN_FB"; do
        if $CURL -o /tmp/sing-box "$_b/$ARCH/sing-box"; then _ok=1; break; fi
    done
    [ "$_ok" = "1" ] || { log "ERROR: failed to download sing-box"; exit 1; }
    chmod +x /tmp/sing-box
    cd /tmp && tar czf "$SINGBOX_GZ" sing-box
    log "sing-box.tar.gz: $(ls -lh "$SINGBOX_GZ" | awk '{print $5}') (compressed locally)"
fi

# ── 5. Install init scripts ───────────────────────────────────────────────────

log "Installing init scripts..."

# get_script <name> <out> — prefer repo/GitHub (Keenetic-specific),
# then Amsterdam main, then CDN (last; may be stale)
get_script() {
    case "$1" in
        vpn-connect.sh) _gh="$SCRIPTS_GH/vpn-connect-keenetic.sh" ;;
        *)              _gh="$SCRIPTS_GH/$1" ;;
    esac
    $CURL -o "$2" "$_gh" && return 0
    $CURL -o "$2" "$SCRIPTS_FB/$1" && return 0
    $CURL -o "$2" "$SCRIPTS/$1"
}

get_script S99vpnd        /opt/etc/init.d/S99vpnd  || { log "ERROR: S99vpnd download failed";  exit 1; }
get_script sing-box-init  /opt/etc/init.d/sing-box || { log "ERROR: sing-box-init failed";     exit 1; }
get_script vpn-connect.sh /opt/etc/vpn-connect.sh  || { log "ERROR: vpn-connect.sh failed";     exit 1; }
chmod +x /opt/etc/init.d/S99vpnd /opt/etc/init.d/sing-box /opt/etc/vpn-connect.sh

# ── 6. Autostart on boot ─────────────────────────────────────────────────────

log "Setting up autostart..."
cat > /opt/etc/ndm/fs.d/010-entware.sh << 'HOOK'
#!/bin/sh
[ -x /opt/etc/init.d/rc.unslung ] && /opt/etc/init.d/rc.unslung start
HOOK
chmod +x /opt/etc/ndm/fs.d/010-entware.sh

# netfilter.d hook: NDM rebuilds iptables on every reconfigure (WAN change, reboot,
# firewall edit) and wipes our custom chains. This restores redirect/filter rules each time.
# NDM passes $type (iptables/ip6tables) and $table (filter/nat/mangle/raw).
# We use nat (VPNBOT_REDIR) and filter (VPNBOT_QUIC) — trigger on both.
mkdir -p /opt/etc/ndm/netfilter.d
cat > /opt/etc/ndm/netfilter.d/100-vpnd.sh << 'NFHOOK'
#!/bin/sh
[ "$type" = "iptables" ] || exit 0
case "$table" in nat|filter) ;; *) exit 0 ;; esac
[ -x /opt/etc/init.d/S99vpnd ] && /opt/etc/init.d/S99vpnd retproxy
NFHOOK
chmod +x /opt/etc/ndm/netfilter.d/100-vpnd.sh

# ── Done ──────────────────────────────────────────────────────────────────────

log ""
log "====================================="
log "  Installation complete!"
log "====================================="
log ""
log "  1. Get a 6-digit code from Telegram bot"
log "  2. Register:"
log "       /opt/etc/vpn-connect.sh 123456"
log ""
log "  3. Start VPN:"
log "       /opt/etc/init.d/S99vpnd start"
log ""
log "  Logs: show log (NDM CLI) or logread | grep -E 'vpnd|singbox'"
log "====================================="
